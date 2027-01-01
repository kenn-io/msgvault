package gvoice

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"log/slog"
	stdmime "mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textimport"
)

const defaultPageSize = 500

// legacyIDBodyBytes is how much of a text body earlier versions hashed into
// its source message ID.
const legacyIDBodyBytes = 50

// Client reads from a Google Voice Takeout export and imports messages
// into the msgvault store.
type Client struct {
	takeoutDir     string
	owner          ownerPhones
	identifier     string // GV phone number used as source identifier
	afterDate      time.Time
	beforeDate     time.Time
	limit          int
	index          []indexEntry
	indexBuilt     bool
	logger         *slog.Logger
	pageSize       int
	attachmentsDir string

	// LRU cache for parsed HTML files (avoid re-parsing when
	// consecutive messages come from the same file)
	lastFilePath string
	lastMessages []textMessage
	lastGroupPar []string
	archived     archivedPages

	// Populated during buildIndex for summary reporting and local MMS media lookup.
	skippedFiles  []string
	callsDirFiles map[string]string   // exact filename -> full path
	callsDirStems map[string][]string // filename without extension -> full paths
}

// ClientOption configures a Client.
type ClientOption func(*Client)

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

// WithLogger sets the logger for the client.
func WithLogger(l *slog.Logger) ClientOption {
	return func(c *Client) { c.logger = l }
}

// WithAttachmentsDir sets the archive attachment root. When it is empty the
// client stores no voicemail audio and behaves as before.
func WithAttachmentsDir(dir string) ClientOption {
	return func(c *Client) { c.attachmentsDir = dir }
}

// NewClient creates a Client from a Google Voice Takeout directory.
// The directory should be the "Voice" folder containing "Calls/"
// and "Phones.vcf".
func NewClient(
	takeoutDir string, opts ...ClientOption,
) (*Client, error) {
	info, err := os.Stat(takeoutDir)
	if err != nil {
		return nil, fmt.Errorf("takeout directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("not a directory: %s", takeoutDir)
	}

	callsDir := filepath.Join(takeoutDir, "Calls")
	if _, err := os.Stat(callsDir); err != nil {
		return nil, fmt.Errorf(
			"calls directory not found in %s: %w",
			takeoutDir, err,
		)
	}

	vcfPath := filepath.Join(takeoutDir, "Phones.vcf")
	vcfData, err := os.ReadFile(vcfPath)
	if err != nil {
		return nil, fmt.Errorf("read Phones.vcf: %w", err)
	}

	owner, err := parseVCF(vcfData)
	if err != nil {
		return nil, fmt.Errorf("parse Phones.vcf: %w", err)
	}

	c := &Client{
		takeoutDir: takeoutDir,
		owner:      owner,
		identifier: owner.GoogleVoice,
		logger:     slog.Default(),
		pageSize:   defaultPageSize,
	}

	for _, opt := range opts {
		opt(c)
	}

	return c, nil
}

// Identifier returns the Google Voice phone number.
func (c *Client) Identifier() string {
	return c.identifier
}

// Close is a no-op for the Takeout client.
func (c *Client) Close() error {
	return nil
}

// Import reads all matching messages from the Takeout export and
// writes them into the msgvault store.
func (c *Client) Import(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
) (*ImportSummary, error) {
	if err := c.buildIndex(); err != nil {
		return nil, fmt.Errorf("build index: %w", err)
	}

	summary := &ImportSummary{
		Skipped:      len(c.skippedFiles),
		SkippedFiles: slices.Clone(c.skippedFiles),
	}

	var maxMessageID int64
	if err := s.DB().QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages`).Scan(&maxMessageID); err != nil {
		return nil, fmt.Errorf("read message boundary: %w", err)
	}

	// Ensure labels
	labelIDs, err := c.ensureLabels(ctx, s, sourceID)
	if err != nil {
		return nil, err
	}

	c.archived = make(archivedPages)
	phoneCache := map[string]int64{} // phone → participantID
	nameEvidenceCache := map[string]struct{}{}
	convCache := map[string]int64{} // threadID → conversationID
	imported := 0

	// Resolve owner participant once for all messages
	ownerID, err := c.resolveParticipant(
		ctx, s, sourceID, c.owner.GoogleVoice, "", false,
		phoneCache, nameEvidenceCache, summary,
	)
	if err != nil {
		return nil, fmt.Errorf("resolve owner: %w", err)
	}

	claimedIDs := make(map[string]bool, len(c.index))
	for _, entry := range c.index {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		if c.limit > 0 && imported >= c.limit {
			break
		}

		switch entry.FileType {
		case fileTypeText, fileTypeGroup:
			n, err := c.importTextEntry(
				ctx, s, sourceID, &entry, ownerID,
				labelIDs, phoneCache, nameEvidenceCache, convCache, summary,
				maxMessageID, claimedIDs,
			)
			if err != nil {
				c.logger.Warn(
					"failed to import text entry",
					"id", entry.ID,
					"error", err,
				)
				summary.Skipped++
				continue
			}
			claimedIDs[entry.ID] = true
			imported += n

		default:
			if err := c.importCallEntry(
				ctx, s, sourceID, &entry, ownerID,
				labelIDs, phoneCache, nameEvidenceCache, convCache, summary,
				maxMessageID,
			); err != nil {
				c.logger.Warn(
					"failed to import call entry",
					"id", entry.ID,
					"error", err,
				)
				summary.Skipped++
				continue
			}
			imported++
		}
	}

	if err := s.RecomputeConversationStatsContext(ctx, sourceID); err != nil {
		return summary, fmt.Errorf("recompute stats: %w", err)
	}

	s.AttachSavedContacts(ctx)
	return summary, nil
}

func (c *Client) ensureLabels(
	ctx context.Context,
	s *store.Store, sourceID int64,
) (map[string]int64, error) {
	labels := map[string]int64{}
	for _, name := range []string{
		"sms", "mms", "call_received",
		"call_placed", "call_missed", "call_recorded", "voicemail",
	} {
		id, err := s.EnsureLabel(ctx, sourceID, name, name, "user")
		if err != nil {
			return nil, fmt.Errorf("ensure label %q: %w", name, err)
		}
		labels[name] = id
	}
	return labels, nil
}

func (c *Client) importTextEntry(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	entry *indexEntry,
	ownerID int64,
	labelIDs map[string]int64,
	phoneCache map[string]int64,
	nameEvidenceCache map[string]struct{},
	convCache map[string]int64,
	summary *ImportSummary,
	maxMessageID int64,
	claimedIDs map[string]bool,
) (int, error) {
	messages, groupParticipants, err := c.getCachedMessages(
		entry.FilePath,
	)
	if err != nil {
		return 0, err
	}

	if entry.MessageIndex >= len(messages) {
		return 0, fmt.Errorf(
			"message index %d out of range (file has %d messages)",
			entry.MessageIndex, len(messages),
		)
	}

	msg := messages[entry.MessageIndex]
	if c.isOwnerSender(msg) {
		msg.IsMe = true
	}

	// Resolve conversation
	convType := "direct_chat"
	title := ""
	if entry.FileType == fileTypeGroup {
		convType = "group_chat"
		title = "Group"
	}

	convID, err := c.ensureConv(
		ctx,
		s, sourceID, entry.ThreadID, convType, title,
		convCache, summary,
	)
	if err != nil {
		return 0, fmt.Errorf("ensure conversation: %w", err)
	}

	// Resolve sender
	senderID, err := c.resolveParticipant(
		ctx, s, sourceID, msg.SenderPhone, msg.SenderName, !msg.IsMe,
		phoneCache, nameEvidenceCache, summary,
	)
	if err != nil {
		return 0, fmt.Errorf("resolve sender: %w", err)
	}

	// For direct chats, resolve the other party (the non-Me participant).
	// For outbound messages msg.SenderPhone is the owner's number, so
	// senderID == ownerID and cannot be used as the "to" recipient.
	var contactID int64
	if !msg.IsMe {
		contactID = senderID
	} else if entry.FileType == fileTypeText {
		if entry.PeerPhone != "" {
			contactID, err = c.resolveParticipant(
				ctx, s, sourceID, entry.PeerPhone, entry.PeerName, entry.PeerName != "",
				phoneCache, nameEvidenceCache, summary,
			)
		} else {
			contactID, err = c.resolveContactID(
				ctx, s, sourceID, messages, phoneCache, nameEvidenceCache, summary,
			)
		}
		if err != nil {
			return 0, fmt.Errorf("resolve contact: %w", err)
		}
		if contactID == 0 {
			summary.SentWithoutRecipient++
		}
	} else if entry.FileType == fileTypeGroup && len(groupParticipants) == 0 {
		summary.SentWithoutRecipient++
	}

	// Ensure conversation participant
	if senderID > 0 {
		_ = s.EnsureConversationParticipantContext(ctx, convID, senderID, "member")
	}

	// Ensure the resolved contact is a conversation participant.
	if contactID > 0 && contactID != senderID {
		_ = s.EnsureConversationParticipantContext(ctx, convID, contactID, "member")
	}

	// Ensure owner as conversation participant
	if ownerID > 0 {
		_ = s.EnsureConversationParticipantContext(ctx, convID, ownerID, "member")
	}

	// Ensure group participants
	for _, phone := range groupParticipants {
		pid, pErr := c.resolveParticipant(
			ctx, s, sourceID, phone, "", false,
			phoneCache, nameEvidenceCache, summary,
		)
		if pErr == nil && pid > 0 {
			_ = s.EnsureConversationParticipantContext(
				ctx,
				convID, pid, "member",
			)
		}
	}

	// Build message
	msgType := MessageTypeForFileType(entry.FileType)
	isFromMe := msg.IsMe

	senderIDNull := sql.NullInt64{}
	if senderID > 0 {
		senderIDNull = sql.NullInt64{Int64: senderID, Valid: true}
	}

	sentAt := sql.NullTime{}
	if !msg.Timestamp.IsZero() {
		sentAt = sql.NullTime{Time: msg.Timestamp, Valid: true}
	}

	hasAttachments := len(msg.Attachments) > 0

	if err := c.archived.rekeyEarlierText(ctx, s, sourceID, entry.ID, msg, maxMessageID, claimedIDs); err != nil {
		return 0, err
	}

	msgID, err := s.UpsertMessageContext(ctx, &store.Message{
		SourceID:                sourceID,
		SourceMessageID:         entry.ID,
		ConversationID:          convID,
		Snippet:                 nullStr(snippet(msg.Body)),
		SentAt:                  sentAt,
		MessageType:             msgType,
		SenderID:                senderIDNull,
		IsFromMe:                isFromMe,
		HasAttachments:          hasAttachments,
		SizeEstimate:            int64(len(msg.Body)),
		PreserveAttachmentStats: hasAttachments,
	})
	if err != nil {
		return 0, fmt.Errorf("upsert message: %w", err)
	}

	// Store body
	if err := s.UpsertMessageBodyContext(
		ctx,
		msgID,
		sql.NullString{String: msg.Body, Valid: msg.Body != ""},
		sql.NullString{},
	); err != nil {
		return 0, fmt.Errorf("upsert message body: %w", err)
	}

	// The HTML covers the whole thread. New texts don't change earlier originals.
	existing, err := s.MessageExistsWithRawBatchContext(ctx, sourceID, []string{entry.ID})
	if err != nil {
		return 0, fmt.Errorf("check text original: %w", err)
	}
	if _, ok := existing[entry.ID]; !ok {
		if rawData, err := os.ReadFile(entry.FilePath); err == nil {
			_ = s.UpsertMessageRawWithFormatContext(ctx, msgID, rawData, "gvoice_html")
		}
	}

	// Write message_recipients
	if err := c.writeTextRecipients(
		ctx, s, sourceID, msgID, msg, ownerID, senderID, contactID, entry.FileType,
		groupParticipants, phoneCache, nameEvidenceCache, summary,
	); err != nil {
		return 0, fmt.Errorf("write message recipients: %w", err)
	}
	if err := s.IndexStoredMessageContext(ctx, msgID); err != nil {
		c.logger.Warn("failed to index message for search", "message_id", msgID, "error", err)
	}

	// Link labels
	for _, labelName := range entry.Labels {
		if lid, ok := labelIDs[labelName]; ok {
			_ = s.LinkMessageLabel(ctx, msgID, lid)
		}
	}
	// Add mms label if has attachments; remove any stale mms label on plain SMS
	// rows upgraded from an earlier colliding SMS+MMS import.
	if hasAttachments {
		if lid, ok := labelIDs["mms"]; ok {
			_ = s.LinkMessageLabel(ctx, msgID, lid)
		}
		if err := c.storeTextAttachments(ctx, s, msgID, entry, msg, msgID <= maxMessageID); err != nil {
			c.logger.Warn("failed to associate MMS attachments", "id", entry.ID, "error", err)
		}
	} else if msgID <= maxMessageID {
		if lid, ok := labelIDs["mms"]; ok {
			_ = s.RemoveMessageLabels(ctx, msgID, []int64{lid})
		}
	}

	summary.MessagesImported++
	return 1, nil
}

func legacyTextMessageID(sender string, msg textMessage) string {
	timestamp := msg.Timestamp.Format(time.RFC3339Nano)
	if len(msg.idBody) >= legacyIDBodyBytes {
		return computeMessageID(sender, timestamp, msg.Body, "full-body")
	}
	return computeMessageID(sender, timestamp, msg.idBody)
}

func textMessageID(sender string, msg textMessage) string {
	if len(msg.Attachments) == 0 {
		return legacyTextMessageID(sender, msg)
	}
	timestamp := msg.Timestamp.Format(time.RFC3339Nano)
	parts := make([]string, 0, 4+len(msg.Attachments))
	parts = append(parts, sender, timestamp, msg.Body, "mms")
	for _, att := range msg.Attachments {
		parts = append(parts, att.HrefInHTML)
	}
	return computeMessageID(parts...)
}

type archivedSender struct {
	at    time.Time
	phone string
}

type archivedMMS struct {
	at     time.Time
	phone  string
	body   string
	idBody string
	hrefs  string
}

func mmsHrefKey(atts []attachmentRef) string {
	if len(atts) == 0 {
		return ""
	}
	parts := make([]string, len(atts))
	for i, att := range atts {
		parts[i] = att.HrefInHTML
	}
	return strings.Join(parts, "\x00")
}

// Each archived text contains the entire page. Keep only sender evidence.
type archivedPages map[[sha256.Size]byte]map[archivedSender]bool

func (pages archivedPages) senders(raw []byte) (map[archivedSender]bool, error) {
	key := sha256.Sum256(raw)
	if senders := pages[key]; senders != nil {
		return senders, nil
	}
	messages, _, _, err := parseTextHTML(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	senders := make(map[archivedSender]bool)
	for _, msg := range messages {
		senders[archivedSender{msg.Timestamp.UTC(), msg.SenderPhone}] = true
	}
	pages[key] = senders
	return senders, nil
}

func archivedRawMatchesMMS(raw []byte, msg textMessage) (bool, error) {
	messages, _, _, err := parseTextHTML(bytes.NewReader(raw))
	if err != nil {
		return false, err
	}
	want := archivedMMS{
		at:     msg.Timestamp.UTC(),
		phone:  msg.SenderPhone,
		body:   msg.Body,
		idBody: msg.idBody,
		hrefs:  mmsHrefKey(msg.Attachments),
	}
	for _, candidate := range messages {
		if candidate.Timestamp.UTC().Equal(want.at) &&
			candidate.SenderPhone == want.phone &&
			(candidate.Body == want.body || candidate.idBody == want.idBody) &&
			mmsHrefKey(candidate.Attachments) == want.hrefs {
			return true, nil
		}
	}
	return false, nil
}

// Move a matching earlier row to the full ID before updating its body.
// Otherwise a formatting change can prevent the next replay from matching it.
// If the earlier import stopped before writing the body, compare snippet and size.
func (pages archivedPages) rekeyEarlierText(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	id string,
	msg textMessage,
	maxMessageID int64,
	claimedIDs map[string]bool,
) error {
	ids := []string{id}
	sender := msg.SenderPhone
	isShortCode := shortCode.MatchString(sender)
	hasAttachments := len(msg.Attachments) > 0
	if hasAttachments {
		ids = append(ids, legacyTextMessageID(sender, msg))
	}
	if isShortCode {
		// Earlier imports dropped short codes before hashing the sender.
		sender = ""
		ids = append(ids, legacyTextMessageID(sender, msg))
	}
	if len(msg.idBody) >= legacyIDBodyBytes {
		ids = append(ids, computeMessageID(sender, msg.Timestamp.Format(time.RFC3339Nano), msg.idBody[:legacyIDBodyBytes]))
	}
	if len(ids) == 1 {
		return nil
	}
	stored, err := s.StoredMessagesContext(ctx, sourceID, "gvoice_html", ids)
	if err != nil {
		return fmt.Errorf("find earlier import: %w", err)
	}
	if _, taken := stored[id]; taken {
		return nil
	}
	for _, legacyID := range ids[1:] {
		if claimedIDs[legacyID] {
			continue
		}
		earlier, ok := stored[legacyID]
		if !ok || earlier.ID > maxMessageID {
			continue
		}
		if hasAttachments && len(earlier.Raw) != 0 {
			matched, err := archivedRawMatchesMMS(earlier.Raw, msg)
			if err != nil {
				return fmt.Errorf("parse earlier MMS import: %w", err)
			}
			if !matched {
				continue
			}
		}
		if isShortCode && len(earlier.Raw) != 0 {
			// The archive stores the whole conversation page for each text.
			senders, err := pages.senders(earlier.Raw)
			if err != nil {
				return fmt.Errorf("parse earlier import: %w", err)
			}
			if !senders[archivedSender{msg.Timestamp.UTC(), msg.SenderPhone}] {
				continue
			}
		}
		body, err := s.GetMessageBodyText(ctx, earlier.ID)
		if err != nil {
			return fmt.Errorf("read earlier import body: %w", err)
		}
		matches := func(text string) bool {
			return body == text || body == "" && earlier.Snippet.String == snippet(text) && earlier.SizeEstimate == int64(len(text))
		}
		if matches(msg.Body) || matches(msg.idBody) {
			_, err = s.RekeyMessageSourceID(ctx, earlier.ID, legacyID, id)
			return err
		}
	}
	return nil
}

// rekeyEarlierCall reconciles a previously misclassified call record (for
// example a voicemail or recorded call earlier archived as "placed") onto its
// corrected source_message_id instead of inserting a duplicate row. It only
// rekeys rows from an earlier import whose archived HTML matches verbatim, so
// distinct calls that share phone and timestamp never overwrite each other.
func rekeyEarlierCall(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	id string,
	callType fileType,
	rawData []byte,
	record *callRecord,
	maxMessageID int64,
) (bool, error) {
	if len(rawData) == 0 {
		return false, nil
	}
	ts := record.Timestamp.Format(time.RFC3339Nano)
	zeroTS := (time.Time{}).Format(time.RFC3339Nano)
	ids := []string{id}
	for _, other := range []fileType{fileTypeReceived, fileTypePlaced, fileTypeMissed, fileTypeVoicemail, fileTypeRecorded} {
		if other != callType {
			ids = append(ids, computeMessageID(other.String(), record.Phone, ts))
		}
		if !record.Timestamp.IsZero() {
			ids = append(ids, computeMessageID(other.String(), record.Phone, zeroTS))
		}
	}
	stored, err := s.StoredMessagesContext(ctx, sourceID, "gvoice_html", ids)
	if err != nil {
		return false, fmt.Errorf("find earlier call import: %w", err)
	}
	if _, taken := stored[id]; taken {
		return false, nil
	}
	for _, legacyID := range ids[1:] {
		earlier, ok := stored[legacyID]
		if !ok || earlier.ID > maxMessageID {
			continue
		}
		if !bytes.Equal(earlier.Raw, rawData) {
			continue
		}
		rekeyed, err := s.RekeyMessageSourceID(ctx, earlier.ID, legacyID, id)
		return rekeyed, err
	}
	return false, nil
}

func (c *Client) importCallEntry(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	entry *indexEntry,
	ownerID int64,
	labelIDs map[string]int64,
	phoneCache map[string]int64,
	nameEvidenceCache map[string]struct{},
	convCache map[string]int64,
	summary *ImportSummary,
	maxMessageID int64,
) error {
	f, err := os.Open(entry.FilePath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	record, err := parseCallHTML(f)
	if err != nil {
		return err
	}

	// Resolve conversation
	convID, err := c.ensureConv(
		ctx,
		s, sourceID, entry.ThreadID, "direct_chat", "",
		convCache, summary,
	)
	if err != nil {
		return fmt.Errorf("ensure conversation: %w", err)
	}

	// Resolve contact
	contactID, err := c.resolveParticipant(
		ctx, s, sourceID, record.Phone, record.Name, true,
		phoneCache, nameEvidenceCache, summary,
	)
	if err != nil {
		return fmt.Errorf("resolve contact: %w", err)
	}
	if contactID > 0 {
		_ = s.EnsureConversationParticipantContext(
			ctx,
			convID, contactID, "member",
		)
	}

	// Ensure owner as conversation participant
	if ownerID > 0 {
		_ = s.EnsureConversationParticipantContext(
			ctx,
			convID, ownerID, "member",
		)
	}

	// Use the resolved call type from indexing (filename keyword wins over
	// localized HTML titles) for direction, duration, and searchable text.
	callType := entry.FileType

	// Determine sender
	var senderID int64
	isFromMe := false
	switch callType {
	case fileTypePlaced:
		senderID = ownerID
		isFromMe = true
	default:
		senderID = contactID
	}

	// Build body
	var body strings.Builder
	switch callType {
	case fileTypeReceived:
		fmt.Fprintf(&body, "Received call from %s", record.Name)
	case fileTypePlaced:
		fmt.Fprintf(&body, "Placed call to %s", record.Name)
	case fileTypeMissed:
		fmt.Fprintf(&body, "Missed call from %s", record.Name)
	case fileTypeVoicemail:
		fmt.Fprintf(&body, "Voicemail from %s", record.Name)
	case fileTypeRecorded:
		fmt.Fprintf(&body, "Recorded call with %s", record.Name)
	default:
		// fileTypeText / fileTypeGroup are not call records; leave body empty.
	}
	if record.Duration != "" {
		fmt.Fprintf(&body, " (%s)", formatDuration(record.Duration))
	}

	msgType := MessageTypeForFileType(callType)

	senderIDNull := sql.NullInt64{}
	if senderID > 0 {
		senderIDNull = sql.NullInt64{
			Int64: senderID, Valid: true,
		}
	}

	sentAt := sql.NullTime{}
	if !record.Timestamp.IsZero() {
		sentAt = sql.NullTime{
			Time: record.Timestamp, Valid: true,
		}
	}

	rawData, rErr := os.ReadFile(entry.FilePath)
	rekeyedCall, err := rekeyEarlierCall(ctx, s, sourceID, entry.ID, callType, rawData, record, maxMessageID)
	if err != nil {
		return err
	}

	bodyStr := body.String()
	msgID, err := s.UpsertMessageContext(ctx, &store.Message{
		SourceID:                sourceID,
		SourceMessageID:         entry.ID,
		ConversationID:          convID,
		Snippet:                 nullStr(snippet(bodyStr)),
		SentAt:                  sentAt,
		MessageType:             msgType,
		SenderID:                senderIDNull,
		IsFromMe:                isFromMe,
		SizeEstimate:            int64(len(bodyStr)),
		PreserveAttachmentStats: true,
	})
	if err != nil {
		return fmt.Errorf("upsert message: %w", err)
	}

	// Received, placed, and recorded calls connected; a voicemail's duration is
	// the recording, and a missed call never connected.
	connected := 0
	if callType == fileTypeReceived || callType == fileTypePlaced || callType == fileTypeRecorded {
		connected = durationSeconds(record.Duration)
	}
	if err := s.SetMessageMetadataContext(ctx, msgID, store.CallConnectedMetadata(connected)); err != nil {
		return fmt.Errorf("record call length: %w", err)
	}

	// Store body
	if err := s.UpsertMessageBodyContext(
		ctx,
		msgID,
		sql.NullString{String: bodyStr, Valid: bodyStr != ""},
		sql.NullString{},
	); err != nil {
		return fmt.Errorf("upsert message body: %w", err)
	}

	// Store raw HTML
	if rErr == nil {
		_ = s.UpsertMessageRawWithFormatContext(
			ctx,
			msgID, rawData, "gvoice_html",
		)
	}

	// Write message_recipients
	if err := writeCallRecipients(
		ctx,
		s, msgID, ownerID, contactID, callType,
	); err != nil {
		return fmt.Errorf("write message recipients: %w", err)
	}
	if err := s.IndexStoredMessageContext(ctx, msgID); err != nil {
		c.logger.Warn("failed to index message for search", "message_id", msgID, "error", err)
	}

	// Link labels (replacing stale call-type labels if a misclassified call was rekeyed).
	if rekeyedCall {
		var callLabelIDs []int64
		for _, labelName := range entry.Labels {
			if lid, ok := labelIDs[labelName]; ok {
				callLabelIDs = append(callLabelIDs, lid)
			}
		}
		_ = s.ReplaceMessageLabels(msgID, callLabelIDs)
	} else {
		for _, labelName := range entry.Labels {
			if lid, ok := labelIDs[labelName]; ok {
				_ = s.LinkMessageLabel(ctx, msgID, lid)
			}
		}
	}

	// New messages' attachments are included in the incremental cache export.
	if err := c.storeCallAudio(ctx, s, msgID, entry, record, msgID <= maxMessageID); err != nil {
		c.logger.Warn(
			"failed to associate call audio",
			"id", entry.ID,
			"error", err,
		)
	}

	summary.MessagesImported++
	return nil
}

// storeCallAudio associates the recording named by a voicemail or recorded-call
// HTML record with its message, or records a typed acquisition gap.
func (c *Client) storeCallAudio(
	ctx context.Context,
	s *store.Store,
	msgID int64,
	entry *indexEntry,
	record *callRecord,
	invalidateCache bool,
) error {
	var partKey string
	switch entry.FileType {
	case fileTypeVoicemail:
		partKey = voicemailAudioPartKey
	case fileTypeRecorded:
		partKey = recordedCallAudioPartKey
	default:
		return nil
	}
	if c.attachmentsDir == "" {
		return nil
	}

	name := record.AudioSrc
	previous, existing, err := readPreviousAttachment(ctx, s, msgID, partKey)
	if err != nil {
		return fmt.Errorf("check existing call audio: %w", err)
	}

	write := store.AttachmentWrite{
		Filename:      name,
		MediaType:     "audio",
		Role:          store.AttachmentRoleStandalone,
		RoleSource:    store.AttachmentRoleSourceImporterSemantics,
		SourcePartKey: partKey,
		State:         attachmentpolicy.StateFailed,
		SkipReason:    attachmentpolicy.SkipFetchFailure,
	}

	if name != "" &&
		!strings.ContainsAny(name, "/\\:\x00") &&
		strings.EqualFold(filepath.Ext(name), ".mp3") {
		write.MIMEType = "audio/mpeg"
		srcPath := filepath.Join(filepath.Dir(entry.FilePath), name)
		relPath, contentHash, size, err := export.StoreAttachmentFromPath(
			ctx,
			c.attachmentsDir, srcPath, 0,
		)
		if err == nil {
			write.StoragePath = relPath
			write.ContentHash = contentHash
			write.Size = size
			write.State = attachmentpolicy.StateStored
			write.SkipReason = ""
		} else {
			write.ContentHash = contentHash
		}
	}

	if write.State == attachmentpolicy.StateFailed && existing &&
		previous.State == attachmentpolicy.StateStored &&
		previous.StoragePath != "" && previous.ContentHash != "" {
		return nil
	}
	if existing && write == previous {
		return nil
	}

	if err := s.UpsertAttachmentRecordWithStats(ctx, msgID, write, invalidateCache); err != nil {
		return fmt.Errorf("write call audio record: %w", err)
	}
	return nil
}

func readPreviousAttachment(ctx context.Context, s *store.Store, msgID int64, partKey string) (store.AttachmentWrite, bool, error) {
	var previous store.AttachmentWrite
	err := s.DB().QueryRowContext(ctx, s.Rebind(`
		SELECT COALESCE(filename, ''), COALESCE(mime_type, ''), COALESCE(storage_path, ''),
		       COALESCE(content_hash, ''), COALESCE(size, 0),
		       COALESCE(source_attachment_id, ''), COALESCE(media_type, ''),
		       COALESCE(width, 0), COALESCE(height, 0), COALESCE(duration_ms, 0),
		       COALESCE(CAST(attachment_metadata AS TEXT), ''),
		       COALESCE(attachment_role, ''), COALESCE(role_source, ''),
		       COALESCE(source_part_key, ''), COALESCE(content_id, ''),
		       COALESCE(attachment_state, ''), COALESCE(attachment_skip_reason, '')
		FROM attachments
		WHERE message_id = ? AND source_part_key = ?
	`), msgID, partKey).Scan(
		&previous.Filename, &previous.MIMEType, &previous.StoragePath, &previous.ContentHash, &previous.Size,
		&previous.SourceAttachmentID, &previous.MediaType, &previous.Width, &previous.Height, &previous.DurationMS,
		&previous.Metadata, &previous.Role, &previous.RoleSource, &previous.SourcePartKey, &previous.ContentID,
		&previous.State, &previous.SkipReason,
	)
	if err == sql.ErrNoRows {
		return store.AttachmentWrite{}, false, nil
	}
	if err != nil {
		return store.AttachmentWrite{}, false, err
	}
	return previous, true, nil
}

// storeTextAttachments archives local MMS photos, videos, and vCards referenced
// by a text message, or records an explicit failed attachment record when the
// local file is unavailable.
func (c *Client) storeTextAttachments(
	ctx context.Context,
	s *store.Store,
	msgID int64,
	entry *indexEntry,
	msg textMessage,
	invalidateCache bool,
) error {
	if c.attachmentsDir == "" || len(msg.Attachments) == 0 {
		return nil
	}
	callsDir := filepath.Dir(entry.FilePath)
	for i, ref := range msg.Attachments {
		partKey := fmt.Sprintf("gvoice:mms:%d", i)
		previous, existing, err := readPreviousAttachment(ctx, s, msgID, partKey)
		if err != nil {
			return fmt.Errorf("check existing MMS attachment %d: %w", i, err)
		}

		srcPath, filename := c.resolveLocalMediaPath(callsDir, ref.HrefInHTML)
		write := store.AttachmentWrite{
			Filename:      filename,
			MediaType:     ref.MediaType,
			Role:          store.AttachmentRoleStandalone,
			RoleSource:    store.AttachmentRoleSourceImporterSemantics,
			SourcePartKey: partKey,
			State:         attachmentpolicy.StateFailed,
			SkipReason:    attachmentpolicy.SkipFetchFailure,
		}
		if ref.MediaType == "contact" {
			write.MIMEType = "text/vcard"
		}
		if srcPath != "" {
			write.MIMEType = detectAttachmentMIME(srcPath, ref.MediaType)
			relPath, contentHash, size, storeErr := export.StoreAttachmentFromPath(
				ctx,
				c.attachmentsDir, srcPath, 0,
			)
			if storeErr == nil {
				write.StoragePath = relPath
				write.ContentHash = contentHash
				write.Size = size
				write.State = attachmentpolicy.StateStored
				write.SkipReason = ""
			} else {
				write.ContentHash = contentHash
			}
		}

		if write.State == attachmentpolicy.StateFailed && existing &&
			previous.State == attachmentpolicy.StateStored &&
			previous.StoragePath != "" && previous.ContentHash != "" {
			continue
		}
		if existing && write == previous {
			continue
		}
		if err := s.UpsertAttachmentRecordWithStats(ctx, msgID, write, invalidateCache); err != nil {
			return fmt.Errorf("write MMS attachment %d: %w", i, err)
		}
	}
	return nil
}

func (c *Client) resolveLocalMediaPath(callsDir, href string) (fullPath, displayName string) {
	raw := strings.TrimSpace(href)
	if raw == "" {
		return "", ""
	}
	candidates := []string{raw}
	if unescaped, err := url.PathUnescape(raw); err == nil && unescaped != raw {
		candidates = append(candidates, unescaped)
	}
	for _, name := range candidates {
		if name == "" || name == "." || name == ".." ||
			strings.ContainsAny(name, "/\\:\x00") || filepath.Base(name) != name {
			continue
		}
		if p, ok := c.callsDirFiles[name]; ok {
			return p, filepath.Base(p)
		}
		if matches := c.callsDirStems[name]; len(matches) == 1 {
			return matches[0], filepath.Base(matches[0])
		}
		candidatePath := filepath.Join(callsDir, name)
		if info, err := os.Stat(candidatePath); err == nil && !info.IsDir() {
			return candidatePath, name
		}
	}
	return "", raw
}

func detectAttachmentMIME(path, mediaType string) string {
	if mediaType == "contact" {
		return "text/vcard"
	}
	if ext := filepath.Ext(path); ext != "" {
		if t := stdmime.TypeByExtension(ext); t != "" {
			if base, _, ok := strings.Cut(t, ";"); ok {
				return strings.TrimSpace(base)
			}
			return t
		}
	}
	f, err := os.Open(path)
	if err == nil {
		var buf [512]byte
		n, _ := f.Read(buf[:])
		_ = f.Close()
		if n > 0 {
			return http.DetectContentType(buf[:n])
		}
	}
	switch mediaType {
	case "image":
		return "image/jpeg"
	case "video":
		return "video/mp4"
	default:
		return "application/octet-stream"
	}
}

// writeTextRecipients writes from/to rows for a text message.
// IsMe=true: from=owner, to=contact(s). IsMe=false: from=sender, to=owner.
// contactID is the other party in a direct chat (may differ from senderID
// for outbound messages where senderID == ownerID).
func (c *Client) writeTextRecipients(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	msgID int64,
	msg textMessage,
	ownerID, senderID, contactID int64,
	ft fileType,
	groupParticipants []string,
	phoneCache map[string]int64,
	nameEvidenceCache map[string]struct{},
	summary *ImportSummary,
) error {
	if msg.IsMe {
		// From: owner
		if ownerID > 0 {
			if err := s.ReplaceMessageRecipientsContext(
				ctx,
				msgID, "from", []int64{ownerID}, nil,
			); err != nil {
				return err
			}
		}
		// To: group participants or the contact (not the sender, who is
		// the owner for outbound messages).
		// Always call Replace even with an empty slice to clear stale rows.
		toIDs := c.collectRecipientIDs(
			ctx, s, sourceID, ft, contactID, groupParticipants,
			phoneCache, nameEvidenceCache, summary,
		)
		if err := s.ReplaceMessageRecipientsContext(
			ctx,
			msgID, "to", toIDs, nil,
		); err != nil {
			return err
		}
	} else {
		// From: external sender
		if senderID > 0 {
			if err := s.ReplaceMessageRecipientsContext(
				ctx,
				msgID, "from", []int64{senderID}, nil,
			); err != nil {
				return err
			}
		}
		// To: owner. Always call Replace to clear stale rows on re-import.
		var toIDs []int64
		if ownerID > 0 {
			toIDs = []int64{ownerID}
		}
		if err := s.ReplaceMessageRecipientsContext(
			ctx,
			msgID, "to", toIDs, nil,
		); err != nil {
			return err
		}
	}
	return nil
}

// collectRecipientIDs returns the "to" participant IDs for an
// outgoing text message. For group chats, all group participants
// (excluding the owner). For direct chats, the contact sender ID.
func (c *Client) collectRecipientIDs(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	ft fileType,
	contactID int64,
	groupParticipants []string,
	phoneCache map[string]int64,
	nameEvidenceCache map[string]struct{},
	summary *ImportSummary,
) []int64 {
	if ft == fileTypeGroup && len(groupParticipants) > 0 {
		var ids []int64
		for _, phone := range groupParticipants {
			pid, err := c.resolveParticipant(
				ctx, s, sourceID, phone, "", false,
				phoneCache, nameEvidenceCache, summary,
			)
			if err == nil && pid > 0 {
				ids = append(ids, pid)
			}
		}
		return ids
	}
	if contactID > 0 {
		return []int64{contactID}
	}
	return nil
}

func (c *Client) isOwnerPhone(phone string) bool {
	if phone == "" {
		return false
	}
	return (c.owner.GoogleVoice != "" && phone == c.owner.GoogleVoice) ||
		(c.owner.Cell != "" && phone == c.owner.Cell)
}

func (c *Client) isOwnerSender(msg textMessage) bool {
	if msg.IsMe {
		return true
	}
	return c.isOwnerPhone(msg.SenderPhone)
}

// resolveContactID finds the non-Me participant in a direct chat's message
// list and returns their participant ID. Returns 0 if no non-Me sender is
// found (e.g., a file containing only outbound messages with no replies).
func (c *Client) resolveContactID(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	messages []textMessage,
	phoneCache map[string]int64,
	nameEvidenceCache map[string]struct{},
	summary *ImportSummary,
) (int64, error) {
	for _, m := range messages {
		if !c.isOwnerSender(m) && m.SenderPhone != "" {
			pid, err := c.resolveParticipant(
				ctx, s, sourceID, m.SenderPhone, m.SenderName, true,
				phoneCache, nameEvidenceCache, summary,
			)
			if err != nil {
				return 0, err
			}
			if pid > 0 {
				return pid, nil
			}
		}
	}
	return 0, nil
}

// writeCallRecipients writes from/to rows for a call record.
// Placed calls: from=owner, to=contact.
// Received/missed/voicemail: from=contact, to=owner.
func writeCallRecipients(
	ctx context.Context,
	s *store.Store,
	msgID, ownerID, contactID int64,
	callType fileType,
) error {
	var fromID, toID int64
	switch callType {
	case fileTypePlaced:
		fromID = ownerID
		toID = contactID
	default:
		fromID = contactID
		toID = ownerID
	}
	if fromID > 0 {
		if err := s.ReplaceMessageRecipientsContext(
			ctx,
			msgID, "from", []int64{fromID}, nil,
		); err != nil {
			return err
		}
	}
	if toID > 0 {
		if err := s.ReplaceMessageRecipientsContext(
			ctx,
			msgID, "to", []int64{toID}, nil,
		); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) ensureConv(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	threadID, convType, title string,
	cache map[string]int64,
	summary *ImportSummary,
) (int64, error) {
	if id, ok := cache[threadID]; ok {
		return id, nil
	}
	id, err := s.EnsureConversationWithTypeContext(
		ctx,
		sourceID, threadID, convType, title,
	)
	if err != nil {
		return 0, err
	}
	cache[threadID] = id
	summary.ConversationsImported++
	return id, nil
}

func (c *Client) resolveParticipant(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	phone, displayName string,
	recordNativeName bool,
	cache map[string]int64,
	nameEvidenceCache map[string]struct{},
	summary *ImportSummary,
) (int64, error) {
	if phone == "" {
		return 0, nil
	}
	address := textimport.NormalizeAddress(phone)
	id, ok := cache[address.Value]
	if !ok {
		var err error
		if address.Kind == textimport.AddressPhone {
			id, err = s.EnsureParticipantByPhone(ctx, address.Value, displayName, "google_voice")
		} else {
			id, err = s.EnsureParticipantByIdentifierContext(ctx, "google_voice", address.Value, displayName)
		}
		if err != nil {
			return 0, err
		}
		cache[address.Value] = id
		summary.ParticipantsResolved++
	}
	name := strings.TrimSpace(displayName)
	if recordNativeName && id > 0 && name != "" {
		key := fmt.Sprintf("%d\x00%s", id, name)
		if _, recorded := nameEvidenceCache[key]; !recorded {
			_, err := s.RecordContactObservationContext(ctx, id, store.ParticipantContactObservationInput{
				SourceID: &sourceID, AddressKind: store.ContactAddressDisplayName,
				OriginalValue: name,
				Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: new("google_voice_takeout")},
			})
			if err != nil {
				return 0, fmt.Errorf("record Google Voice participant name: %w", err)
			}
			nameEvidenceCache[key] = struct{}{}
		}
	}
	return id, nil
}

type parsedTextFile struct {
	filePath          string
	contactHint       string
	fileType          fileType
	messages          []textMessage
	groupParticipants []string
}

type parsedCallFile struct {
	filePath string
	fileType fileType
	record   *callRecord
}

// buildIndex walks the Calls directory, parses each HTML file, and
// builds a sorted index of all messages and call records.
func (c *Client) buildIndex() error {
	if c.indexBuilt {
		return nil
	}

	callsDir := filepath.Join(c.takeoutDir, "Calls")
	entries, err := os.ReadDir(callsDir)
	if err != nil {
		return fmt.Errorf("read Calls directory: %w", err)
	}

	c.logger.Info("building index", "files", len(entries))

	c.callsDirFiles = make(map[string]string, len(entries))
	c.callsDirStems = make(map[string][]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		full := filepath.Join(callsDir, name)
		c.callsDirFiles[name] = full
		if !strings.HasSuffix(strings.ToLower(name), ".html") {
			if ext := filepath.Ext(name); ext != "" {
				stem := strings.TrimSuffix(name, ext)
				c.callsDirStems[stem] = append(c.callsDirStems[stem], full)
			}
		}
	}

	var (
		parsedTexts  []parsedTextFile
		parsedCalls  []parsedCallFile
		skippedFiles []string
		nameToPhones = make(map[string]map[string]struct{})
	)
	recordNamePhone := func(name, phone string) {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" || key == "me" || phone == "" || c.isOwnerPhone(phone) {
			return
		}
		if nameToPhones[key] == nil {
			nameToPhones[key] = make(map[string]struct{})
		}
		nameToPhones[key][phone] = struct{}{}
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		fileName := entry.Name()
		if !strings.EqualFold(filepath.Ext(fileName), ".html") || strings.EqualFold(fileName, "Bills.html") {
			continue
		}
		filePath := filepath.Join(callsDir, fileName)

		contactHint, ft, explicit, err := classifyFileDetail(fileName)
		if err != nil || !explicit {
			f, openErr := os.Open(filePath)
			if openErr != nil {
				c.logger.Warn("failed to open HTML file", "file", fileName, "error", openErr)
				skippedFiles = append(skippedFiles, fileName)
				continue
			}
			contentHint, contentType, contentExplicit, contentErr := classifyHTMLContent(fileName, f)
			_ = f.Close()
			if contentErr != nil {
				c.logger.Warn("skipping unrecognized HTML file", "file", fileName, "error", contentErr)
				skippedFiles = append(skippedFiles, fileName)
				continue
			}
			if err != nil || contactHint == "" || contentType == fileTypeGroup {
				contactHint = contentHint
			}
			ft = contentType
			explicit = contentExplicit
		}

		switch ft {
		case fileTypeText, fileTypeGroup:
			f, err := os.Open(filePath)
			if err != nil {
				c.logger.Warn("failed to open text file", "file", fileName, "error", err)
				skippedFiles = append(skippedFiles, fileName)
				continue
			}
			messages, groupParticipants, unreadableTimestamps, err := parseTextHTML(f)
			_ = f.Close()
			if err != nil {
				c.logger.Warn("failed to index text file", "file", fileName, "error", err)
				skippedFiles = append(skippedFiles, fileName)
				continue
			}
			for _, raw := range unreadableTimestamps {
				c.logger.Warn(
					"skipped text message with unreadable timestamp",
					"file", fileName,
					"timestamp", raw,
				)
			}
			if len(messages) == 0 {
				c.logger.Warn("skipping text file with no readable messages", "file", fileName)
				skippedFiles = append(skippedFiles, fileName)
				continue
			}
			for i := range messages {
				if c.isOwnerSender(messages[i]) {
					messages[i].IsMe = true
				} else {
					recordNamePhone(messages[i].SenderName, messages[i].SenderPhone)
				}
			}
			parsedTexts = append(parsedTexts, parsedTextFile{
				filePath:          filePath,
				contactHint:       contactHint,
				fileType:          ft,
				messages:          messages,
				groupParticipants: groupParticipants,
			})

		default:
			f, err := os.Open(filePath)
			if err != nil {
				c.logger.Warn("failed to open call file", "file", fileName, "error", err)
				skippedFiles = append(skippedFiles, fileName)
				continue
			}
			record, err := parseCallHTML(f)
			_ = f.Close()
			if err != nil {
				c.logger.Warn("failed to index call file", "file", fileName, "error", err)
				skippedFiles = append(skippedFiles, fileName)
				continue
			}
			if !explicit && record.CallType != fileTypeUnknown {
				ft = record.CallType
			}
			if ft == fileTypeUnknown {
				ft = fileTypePlaced
			}
			recordNamePhone(record.Name, record.Phone)
			parsedCalls = append(parsedCalls, parsedCallFile{
				filePath: filePath,
				fileType: ft,
				record:   record,
			})
		}
	}

	var index []indexEntry
	for _, pf := range parsedTexts {
		index = append(index, c.buildTextEntries(pf, nameToPhones)...)
	}
	for _, pc := range parsedCalls {
		ft := pc.fileType
		id := computeMessageID(
			ft.String(), pc.record.Phone,
			pc.record.Timestamp.Format(time.RFC3339Nano),
		)
		threadID := computeThreadID(ft, pc.record.Phone, nil)
		index = append(index, indexEntry{
			ID:        id,
			ThreadID:  threadID,
			FilePath:  pc.filePath,
			Timestamp: pc.record.Timestamp,
			FileType:  ft,
			Labels:    []string{labelForFileType(ft)},
		})
	}

	// Apply date filters
	var filtered []indexEntry
	for _, e := range index {
		if !c.afterDate.IsZero() && e.Timestamp.Before(c.afterDate) {
			continue
		}
		if !c.beforeDate.IsZero() &&
			!e.Timestamp.Before(c.beforeDate) {
			continue
		}
		filtered = append(filtered, e)
	}

	sort.Slice(filtered, func(i, j int) bool {
		return filtered[i].Timestamp.Before(filtered[j].Timestamp)
	})
	sort.Strings(skippedFiles)

	c.index = filtered
	c.skippedFiles = skippedFiles
	c.indexBuilt = true

	c.logger.Info("index built",
		"total_entries", len(index),
		"filtered_entries", len(filtered),
		"skipped_files", len(skippedFiles),
	)

	return nil
}

func (c *Client) resolveDirectPeer(pf parsedTextFile, nameToPhones map[string]map[string]struct{}) (phone, name string) {
	for _, m := range pf.messages {
		if !m.IsMe && m.SenderPhone != "" {
			return m.SenderPhone, m.SenderName
		}
	}
	hint := strings.TrimSpace(pf.contactHint)
	if hint == "" {
		return "", ""
	}
	addr := textimport.NormalizeAddress(hint)
	if (addr.Kind == textimport.AddressPhone || shortCode.MatchString(addr.Value)) && !c.isOwnerPhone(addr.Value) {
		return addr.Value, ""
	}
	if phones := nameToPhones[strings.ToLower(hint)]; len(phones) == 1 {
		for p := range phones {
			return p, hint
		}
	}
	return "", ""
}

func (c *Client) buildTextEntries(pf parsedTextFile, nameToPhones map[string]map[string]struct{}) []indexEntry {
	var peerPhone, peerName string
	if pf.fileType == fileTypeText {
		peerPhone, peerName = c.resolveDirectPeer(pf, nameToPhones)
	}
	label := labelForFileType(pf.fileType)
	result := make([]indexEntry, 0, len(pf.messages))
	for i, msg := range pf.messages {
		var threadID string
		if pf.fileType == fileTypeGroup {
			threadID = computeThreadID(fileTypeGroup, "", pf.groupParticipants)
		} else {
			otherPhone := msg.SenderPhone
			if msg.IsMe {
				otherPhone = peerPhone
			}
			if otherPhone != "" && !c.isOwnerPhone(otherPhone) {
				threadID = computeThreadID(fileTypeText, otherPhone, nil)
			} else if peerPhone != "" {
				threadID = computeThreadID(fileTypeText, peerPhone, nil)
			} else {
				// Distinct fallback key per unresolved outgoing-only file so
				// unrelated chats are never merged under the owner's number.
				threadID = "unresolved:" + computeMessageID(filepath.Base(pf.filePath))
			}
		}
		id := textMessageID(msg.SenderPhone, msg)

		result = append(result, indexEntry{
			ID:           id,
			ThreadID:     threadID,
			FilePath:     pf.filePath,
			MessageIndex: i,
			Timestamp:    msg.Timestamp,
			FileType:     pf.fileType,
			Labels:       []string{label},
			PeerPhone:    peerPhone,
			PeerName:     peerName,
		})
	}
	return result
}

// getCachedMessages returns parsed messages for a file, using a
// simple LRU cache.
func (c *Client) getCachedMessages(
	filePath string,
) ([]textMessage, []string, error) {
	if c.lastFilePath == filePath {
		return c.lastMessages, c.lastGroupPar, nil
	}

	f, err := os.Open(filePath)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()

	messages, groupParticipants, _, err := parseTextHTML(f)
	if err != nil {
		return nil, nil, err
	}

	c.lastFilePath = filePath
	c.lastMessages = messages
	c.lastGroupPar = groupParticipants

	return messages, groupParticipants, nil
}

func nullStr(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

// durationSeconds converts an ISO 8601 time duration such as PT1M23S to
// whole seconds, or 0 when it does not parse.
func durationSeconds(iso string) int {
	rest, ok := strings.CutPrefix(iso, "PT")
	if !ok || rest == "" {
		return 0
	}
	d, err := time.ParseDuration(strings.ToLower(rest))
	if err != nil || d < 0 {
		return 0
	}
	return int(d / time.Second)
}

// formatDuration converts ISO 8601 duration to human-readable format.
func formatDuration(iso string) string {
	iso = strings.TrimPrefix(iso, "PT")
	var parts []string

	if i := strings.Index(iso, "H"); i >= 0 {
		parts = append(parts, iso[:i]+"h")
		iso = iso[i+1:]
	}
	if i := strings.Index(iso, "M"); i >= 0 {
		parts = append(parts, iso[:i]+"m")
		iso = iso[i+1:]
	}
	if before, _, ok := strings.Cut(iso, "S"); ok {
		parts = append(parts, before+"s")
	}

	if len(parts) == 0 {
		return "0s"
	}
	return strings.Join(parts, " ")
}
