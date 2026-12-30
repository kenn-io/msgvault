package matrix

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/whatsapp"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// A mautrix-whatsapp bridge puts every WhatsApp chat of its logins in a Matrix
// portal room. Archived as plain Matrix rooms, those messages would carry
// Matrix ghost IDs instead of phone numbers and Matrix event IDs instead of
// WhatsApp message IDs, so they would neither join the people that the native
// WhatsApp importers identify by phone nor deduplicate against them.
//
// The bridge database holds what the Matrix events lack: each event's
// WhatsApp message ID, the chat and sender JIDs, and the LID-to-phone map.
// ImportWhatsAppBridge reads it, fetches each event's content from Matrix, and
// writes the messages into the whatsapp source of the login's phone number,
// with the same conversation keys, message IDs and phone identities as the
// WhatsApp Desktop importer. A message both importers see is stored once.

const (
	// WhatsAppBridgeSyncType names the sync runs this importer records on
	// the whatsapp source of each bridge login.
	WhatsAppBridgeSyncType  = "whatsapp_matrix_bridge"
	whatsAppBridgeRawFormat = "matrix_whatsapp_json"
	whatsAppSourceType      = "whatsapp"
	// whatsAppBridgeWindow adds overlap to each incremental run.
	whatsAppBridgeWindow = 7 * 24 * time.Hour
)

// WhatsAppBridge is a read-only handle on a mautrix-whatsapp database.
type WhatsAppBridge struct {
	db *sql.DB
}

// OpenWhatsAppBridge opens the bridge's SQLite database read-only. The
// bridge owns the file and its WAL sidecars, so the archive never writes.
func OpenWhatsAppBridge(ctx context.Context, path string) (*WhatsAppBridge, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve mautrix-whatsapp database path: %w", err)
	}
	if _, err := os.Stat(abs); err != nil {
		return nil, fmt.Errorf("open mautrix-whatsapp database: %w", err)
	}
	uriPath := filepath.ToSlash(abs)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	dsn := (&url.URL{Scheme: "file", Path: uriPath, RawQuery: "mode=ro&_busy_timeout=5000"}).String()
	db, err := sql.Open(sqliteutil.ImportDriverName(), dsn)
	if err != nil {
		return nil, fmt.Errorf("open mautrix-whatsapp database: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open mautrix-whatsapp database: %w", err)
	}
	return &WhatsAppBridge{db: db}, nil
}

// Close releases the database handle.
func (b *WhatsAppBridge) Close() error { return b.db.Close() }

// PortalRooms returns the Matrix room IDs of every bridged WhatsApp chat.
// The Matrix importer skips them, since ImportWhatsAppBridge archives them.
func (b *WhatsAppBridge) PortalRooms(ctx context.Context, userID string) ([]string, error) {
	rows, err := b.db.QueryContext(ctx, `SELECT p.mxid, p.id, l.id FROM portal p
		JOIN user_login l ON l.bridge_id = p.bridge_id AND l.user_mxid = ?
		WHERE COALESCE(p.mxid, '') <> '' AND (
		  (p.receiver <> '' AND l.id = p.receiver) OR
		  (p.receiver = '' AND EXISTS (SELECT 1 FROM user_portal u WHERE u.bridge_id = p.bridge_id AND u.user_mxid = l.user_mxid AND u.login_id = l.id AND u.portal_id = p.id AND u.portal_receiver = p.receiver))
		) ORDER BY p.mxid`, userID)
	if err != nil {
		return nil, fmt.Errorf("list WhatsApp portal rooms: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var rooms []string
	seen := make(map[string]bool)
	for rows.Next() {
		var room, chat, login string
		if err := rows.Scan(&room, &chat, &login); err != nil {
			return nil, fmt.Errorf("list WhatsApp portal rooms: %w", err)
		}
		if importableWhatsAppChat(chat) && whatsapp.NormalizePhone(login, "") != "" && !seen[room] {
			rooms = append(rooms, room)
			seen[room] = true
		}
	}
	return rooms, rows.Err()
}

type bridgeLogin struct {
	ID    string // WhatsApp user part of the login, digits only
	Phone string // E.164 form of ID
}

type bridgeMessage struct {
	RawID      string
	WAID       string // WhatsApp message ID, the native importers' source_message_id
	ChatJID    string
	SenderJID  string
	Receiver   string // login ID for direct chats, empty for groups
	EventID    id.EventID
	RoomID     id.RoomID
	PortalName string
	Timestamp  time.Time
	HasEdits   bool
}

// bridgeSnapshot is the bridge state one run needs, read up front.
type bridgeSnapshot struct {
	logins       []bridgeLogin
	lidPhones    map[string]string            // LID user part -> E.164 phone
	contactNames map[string]map[string]string // login ID -> E.164 phone -> name
	groupLogins  map[string][]string          // group JID -> login IDs in it
	messages     []bridgeMessage
	rooms        []string
}

func (b *WhatsAppBridge) snapshot(ctx context.Context, userID string, rooms []string) (*bridgeSnapshot, error) {
	logins, err := b.logins(ctx, userID)
	if err != nil {
		return nil, err
	}
	snap := &bridgeSnapshot{
		logins:       logins,
		rooms:        rooms,
		lidPhones:    map[string]string{},
		contactNames: map[string]map[string]string{},
		groupLogins:  map[string][]string{},
	}
	if len(snap.logins) == 0 {
		return snap, nil
	}
	if err := b.each(ctx, `SELECT lid, pn FROM whatsmeow_lid_map`, nil, func(rows *sql.Rows) error {
		var lid, pn string
		if err := rows.Scan(&lid, &pn); err != nil {
			return err
		}
		if phone := whatsapp.NormalizePhone(pn, ""); phone != "" {
			snap.lidPhones[jidUser(lid)] = phone
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read WhatsApp LID map: %w", err)
	}
	if err := b.each(ctx, `
		SELECT COALESCE(our_jid, ''), COALESCE(their_jid, ''), COALESCE(full_name, ''),
		       COALESCE(first_name, ''), COALESCE(push_name, ''), COALESCE(business_name, '')
		FROM whatsmeow_contacts`, nil, func(rows *sql.Rows) error {
		var ours, theirs, full, first, push, business string
		if err := rows.Scan(&ours, &theirs, &full, &first, &push, &business); err != nil {
			return err
		}
		phone := snap.jidPhone(theirs)
		name := firstNonEmpty(full, first, push, business)
		if phone == "" || name == "" {
			return nil
		}
		login := jidUser(ours)
		if snap.contactNames[login] == nil {
			snap.contactNames[login] = map[string]string{}
		}
		snap.contactNames[login][phone] = name
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read WhatsApp contacts: %w", err)
	}
	if err := b.each(ctx, `
		SELECT portal_id, login_id FROM user_portal
		WHERE portal_receiver = '' AND user_mxid = ? ORDER BY portal_id, login_id`, []any{userID}, func(rows *sql.Rows) error {
		var portal, login string
		if err := rows.Scan(&portal, &login); err != nil {
			return err
		}
		snap.groupLogins[portal] = append(snap.groupLogins[portal], login)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read WhatsApp group logins: %w", err)
	}
	if len(rooms) == 0 {
		return snap, nil
	}
	roomArgs := make([]any, 0, len(rooms))
	for _, room := range rooms {
		roomArgs = append(roomArgs, room)
	}
	// One WhatsApp message can span several Matrix events (parts); the first
	// part carries the message, the native importers store one row per ID.
	// edit_count only counts edits sent from Matrix. The bridge lists the ones
	// that came from WhatsApp in metadata.edits.
	if err := b.each(ctx, `
		SELECT m.id, m.mxid, m.room_id, m.room_receiver, m.timestamp,
		       m.edit_count > 0 OR COALESCE(json_array_length(m.metadata, '$.edits'), 0) > 0,
		       COALESCE(p.mxid, ''), p.name
		FROM message m
		JOIN portal p ON p.bridge_id = m.bridge_id AND p.id = m.room_id AND p.receiver = m.room_receiver
		WHERE p.mxid IN (`+strings.TrimRight(strings.Repeat("?,", len(rooms)), ",")+`)
		  AND m.part_id = (
		    SELECT MIN(first.part_id) FROM message first
		    WHERE first.bridge_id = m.bridge_id AND first.room_receiver = m.room_receiver AND first.id = m.id)
		ORDER BY m.timestamp, m.rowid`, roomArgs, func(rows *sql.Rows) error {
		var rawID, mxid, chat, receiver, roomID, portalName string
		var ts int64
		var hasEdits bool
		if err := rows.Scan(&rawID, &mxid, &chat, &receiver, &ts, &hasEdits, &roomID, &portalName); err != nil {
			return err
		}
		sender, waID, ok := splitBridgeMessageID(rawID)
		if strings.HasPrefix(rawID, "fake:") || strings.HasPrefix(waID, "FAKE::") {
			return nil
		}
		// A message the bridge never sent to Matrix has a "~fake:" mxid and
		// no content to fetch.
		if roomID == "" || !strings.HasPrefix(mxid, "$") {
			return nil
		}
		if !ok {
			return fmt.Errorf("unsupported WhatsApp bridge message key for room %s", chat)
		}
		snap.messages = append(snap.messages, bridgeMessage{
			RawID: rawID, WAID: waID, ChatJID: chat, SenderJID: sender, Receiver: receiver,
			EventID: id.EventID(mxid), RoomID: id.RoomID(roomID), PortalName: portalName,
			Timestamp: time.Unix(0, ts).UTC(), HasEdits: hasEdits,
		})
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read WhatsApp bridge messages: %w", err)
	}
	return snap, nil
}

// logins returns the WhatsApp accounts that userID linked to the bridge.
func (b *WhatsAppBridge) logins(ctx context.Context, userID string) ([]bridgeLogin, error) {
	var logins []bridgeLogin
	err := b.each(ctx, `SELECT id FROM user_login WHERE user_mxid = ? ORDER BY id`, []any{userID}, func(rows *sql.Rows) error {
		var loginID string
		if err := rows.Scan(&loginID); err != nil {
			return err
		}
		if phone := whatsapp.NormalizePhone(loginID, ""); phone != "" {
			logins = append(logins, bridgeLogin{ID: loginID, Phone: phone})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read WhatsApp bridge logins: %w", err)
	}
	return logins, nil
}

// waIDForEvent maps a bridged event to its WhatsApp message ID and time.
func (b *WhatsAppBridge) waIDForEvent(ctx context.Context, eventID id.EventID) (string, time.Time, error) {
	var rawID string
	var timestamp int64
	err := b.db.QueryRowContext(ctx, `SELECT id, timestamp FROM message WHERE mxid = ? LIMIT 1`, eventID.String()).Scan(&rawID, &timestamp)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	_, waID, _ := splitBridgeMessageID(rawID)
	return waID, time.Unix(0, timestamp), nil
}

func (b *WhatsAppBridge) each(ctx context.Context, query string, args []any, scan func(*sql.Rows) error) error {
	rows, err := b.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// loginsFor returns the logins whose source receives msg: the receiver of a
// direct chat, or every login that is in a group.
func (snap *bridgeSnapshot) loginsFor(msg bridgeMessage) []string {
	if msg.Receiver != "" {
		return []string{msg.Receiver}
	}
	return snap.groupLogins[msg.ChatJID]
}

// jidPhone resolves a phone or LID JID to an E.164 phone, or "".
func (snap *bridgeSnapshot) jidPhone(jid string) string {
	user, server := splitJID(jid)
	switch server {
	case "lid":
		return snap.lidPhones[user]
	case "s.whatsapp.net", "":
		return whatsapp.NormalizePhone(user, server)
	}
	return ""
}

// canonicalChat is the conversation key the WhatsApp Desktop importer uses:
// <digits>@s.whatsapp.net when the chat resolves to a phone, else the JID.
func (snap *bridgeSnapshot) canonicalChat(jid string) string {
	if !strings.HasSuffix(strings.ToLower(jid), "@g.us") {
		if phone := snap.jidPhone(jid); phone != "" {
			return strings.TrimPrefix(phone, "+") + "@s.whatsapp.net"
		}
	}
	return strings.ToLower(strings.TrimSpace(jid))
}

// splitBridgeMessageID splits mautrix-whatsapp's "<chat>:<sender>:<id>"
// message key. JIDs in it carry no device part, so the first colon ends the
// sender.
func splitBridgeMessageID(rawID string) (sender, waID string, ok bool) {
	parts := strings.SplitN(rawID, ":", 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// splitJID returns a JID's user part without agent or device, and its server.
func splitJID(jid string) (user, server string) {
	jid = strings.ToLower(strings.TrimSpace(jid))
	user, server, _ = strings.Cut(jid, "@")
	user, _, _ = strings.Cut(user, ":")
	return user, server
}

func jidUser(jid string) string {
	user, _ := splitJID(jid)
	return user
}

func importableWhatsAppChat(jid string) bool {
	_, server := splitJID(jid)
	return server == "s.whatsapp.net" || server == "lid" || server == "g.us"
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// WhatsAppBridgeOptions configures one bridge import.
type WhatsAppBridgeOptions struct {
	// UserID is the Matrix account whose bridge logins are imported.
	UserID string
	// Full revisits every bridged message instead of the recent window.
	Full                bool
	Rooms, ExcludeRooms []string
	Progress            func(string)
	NoMedia             bool
	AttachmentsDir      string
	MediaPolicy         attachmentpolicy.Policy
	MediaMutation       func(context.Context, func() error) error
}

// WhatsAppBridgeSummary counts one bridge import across its logins.
type WhatsAppBridgeSummary struct {
	Logins             int64
	LoginsBusy         int64 // skipped because another import held the source
	MessagesProcessed  int64
	MessagesAdded      int64
	MessagesUpdated    int64
	MessagesSkipped    int64
	MessagesDeleted    int64
	ErrorsCount        int64
	AttachmentsPending int64
	AttachmentsFailed  int64
}

type whatsAppBridgeImporter struct {
	store      *store.Store
	client     *mautrix.Client
	runtime    *Runtime
	bridge     *WhatsAppBridge
	snap       *bridgeSnapshot
	login      bridgeLogin
	sourceID   int64
	selfID     int64
	people     map[string]int64
	convs      map[string]int64
	sum        *WhatsAppBridgeSummary
	decryptErr error
	media      *Importer
	mediaOpts  ImportOptions
	rosters    map[id.RoomID]int
}

// ImportWhatsAppBridge archives the bridged WhatsApp chats of opts.UserID
// into one whatsapp source per bridge login.
func ImportWhatsAppBridge(ctx context.Context, s *store.Store, runtime *Runtime, bridge *WhatsAppBridge, opts WhatsAppBridgeOptions) (*WhatsAppBridgeSummary, error) {
	if opts.UserID == "" {
		return nil, errors.New("matrix user ID required")
	}
	rooms, err := bridge.PortalRooms(ctx, opts.UserID)
	if err != nil {
		return nil, err
	}
	rooms = slices.DeleteFunc(rooms, func(room string) bool { return !roomIncluded(room, opts.Rooms, opts.ExcludeRooms) })
	snap, err := bridge.snapshot(ctx, opts.UserID, rooms)
	if err != nil {
		return nil, err
	}
	sum := &WhatsAppBridgeSummary{}
	var failures []error
	for _, login := range snap.logins {
		source, err := whatsAppBridgeSource(ctx, s, login.Phone)
		if err != nil {
			return nil, fmt.Errorf("WhatsApp source %s: %w", login.Phone, err)
		}
		since := time.Unix(0, 0)
		if !opts.Full {
			last, err := s.GetLastSuccessfulSyncByType(ctx, source.ID, WhatsAppBridgeSyncType)
			if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
				return nil, err
			}
			if err == nil {
				since = last.StartedAt.Add(-whatsAppBridgeWindow)
			}
		}
		var messages []bridgeMessage
		for _, msg := range snap.messages {
			if slices.Contains(snap.loginsFor(msg), login.ID) {
				messages = append(messages, msg)
			}
		}
		err = importWhatsAppBridgeLogin(ctx, s, runtime, bridge, snap, login, source, messages, since, opts, sum)
		switch {
		case errors.Is(err, store.ErrSyncAlreadyActive):
			sum.LoginsBusy++
		case err != nil:
			if ctx.Err() != nil {
				return sum, errors.Join(err, ctx.Err())
			}
			failures = append(failures, fmt.Errorf("WhatsApp %s: %w", login.Phone, err))
		default:
			sum.Logins++
		}
		if opts.Progress != nil {
			opts.Progress(fmt.Sprintf("WhatsApp bridge %s: %d bridged messages", login.Phone, len(messages)))
		}
	}
	return sum, errors.Join(failures...)
}

// whatsAppBridgeSource returns the login's whatsapp source with its phone number
// confirmed as the account's own identity, as import-whatsapp does.
func whatsAppBridgeSource(ctx context.Context, s *store.Store, phone string) (*store.Source, error) {
	source, err := s.GetOrCreateSourceContext(ctx, whatsAppSourceType, phone)
	if err != nil {
		return nil, err
	}
	identityops.ConfirmDefaultIdentity(ctx, io.Discard, s, source.ID, phone, phone, "phone-e164", logging.FromContext(ctx))
	return source, nil
}

// failedRecountLimit matches the time a canceled child process gets to stop.
var failedRecountLimit = 30 * time.Second

func importWhatsAppBridgeLogin(ctx context.Context, s *store.Store, runtime *Runtime, bridge *WhatsAppBridge, snap *bridgeSnapshot, login bridgeLogin, source *store.Source, messages []bridgeMessage, since time.Time, opts WhatsAppBridgeOptions, total *WhatsAppBridgeSummary) (err error) {
	syncID, err := s.StartSyncContext(ctx, source.ID, WhatsAppBridgeSyncType)
	if err != nil {
		return err
	}
	scoped := s.ScopedToSync(source.ID, syncID)
	sum := &WhatsAppBridgeSummary{}
	checkpoint := func() *store.Checkpoint {
		return &store.Checkpoint{
			MessagesProcessed: sum.MessagesProcessed, MessagesAdded: sum.MessagesAdded,
			MessagesUpdated: sum.MessagesUpdated, ErrorsCount: sum.ErrorsCount,
		}
	}
	defer func() {
		total.MessagesProcessed += sum.MessagesProcessed
		total.MessagesAdded += sum.MessagesAdded
		total.MessagesUpdated += sum.MessagesUpdated
		total.MessagesSkipped += sum.MessagesSkipped
		total.MessagesDeleted += sum.MessagesDeleted
		total.ErrorsCount += sum.ErrorsCount
		if err != nil {
			// Recount before failing the sync, including after cancellation. The
			// limit keeps a large account from holding the archive. The next
			// complete run recounts anyway.
			recountCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), failedRecountLimit)
			defer cancel()
			if recountErr := scoped.RecomputeConversationStatsContext(recountCtx, source.ID); recountErr != nil {
				err = errors.Join(err, fmt.Errorf("recompute WhatsApp conversation stats: %w", recountErr))
			}
			_ = scoped.FailSyncWithCheckpointContext(context.WithoutCancel(ctx), syncID, err.Error(), checkpoint())
		}
	}()
	defer scoped.FailSyncOnPanic(ctx, syncID) // runs before the defer above
	selfID, err := scoped.EnsureParticipantByPhone(ctx, login.Phone, "", whatsAppSourceType)
	if err != nil {
		return fmt.Errorf("ensure self participant: %w", err)
	}
	imp := &whatsAppBridgeImporter{
		store: scoped, client: runtime.Client, runtime: runtime, bridge: bridge, snap: snap, login: login,
		sourceID: source.ID, selfID: selfID, people: map[string]int64{login.Phone: selfID},
		convs: map[string]int64{}, sum: sum,
		media: NewImporter(scoped, runtime), rosters: map[id.RoomID]int{},
		mediaOpts: ImportOptions{NoMedia: opts.NoMedia, AttachmentsDir: opts.AttachmentsDir, MediaPolicy: opts.MediaPolicy, MediaMutation: opts.MediaMutation, Full: opts.Full},
	}
	messages, stored, err := bridgeMessagesToRevisit(ctx, scoped, source.ID, messages, since)
	if err != nil {
		return err
	}
	for _, msg := range messages {
		if err := ctx.Err(); err != nil {
			return err
		}
		sum.MessagesProcessed++
		if err := imp.importMessage(ctx, msg, stored); err != nil {
			return fmt.Errorf("message %s: %w", msg.WAID, err)
		}
	}
	if err := imp.reconcileMissing(ctx, since, snap.rooms); err != nil {
		return err
	}
	if err := imp.retryArchivedMedia(ctx); err != nil {
		return err
	}
	pending, failed, err := scoped.MatrixOutstandingMedia(ctx, source.ID, nil, nil)
	if err != nil {
		return err
	}
	total.AttachmentsPending += pending
	total.AttachmentsFailed += failed
	if err := scoped.RecomputeConversationStatsContext(ctx, source.ID); err != nil {
		return fmt.Errorf("recompute WhatsApp conversation stats: %w", err)
	}
	if imp.decryptErr != nil {
		return imp.decryptErr
	}
	if err := scoped.UpdateSyncCheckpointContext(ctx, syncID, checkpoint()); err != nil {
		return err
	}
	return scoped.CompleteSyncAndPreserveSourceCursorContext(ctx, syncID, source.ID, "")
}

// retryArchivedMedia retries media from the saved event, as the Matrix importer
// does, so it works after the bridge forgets the message or the event is redacted.
func (imp *whatsAppBridgeImporter) retryArchivedMedia(ctx context.Context) error {
	for after := int64(0); ; {
		items, err := imp.store.ListMatrixRetryableAttachmentMessagesContext(ctx, imp.sourceID, after, 100, attachmentpolicy.Policy{})
		if err != nil || len(items) == 0 {
			return err
		}
		ids := make([]string, 0, len(items))
		for _, item := range items {
			ids = append(ids, item.SourceMessageID)
		}
		stored, err := imp.store.StoredMessagesContext(ctx, imp.sourceID, whatsAppBridgeRawFormat, ids)
		if err != nil {
			return err
		}
		for _, item := range items {
			after = item.MessageID
			saved := stored[item.SourceMessageID]
			var raw whatsAppBridgeRaw
			if json.Unmarshal(saved.Raw, &raw) != nil || raw.Event == nil || !slices.Contains(imp.snap.rooms, raw.Event.RoomID.String()) || !parseContent(raw.Event) || (raw.Edit != nil && !parseContent(raw.Edit)) {
				continue
			}
			content := mediaContent(raw.Event)
			if raw.Edit != nil {
				content = mediaContent(raw.Edit).NewContent
			}
			if content == nil {
				continue
			}
			conversation := attachmentpolicy.Conversation{Type: item.ConversationType, ParticipantCount: item.ParticipantCount}
			if imp.mediaOpts.MediaPolicy.MaxParticipants > 0 && !imp.mediaOpts.NoMedia {
				// Recount members: a group may have shrunk below the limit since its media was skipped.
				if _, conversation, err = imp.mediaContext(ctx, bridgeMessage{ChatJID: raw.ChatJID, RoomID: raw.Event.RoomID}, saved.ConversationID, raw.Event, raw.Edit); err != nil {
					return err
				}
			}
			retry, err := imp.media.shouldRetryMedia(ctx, item.MessageID, conversation, imp.mediaOpts)
			if err != nil {
				return err
			}
			if retry {
				if err := imp.media.applyMedia(ctx, item.MessageID, content, raw.Event.Type, conversation, imp.mediaOpts, &ImportSummary{}); err != nil {
					return err
				}
			}
		}
	}
}

func bridgeMessagesToRevisit(ctx context.Context, s *store.Store, sourceID int64, messages []bridgeMessage, since time.Time) ([]bridgeMessage, map[string]store.StoredMessage, error) {
	ids := make([]string, 0, len(messages))
	times := make(map[string]int64, len(messages))
	shared := make(map[string]bool)
	for _, msg := range messages {
		ids = append(ids, msg.WAID)
		if at, seen := times[msg.WAID]; seen && at != msg.Timestamp.Unix() {
			shared[msg.WAID] = true
		}
		times[msg.WAID] = msg.Timestamp.Unix()
	}
	exists, err := s.MessageExistsBatchContext(ctx, sourceID, ids)
	if err != nil {
		return nil, nil, err
	}
	messages = slices.DeleteFunc(messages, func(msg bridgeMessage) bool {
		_, found := exists[msg.WAID]
		// If several messages have the ID, importMessage finds out whose row it is.
		return msg.Timestamp.Before(since) && found && !shared[msg.WAID]
	})
	ids = ids[:0]
	for _, msg := range messages {
		ids = append(ids, msg.WAID)
	}
	stored, err := s.StoredMessagesContext(ctx, sourceID, whatsAppBridgeRawFormat, ids)
	return messages, stored, err
}

// whatsAppBridgeRaw is the stored raw form: the bridged event, the edit that
// supplied the current body, and the bridge keys that tie it to WhatsApp.
type whatsAppBridgeRaw struct {
	ChatJID   string       `json:"chat_jid"`
	SenderJID string       `json:"sender_jid"`
	MessageID string       `json:"message_id"`
	Event     *event.Event `json:"event"`
	Edit      *event.Event `json:"edit,omitempty"`
}

// sameBridgeMessage reports whether an archived row is msg. The sender's app
// chooses the ID, so another person can use it again. Another importer's row has
// no bridge keys, and counts as the same message.
func sameBridgeMessage(stored store.StoredMessage, msg bridgeMessage) bool {
	if stored.Raw == nil || !stored.SentAt.Valid || msg.Timestamp.IsZero() ||
		stored.SentAt.Time.Truncate(time.Second).Equal(msg.Timestamp.Truncate(time.Second)) {
		return true
	}
	var raw whatsAppBridgeRaw
	return json.Unmarshal(stored.Raw, &raw) != nil || raw.ChatJID == msg.ChatJID && raw.SenderJID == msg.SenderJID
}

func (imp *whatsAppBridgeImporter) importMessage(ctx context.Context, msg bridgeMessage, stored map[string]store.StoredMessage) error {
	existing, exists := stored[msg.WAID]
	archiveID := msg.WAID
	if exists && !sameBridgeMessage(existing, msg) {
		archiveID = whatsapp.ReusedMessageID(msg.WAID, msg.Timestamp)
		own, err := imp.store.StoredMessagesContext(ctx, imp.sourceID, whatsAppBridgeRawFormat, []string{archiveID})
		if err != nil {
			return fmt.Errorf("load stored bridged message: %w", err)
		}
		existing, exists = own[archiveID]
	}
	// A row stored by another importer (WhatsApp Desktop) stays as it is.
	if exists && existing.Raw == nil {
		imp.sum.MessagesSkipped++
		return nil
	}
	evt, err := imp.client.GetEvent(ctx, msg.RoomID, msg.EventID)
	if errors.Is(err, mautrix.MNotFound) || errors.Is(err, mautrix.MForbidden) {
		imp.sum.ErrorsCount++
		return nil
	}
	if err != nil {
		return fmt.Errorf("fetch Matrix event %s: %w", msg.EventID, err)
	}
	if evt.Unsigned.RedactedBecause != nil {
		if exists {
			imp.sum.MessagesDeleted++
			return imp.store.MarkMessageDeletedContext(ctx, imp.sourceID, archiveID)
		}
		imp.sum.MessagesSkipped++
		return nil
	}
	evt.RoomID = msg.RoomID
	if evt.Type == event.EventEncrypted {
		plain, _, decryptErr := imp.runtime.decryptWithIndex(ctx, evt)
		if decryptErr != nil {
			imp.recordDecryptError(fmt.Errorf("decrypt Matrix event %s: %w", msg.EventID, decryptErr))
			return nil
		}
		evt = plain
	}
	if (evt.Type != event.EventMessage && evt.Type != event.EventSticker) || !parseContent(evt) {
		imp.sum.MessagesSkipped++
		return nil
	}
	content := evt.Content.AsMessage()
	body := messageBody(content)
	var edit *event.Event
	edited := false
	if msg.HasEdits {
		previousErrors := imp.sum.ErrorsCount
		edit, err = imp.latestEdit(ctx, evt)
		if errors.Is(err, mautrix.MNotFound) || errors.Is(err, mautrix.MForbidden) {
			imp.sum.ErrorsCount++
			return nil
		}
		if err != nil {
			return err
		}
		if exists && imp.sum.ErrorsCount > previousErrors {
			return nil
		}
		if edit != nil {
			original := body
			body = editedBody(evt, edit.Content.AsMessage().NewContent)
			// WhatsApp sends the HD copy of a photo or video as an edit.
			edited = body != original || (content.MsgType != event.MsgImage && content.MsgType != event.MsgVideo)
		}
	}
	if strings.TrimSpace(body) == "" {
		imp.sum.MessagesSkipped++
		return nil
	}

	senderPhone := imp.snap.jidPhone(msg.SenderJID)
	fromMe := senderPhone == imp.login.Phone
	convID, err := imp.conversation(ctx, msg)
	if err != nil {
		return err
	}
	var senderID sql.NullInt64
	if senderPhone != "" {
		pid, err := imp.participant(ctx, senderPhone)
		if err != nil {
			return err
		}
		senderID = sql.NullInt64{Int64: pid, Valid: true}
		if err := imp.store.EnsureConversationParticipantContext(ctx, convID, pid, "member"); err != nil {
			return fmt.Errorf("add WhatsApp sender: %w", err)
		}
	}
	raw, err := encodeBridgeRaw(msg, evt, edit)
	if err != nil {
		return err
	}
	sentAt := sql.NullTime{Time: msg.Timestamp, Valid: !msg.Timestamp.IsZero()}
	message := store.Message{
		ConversationID: convID, SourceID: imp.sourceID, SourceMessageID: archiveID,
		MessageType: whatsAppSourceType, SentAt: sentAt, InternalDate: sentAt,
		SenderID: senderID, IsFromMe: fromMe, Snippet: sql.NullString{String: snippet(body), Valid: body != ""},
		SizeEstimate: int64(len(body)), ArchivedAt: time.Now(),
		PreserveAttachmentStats: true,
	}
	if exists && existing.HasAttachments {
		message.SizeEstimate = existing.SizeEstimate
	}
	bodyText := sql.NullString{String: body, Valid: true}
	data := &store.MessagePersistData{
		Message: &message, BodyText: bodyText, RawMIME: raw, RawFormat: whatsAppBridgeRawFormat,
		PreserveLabels: true, Edited: edited,
		IndexStoredFTS: true,
	}
	writeExtras, err := imp.prepareExtras(ctx, msg, convID, evt, edit)
	if err != nil {
		return err
	}
	if exists && existing.Matches(&message, raw) {
		unchanged, err := imp.store.StoredMessageContentMatchesContext(ctx, existing.ID, bodyText)
		if err != nil {
			return err
		}
		if unchanged {
			imp.sum.MessagesSkipped++
			if err := writeExtras(existing.ID); err != nil {
				return err
			}
			return imp.linkReply(ctx, existing.ID, convID, content)
		}
	}
	messageID, err := imp.store.PersistMessageContext(ctx, data)
	if err != nil {
		return fmt.Errorf("persist bridged message: %w", err)
	}
	if !exists {
		stored[archiveID] = store.StoredMessage{ID: messageID, ConversationID: convID, SenderID: senderID, SentAt: sentAt, Raw: raw}
	}
	if err := writeExtras(messageID); err != nil {
		return err
	}
	if exists && existing.HasAttachments {
		if err := imp.store.RecomputeMessageSizeEstimateContext(ctx, messageID); err != nil {
			return err
		}
	}
	if exists {
		imp.sum.MessagesUpdated++
	} else {
		imp.sum.MessagesAdded++
	}
	return imp.linkReply(ctx, messageID, convID, content)
}

// encodeBridgeRaw drops unsigned, which the homeserver recomputes on every
// fetch and would make an unchanged message look edited.
func encodeBridgeRaw(msg bridgeMessage, evt, edit *event.Event) ([]byte, error) {
	evt.Unsigned = event.Unsigned{}
	if edit != nil {
		edit.Unsigned = event.Unsigned{}
	}
	raw, err := json.Marshal(whatsAppBridgeRaw{
		ChatJID: msg.ChatJID, SenderJID: msg.SenderJID, MessageID: msg.WAID, Event: evt, Edit: edit,
	}, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("encode bridged event: %w", err)
	}
	return raw, nil
}

// prepareExtras reads what a message's media and reactions need from the
// homeserver and the bridge before the message is saved, so a failed read leaves
// it unarchived for the next sync. It returns the write for the saved message.
func (imp *whatsAppBridgeImporter) prepareExtras(ctx context.Context, msg bridgeMessage, convID int64, evt, edit *event.Event) (func(messageID int64) error, error) {
	content, conversation, err := imp.mediaContext(ctx, msg, convID, evt, edit)
	if err != nil {
		return nil, err
	}
	reactions, err := imp.bridgeReactions(ctx, msg)
	if err != nil {
		return nil, err
	}
	return func(messageID int64) error {
		if err := imp.media.applyMedia(ctx, messageID, content, evt.Type, conversation, imp.mediaOpts, &ImportSummary{}); err != nil {
			return err
		}
		return imp.replaceReactions(ctx, messageID, reactions)
	}, nil
}

func (imp *whatsAppBridgeImporter) mediaContext(ctx context.Context, msg bridgeMessage, convID int64, evt, edit *event.Event) (*event.MessageEventContent, attachmentpolicy.Conversation, error) {
	content := mediaContent(evt)
	if edit != nil {
		content = mediaContent(edit).NewContent
	}
	conversation := attachmentpolicy.Conversation{Type: "direct_chat"}
	if strings.HasSuffix(imp.snap.canonicalChat(msg.ChatJID), "@g.us") {
		conversation.Type = "group_chat"
		if content.MsgType.IsMedia() {
			count, ok := imp.rosters[msg.RoomID]
			if !ok {
				members, err := imp.client.Members(ctx, msg.RoomID, mautrix.ReqMembers{Membership: event.MembershipJoin})
				if err != nil {
					return nil, conversation, fmt.Errorf("list Matrix room %s members: %w", msg.RoomID, err)
				}
				count = len(members.Chunk)
				imp.rosters[msg.RoomID] = count
			}
			conversation.ParticipantCount = count
			if err := imp.store.SetConversationMemberCountContext(ctx, convID, count); err != nil {
				return nil, conversation, err
			}
		}
	}
	return content, conversation, nil
}

// latestEdit returns the newest valid replacement of evt, or nil.
func (imp *whatsAppBridgeImporter) latestEdit(ctx context.Context, evt *event.Event) (*event.Event, error) {
	var latest *event.Event
	from := ""
	for {
		resp, err := imp.client.GetRelations(ctx, evt.RoomID, evt.ID, &mautrix.ReqGetRelations{
			RelationType: event.RelReplace, Dir: mautrix.DirectionBackward, Limit: 50, From: from,
		})
		if err != nil {
			return nil, fmt.Errorf("fetch edits of %s: %w", evt.ID, err)
		}
		for _, candidate := range resp.Chunk {
			if candidate == nil || candidate.Unsigned.RedactedBecause != nil {
				continue
			}
			if candidate.Type == event.EventEncrypted {
				candidate.RoomID = evt.RoomID
				candidate, _, err = imp.runtime.decryptWithIndex(ctx, candidate)
				if err != nil {
					imp.recordDecryptError(fmt.Errorf("decrypt edit of %s: %w", evt.ID, err))
					continue
				}
			}
			if !parseContent(candidate) {
				continue
			}
			content := candidate.Content.AsMessage()
			if content.NewContent == nil || content.RelatesTo.GetReplaceID() != evt.ID || !validReplacement(evt, candidate) {
				continue
			}
			if content.NewContent.MsgType == event.MsgNotice && evt.Content.AsMessage().MsgType.IsMedia() {
				// The bridge failed to fetch the HD copy and says so in a notice.
				continue
			}
			if latest == nil || candidate.Timestamp > latest.Timestamp ||
				(candidate.Timestamp == latest.Timestamp && candidate.ID > latest.ID) {
				latest = candidate
			}
		}
		if resp.NextBatch == "" || resp.NextBatch == from {
			break
		}
		from = resp.NextBatch
	}
	return latest, nil
}

func (imp *whatsAppBridgeImporter) conversation(ctx context.Context, msg bridgeMessage) (int64, error) {
	key := imp.snap.canonicalChat(msg.ChatJID)
	if convID, ok := imp.convs[key]; ok {
		return convID, nil
	}
	convType, title := "direct_chat", ""
	if strings.HasSuffix(key, "@g.us") {
		convType, title = "group_chat", strings.TrimSpace(msg.PortalName)
	}
	convID, err := imp.store.EnsureConversationWithTypeContext(ctx, imp.sourceID, key, convType, title)
	if err != nil {
		return 0, fmt.Errorf("ensure WhatsApp conversation: %w", err)
	}
	if err := imp.store.EnsureConversationParticipantContext(ctx, convID, imp.selfID, "member"); err != nil {
		return 0, fmt.Errorf("add self to WhatsApp conversation: %w", err)
	}
	if convType == "direct_chat" {
		if phone := imp.snap.jidPhone(msg.ChatJID); phone != "" {
			pid, err := imp.participant(ctx, phone)
			if err != nil {
				return 0, err
			}
			if err := imp.store.EnsureConversationParticipantContext(ctx, convID, pid, "member"); err != nil {
				return 0, fmt.Errorf("add WhatsApp direct participant: %w", err)
			}
		}
	}
	imp.convs[key] = convID
	return convID, nil
}

// participant returns the participant for an E.164 phone. A known contact
// name only fills a blank display name; it never replaces one.
func (imp *whatsAppBridgeImporter) participant(ctx context.Context, phone string) (int64, error) {
	if pid, ok := imp.people[phone]; ok {
		return pid, nil
	}
	pid, err := imp.store.EnsureParticipantByPhone(ctx, phone, imp.snap.contactNames[imp.login.ID][phone], whatsAppSourceType)
	if err != nil {
		return 0, fmt.Errorf("ensure WhatsApp participant: %w", err)
	}
	imp.people[phone] = pid
	return pid, nil
}

func (imp *whatsAppBridgeImporter) linkReply(ctx context.Context, messageID, convID int64, content *event.MessageEventContent) error {
	target := content.RelatesTo.GetReplyTo()
	if target == "" {
		return nil
	}
	waID, sentAt, err := imp.bridge.waIDForEvent(ctx, target)
	if err != nil || waID == "" {
		return err
	}
	reusedID := whatsapp.ReusedMessageID(waID, sentAt)
	found, err := imp.store.MessageExistsBatchContext(ctx, imp.sourceID, []string{waID, reusedID})
	if err != nil {
		return err
	}
	replyTo := cmp.Or(found[reusedID], found[waID])
	if replyTo == 0 {
		return nil
	}
	targetMsg, err := imp.store.GetMessageRelationTarget(ctx, replyTo)
	if err != nil || targetMsg.ConversationID != convID {
		return err
	}
	return imp.store.SetMessageReplyContext(ctx, messageID, replyTo)
}

func (imp *whatsAppBridgeImporter) recordDecryptError(err error) {
	if imp.decryptErr == nil && (errors.Is(err, errRoomBackupFetch) || imp.runtime.failure != nil || imp.runtime.key == nil && !imp.runtime.skipBackup) {
		imp.decryptErr = err
	}
	imp.sum.ErrorsCount++
}

type bridgeReaction struct {
	sender, emoji string
	timestamp     int64
}

func (imp *whatsAppBridgeImporter) bridgeReactions(ctx context.Context, msg bridgeMessage) ([]bridgeReaction, error) {
	var reactions []bridgeReaction
	err := imp.bridge.each(ctx, `SELECT sender_id, emoji, timestamp FROM reaction WHERE room_id = ? AND room_receiver = ? AND message_id = ?`, []any{msg.ChatJID, msg.Receiver, msg.RawID}, func(rows *sql.Rows) error {
		var r bridgeReaction
		if err := rows.Scan(&r.sender, &r.emoji, &r.timestamp); err != nil {
			return err
		}
		reactions = append(reactions, r)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read bridge reactions: %w", err)
	}
	return reactions, nil
}

func (imp *whatsAppBridgeImporter) replaceReactions(ctx context.Context, messageID int64, reactions []bridgeReaction) error {
	var refs []store.ReactionRef
	for _, r := range reactions {
		sender := r.sender
		if lid, ok := strings.CutPrefix(sender, "lid-"); ok {
			sender = lid + "@lid"
		}
		phone := imp.snap.jidPhone(sender)
		if phone == "" {
			continue
		}
		pid, err := imp.participant(ctx, phone)
		if err != nil {
			return err
		}
		refs = append(refs, store.ReactionRef{ParticipantID: pid, Type: "emoji", Value: r.emoji, CreatedAt: time.Unix(0, r.timestamp).UTC()})
	}
	return imp.store.ReplaceReactionsContext(ctx, messageID, refs)
}

func (imp *whatsAppBridgeImporter) reconcileMissing(ctx context.Context, since time.Time, rooms []string) error {
	events := make(map[id.EventID]bool, len(imp.snap.messages))
	for _, msg := range imp.snap.messages {
		events[msg.EventID] = true
	}
	var after int64
	for {
		page, err := imp.store.ListArchivedMessagesRawPageContext(ctx, imp.sourceID, whatsAppBridgeRawFormat, after, 200)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		ids := make([]string, 0, len(page))
		for _, item := range page {
			ids = append(ids, item.SourceMessageID)
		}
		stored, err := imp.store.StoredMessagesContext(ctx, imp.sourceID, whatsAppBridgeRawFormat, ids)
		if err != nil {
			return err
		}
		for _, item := range page {
			after = item.MessageID
			m := stored[item.SourceMessageID]
			var raw whatsAppBridgeRaw
			if json.Unmarshal(item.Raw, &raw) != nil || raw.Event == nil || !slices.Contains(rooms, raw.Event.RoomID.String()) {
				continue
			}
			if !m.ReplyToMessageID.Valid && parseContent(raw.Event) {
				if err := imp.linkReply(ctx, item.MessageID, m.ConversationID, raw.Event.Content.AsMessage()); err != nil {
					return err
				}
			}
			if m.DeletedFromSourceAt.Valid || !m.SentAt.Valid || m.SentAt.Time.Before(since) {
				continue
			}
			if events[raw.Event.ID] {
				continue
			}
			evt, err := imp.client.GetEvent(ctx, raw.Event.RoomID, raw.Event.ID)
			if errors.Is(err, mautrix.MNotFound) || errors.Is(err, mautrix.MForbidden) {
				imp.sum.ErrorsCount++
				continue
			}
			if err != nil {
				return fmt.Errorf("fetch missing Matrix event %s: %w", raw.Event.ID, err)
			}
			if evt.Unsigned.RedactedBecause != nil {
				if err := imp.store.MarkMessageDeletedContext(ctx, imp.sourceID, item.SourceMessageID); err != nil {
					return err
				}
				imp.sum.MessagesDeleted++
			}
		}
	}
}
