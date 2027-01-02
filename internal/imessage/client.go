package imessage

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textimport"
	"go.kenn.io/msgvault/internal/textutil"
)

const defaultPageSize = 500
const defaultOwnerEmail = "me@imessage.local"

// Client reads from macOS's iMessage chat.db and imports messages
// directly into the msgvault store.
type Client struct {
	db                *sql.DB
	afterROWID        int64
	afterGUID         string
	afterDate         time.Time // only import messages after this date
	beforeDate        time.Time // only import messages before this date
	limit             int       // max total messages to import (0 = unlimited)
	ownerHandle       string    // phone/email of device owner (from --me flag)
	logger            *slog.Logger
	pageSize          int
	attachmentsDir    string
	messagesRoot      string
	rebaseAttachments bool
	mediaPolicy       attachmentpolicy.Policy
	attachmentQuery   string
	participantCounts map[int64]int
	messageColumns    map[string]bool
	handleColumns     map[string]bool
	// archiveHasMessages is false for a first import, which has no earlier
	// conversation to look for.
	archiveHasMessages bool
	// afterFingerprint lets tests change chat.db between the fingerprint and the full check.
	afterFingerprint func()
}

// ClientOption configures a Client.
type ClientOption func(*Client)

// ResumeAfter starts the next import after the saved message when it still exists.
func (c *Client) ResumeAfter(ctx context.Context, rowID int64, guid string) {
	var found int
	if c.db.QueryRowContext(ctx, `SELECT 1 FROM message WHERE ROWID = ? AND guid = ?`, rowID, guid).Scan(&found) == nil {
		c.afterROWID, c.afterGUID = rowID, guid
	}
}

// WithAfterDate filters to messages on or after this date.
func WithAfterDate(t time.Time) ClientOption {
	return func(c *Client) { c.afterDate = t }
}

// WithBeforeDate filters to messages before this date.
func WithBeforeDate(t time.Time) ClientOption {
	return func(c *Client) { c.beforeDate = t }
}

// WithLimit sets the maximum number of messages to import.
func WithLimit(n int) ClientOption {
	return func(c *Client) { c.limit = n }
}

// WithOwnerHandle sets the device owner's phone or email for
// recipient tracking. Used to create message_recipients rows.
func WithOwnerHandle(handle string) ClientOption {
	return func(c *Client) { c.ownerHandle = handle }
}

// WithImessageLogger sets the logger for the client.
func WithImessageLogger(l *slog.Logger) ClientOption {
	return func(c *Client) { c.logger = l }
}

func openChatDB(ctx context.Context, dbPath string) (*sql.DB, error) {
	// DatabaseDSN calls filepath.Abs, which would collapse link/.. before following the link.
	resolved, err := filepath.EvalSymlinks(dbPath)
	if err != nil {
		return nil, err
	}
	return sqliteutil.OpenReadOnlyDatabase(ctx, resolved,
		"message", "handle", "chat", "chat_message_join", "chat_handle_join")
}

// NewClient opens a read-only connection to an iMessage chat.db file.
func NewClient(ctx context.Context, dbPath string, opts ...ClientOption) (*Client, error) {
	db, err := openChatDB(ctx, dbPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) || sqliteutil.IsSQLitePermissionError(err) {
			return nil, fmt.Errorf("open chat.db: %w; %s", err, fileutil.FullDiskAccessHint)
		}
		return nil, fmt.Errorf("open chat.db: %w", err)
	}

	c := &Client{
		db:       db,
		logger:   slog.Default(),
		pageSize: defaultPageSize,
	}

	for _, opt := range opts {
		opt(c)
	}
	if err := c.mediaPolicy.Validate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if c.mediaPolicy.MaxBytes == 0 {
		c.mediaPolicy.MaxBytes = attachmentpolicy.DefaultChatMaxBytes
	}
	if c.attachmentsDir != "" && c.rebaseAttachments {
		info, err := os.Stat(c.messagesRoot)
		if err == nil && !info.IsDir() {
			err = errors.New("not a directory")
		}
		if err != nil {
			_ = db.Close()
			if errors.Is(err, os.ErrPermission) {
				return nil, fmt.Errorf("messages root %q: %w; %s", c.messagesRoot, err, fileutil.FullDiskAccessHint)
			}
			return nil, fmt.Errorf("messages root %q: %w", c.messagesRoot, err)
		}
	}
	if c.messagesRoot == "" && c.attachmentsDir != "" {
		home, err := os.UserHomeDir()
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		c.messagesRoot = filepath.Join(home, "Library", "Messages")
	}

	return c, nil
}

// Close closes the database connection.
func (c *Client) Close() error {
	return c.db.Close()
}

// dateFilter uses the same per-row timestamp threshold as appleTimestampToTime.
func (c *Client) dateFilter(col string) (string, []any) {
	if c.afterDate.IsZero() && c.beforeDate.IsZero() {
		return "", nil
	}
	seconds := fmt.Sprintf("%[1]s BETWEEN %[2]d AND %[3]d AND %[1]s <> 0", col, appleMinSeconds+1, appleMaxSeconds)
	nanoseconds := fmt.Sprintf("%[1]s NOT BETWEEN -%[2]d AND %[2]d AND %[1]s BETWEEN -9223372036854775807 AND 9223372036854775806", col, appleNanosecondThreshold)
	var secondArgs, nanoArgs []any
	var comparisons strings.Builder
	for _, bound := range []struct {
		date time.Time
		op   string
	}{{c.afterDate, ">="}, {c.beforeDate, "<"}} {
		if bound.date.IsZero() {
			continue
		}
		comparisons.WriteString(" AND " + col + " " + bound.op + " ?")
		secondArgs = append(secondArgs, timeToAppleTimestamp(bound.date, false))
		nanoArgs = append(nanoArgs, timeToAppleTimestamp(bound.date, true))
	}
	return " AND ((" + seconds + comparisons.String() + ") OR (" + nanoseconds + comparisons.String() + "))", append(secondArgs, nanoArgs...)
}

// CountFilteredMessages returns the total count of messages matching
// the date filters, for progress reporting.
func (c *Client) CountFilteredMessages(ctx context.Context) int64 {
	sqlQuery := "SELECT COUNT(*) FROM message WHERE 1=1"
	if err := c.prepareMessageColumns(ctx); err != nil {
		c.logger.Warn("could not inspect iMessage columns for progress count", "error", err)
	}
	if c.messageColumns["associated_message_guid"] && c.messageColumns["associated_message_type"] {
		sqlQuery += " AND (associated_message_type IS NULL OR associated_message_type NOT BETWEEN 2000 AND 2007 AND associated_message_type NOT BETWEEN 3000 AND 3007)"
	}
	clause, args := c.dateFilter("date")
	sqlQuery += clause

	var count int64
	if err := c.db.QueryRowContext(ctx, sqlQuery, args...).Scan(&count); err != nil {
		return 0
	}
	return count
}

// Import reads all matching messages from chat.db and writes them
// into the msgvault store using direct store methods.
func (c *Client) Import(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
) (*ImportSummary, error) {
	return c.ImportWithProgress(ctx, s, sourceID, nil)
}

// ImportWithProgress reports cumulative progress after each page.
func (c *Client) ImportWithProgress(ctx context.Context, s *store.Store, sourceID int64, onProgress func(ImportSummary)) (summary *ImportSummary, err error) {
	summary = &ImportSummary{LastROWID: c.afterROWID, LastGUID: c.afterGUID}
	// Refresh optional columns in case chat.db's schema changed between imports.
	c.messageColumns = nil
	c.handleColumns = nil
	if err := c.prepareMessageColumns(ctx); err != nil {
		return summary, fmt.Errorf("read message schema: %w", err)
	}
	replies := make(map[string][]string)
	tapbacks := make(map[string][]messageRow)
	if err := c.prepareAttachments(ctx); err != nil {
		return summary, fmt.Errorf("read attachment schema: %w", err)
	}
	identity, err := c.verifySourceIdentity(ctx, s, sourceID)
	if err != nil {
		return summary, err
	}
	if identity.hasDBFirst {
		summary.FirstROWID, summary.FirstGUID = identity.dbFirst.ROWID, identity.dbFirst.GUID
		summary.ArchiveMatched = identity.archiveMatched
		summary.CheckedDigest = identity.checkedDigest
		summary.ArchiveRevision, summary.ArchiveRevisionKnown = identity.revision, identity.revisionKnown
	} else {
		return summary, nil
	}

	c.archiveHasMessages, err = s.HasMessagesForSource(ctx, sourceID)
	if err != nil {
		return summary, fmt.Errorf("check for archived messages: %w", err)
	}

	// Pre-create service labels
	imessageLabelID, err := s.EnsureLabel(
		ctx,
		sourceID, "iMessage", "iMessage", "user",
	)
	if err != nil {
		return nil, fmt.Errorf("ensure iMessage label: %w", err)
	}
	smsLabelID, err := s.EnsureLabel(ctx, sourceID, "SMS", "SMS", "user")
	if err != nil {
		return nil, fmt.Errorf("ensure SMS label: %w", err)
	}
	rcsLabelID, err := s.EnsureLabel(ctx, sourceID, "RCS", "RCS", "user")
	if err != nil {
		return nil, fmt.Errorf("ensure RCS label: %w", err)
	}

	c, err = c.withSavedOwner(ctx, s, sourceID)
	if err != nil {
		return nil, err
	}
	var ownerPID int64
	if c.ownerHandle != "" {
		phone, email, _ := resolveHandle(c.ownerHandle)
		if phone == "" && email == "" {
			if _, err := textimport.NormalizePhone(c.ownerHandle); errors.Is(err, textimport.ErrMissingCountryCode) {
				return nil, fmt.Errorf("resolve owner handle %q: %w", c.ownerHandle, err)
			}
		}
		pid, err := c.resolveParticipant(
			ctx,
			s, phone, email,
			map[string]int64{}, map[string]int64{},
			summary,
		)
		if err != nil {
			return nil, fmt.Errorf("resolve owner handle %q: %w",
				c.ownerHandle, err)
		}
		if phone != "" {
			identityops.ConfirmDefaultIdentity(ctx, io.Discard, s, sourceID, phone, phone, "phone-e164", c.logger)
		} else if email != "" {
			identityops.ConfirmDefaultIdentity(ctx, io.Discard, s, sourceID, email, email, "account-identifier", c.logger)
		}
		ownerPID = pid
	} else {
		// A merge may have retained the default address as an alias.
		ownerPID, err = s.EmailParticipantContext(ctx, defaultOwnerEmail)
		if err == nil && ownerPID == 0 {
			ownerPID, err = s.EnsureParticipantContext(ctx, defaultOwnerEmail, "Me", "")
		}
		if err != nil {
			return nil, fmt.Errorf("resolve default owner: %w", err)
		}
	}

	// Track resolved participants to avoid repeated DB calls
	phoneCache := map[string]int64{} // normalized phone or raw iMessage handle -> participantID
	emailCache := map[string]int64{} // email -> participantID
	convCache := map[string]int64{}  // chatGUID -> conversationID
	// Recompute counts even when cancellation stops the scan after messages were saved.
	finalize := func(err error) error {
		// A run that processed no message left every count as the last run computed it.
		if err == nil && summary.MessagesImported == 0 && summary.Skipped == 0 {
			return err
		}
		if statsErr := s.RecomputeConversationStatsContext(context.WithoutCancel(ctx), sourceID); statsErr != nil {
			return errors.Join(err, fmt.Errorf("recompute stats: %w", statsErr))
		}
		return err
	}
	defer func() { err = finalize(err) }()

	for {
		if err := ctx.Err(); err != nil {
			return summary, err
		}

		if c.limit > 0 && summary.MessagesImported >= c.limit {
			break
		}

		rows, err := c.fetchPage(ctx, summary.LastROWID)
		if err != nil {
			return summary, fmt.Errorf("fetch page: %w", err)
		}
		if len(rows) == 0 {
			break
		}

		messageIDs := make([]string, 0, len(rows))
		for _, msg := range rows {
			messageIDs = append(messageIDs, strconv.FormatInt(msg.ROWID, 10))
		}
		stored, err := s.StoredMessagesContext(ctx, sourceID, rawFormatIMessage, messageIDs)
		if err != nil {
			return summary, fmt.Errorf("load stored messages: %w", err)
		}
		if err := checkPageGUIDs(rows, stored); err != nil {
			return summary, err
		}
		storedIDs := make([]int64, 0, len(stored))
		for _, message := range stored {
			storedIDs = append(storedIDs, message.ID)
		}
		labels, err := s.MessageLabelIDsBatchContext(ctx, storedIDs)
		if err != nil {
			return summary, err
		}

		lastRowID, lastGUID := summary.LastROWID, summary.LastGUID
		var batch []pendingMessage
		flush := func() error {
			if len(batch) == 0 {
				return nil
			}
			err := c.saveMessages(ctx, s, batch, summary)
			clear(batch)
			batch = batch[:0]
			return err
		}
		for i, msg := range rows {
			// Keep the highest-numbered chat even when a message spans pages.
			if i > 0 && msg.ROWID == rows[i-1].ROWID {
				continue
			}
			if err := ctx.Err(); err != nil {
				return summary, err
			}
			if c.limit > 0 && summary.MessagesImported >= c.limit {
				break
			}

			if len(batch) == 50 || (c.limit > 0 && summary.MessagesImported+len(batch) >= c.limit) {
				if err := flush(); err != nil {
					return summary, err
				}
				if c.limit > 0 && summary.MessagesImported >= c.limit {
					break
				}
			}
			lastRowID, lastGUID = msg.ROWID, msg.GUID
			if isTapback(msg.AssocType) {
				target := tapbackTarget(msg.AssocGUID)
				if target == "" || (*msg.AssocType == 2006 && (msg.AssocEmoji == nil || *msg.AssocEmoji == "")) {
					summary.TapbacksDropped++
					continue
				}
				// Keep only the event fields while later pages import its target.
				tapbacks[target] = append(tapbacks[target], messageRow{
					ROWID: msg.ROWID, GUID: msg.GUID, Date: msg.Date, IsFromMe: msg.IsFromMe, ChatROWID: msg.ChatROWID, ChatGUID: msg.ChatGUID,
					HandleID: msg.HandleID, HandleCountry: msg.HandleCountry, AssocType: msg.AssocType, AssocEmoji: msg.AssocEmoji,
				})
				continue
			}
			if guid := msg.OriginatorGUID; guid != "" {
				key := strconv.FormatInt(msg.ROWID, 10)
				replies[guid] = append(replies[guid], key)
			}
			// Finish earlier writes before handling an existing row or copying files.
			if _, exists := stored[strconv.FormatInt(msg.ROWID, 10)]; exists || msg.HasAttachments != 0 {
				if err := flush(); err != nil {
					return summary, err
				}
			}
			undecodedBefore, attachmentsBefore := summary.BodiesUndecoded, summary.AttachmentFailures
			if err := c.importMessage(
				ctx, s, sourceID, &msg, stored, labels,
				imessageLabelID, smsLabelID, rcsLabelID,
				phoneCache, emailCache, convCache,
				ownerPID, summary, &batch,
			); err != nil {
				if summary.BodiesUndecoded > undecodedBefore && (fatalImportError(ctx, err) == nil || summary.AttachmentFailures > attachmentsBefore) {
					summary.unreadableAlsoFailed++
				}
				if fatal := fatalImportError(ctx, err); fatal != nil {
					return summary, fatal
				}
				if errors.Is(err, ErrAttachmentImport) {
					// Keep scanning later messages and report the count once the scan ends.
					continue
				}
				c.logger.Warn(
					"failed to import message",
					"rowid", msg.ROWID,
					"error", err,
				)
				summary.Skipped++
				continue
			}
		}
		if err := flush(); err != nil {
			return summary, err
		}

		// Only advance the resume point after all pending writes have committed.
		summary.LastROWID, summary.LastGUID = lastRowID, lastGUID
		if onProgress != nil {
			onProgress(*summary)
		}
	}

	if err := c.flushReplies(ctx, s, sourceID, replies); err != nil {
		return summary, err
	}
	if err := c.flushTapbacks(ctx, s, sourceID, tapbacks, ownerPID, phoneCache, emailCache, summary); err != nil {
		return summary, err
	}

	if !identity.hasCursor && identity.hasDBFirst && identity.dbFirst.GUID != "" && summary.MessagesImported > 0 {
		encoded, marshalErr := json.Marshal(SyncCursor{
			Version:    CursorVersion,
			FirstROWID: identity.dbFirst.ROWID,
			FirstGUID:  identity.dbFirst.GUID,
		})
		if marshalErr == nil {
			if saveErr := s.UpdateSourceSyncState(ctx, sourceID, string(encoded)); saveErr != nil {
				c.logger.Warn("could not save iMessage source identity", "error", saveErr)
			}
		}
	}

	var scanErr error
	if summary.AttachmentFailures > 0 {
		scanErr = fmt.Errorf("%d messages had attachment errors: %w", summary.AttachmentFailures, ErrAttachmentImport)
	}
	return summary, scanErr
}

// fatalImportError returns the error that ends the run: cancellation or a failed archive write.
func fatalImportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, errAttachmentStore) {
		return err
	}
	return nil
}

// fetchPage queries the next batch of messages from chat.db.
func (c *Client) fetchPage(
	ctx context.Context,
	afterROWID int64,
) ([]messageRow, error) {
	assocType, assocGUID, assocEmoji := "NULL", "NULL", "NULL"
	if c.messageColumns["associated_message_guid"] && c.messageColumns["associated_message_type"] {
		assocType = "m.associated_message_type"
		assocGUID = "m.associated_message_guid"
		if c.messageColumns["associated_message_emoji"] {
			assocEmoji = "m.associated_message_emoji"
		}
	}
	optionalColumns := strings.Join([]string{
		optionalColumn(c.messageColumns, "m", "thread_originator_guid", "''"),
		optionalColumn(c.messageColumns, "m", "date_edited", "0"),
		optionalColumn(c.messageColumns, "m", "date_retracted", "0"),
		optionalColumn(c.messageColumns, "m", "message_summary_info", "x''"),
	}, ", ")
	handleCountry := optionalColumn(c.handleColumns, "h", "country", "''")
	sqlQuery := `
		SELECT
			m.ROWID, m.guid, m.text, m.attributedBody,
			m.date, m.is_from_me, m.service,
			m.cache_has_attachments,
			h.id, ` + handleCountry + `,
			c.ROWID, c.guid, c.display_name, c.chat_identifier,
			` + assocType + `, ` + assocGUID + `, ` + assocEmoji + `,
			` + optionalColumns + `
		FROM message m
		LEFT JOIN handle h ON h.ROWID = m.handle_id
		LEFT JOIN chat_message_join cmj ON cmj.message_id = m.ROWID
		LEFT JOIN chat c ON c.ROWID = cmj.chat_id
		WHERE m.ROWID > ?`
	args := []any{afterROWID}

	clause, filterArgs := c.dateFilter("m.date")
	sqlQuery += clause
	args = append(args, filterArgs...)

	pageSize := c.pageSize
	if c.limit > 0 {
		remaining := c.limit
		if remaining < pageSize {
			pageSize = remaining
		}
	}
	sqlQuery += ` ORDER BY m.ROWID ASC, cmj.chat_id DESC LIMIT ?`
	args = append(args, pageSize)

	dbRows, err := c.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("query messages: %w", err)
	}
	defer func() { _ = dbRows.Close() }()

	var result []messageRow
	for dbRows.Next() {
		var msg messageRow
		if err := dbRows.Scan(
			&msg.ROWID, &msg.GUID, &msg.Text, &msg.AttributedBody,
			&msg.Date, &msg.IsFromMe, &msg.Service,
			&msg.HasAttachments,
			&msg.HandleID, &msg.HandleCountry,
			&msg.ChatROWID, &msg.ChatGUID, &msg.ChatDisplayName,
			&msg.ChatIdentifier,
			&msg.AssocType, &msg.AssocGUID, &msg.AssocEmoji,
			&msg.OriginatorGUID, &msg.DateEdited, &msg.DateRetracted, &msg.SummaryInfo,
		); err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		result = append(result, msg)
	}
	if err := dbRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate messages: %w", err)
	}

	return result, nil
}

type pendingMessage struct {
	data      *store.MessagePersistData
	row       *messageRow
	undecoded bool
}

func (c *Client) saveMessages(ctx context.Context, s *store.Store, batch []pendingMessage, summary *ImportSummary) error {
	writes := make([]*store.MessagePersistData, len(batch))
	for j, item := range batch {
		writes[j] = item.data
	}
	ids, batchErr := s.PersistMessagesContext(ctx, writes)
	if batchErr != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	// All rows are durable even if attachment processing stops early.
	summary.MessagesAdded += len(ids)
	summary.MessagesImported += len(ids)
	for j, item := range batch {
		var id int64
		if batchErr != nil {
			// The transaction rolled back. Isolate the bad row and keep the rest.
			var err error
			id, err = s.PersistMessageContext(ctx, item.data)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				c.logger.Warn("failed to import message", "rowid", item.row.ROWID, "error", err)
				summary.Skipped++
				if item.undecoded {
					summary.unreadableAlsoFailed++
				}
				continue
			}
			summary.MessagesAdded++
			summary.MessagesImported++
		} else {
			id = ids[j]
		}
		if err := c.finishMessageAttachments(ctx, s, id, item.row, summary, false, false); err != nil {
			if item.undecoded && errors.Is(err, ErrAttachmentImport) {
				summary.unreadableAlsoFailed++
			}
			if fatal := fatalImportError(ctx, err); fatal != nil {
				return fatal
			}
		}
	}
	return ctx.Err()
}

func (c *Client) importMessage(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	msg *messageRow,
	stored map[string]store.StoredMessage,
	storedLabels map[int64][]int64,
	imessageLabelID, smsLabelID, rcsLabelID int64,
	phoneCache map[string]int64,
	emailCache map[string]int64,
	convCache map[string]int64,
	ownerPID int64,
	summary *ImportSummary, batch *[]pendingMessage,
) error {
	sourceMessageID := strconv.FormatInt(msg.ROWID, 10)
	existing, exists := stored[sourceMessageID]
	if exists {
		inChat, known, err := c.inArchivedChat(ctx, s, sourceID, msg, existing.ConversationID)
		if err != nil {
			return err
		}
		if !known {
			summary.MessagesImported++
			return nil
		}
		msg = inChat
	}

	// Determine conversation
	chatGUID := "no-chat-" + strconv.FormatInt(msg.ROWID, 10)
	if msg.ChatGUID != nil {
		chatGUID = *msg.ChatGUID
	}

	convID, isNewConv, err := c.ensureConversation(
		ctx, s, sourceID, msg, chatGUID, convCache,
		phoneCache, emailCache, summary,
	)
	if err != nil {
		return fmt.Errorf("ensure conversation: %w", err)
	}
	if isNewConv {
		summary.ConversationsImported++
	}

	// Resolve sender
	var senderID sql.NullInt64
	if msg.IsFromMe != 0 {
		// is_from_me: sender is the device owner
		if ownerPID > 0 {
			senderID = sql.NullInt64{Int64: ownerPID, Valid: true}
		}
	} else if msg.HandleID != nil {
		pid, err := c.resolveImportedParticipant(
			ctx, s, sourceID, *msg.HandleID, msg.HandleCountry, phoneCache, emailCache, summary,
		)
		if err != nil {
			return fmt.Errorf("resolve message sender: %w", err)
		}
		if pid > 0 {
			senderID = sql.NullInt64{Int64: pid, Valid: true}
			if err := s.EnsureConversationParticipantContext(ctx, convID, pid, "member"); err != nil {
				return fmt.Errorf("link sender to conversation: %w", err)
			}
		}
	}

	serviceLabels := map[string]int64{"imessage": imessageLabelID, "sms": smsLabelID, "rcs": rcsLabelID}
	msgType := "imessage"
	if msg.Service != nil {
		if service := strings.ToLower(*msg.Service); serviceLabels[service] != 0 {
			msgType = service
		}
	}
	labelID := serviceLabels[msgType]

	rev := parseRevisions(msg.SummaryInfo)
	edited := msg.DateEdited > 0 || rev.changed()
	body, decoded := "", true
	if msg.Text != nil {
		body = *msg.Text
	}
	switch {
	case rev.fullyRetracted():
		// A full retraction overrides even a stale or unreadable attributed body.
		body = ""
	case len(msg.AttributedBody) > 0 && (msg.Text == nil || edited && body == ""):
		// On edited rows, trust the attributed body as current only when
		// plain text is absent or empty.
		body, decoded = extractAttributedBodyTextWithStatus(msg.AttributedBody)
		if !decoded && rev.changed() {
			body, decoded = rev.current("")
		}
	case rev.changed():
		body, decoded = rev.current(body)
	case edited:
		// An edit date alone cannot confirm the plain text is current.
		body, decoded = "", false
	}

	msgDate := appleTimestampToTime(msg.Date)
	var sentAt sql.NullTime
	if !msgDate.IsZero() {
		sentAt = sql.NullTime{Time: msgDate, Valid: true}
	}
	if !decoded {
		if exists {
			body, err = s.GetMessageBodyText(ctx, existing.ID)
			if err != nil {
				return fmt.Errorf("read archived body: %w", err)
			}
			body = archivedMessageBody(existing.Raw, body)
		}
		summary.BodiesUndecoded++
		if len(summary.Unreadable) < store.SyncRunItemErrorDisplayLimit {
			item := UnreadableMessage{RowID: msg.ROWID, Date: msgDate}
			if msg.ChatDisplayName != nil && *msg.ChatDisplayName != "" {
				item.ChatName = *msg.ChatDisplayName
			} else if msg.ChatIdentifier != nil {
				item.ChatName = *msg.ChatIdentifier
			}
			summary.Unreadable = append(summary.Unreadable, item)
		}
		// Warn once per run and count the rest.
		level := slog.LevelDebug
		if summary.BodiesUndecoded == 1 {
			level = slog.LevelWarn
		}
		warning := "failed to decode attributed body"
		if edited {
			warning = "could not determine current message text"
		}
		c.logger.Log(ctx, level, warning,
			"rowid", msg.ROWID, "archived_text_kept", exists)
	}
	bodyText := storedMessageBody(body)
	message := &store.Message{
		SourceID:        sourceID,
		SourceMessageID: sourceMessageID,
		ConversationID:  convID,
		MessageType:     msgType,
		SentAt:          sentAt,
		InternalDate:    sentAt,
		SenderID:        senderID,
		IsFromMe:        msg.IsFromMe != 0,
		Snippet: sql.NullString{
			String: snippet(bodyText, 100),
			Valid:  bodyText != "",
		},
		SizeEstimate:            int64(len(bodyText)),
		HasAttachments:          msg.HasAttachments != 0,
		PreserveAttachmentStats: true,
	}
	raw, err := marshalMessageRaw(msg, body)
	if err != nil {
		return err
	}
	recipients, err := c.messageRecipients(ctx, s, sourceID, msg, senderID, ownerPID, phoneCache, emailCache, summary)
	if err != nil {
		return fmt.Errorf("resolve message recipients: %w", err)
	}
	labels := storedLabels[existing.ID]
	if exists && existing.Matches(message, raw) && slices.Contains(labels, labelID) {
		storedBody, err := s.GetMessageBodyText(ctx, existing.ID)
		if err != nil {
			return fmt.Errorf("compare message body: %w", err)
		}
		matches, err := s.MessageRecipientsMatchContext(ctx, existing.ID, recipients)
		if err != nil {
			return fmt.Errorf("compare message recipients: %w", err)
		}
		if matches && storedBody == bodyText {
			if err := s.IndexStoredMessageContext(ctx, existing.ID); err != nil {
				c.logger.Warn("failed to index message for search", "message_id", existing.ID, "error", err)
			}
			summary.MessagesImported++
			return c.finishMessageAttachments(ctx, s, existing.ID, msg, summary, true, true)
		}
	}
	if exists && existing.MessageType != msgType {
		previous := serviceLabels[existing.MessageType]
		labels = slices.DeleteFunc(labels, func(id int64) bool { return id == previous })
	}
	if !slices.Contains(labels, labelID) {
		labels = append(labels, labelID)
	}
	data := &store.MessagePersistData{
		Edited:          edited,
		ClearRawHistory: rev.hasNewRetraction(existing.Raw),
		Message:         message, BodyText: sql.NullString{String: bodyText, Valid: true},
		RawMIME: raw, RawFormat: rawFormatIMessage, Recipients: recipients,
		LabelIDs: labels, IndexStoredFTS: true,
		OnFTSError: func(err error) error {
			c.logger.Warn("failed to index message for search", "rowid", msg.ROWID, "error", err)
			return nil
		},
	}
	if !exists && msg.HasAttachments == 0 {
		*batch = append(*batch, pendingMessage{data, msg, !decoded})
		return nil
	}
	msgID, err := s.PersistMessageContext(ctx, data)
	if err != nil {
		return fmt.Errorf("persist message: %w", err)
	}
	if exists {
		summary.MessagesUpdated++
		if msgDate.IsZero() && (existing.SentAt.Valid || existing.InternalDate.Valid) {
			summary.DatesCleared++
		}
	} else {
		summary.MessagesAdded++
	}
	summary.MessagesImported++
	return c.finishMessageAttachments(ctx, s, msgID, msg, summary, exists, false)
}

func (c *Client) finishMessageAttachments(ctx context.Context, s *store.Store, msgID int64, msg *messageRow, summary *ImportSummary, existing, countUpdate bool) error {
	changed, err := c.importAttachments(ctx, s, msgID, msg, summary, existing)
	if countUpdate && changed {
		summary.MessagesUpdated++
	}
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		summary.AttachmentFailures++
		// The first failure explains the run; the count covers the rest.
		level := slog.LevelDebug
		if summary.AttachmentFailures == 1 {
			level = slog.LevelWarn
		}
		c.logger.Log(ctx, level, "failed to import message attachments", "rowid", msg.ROWID, "error", err)
		return fmt.Errorf("%w: %w", ErrAttachmentImport, err)
	}

	return nil
}

// messageRecipients builds the from/to snapshots for this import.
func (c *Client) messageRecipients(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	msg *messageRow,
	senderID sql.NullInt64,
	ownerPID int64,
	phoneCache, emailCache map[string]int64,
	summary *ImportSummary,
) ([]store.RecipientSet, error) {
	sets := []store.RecipientSet{{Type: "from"}, {Type: "to"}}
	ownerEmail := originalEmailHandle(c.ownerHandle)
	if senderID.Valid {
		sets[0].ParticipantIDs = []int64{senderID.Int64}
		senderEmail := ownerEmail
		if msg.IsFromMe == 0 {
			senderEmail = ""
			if msg.HandleID != nil {
				senderEmail = originalEmailHandle(*msg.HandleID)
			}
		}
		sets[0].EmailAddresses = []string{senderEmail}
	}
	if msg.IsFromMe != 0 {
		pids, emails, err := c.getChatParticipantIDs(ctx, s, sourceID, msg, phoneCache, emailCache, summary)
		if err != nil {
			return nil, err
		}
		sets[1].ParticipantIDs, sets[1].EmailAddresses = pids, emails
	} else if ownerPID > 0 {
		sets[1].ParticipantIDs = []int64{ownerPID}
		sets[1].EmailAddresses = []string{ownerEmail}
	}
	return sets, nil
}

// getChatParticipantIDs returns participant IDs and source envelope emails
// for the chat members. Used for "to" recipients on is_from_me messages.
func (c *Client) getChatParticipantIDs(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	msg *messageRow,
	phoneCache map[string]int64,
	emailCache map[string]int64,
	summary *ImportSummary,
) ([]int64, []string, error) {
	if msg.ChatROWID == nil {
		// No chat info; fall back to handle if available
		if msg.HandleID != nil {
			pid, err := c.resolveImportedParticipant(
				ctx, s, sourceID, *msg.HandleID, msg.HandleCountry,
				phoneCache, emailCache, summary,
			)
			if err != nil {
				return nil, nil, err
			}
			if pid > 0 {
				return []int64{pid}, []string{originalEmailHandle(*msg.HandleID)}, nil
			}
		}
		return nil, nil, nil
	}

	rows, err := c.db.QueryContext(ctx, `
		SELECT h.id, `+optionalColumn(c.handleColumns, "h", "country", "''")+`
		FROM chat_handle_join chj
		JOIN handle h ON h.ROWID = chj.handle_id
		WHERE chj.chat_id = ?
	`, *msg.ChatROWID)
	if err != nil {
		return nil, nil, fmt.Errorf("query chat participant handles: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var pids []int64
	var emails []string
	for rows.Next() {
		var handleID, country string
		if err := rows.Scan(&handleID, &country); err != nil {
			return nil, nil, fmt.Errorf("scan chat participant handle: %w", err)
		}
		pid, err := c.resolveImportedParticipant(
			ctx, s, sourceID, handleID, country, phoneCache, emailCache, summary,
		)
		if err != nil {
			return nil, nil, err
		}
		if pid > 0 {
			pids = append(pids, pid)
			emails = append(emails, originalEmailHandle(handleID))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate chat participants: %w", err)
	}
	return pids, emails, nil
}

func storedMessageBody(body string) string {
	// PostgreSQL text columns reject NUL. Keep the original body in the raw record.
	bodyText := textutil.ReplaceNUL(body)
	// Keep inline attachment positions only when there is text to read.
	if strings.ContainsRune(bodyText, '\uFFFC') && strings.TrimSpace(strings.ReplaceAll(bodyText, "\uFFFC", "")) == "" {
		bodyText = ""
	}
	return bodyText
}

// Recover the original body only when its stored form matches the archive.
func archivedMessageBody(raw []byte, storedText string) string {
	var payload struct {
		Body string `json:"body"`
	}
	if json.Unmarshal(raw, &payload) == nil && storedMessageBody(payload.Body) == storedText {
		return payload.Body
	}
	return storedText
}

func (rev revisions) hasNewRetraction(raw []byte) bool {
	if len(rev.retracted) == 0 {
		return false
	}
	var stored struct {
		SummaryInfo []byte `json:"message_summary_info"`
	}
	if json.Unmarshal(raw, &stored) != nil {
		return true
	}
	before := parseRevisions(stored.SummaryInfo)
	for part := range rev.retracted {
		if !before.retracted[part] {
			return true
		}
	}
	return false
}

// marshalMessageRaw serializes the source message for comparison and storage.
func marshalMessageRaw(msg *messageRow, body string) ([]byte, error) {
	raw := map[string]any{
		"rowid":           msg.ROWID,
		"guid":            msg.GUID,
		"date":            msg.Date,
		"is_from_me":      msg.IsFromMe,
		"body":            body,
		"attributed_body": msg.AttributedBody, // base64-encoded by json.Marshal
	}
	if msg.OriginatorGUID != "" {
		raw["thread_originator_guid"] = msg.OriginatorGUID
	}
	if msg.DateEdited != 0 {
		raw["date_edited"] = msg.DateEdited
	}
	if msg.DateRetracted != 0 {
		raw["date_retracted"] = msg.DateRetracted
	}
	if len(msg.SummaryInfo) > 0 {
		raw["message_summary_info"] = msg.SummaryInfo
	}
	if msg.Service != nil {
		raw["service"] = *msg.Service
	}
	if msg.HandleID != nil {
		raw["handle_id"] = *msg.HandleID
	}
	if msg.ChatGUID != nil {
		raw["chat_guid"] = *msg.ChatGUID
	}
	if msg.ChatDisplayName != nil {
		raw["chat_display_name"] = *msg.ChatDisplayName
	}
	if msg.ChatIdentifier != nil {
		raw["chat_identifier"] = *msg.ChatIdentifier
	}
	rawJSON, err := json.Marshal(raw, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("marshal raw JSON: %w", err)
	}
	return rawJSON, nil
}

// chatMessagesNewestFirst lists the messages of a chat without the import's
// filters. It leaves out messages that are also in another chat. They are
// archived under one of the chats, and a chat can be added later.
func (c *Client) chatMessagesNewestFirst(ctx context.Context, chatROWID int64) iter.Seq2[*store.Message, error] {
	return func(yield func(*store.Message, error) bool) {
		rows, err := c.db.QueryContext(ctx, `
			SELECT cmj.message_id FROM chat_message_join cmj
			WHERE cmj.chat_id = ? AND NOT EXISTS (
				SELECT 1 FROM chat_message_join other
				WHERE other.message_id = cmj.message_id AND other.chat_id <> cmj.chat_id)
			ORDER BY cmj.message_id DESC`, chatROWID)
		if err != nil {
			yield(nil, fmt.Errorf("find messages of chat %d: %w", chatROWID, err))
			return
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				yield(nil, fmt.Errorf("read message of chat %d: %w", chatROWID, err))
				return
			}
			if !yield(&store.Message{SourceMessageID: strconv.FormatInt(id, 10)}, nil) {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(nil, fmt.Errorf("read messages of chat %d: %w", chatROWID, err))
		}
	}
}

// inArchivedChat returns an archived message as it is in the chat that it was
// archived from, even if it is in a higher-numbered chat too. A move would take
// the policy of the first chat to the other one. A message in one chat is
// returned as it is, because that chat can have a new GUID.
//
// known is false if the message is in several chats and none is the archived
// one. Any of them can have a new GUID, so the archived message must stay as it
// is.
func (c *Client) inArchivedChat(
	ctx context.Context, s *store.Store, sourceID int64, msg *messageRow, archivedID int64,
) (_ *messageRow, known bool, err error) {
	isArchived := func(row *messageRow) (bool, error) {
		if row.ChatGUID == nil {
			return false, nil
		}
		id, found, err := s.LookupConversationIDContext(ctx, sourceID, *row.ChatGUID)
		if err != nil {
			return false, fmt.Errorf("look up chat of message %d: %w", msg.ROWID, err)
		}
		return found && id == archivedID, nil
	}
	if found, err := isArchived(msg); found || err != nil {
		return msg, found, err
	}
	others, err := c.otherChats(ctx, msg)
	if err != nil {
		return nil, false, err
	}
	for _, other := range others {
		if found, err := isArchived(other); found || err != nil {
			return other, found, err
		}
	}
	return msg, len(others) == 0, nil
}

// otherChats returns the message as it is in each of its chats besides
// msg's own, highest-numbered first.
func (c *Client) otherChats(ctx context.Context, msg *messageRow) ([]*messageRow, error) {
	if msg.ChatROWID == nil {
		return nil, nil
	}
	rows, err := c.db.QueryContext(ctx, `
		SELECT c.ROWID, c.guid, c.display_name, c.chat_identifier
		FROM chat_message_join cmj JOIN chat c ON c.ROWID = cmj.chat_id
		WHERE cmj.message_id = ? AND cmj.chat_id <> ?
		ORDER BY cmj.chat_id DESC`, msg.ROWID, *msg.ChatROWID)
	if err != nil {
		return nil, fmt.Errorf("find other chats of message %d: %w", msg.ROWID, err)
	}
	defer func() { _ = rows.Close() }()
	var others []*messageRow
	for rows.Next() {
		other := *msg
		if err := rows.Scan(&other.ChatROWID, &other.ChatGUID, &other.ChatDisplayName, &other.ChatIdentifier); err != nil {
			return nil, fmt.Errorf("read other chat of message %d: %w", msg.ROWID, err)
		}
		others = append(others, &other)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read other chats of message %d: %w", msg.ROWID, err)
	}
	return others, nil
}

// ensureConversation gets or creates a conversation for the chat,
// resolving participants and setting the title.
func (c *Client) ensureConversation(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	msg *messageRow,
	chatGUID string,
	convCache map[string]int64,
	phoneCache map[string]int64,
	emailCache map[string]int64,
	summary *ImportSummary,
) (int64, bool, error) {
	if id, ok := convCache[chatGUID]; ok {
		return id, false, nil
	}

	// Determine conversation type from chat GUID format.
	// iMessage uses "any;+;" for group chats, "any;-;" for 1:1 direct.
	convType := "direct_chat"
	if chatGUID != "" && strings.Contains(chatGUID, ";+;") {
		convType = "group_chat"
	}

	// Build conversation title.
	title := ""
	if msg.ChatDisplayName != nil && *msg.ChatDisplayName != "" {
		title = *msg.ChatDisplayName
	} else if convType == "direct_chat" {
		// An outgoing first message may have no sender handle.
		handle := msg.HandleID
		country := msg.HandleCountry
		if handle == nil || *handle == "" {
			handle = msg.ChatIdentifier
			country = ""
			if handle != nil && *handle != "" && msg.ChatROWID != nil {
				country = c.chatHandleCountry(ctx, *msg.ChatROWID, *handle)
			}
		}
		if handle != nil {
			phone, email, name := resolveHandleWithCountry(*handle, country)
			if name != "" {
				title = name
			} else if phone != "" {
				title = phone
			} else if email != "" {
				title = email
			}
		}
	}
	// Group chats without a display_name: title will be set after
	// participants are resolved (below).

	convID, err := s.EnsureConversationWithTypeContext(
		ctx,
		sourceID, chatGUID, convType, title,
	)
	if err != nil {
		return 0, false, err
	}
	if msg.ChatROWID != nil && c.archiveHasMessages {
		// macOS can give a chat a new GUID.
		messages := c.chatMessagesNewestFirst(ctx, *msg.ChatROWID)
		if err := s.CarryChatExclusionContext(ctx, sourceID, convID, messages, nil); err != nil {
			return 0, false, fmt.Errorf("keep policy of chat %s: %w", chatGUID, err)
		}
	}
	// Purge trusts the stored roster size, so refresh it for every chat the run sees.
	if msg.ChatROWID != nil {
		if _, err := c.chatParticipantCount(ctx, s, convID, *msg.ChatROWID); err != nil {
			return 0, false, err
		}
	}
	convCache[chatGUID] = convID

	// Link chat participants to the conversation
	if msg.ChatROWID != nil {
		if err := c.linkChatParticipants(
			ctx, s, sourceID, *msg.ChatROWID, convID,
			phoneCache, emailCache, summary,
		); err != nil {
			return 0, false, fmt.Errorf("link chat participants: %w", err)
		}
	}

	// For group chats without a title, build one from participants
	if title == "" && convType == "group_chat" {
		title = c.buildGroupTitle(ctx, s, convID)
		if title != "" {
			_, _ = s.DB().ExecContext(
				ctx,
				s.Rebind("UPDATE conversations SET title = ? WHERE id = ?"),
				title, convID,
			)
		}
	}

	return convID, true, nil
}

// buildGroupTitle builds a group chat title from participant names/phones.
// Returns something like "Alice, +15551234567, Bob" or "Alice, Bob +3 more".
func (c *Client) buildGroupTitle(
	ctx context.Context, s *store.Store, convID int64,
) string {
	// Get total non-self participant count
	var totalCount int
	_ = s.DB().QueryRowContext(ctx, s.Rebind(`
		SELECT COUNT(*) FROM conversation_participants cp
		JOIN participants p ON p.id = cp.participant_id
		WHERE cp.conversation_id = ?
		  AND COALESCE(p.email_address, '') != 'me@imessage.local'
		  AND COALESCE(p.display_name, '') != 'Me'
	`), convID).Scan(&totalCount)

	// Get first few names for display. The literal '?' in COALESCE is
	// inside single quotes, so Rebind (which only converts ? outside
	// quoted strings) leaves it intact.
	rows, err := s.DB().QueryContext(ctx, s.Rebind(`
		SELECT COALESCE(
			NULLIF(p.display_name, ''),
			NULLIF(p.phone_number, ''),
			NULLIF(p.email_address, ''),
			'?'
		)
		FROM conversation_participants cp
		JOIN participants p ON p.id = cp.participant_id
		WHERE cp.conversation_id = ?
		  AND COALESCE(p.email_address, '') != 'me@imessage.local'
		  AND COALESCE(p.display_name, '') != 'Me'
		ORDER BY p.id
		LIMIT 3
	`), convID)
	if err != nil {
		return ""
	}
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			continue
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		c.logger.Warn("iterate chat title names", "error", err)
	}
	if len(names) == 0 {
		return ""
	}
	if totalCount > len(names) {
		return strings.Join(names, ", ") +
			fmt.Sprintf(" +%d more", totalCount-len(names))
	}
	return strings.Join(names, ", ")
}

// chatHandleCountry returns the country recorded on the chat handle matching
// handleID, or "" when unavailable.
func (c *Client) chatHandleCountry(ctx context.Context, chatROWID int64, handleID string) string {
	if !c.handleColumns["country"] {
		return ""
	}
	var country string
	err := c.db.QueryRowContext(ctx, `
		SELECT COALESCE(h.country, '')
		FROM chat_handle_join chj
		JOIN handle h ON h.ROWID = chj.handle_id
		WHERE chj.chat_id = ? AND h.id = ?
		ORDER BY h.ROWID
		LIMIT 1
	`, chatROWID, handleID).Scan(&country)
	if err != nil {
		return ""
	}
	return country
}

// linkChatParticipants resolves all handles in a chat and links them
// as conversation participants.
func (c *Client) linkChatParticipants(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	chatROWID, convID int64,
	phoneCache map[string]int64,
	emailCache map[string]int64,
	summary *ImportSummary,
) error {
	rows, err := c.db.QueryContext(ctx, `
		SELECT h.id, `+optionalColumn(c.handleColumns, "h", "country", "''")+`
		FROM chat_handle_join chj
		JOIN handle h ON h.ROWID = chj.handle_id
		WHERE chj.chat_id = ?
	`, chatROWID)
	if err != nil {
		return fmt.Errorf("query chat participants for chat %d: %w", chatROWID, err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var handleID, country string
		if err := rows.Scan(&handleID, &country); err != nil {
			return fmt.Errorf("scan chat participant handle: %w", err)
		}
		pid, err := c.resolveImportedParticipant(
			ctx, s, sourceID, handleID, country, phoneCache, emailCache, summary,
		)
		if err != nil {
			return fmt.Errorf("resolve chat participant: %w", err)
		}
		if pid == 0 {
			continue
		}
		if err := s.EnsureConversationParticipantContext(ctx, convID, pid, "member"); err != nil {
			return fmt.Errorf("link participant %d to conversation: %w", pid, err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate chat handles: %w", err)
	}
	return nil
}

// withSavedOwner returns the client to import with: without --me, a copy that
// uses the source's confirmed phone or email, so a reused client keeps no
// handle between imports. Other saved identities, such as labels, are ignored.
func (c *Client) withSavedOwner(ctx context.Context, s *store.Store, sourceID int64) (*Client, error) {
	if c.ownerHandle != "" {
		return c, nil
	}
	ids, err := s.ListAccountIdentitiesContext(ctx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("list Apple Messages identities: %w", err)
	}
	for _, id := range ids {
		if phone, email, _ := resolveHandle(id.Address); phone != "" || email != "" {
			client := *c
			client.ownerHandle = id.Address
			return &client, nil
		}
	}
	return c, nil
}

// resolveParticipant resolves a phone or email to a participant ID in the
// store, creating the participant if needed.
func (c *Client) resolveParticipant(
	ctx context.Context,
	s *store.Store,
	phone, email string,
	phoneCache map[string]int64,
	emailCache map[string]int64,
	summary *ImportSummary,
) (int64, error) {
	if phone != "" {
		if pid, ok := phoneCache[phone]; ok {
			return pid, nil
		}
		pid, err := s.PhoneParticipantContext(ctx, phone)
		if err != nil {
			return 0, err
		}
		if pid == 0 {
			// Leave the display name for an import with contact names.
			pid, err = s.EnsureParticipantByPhone(ctx, phone, "", "imessage")
		} else {
			err = s.SetParticipantIdentifierContext(ctx, pid, "imessage", phone)
		}
		if err != nil {
			return 0, fmt.Errorf("resolve iMessage phone participant: %w", err)
		}
		phoneCache[phone] = pid
		summary.ParticipantsResolved++
		return pid, nil
	}

	if email != "" {
		if pid, ok := emailCache[email]; ok {
			return pid, nil
		}
		pid, err := s.EmailParticipantContext(ctx, email)
		if err != nil {
			return 0, err
		}
		if pid == 0 {
			result, err := s.EnsureParticipantsBatch(ctx, []mime.Address{{Email: email}})
			if err != nil {
				return 0, fmt.Errorf("ensure participant by email %s: %w", email, err)
			}
			pid = result[email]
		}
		emailCache[email] = pid
		summary.ParticipantsResolved++
		return pid, nil
	}

	return 0, nil
}

func (c *Client) resolveImportedParticipant(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	handleID string,
	country string,
	phoneCache map[string]int64,
	emailCache map[string]int64,
	summary *ImportSummary,
) (int64, error) {
	phone, email, name := resolveHandleWithCountry(handleID, country)
	if phone == "" && email == "" {
		name = strings.TrimSpace(name)
		if name == "" {
			return 0, nil
		}
		if pid, ok := phoneCache[name]; ok {
			return pid, nil
		}
		pid, err := s.EnsureParticipantByIdentifierContext(ctx, "imessage", name, name)
		if err != nil {
			return 0, fmt.Errorf("resolve iMessage handle participant: %w", err)
		}
		phoneCache[name] = pid
		summary.ParticipantsResolved++
		return pid, nil
	}
	_, wasResolved := emailCache[email]
	participantID, err := c.resolveParticipant(ctx, s, phone, email, phoneCache, emailCache, summary)
	if err != nil || participantID == 0 {
		return participantID, err
	}
	if email == "" || wasResolved {
		return participantID, nil
	}
	sourceRef := "imessage:handle:" + strings.TrimSpace(handleID)
	_, err = s.RecordContactObservationContext(ctx, participantID, store.ParticipantContactObservationInput{
		SourceID: &sourceID, AddressKind: store.ContactAddressEmail,
		OriginalValue: strings.TrimSpace(handleID),
		Envelope: store.ValueEnvelopeInput{
			Source: store.ProvenanceArchiveObservation, SourceRef: &sourceRef,
		},
	})
	if err != nil {
		delete(emailCache, email)
		return 0, fmt.Errorf("record iMessage email evidence: %w", err)
	}
	return participantID, nil
}

func originalEmailHandle(handleID string) string {
	_, email, _ := resolveHandle(handleID)
	if email == "" {
		return ""
	}
	return strings.TrimSpace(handleID)
}
