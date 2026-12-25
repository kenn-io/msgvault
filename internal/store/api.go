package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calevent"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/senderclass"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/sqliteutil"
)

// participantDisplaySQL formats a participant joined as `p` (with the
// optional per-recipient `mr.display_name` row) into one display string
// the way the query-backed engines do: "Name <addr>" when both name
// and addr are present, otherwise the bare email/phone, otherwise the
// bare name. The store-backed API used to read only p.email_address,
// which dropped phone-only and identifier-only participants (synctech
// SMS/MMS, etc.). Standard SQL (CASE + ||) — works on SQLite and PG.
func participantNameValueSQL(value string) string {
	return `CASE WHEN ` + FullParticipantNameWhere("p.id", value) +
		` THEN NULLIF(TRIM(` + value + `), '') END`
}

// Service IDs are display fallbacks, not observed names.
var participantIdentifierSQL = identityindex.ParticipantIdentifierExpr("p", "")

func participantContactValueSQL(kind ContactAddressKind, value string) string {
	return `CASE WHEN ` + FullParticipantValueWhere("p.id", "'"+string(kind)+"'", value) +
		` THEN NULLIF(` + value + `, '') END`
}

const participantSenderJoinsSQL = `LEFT JOIN message_recipients mr ON mr.id = (
			SELECT mr2.id FROM message_recipients mr2
			WHERE mr2.message_id = m.id AND mr2.recipient_type = 'from'
			ORDER BY mr2.id LIMIT 1
		)
		LEFT JOIN participants p ON p.id = COALESCE(m.sender_id, mr.participant_id)`

// participantSenderAddressSQL keeps a relayed author's envelope address and
// otherwise uses the participant's eligible email.
var participantSenderAddressSQL = `COALESCE(CASE WHEN mr.is_relayed THEN NULLIF(mr.email_address, '') END, ` +
	participantContactValueSQL(ContactAddressEmail, "p.email_address") + `)`

var participantDisplaySQL = func() string {
	name := `COALESCE(` + participantNameValueSQL("mr.display_name") + `,` +
		participantNameValueSQL("p.display_name") + `)`
	address := `COALESCE(` + participantSenderAddressSQL + `,` +
		participantContactValueSQL(ContactAddressPhone, "p.phone_number") + `)`
	// Evaluate the eligibility checks once; repeating them makes PostgreSQL compile thousands of query functions.
	return `(WITH display_values AS MATERIALIZED (SELECT ` + name + ` AS name, ` + address + ` AS address)
		SELECT COALESCE(CASE
			WHEN NULLIF(TRIM(name), '') IS NOT NULL AND NULLIF(address, '') IS NOT NULL
			THEN name || ' <' || address || '>'
			ELSE COALESCE(NULLIF(address, ''), NULLIF(TRIM(name), ''), ` + participantIdentifierSQL + `, '')
		END, '') FROM display_values)`
}()

var (
	participantSenderEmailSQL   = `COALESCE(` + participantSenderAddressSQL + `, '')`
	participantSenderNameSQL    = `COALESCE(NULLIF(TRIM(COALESCE(` + participantNameValueSQL("mr.display_name") + `,` + participantNameValueSQL("p.display_name") + `)), ''), ` + participantIdentifierSQL + `, '')`
	participantSenderPhoneSQL   = `COALESCE(` + participantContactValueSQL(ContactAddressPhone, "p.phone_number") + `, '')`
	participantSummarySenderSQL = participantDisplaySQL + ` as from_display,
			` + participantSenderEmailSQL + ` as from_email,
			` + participantSenderNameSQL + ` as from_name,
			` + participantSenderPhoneSQL + ` as from_phone`
)

// APIMessage represents a message for API responses.
type APIMessage struct {
	senderclass.Readout

	AttachmentNames []string          `json:"attachment_names,omitzero"`
	IsDraft         bool              `json:"is_draft,omitzero"`
	IsEdited        bool              `json:"is_edited,omitzero"`
	Reactions       []MessageReaction `json:"reactions,omitempty"`

	ImportedRecords  []mailrecords.ImportedRecord
	LinkedMessageIDs []int64
	RawVersions      []MessageRawVersion

	SenderAuth           *senderauth.Verdict
	ReplyToMessageID     *int64
	RelatedMessageID     *int64
	ConversationTitle    string
	ConversationType     string
	Calendar             *CalendarProjection
	ID                   int64
	SourceID             int64
	SourceMessageID      string
	ConversationID       int64
	SourceConversationID string
	Subject              string
	MessageType          string
	FromParticipantID    int64
	ToParticipants       []ParticipantDisplay
	From                 string
	FromEmail            string
	FromName             string
	FromPhone            string
	To                   []string
	Cc                   []string
	Bcc                  []string
	SentAt               time.Time
	Snippet              string
	Labels               []string
	HasAttachments       bool
	AttachmentCount      int
	HiddenTextPresent    bool
	SizeEstimate         int64
	DeletedAt            *time.Time
	Body                 string
	BodyText             string
	BodyHTML             string
	BodyOmitted          bool
	IsFromMe             bool
	Headers              map[string]string
	Attachments          []APIAttachment
}

// ParticipantDisplay retains the archived person behind a recipient label.
type ParticipantDisplay struct {
	ParticipantID int64
	Display       string
}

func recipientDisplays(values []ParticipantDisplay) []string {
	var result []string
	for _, value := range values {
		result = append(result, value.Display)
	}
	return result
}

// MessageRecipient is one archived message-recipient relationship.
// EmailAddress falls back to the current participant when the snapshot is absent.
// EnvelopeAddress contains only the per-message snapshot, empty when absent.
type MessageRecipient struct {
	ParticipantID   int64
	EmailAddress    string
	EnvelopeAddress string
	DisplayName     string
}

// APIAttachment represents attachment metadata for API responses.
type APIAttachment struct {
	Docbank     []DocbankAttachmentRef
	ID          int64
	Filename    string
	MimeType    string
	Size        int64
	ContentHash string
	URL         string
}

// ListMessages returns a paginated list of messages with batch-loaded
// recipients and labels.
func (s *Store) ListMessages(offset, limit int) ([]APIMessage, int64, error) {
	return s.ListMessagesContext(context.Background(), offset, limit, nil)
}

func listMessagesSourceFilter(ctx context.Context, sourceIDs []int64, column string) (string, []any) {
	var clause string
	var args []any
	if sourceIDs != nil {
		predicate := "0 = 1"
		if len(sourceIDs) > 0 {
			predicate, args = messageExportInClause(column, sourceIDs)
		}
		clause = " AND " + predicate
	}
	authorized, authorizedArgs := sourceScopeClause(ctx, column)
	return clause + authorized, append(args, authorizedArgs...)
}

// Production writers keep each message's source_id equal to its conversation's source_id.
func listMessagesCountSQL(ctx context.Context, sourceIDs []int64) (string, []any) {
	scope, args := listMessagesSourceFilter(ctx, sourceIDs, "s.id")
	query := `WITH scoped AS (SELECT s.id, s.source_type FROM sources s WHERE 1=1` + scope + `)
		SELECT (SELECT COALESCE(SUM(smc.live_count), 0) FROM source_message_counts smc
		JOIN scoped s ON s.id = smc.source_id WHERE s.source_type NOT IN (` + chatSourceTypes + `))
		- (SELECT COUNT(*) FROM messages m WHERE ` + LiveMessagesWhere("m", true) + `
		AND m.conversation_id IN (SELECT cp.conversation_id FROM conversation_policy cp
		CROSS JOIN conversations c JOIN scoped s ON s.id = c.source_id
		WHERE c.id = cp.conversation_id AND cp.effective_tier <> 'full' AND s.source_type NOT IN (` + chatSourceTypes + `)))
		+ (SELECT COUNT(*) FROM messages m WHERE ` + LiveMessagesWhere("m", true) + `
		AND m.conversation_id IN (SELECT cp.conversation_id FROM conversation_policy cp
		CROSS JOIN conversations c JOIN scoped s ON s.id = c.source_id
		WHERE c.id = cp.conversation_id AND cp.effective_tier = 'full' AND s.source_type IN (` + chatSourceTypes + `)))`
	return query, args
}

// ListMessagesContext is the context-aware form of ListMessages. Request
// paths pass the request context so the count, list, and hydration queries
// carry the request_id for SQL logging and are cancelled together when the
// request is abandoned or times out.
func (s *Store) ListMessagesContext(ctx context.Context, offset, limit int, sourceIDs []int64) ([]APIMessage, int64, error) {
	scope, args := listMessagesSourceFilter(ctx, sourceIDs, "m.source_id")
	scope += " AND " + FullMessageWhere("m")
	incoming, incomingArgs := s.incomingScopeClause(ctx, "m.id", "m.source_id")
	scope += incoming
	args = append(args, incomingArgs...)
	countQuery := "SELECT COUNT(*) FROM messages m WHERE " + LiveMessagesWhere("m", true) + scope
	countArgs := args
	if !sourcescope.IncomingRestricted(ctx) {
		applied, err := s.IsMigrationAppliedContext(ctx, migrationSourceMessageCounts, 1)
		if err != nil {
			return nil, 0, err
		}
		if applied {
			countQuery, countArgs = listMessagesCountSQL(ctx, sourceIDs)
		}
	}
	// Query messages with sender info
	query := fmt.Sprintf(`
		SELECT
			m.id,
			m.source_id,
			COALESCE(m.source_message_id, '') as source_message_id,
			COALESCE(m.conversation_id, 0) as conversation_id,
			COALESCE(c.source_conversation_id, '') as source_conversation_id,
			COALESCE(m.subject, '') as subject,
			COALESCE(m.message_type, '') as message_type,
			%s,
			COALESCE(m.sent_at, m.received_at, m.internal_date) as sent_at,
			COALESCE(m.snippet, '') as snippet,
			m.has_attachments,
			m.hidden_text_present,
			m.size_estimate
		FROM messages m
		LEFT JOIN message_recipients mr ON mr.id = (
			SELECT mr2.id FROM message_recipients mr2
			WHERE mr2.message_id = m.id AND mr2.recipient_type = 'from'
			ORDER BY mr2.id LIMIT 1
		)
		LEFT JOIN participants p ON p.id = COALESCE(m.sender_id, mr.participant_id)
		LEFT JOIN conversations c ON c.id = m.conversation_id
		WHERE %s
		ORDER BY COALESCE(m.sent_at, m.received_at, m.internal_date) DESC NULLS LAST, m.id DESC
		LIMIT ? OFFSET ?
	`, participantSummarySenderSQL, LiveMessagesWhere("m", true)+scope)

	var (
		total    int64
		messages []APIMessage
		ids      []int64
	)
	err := RunIndependentReads(ctx, s.db.DB,
		func(ctx context.Context) error {
			return s.db.QueryRowContext(ctx,
				countQuery, countArgs...,
			).Scan(&total)
		},
		func(ctx context.Context) error {
			rows, err := s.db.QueryContext(ctx, query, append(slices.Clip(args), limit, offset)...)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			// Use scanMessageRows for robust date parsing
			messages, ids, err = scanMessageRows(rows)
			return err
		},
	)
	if err != nil {
		return nil, 0, err
	}

	if len(ids) == 0 {
		return messages, total, nil
	}

	// Batch-load recipients and labels for all messages
	if err := s.batchPopulateContext(ctx, messages, ids); err != nil {
		return nil, 0, err
	}

	return messages, total, nil
}

// ErrMessageNotFound is returned by GetMessage when no message row
// matches the given ID. Wrapped via fmt.Errorf("...: %w", ...) so
// callers can use errors.Is to distinguish absence from real DB errors.
var ErrMessageNotFound = errors.New("message not found")

// GetMessageSourceContext resolves only the source attached to one message.
// Callers use it to authorize access before reading message content.
func (s *Store) GetMessageSourceContext(ctx context.Context, messageID int64) (*Source, error) {
	var sourceID int64
	err := s.db.QueryRowContext(ctx,
		s.Rebind(`SELECT source_id FROM messages WHERE id = ?`), messageID,
	).Scan(&sourceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("message %d: %w", messageID, ErrMessageNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get message %d source: %w", messageID, err)
	}
	return s.GetSourceByIDContext(ctx, sourceID)
}

// GetMessage returns a single message with full details.
// Only this method accesses message_bodies (single PK lookup).
func (s *Store) GetMessage(id int64) (*APIMessage, error) {
	return s.GetMessageContext(context.Background(), id)
}

// GetMessageContext is the context-aware form of GetMessage. Request paths
// pass the request context so the base row, recipient, label, body, and
// attachment queries carry the request_id for SQL logging and cancel together.
func (s *Store) GetMessageContext(ctx context.Context, id int64) (*APIMessage, error) {
	scope, scopeArgs := sourceScopeClause(ctx, "m.source_id")
	incoming, incomingArgs := s.incomingScopeClause(ctx, "m.id", "m.source_id")
	scope += incoming
	scopeArgs = append(scopeArgs, incomingArgs...)
	query := fmt.Sprintf(`
		SELECT
			m.id,
			m.source_id,
			COALESCE(m.source_message_id, '') as source_message_id,
			COALESCE(m.conversation_id, 0) as conversation_id,
			COALESCE(c.source_conversation_id, '') as source_conversation_id,
			COALESCE(c.title, ''),
			COALESCE(c.conversation_type, ''),
			COALESCE(m.subject, '') as subject,
			COALESCE(m.message_type, '') as message_type,
			%s,
			COALESCE(m.sent_at, m.received_at, m.internal_date) as sent_at,
			COALESCE(m.snippet, '') as snippet,
			m.has_attachments,
			m.hidden_text_present,
			m.size_estimate,
			m.is_from_me,
			m.deleted_from_source_at,
			m.metadata, (SELECT original_start_date FROM calendar_events WHERE message_id = m.id), m.reply_to_message_id
		FROM messages m
		`+participantSenderJoinsSQL+`
		LEFT JOIN conversations c ON c.id = m.conversation_id
		WHERE m.id = ?%s
	`, participantSummarySenderSQL, scope)

	var m APIMessage
	// sentAt is a COALESCE expression; use nullableTimestamp so
	// SQLite TEXT results parse correctly. deletedAt is a real
	// TIMESTAMP column but routing it through the same scanner
	// keeps the API consistent and tolerant of either driver.
	var sentAt, deletedAt nullableTimestamp
	var isFromMe sql.NullBool
	var metadata, originalDate sql.NullString
	err := s.db.QueryRowContext(ctx, query, append([]any{id}, scopeArgs...)...).Scan(
		&m.ID,
		&m.SourceID,
		&m.SourceMessageID,
		&m.ConversationID,
		&m.SourceConversationID,
		&m.ConversationTitle,
		&m.ConversationType,
		&m.Subject,
		&m.MessageType,
		&m.From,
		&m.FromEmail,
		&m.FromName,
		&m.FromPhone,
		&sentAt,
		&m.Snippet,
		&m.HasAttachments,
		&m.HiddenTextPresent,
		&m.SizeEstimate,
		&isFromMe,
		&deletedAt,
		&metadata, &originalDate, &m.ReplyToMessageID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("message %d: %w", id, ErrMessageNotFound)
	}
	if err != nil {
		return nil, err
	}
	m.ImportedRecords = mailrecords.ImportedFromMetadata(metadata.String)
	m.RelatedMessageID = RelatedMessageCandidate(m.ID, m.MessageType, metadata.String)
	if m.MessageType == messageTypeCalendarEvent {
		m.Calendar = ParseCalendarProjection(metadata.String, originalDate.String)
	}
	messages := []APIMessage{m}
	if err := s.populateRelatedMessages(ctx, messages); err != nil {
		return nil, err
	}
	m.ReplyToMessageID = messages[0].ReplyToMessageID
	m.RelatedMessageID = messages[0].RelatedMessageID
	m.LinkedMessageIDs = messages[0].LinkedMessageIDs
	m.IsFromMe = isFromMe.Bool
	if sentAt.Valid {
		m.SentAt = sentAt.Time
	}
	if deletedAt.Valid {
		t := deletedAt.Time
		m.DeletedAt = &t
	}

	// Get recipients (single message, per-row is fine)
	m.To, err = s.getRecipients(ctx, m.ID, "to")
	if err != nil {
		return nil, err
	}
	m.Cc, err = s.getRecipients(ctx, m.ID, "cc")
	if err != nil {
		return nil, err
	}
	m.Bcc, err = s.getRecipients(ctx, m.ID, "bcc")
	if err != nil {
		return nil, err
	}

	// Get labels (single message, per-row is fine)
	m.Labels, err = s.getLabels(ctx, m.ID)
	if err != nil {
		return nil, err
	}
	// Get body (single PK lookup — only place we touch message_bodies)
	var bodyText, bodyHTML sql.NullString
	err = s.db.QueryRowContext(ctx, "SELECT body_text, body_html FROM message_bodies WHERE message_id = ?", id).Scan(&bodyText, &bodyHTML)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("get message body: %w", err)
	}
	m.BodyText = nullStringValue(bodyText)
	m.BodyHTML = nullStringValue(bodyHTML)
	if m.BodyText != "" {
		m.Body = m.BodyText
	} else {
		m.Body = m.BodyHTML
	}

	// Get attachments
	attRows, err := s.db.QueryContext(ctx, "SELECT id, COALESCE(filename, ''), COALESCE(mime_type, ''), COALESCE(size, 0), COALESCE(content_hash, ''), storage_path, COALESCE(source_attachment_id, '') FROM attachments WHERE message_id = ?", id)
	if err != nil {
		return nil, fmt.Errorf("get attachments: %w", err)
	}
	defer func() { _ = attRows.Close() }()
	var hashes []string
	for attRows.Next() {
		var att APIAttachment
		var storagePath, sourceAttachmentID string
		if err := attRows.Scan(
			&att.ID, &att.Filename, &att.MimeType, &att.Size, &att.ContentHash,
			&storagePath, &sourceAttachmentID,
		); err != nil {
			return nil, fmt.Errorf("scan attachment: %w", err)
		}
		receiptHash := AttachmentReceiptHash(att.ContentHash, storagePath, sourceAttachmentID)
		att.ContentHash = receiptHash
		if IsURLStoragePath(storagePath) {
			att.URL = storagePath
		}
		m.Attachments = append(m.Attachments, att)
		hashes = append(hashes, receiptHash)
	}
	if err := attRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate attachments: %w", err)
	}

	if err := attRows.Close(); err != nil {
		return nil, err
	}
	refs, err := LoadDocbankAttachmentRefs(ctx, ReadDBContext(ctx, s.db.DB), s.Rebind, "", hashes)
	if err != nil {
		return nil, err
	}
	for i := range m.Attachments {
		m.Attachments[i].Docbank = refs[strings.ToLower(hashes[i])]
	}
	m.Headers = make(map[string]string)

	// Read history last so an edit observed in the body includes its predecessor.
	m.RawVersions, err = MessageRawVersionsContext(ctx, ReadDBContext(ctx, s.DB()), s.Rebind, m.ID)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// GetMessagesSummariesByIDs returns summary-level (no body, no
// attachments) APIMessage rows for the supplied IDs in the same order
// as ids. Missing IDs are silently dropped — callers are expected to
// have already filtered for live messages, and a missing row in the
// summary set is just "ignore this hit". Recipients and labels are
// batch-loaded with the same shape as SearchMessages, so the worst
// case remains bounded regardless of len(ids). This is the
// designated hydration path for vector/hybrid search hits, where
// callers loop over many MessageIDs and never need body or
// attachments — calling GetMessage in that loop costs ~7 queries per
// hit (body + attachments + 3 recipients + labels + base) and
// dominates p50 search latency past a handful of results.
func (s *Store) GetMessagesSummariesByIDs(ids []int64) ([]APIMessage, error) {
	return s.GetMessagesSummariesByIDsContext(context.Background(), ids)
}

// GetMessagesSummariesByIDsContext is the context-aware form of
// GetMessagesSummariesByIDs. Request paths pass the request context so the
// summary and hydration queries carry the request_id for SQL logging and are
// cancelled together with the request.
func (s *Store) GetMessagesSummariesByIDsContext(ctx context.Context, ids []int64) ([]APIMessage, error) {
	return s.messageSummariesByIDs(ctx, ids, LiveMessagesWhere("m", true)+" AND "+FullMessageWhere("m"))
}

// GetArchivedMessagesSummariesByIDsContext returns summaries for known
// archive rows whatever their room policy. Importers and actions that address
// a message by ID use it; search hydration must keep cold rooms out.
func (s *Store) GetArchivedMessagesSummariesByIDsContext(ctx context.Context, ids []int64) ([]APIMessage, error) {
	return s.messageSummariesByIDs(ctx, ids, LiveMessagesWhere("m", true))
}

func (s *Store) messageSummariesByIDs(ctx context.Context, ids []int64, visibility string) ([]APIMessage, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, 0, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	scope, scopeArgs := s.incomingScopeClause(ctx, "m.id", "m.source_id")
	args = append(args, scopeArgs...)
	q := fmt.Sprintf(`
		SELECT
			m.id,
			m.source_id,
			COALESCE(m.source_message_id, '') as source_message_id,
			COALESCE(m.conversation_id, 0) as conversation_id,
			COALESCE(c.source_conversation_id, '') as source_conversation_id,
			COALESCE(m.subject, '') as subject,
			COALESCE(m.message_type, '') as message_type,
			%s,
			COALESCE(m.sent_at, m.received_at, m.internal_date) as sent_at,
			COALESCE(m.snippet, '') as snippet,
			m.has_attachments,
			m.hidden_text_present,
			m.size_estimate
		FROM messages m
		LEFT JOIN message_recipients mr ON mr.id = (
			SELECT mr2.id FROM message_recipients mr2
			WHERE mr2.message_id = m.id AND mr2.recipient_type = 'from'
			ORDER BY mr2.id LIMIT 1
		)
		LEFT JOIN participants p ON p.id = COALESCE(m.sender_id, mr.participant_id)
		LEFT JOIN conversations c ON c.id = m.conversation_id
		WHERE m.id IN (%s) AND %s%s
	`, participantSummarySenderSQL, strings.Join(placeholders, ","), visibility, scope)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("get message summaries: %w", err)
	}
	defer func() { _ = rows.Close() }()

	messages, foundIDs, err := scanMessageRows(rows)
	if err != nil {
		return nil, err
	}
	if len(messages) == 0 {
		return nil, nil
	}
	if err := s.batchPopulateContext(ctx, messages, foundIDs); err != nil {
		return nil, err
	}

	// Re-order to match the caller's id order so search rank is
	// preserved end-to-end.
	indexByID := make(map[int64]int, len(messages))
	for i, m := range messages {
		indexByID[m.ID] = i
	}
	ordered := make([]APIMessage, 0, len(ids))
	for _, id := range ids {
		if idx, ok := indexByID[id]; ok {
			ordered = append(ordered, messages[idx])
		}
	}
	return ordered, nil
}

// SearchMessages searches messages using full-text search, with
// batch-loaded recipients and labels. The raw query string is split on
// whitespace into TextTerms and the work is delegated to
// SearchMessagesQuery so both call sites share one FTS-argument
// pipeline. Previously this function bound the raw user string straight
// into FTSSearchClause's placeholder, which on PostgreSQL fed
// to_tsquery un-escaped input (whitespace and metacharacters in user
// queries broke the parser) and on SQLite let FTS5 metacharacters
// reach the MATCH parser. Routing through BuildFTSArg sanitizes per
// dialect and reuses the FALSE fallback for tokenless inputs.
func (s *Store) SearchMessages(query string, offset, limit int) ([]APIMessage, int64, error) {
	return s.SearchMessagesContext(context.Background(), query, offset, limit)
}

// SearchMessagesContext is the context-aware form of SearchMessages. The
// context is threaded to the underlying SQLite driver so an abandoned or
// timed-out request aborts the query instead of running to completion.
func (s *Store) SearchMessagesContext(
	ctx context.Context, query string, offset, limit int,
) ([]APIMessage, int64, error) {
	terms := strings.Fields(query)
	if len(terms) == 0 {
		// Whitespace-only / empty input: no search performed. Returning
		// every row (the "no FTS filter applied" interpretation) would
		// be a startling UX change vs. the prior behavior, where empty
		// queries errored at the FTS parser. Treat as "no matches".
		return []APIMessage{}, 0, nil
	}
	return s.SearchMessagesQueryContext(
		ctx, &search.Query{TextTerms: terms}, offset, limit,
	)
}

// SearchMessagesQuery searches messages using a parsed query with
// support for structured operators (from:, to:, label:, etc.).
func (s *Store) SearchMessagesQuery(
	q *search.Query, offset, limit int,
) ([]APIMessage, int64, error) {
	return s.SearchMessagesQueryContext(context.Background(), q, offset, limit)
}

// SearchMessagesQueryContext is the context-aware form of
// SearchMessagesQuery. Request paths pass the request context so query
// cancellation (client disconnect or server-side timeout) stops the scan.
func (s *Store) SearchMessagesQueryContext(
	ctx context.Context, q *search.Query, offset, limit int,
) ([]APIMessage, int64, error) {
	return s.searchMessagesQueryImpl(ctx, q, offset, limit, s.ftsSearchReadyContext(ctx))
}

type searchOperator struct {
	condition int
	matching  string
	args      []any
}

const MaxExploreCandidateMessageIDs = 10_000

const messageSearchDateOrder = "COALESCE(m.sent_at, m.received_at, m.internal_date) DESC NULLS LAST, m.id DESC"

type messageSearchSQL struct {
	operators  []searchOperator
	conditions []string
	join       string
	where      string
	orderBy    string
	rank       string
	args       []any
	orderArgs  []any
	fts        bool
	indexHint  string
}

// buildMessageSearchSQL keeps candidate-only and full-message searches on the
// same filters and ranking, including the subject/snippet fallback without FTS.
func (s *Store) buildMessageSearchSQL(ctx context.Context, q *search.Query, ftsAvailable bool) messageSearchSQL {
	return s.buildMessageSearchSQLMode(ctx, q, ftsAvailable, false)
}

func (s *Store) buildMessageSearchSQLMode(ctx context.Context, q *search.Query, ftsAvailable, rowIDs bool) messageSearchSQL {
	var visibility string
	// The FTS index covers source-deleted messages too: soft deletion only
	// stamps deleted_from_source_at, leaving the FTS5 row (and the PG
	// tsvector on the surviving messages row) intact. Honoring the
	// caller-requested scope here lets the explore lexical resolver search
	// deleted or unrestricted populations; every caller that leaves the
	// scope at its zero value keeps the historical active-only behavior.
	switch q.DeletionScope {
	case search.DeletionScopeDeleted:
		visibility = SourceDeletedMessagesWhere("m")
	case search.DeletionScopeAny:
		visibility = LiveMessagesWhere("m", false)
	case search.DeletionScopeActive:
		visibility = LiveMessagesWhere("m", true)
	default:
		visibility = LiveMessagesWhere("m", true)
	}

	plan := s.buildMessageSearchSQLWithVisibilityMode(ctx, q, ftsAvailable, visibility, rowIDs)
	scope, scopeArgs := sourceScopeClause(ctx, "m.source_id")
	incoming, incomingArgs := s.incomingScopeClause(ctx, "m.id", "m.source_id")
	scope += incoming
	scopeArgs = append(scopeArgs, incomingArgs...)
	plan.where += scope
	plan.args = append(plan.args, scopeArgs...)
	return plan
}

func (s *Store) buildMessageSearchSQLWithVisibilityMode(ctx context.Context, q *search.Query, ftsAvailable bool, visibility string, rowIDs bool) messageSearchSQL {
	plan := s.buildMessageSearchCriteria(q, ftsAvailable, rowIDs)
	s.preferOperatorLookups(ctx, &plan)
	// The policy condition binds no arguments; keep it after the operator
	// conditions so each condition stays aligned with its arguments.
	policy := LexicalMessageWhere("m", q.IncludeCold)
	if !s.IsPostgreSQL() {
		policy = sqliteLexicalMessageWhere("m", q.IncludeCold)
	}
	plan.conditions = append(append([]string{visibility}, plan.conditions...), policy)
	plan.where = strings.Join(plan.conditions, " AND ")
	return plan
}

func (s *Store) buildMessageSearchCriteria(q *search.Query, ftsAvailable, rowIDs bool) messageSearchSQL {
	if q.HasOR() {
		conditions, args := CombineOR(q, func(branch *search.Query) ([]string, []any) {
			plan := s.buildMessageSearchCriteria(branch, ftsAvailable, true)
			return plan.conditions, plan.args
		})
		return messageSearchSQL{conditions: conditions, where: strings.Join(conditions, " AND "), args: args, orderBy: messageSearchDateOrder, fts: ftsAvailable && q.HasAnyTextTerms()}
	}
	var conditions []string
	var args []any

	// FTS text terms. ftsEnabled is the authoritative signal that FTS is
	// active — ftsJoin may be empty on dialects (e.g. PostgreSQL) whose
	// tsvector lives on the main table and needs no extra join.
	ftsEnabled := len(q.TextTerms) > 0 && ftsAvailable
	var ftsJoin, ftsOrder, ftsExpr string
	var ftsOrderArgCount int
	if ftsEnabled {
		ftsExpr = s.dialect.BuildFTSArg(q.TextTerms)
		if ftsExpr == "" {
			// Every text term reduced to nothing usable (punctuation-
			// only input like "!!!" or "---"). Dispatching the dialect's
			// FTS WHERE here would feed PG's to_tsquery an empty string
			// ("text-search query doesn't contain lexemes") and SQLite's
			// FTS5 MATCH a syntax error. Substitute FALSE so the query
			// returns zero rows without ever touching the FTS function,
			// matching the (expr="FALSE", arg="") fallback that the
			// query package's BuildFTSTerm uses for the same input.
			conditions = append(conditions, "FALSE")
			ftsEnabled = false
		} else {
			join, where, orderBy, orderArgCount := s.dialect.FTSSearchClause(rowIDs, q.TextTerms)
			ftsJoin = join
			if rowIDs && !s.IsPostgreSQL() {
				ftsJoin = ""
			}
			ftsOrder = orderBy
			ftsOrderArgCount = orderArgCount
			conditions = append(conditions, where)
			args = append(args, ftsExpr)
		}
	} else if len(q.TextTerms) > 0 {
		// FTS unavailable but the caller still has free-text terms.
		// Match each term against subject OR snippet so the no-FTS
		// path catches snippet hits, not just subjects. Per CLAUDE.md,
		// search queries never scan message_bodies.
		added := 0
		for _, term := range q.TextTerms {
			// Skip terms with no searchable token (empty string,
			// punctuation-only). hasFTSToken is the same predicate the
			// FTS path uses via BuildFTSArg, so both paths agree on what
			// is "tokenless". Without this, term=="" becomes LIKE '%%'
			// and matches every message instead of nothing.
			if !hasFTSToken(term) {
				continue
			}
			like := "%" + escapeLike(strings.ToLower(term)) + "%"
			conditions = append(conditions,
				`(LOWER(m.subject) LIKE ? ESCAPE '\' OR LOWER(m.snippet) LIKE ? ESCAPE '\')`)
			args = append(args, like, like)
			added++
		}
		if added == 0 {
			// All terms were tokenless: substitute FALSE so the LIKE
			// fallback returns zero rows, matching the FTS path.
			conditions = append(conditions, "FALSE")
		}
	}

	// subject: filters use the dialect's Unicode-aware lowercase on both
	// sides for case-insensitive literal substring matching.
	for _, term := range q.SubjectTerms {
		// An empty subject term would build LIKE '%%' and match every
		// message; skip it. (The parser already drops empties; this guards
		// directly-constructed queries.) Punctuation-only terms are kept —
		// the subject filter is a literal substring match, not FTS.
		if strings.TrimSpace(term) == "" {
			continue
		}
		conditions = append(conditions, fmt.Sprintf(`%s LIKE %s ESCAPE '\'`,
			s.dialect.FoldExpression("COALESCE(m.subject, '')"), s.dialect.FoldExpression("?")))
		args = append(args, "%"+escapeLike(term)+"%")
	}

	// list: / list-id: filters. Each predicate is separate so repeated
	// operators are ANDed. list_id being NULL naturally excludes rows.
	for _, listID := range q.ListIDs {
		if strings.TrimSpace(listID) == "" {
			continue
		}
		conditions = append(conditions, fmt.Sprintf(`%s LIKE %s ESCAPE '\'`,
			s.dialect.UnicodeLowerExpression("COALESCE(m.list_id, '')"),
			s.dialect.UnicodeLowerExpression("?")))
		args = append(args, "%"+escapeLike(strings.ToLower(listID))+"%")
	}
	for _, filename := range q.Filenames {
		conditions = append(conditions, fmt.Sprintf(`EXISTS (SELECT 1 FROM attachments fa WHERE fa.message_id = m.id AND %s LIKE %s ESCAPE '\')`,
			s.dialect.FoldExpression("COALESCE(fa.filename, '')"), s.dialect.FoldExpression("?")))
		args = append(args, "%"+escapeLike(filename)+"%")
	}
	// Structured Explore mailing-list filters use exact membership. Each
	// request filter is an OR group, and repeated filters are ANDed.
	for _, group := range q.ListIDExactGroups {
		if len(group) == 0 {
			continue
		}
		parts := make([]string, len(group))
		for i, listID := range group {
			parts[i] = fmt.Sprintf(`%s = %s`,
				s.dialect.UnicodeLowerExpression("COALESCE(m.list_id, '')"),
				s.dialect.UnicodeLowerExpression("?"))
			args = append(args, listID)
		}
		conditions = append(conditions, "("+strings.Join(parts, " OR ")+")")
	}
	// account: and received: match the derived account projection.
	if accountConditions, accountArgs := search.AccountConditions(q, "m"); len(accountConditions) > 0 {
		conditions = append(conditions, accountConditions...)
		args = append(args, accountArgs...)
	}
	// Structured scopes narrow candidates before any limit applies.
	if scopeConditions, scopeArgs := search.AccountScopeConditions(q.AccountScopes, "m"); len(scopeConditions) > 0 {
		conditions = append(conditions, scopeConditions...)
		args = append(args, scopeArgs...)
	}

	// message_type: / message_type= filter. An "email" value also matches an
	// empty or NULL message_type. Rows imported before the column existed
	// carry a blank value on current schemas and NULL on pre-constraint
	// archives (see newLegacyNullableMessageTypeStore coverage); both count
	// as email everywhere else (IsEmailMessageType, the analytical email
	// filters), so a plain IN list would drop legacy mail from
	// message_type:email searches.
	if len(q.MessageTypes) > 0 {
		var parts, exact []string
		for _, typ := range q.MessageTypes {
			if IsEmailMessageType(typ) {
				continue
			}
			exact = append(exact, typ)
		}
		if len(exact) < len(q.MessageTypes) {
			parts = append(parts,
				"(m.message_type = ? OR m.message_type = '' OR m.message_type IS NULL)")
			args = append(args, MessageTypeEmail)
		}
		if len(exact) > 0 {
			placeholders := make([]string, len(exact))
			for i, typ := range exact {
				placeholders[i] = "?"
				args = append(args, typ)
			}
			parts = append(parts, "m.message_type IN ("+strings.Join(placeholders, ",")+")")
		}
		conditions = append(conditions, "("+strings.Join(parts, " OR ")+")")
	}

	// Account scoping (in: / API account/collection filter). The HTTP
	// search endpoints resolve an account or collection to its source IDs
	// and put them here; without this condition the scope is validated at
	// the front door and then silently dropped, returning every account's
	// messages. Uses the same IN-placeholder style as message_type so it
	// works on both SQLite and PostgreSQL after Rebind.
	if len(q.AccountIDs) > 0 {
		placeholders := make([]string, len(q.AccountIDs))
		for i, id := range q.AccountIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		conditions = append(conditions,
			"m.source_id IN ("+strings.Join(placeholders, ",")+")")
	}

	if scope := q.ConversationScope.Condition("m."); scope != "" {
		conditions = append(conditions, scope)
	}
	// conversation_id: filters one or more internal conversation scopes.
	// Repeated operators are alternatives within the same dimension.
	if q.ConversationIDs != nil {
		if len(q.ConversationIDs) == 0 {
			conditions = append(conditions, "1=0")
		} else {
			placeholders := make([]string, len(q.ConversationIDs))
			for i, id := range q.ConversationIDs {
				placeholders[i] = "?"
				args = append(args, id)
			}
			conditions = append(conditions,
				"m.conversation_id IN ("+strings.Join(placeholders, ",")+")")
		}
	}

	// has:attachment
	if q.HasAttachment != nil && *q.HasAttachment {
		conditions = append(conditions,
			s.dialect.BoolTrueExpr("m.has_attachments"))
	}

	// larger: / smaller:
	if q.LargerThan != nil {
		conditions = append(conditions, "m.size_estimate > ?")
		args = append(args, *q.LargerThan)
	}
	if q.SmallerThan != nil {
		conditions = append(conditions, "m.size_estimate < ?")
		args = append(args, *q.SmallerThan)
	}

	// after: / before:
	// PostgreSQL compares typed TIMESTAMPTZ values directly. SQLite archives can
	// contain both UTC and offset-bearing timestamp strings, so compare Julian
	// day values instead of their lexical encodings. Normalizing the bound to UTC
	// keeps the argument stable on both backends. [cr2-9]
	timestampExpr := "COALESCE(m.sent_at, m.received_at, m.internal_date)"
	boundExpr := "?"
	if !s.IsPostgreSQL() {
		timestampExpr = "julianday(" + timestampExpr + ")"
		boundExpr = "julianday(?)"
	}
	if q.AfterDate != nil {
		conditions = append(conditions, timestampExpr+" >= "+boundExpr)
		args = append(args, q.AfterDate.UTC())
	}
	if q.BeforeDate != nil {
		conditions = append(conditions, timestampExpr+" < "+boundExpr)
		args = append(args, q.BeforeDate.UTC())
	}

	// Operators come last so a condition before them identifies a search
	// already narrowed by another filter.
	var operators []searchOperator
	for _, address := range q.FromAddrs {
		condition, matching, senderArgs := search.SenderLookup(address, s.dialect.UnicodeLowerExpression, s.dialect.FoldExpression, "messages", "message_recipients", "participants", "m", SenderEligibility)
		if !rowIDs {
			operators = append(operators, searchOperator{condition: len(conditions), matching: matching, args: senderArgs})
		}
		conditions = append(conditions, condition)
		args = append(args, senderArgs...)
	}
	for _, group := range []struct {
		role  string
		addrs []string
	}{{"to", q.ToAddrs}, {"cc", q.CcAddrs}, {"bcc", q.BccAddrs}} {
		for _, addr := range group.addrs {
			match, storedMatch, exact, arg := s.recipientAddressMatch(group.role, addr)
			args = append(args, arg, arg)
			postgres := s.IsPostgreSQL()
			eligible := FullParticipantValueWhere("p2.id", "'email'", "p2.email_address")
			if postgres || !rowIDs {
				matching := recipientLookup(group.role, match, eligible, storedMatch, exact, postgres)
				if postgres {
					// Compute recipient IDs once. Without statistics, IN can
					// choose a nested loop that rescans them for each message.
					conditions = append(conditions, "m.id = ANY(ARRAY("+matching+"))")
					continue
				}
				operators = append(operators, searchOperator{condition: len(conditions), matching: matching, args: []any{arg, arg}})
			}
			conditions = append(conditions, fmt.Sprintf(`(EXISTS (
				SELECT 1 FROM message_recipients mr2 JOIN participants p2 ON p2.id = mr2.participant_id
				WHERE mr2.message_id = m.id AND mr2.recipient_type = '%s' AND %s AND %s
			) OR m.id IN (SELECT mr2.message_id FROM message_recipients mr2 WHERE %s))`, group.role, match, eligible, storedMatch))
		}
	}
	labelMatch := `ml2.label_id IN (SELECT l2.id FROM labels l2 WHERE ` + s.dialect.FoldExpression("l2.name") + ` LIKE ` + s.dialect.FoldExpression("?") + ` ESCAPE '\')`
	for _, lbl := range q.Labels {
		arg := "%" + escapeLike(lbl) + "%"
		if !rowIDs {
			operators = append(operators, searchOperator{condition: len(conditions), matching: `SELECT ml2.message_id FROM message_labels ml2
				WHERE ` + labelMatch, args: []any{arg}})
		}
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM message_labels ml2
			WHERE ml2.message_id = m.id
			AND `+labelMatch+`
		)`)
		args = append(args, arg)
	}
	for _, lbl := range q.ExactLabels {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM message_labels ml2
			JOIN labels l2 ON l2.id = ml2.label_id
			WHERE ml2.message_id = m.id
			AND LOWER(l2.name) = LOWER(?)
		)`)
		args = append(args, lbl)
	}

	// Excluded criteria (-word, -op:value). Placed after positive operators so
	// preferOperatorLookups still sees positive operators at index 0.
	ftsUsed := ftsEnabled
	if len(q.Exclude.TextTerms) > 0 {
		if ftsAvailable {
			if where, exclArgs := s.dialect.FTSExcludeClause(q.Exclude.TextTerms); where != "" {
				conditions = append(conditions, where)
				args = append(args, exclArgs...)
				ftsUsed = true
			}
		} else {
			for _, term := range q.Exclude.TextTerms {
				if !hasFTSToken(term) {
					continue
				}
				like := "%" + escapeLike(strings.ToLower(term)) + "%"
				conditions = append(conditions,
					`NOT (LOWER(COALESCE(m.subject, '')) LIKE ? ESCAPE '\' OR LOWER(COALESCE(m.snippet, '')) LIKE ? ESCAPE '\')`)
				args = append(args, like, like)
			}
		}
	}
	for _, term := range q.Exclude.SubjectTerms {
		if strings.TrimSpace(term) == "" {
			continue
		}
		conditions = append(conditions, fmt.Sprintf(`NOT (%s LIKE %s ESCAPE '\')`,
			s.dialect.FoldExpression("COALESCE(m.subject, '')"), s.dialect.FoldExpression("?")))
		args = append(args, "%"+escapeLike(term)+"%")
	}
	for _, listID := range q.Exclude.ListIDs {
		if strings.TrimSpace(listID) == "" {
			continue
		}
		conditions = append(conditions, fmt.Sprintf(`NOT (%s LIKE %s ESCAPE '\')`,
			s.dialect.UnicodeLowerExpression("COALESCE(m.list_id, '')"),
			s.dialect.UnicodeLowerExpression("?")))
		args = append(args, "%"+escapeLike(strings.ToLower(listID))+"%")
	}
	for _, filename := range q.Exclude.Filenames {
		conditions = append(conditions, fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM attachments fa WHERE fa.message_id = m.id AND %s LIKE %s ESCAPE '\')`,
			s.dialect.FoldExpression("COALESCE(fa.filename, '')"), s.dialect.FoldExpression("?")))
		args = append(args, "%"+escapeLike(filename)+"%")
	}
	if exclAccountConds, exclAccountArgs := search.ExcludedAccountConditions(q, "m"); len(exclAccountConds) > 0 {
		conditions = append(conditions, exclAccountConds...)
		args = append(args, exclAccountArgs...)
	}
	if len(q.Exclude.MessageTypes) > 0 {
		var parts, exact []string
		for _, typ := range q.Exclude.MessageTypes {
			if IsEmailMessageType(typ) {
				continue
			}
			exact = append(exact, typ)
		}
		if len(exact) < len(q.Exclude.MessageTypes) {
			parts = append(parts,
				"(m.message_type = ? OR m.message_type = '' OR m.message_type IS NULL)")
			args = append(args, MessageTypeEmail)
		}
		if len(exact) > 0 {
			placeholders := make([]string, len(exact))
			for i, typ := range exact {
				placeholders[i] = "?"
				args = append(args, typ)
			}
			parts = append(parts, "COALESCE(m.message_type, '') IN ("+strings.Join(placeholders, ",")+")")
		}
		conditions = append(conditions, "NOT ("+strings.Join(parts, " OR ")+")")
	}
	if len(q.Exclude.ConversationIDs) > 0 {
		placeholders := make([]string, len(q.Exclude.ConversationIDs))
		for i, id := range q.Exclude.ConversationIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		conditions = append(conditions,
			"(m.conversation_id IS NULL OR m.conversation_id NOT IN ("+strings.Join(placeholders, ",")+"))")
	}
	if q.Exclude.HasAttachment != nil && *q.Exclude.HasAttachment {
		conditions = append(conditions, "NOT COALESCE("+s.dialect.BoolTrueExpr("m.has_attachments")+", FALSE)")
	}
	if q.Exclude.LargerThan != nil {
		conditions = append(conditions, "(m.size_estimate IS NULL OR m.size_estimate <= ?)")
		args = append(args, *q.Exclude.LargerThan)
	}
	if q.Exclude.SmallerThan != nil {
		conditions = append(conditions, "(m.size_estimate IS NULL OR m.size_estimate >= ?)")
		args = append(args, *q.Exclude.SmallerThan)
	}
	if q.Exclude.AfterDate != nil {
		conditions = append(conditions, "("+timestampExpr+" IS NULL OR "+timestampExpr+" < "+boundExpr+")")
		args = append(args, q.Exclude.AfterDate.UTC())
	}
	if q.Exclude.BeforeDate != nil {
		conditions = append(conditions, "("+timestampExpr+" IS NULL OR "+timestampExpr+" >= "+boundExpr+")")
		args = append(args, q.Exclude.BeforeDate.UTC())
	}
	for _, address := range q.Exclude.FromAddrs {
		condition, _, senderArgs := search.SenderLookup(address, s.dialect.UnicodeLowerExpression, s.dialect.FoldExpression, "messages", "message_recipients", "participants", "m", SenderEligibility)
		conditions = append(conditions, "NOT ("+condition+")")
		args = append(args, senderArgs...)
	}
	for _, group := range []struct {
		role  string
		addrs []string
	}{{"to", q.Exclude.ToAddrs}, {"cc", q.Exclude.CcAddrs}, {"bcc", q.Exclude.BccAddrs}} {
		for _, addr := range group.addrs {
			match, storedMatch, _, arg := s.recipientAddressMatch(group.role, addr)
			storedRows := "SELECT mr2.message_id FROM message_recipients mr2 WHERE " + storedMatch
			conditions = append(conditions, "("+fmt.Sprintf(`NOT EXISTS (
			SELECT 1 FROM message_recipients mr2
			JOIN participants p2 ON p2.id = mr2.participant_id
			WHERE mr2.message_id = m.id
			AND mr2.recipient_type = '%s'
			AND %s
			AND %s
		)`, group.role, match, FullParticipantValueWhere("p2.id", "'email'", "p2.email_address"))+" AND m.id NOT IN ("+storedRows+"))")
			args = append(args, arg, arg)
		}
	}
	for _, lbl := range q.Exclude.Labels {
		arg := "%" + escapeLike(lbl) + "%"
		conditions = append(conditions, `NOT EXISTS (
			SELECT 1 FROM message_labels ml2
			WHERE ml2.message_id = m.id
			AND `+labelMatch+`
		)`)
		args = append(args, arg)
	}

	orderBy := messageSearchDateOrder
	var orderArgs []any
	var rank string
	if ftsEnabled {
		rank = ftsOrder
		orderBy = ftsOrder + ", " + orderBy
		for range ftsOrderArgCount {
			orderArgs = append(orderArgs, ftsExpr)
		}
	}
	return messageSearchSQL{
		operators: operators, conditions: conditions, join: ftsJoin, where: strings.Join(conditions, " AND "), orderBy: orderBy,
		args: args, orderArgs: orderArgs, rank: rank, fts: ftsUsed,
	}
}

// newestMessageSearchPlan orders common searches by date, using the date index
// for unrestricted FTS searches and leaving filtered searches to the planner.
func (s *Store) newestMessageSearchPlan(ctx context.Context, q *search.Query, ftsAvailable, candidates bool) messageSearchSQL {
	plan := s.buildMessageSearchSQLMode(ctx, q, ftsAvailable, true)
	plan.rank = ""
	plan.orderArgs = nil
	plan.orderBy = messageSearchDateOrder
	// The three conditions are visibility, the FTS predicate, and lexical
	// policy. OR branches can hide other filters inside their one condition.
	unrestricted := plan.fts && len(q.TextTerms) > 0 && !q.HasOR() && len(plan.conditions) == 3 &&
		!sourcescope.Restricted(ctx) && !sourcescope.IncomingRestricted(ctx) && q.DeletionScope != search.DeletionScopeDeleted
	if candidates {
		plan.orderBy = "m.sent_at DESC NULLS LAST, m.source_id ASC, COALESCE(NULLIF(m.source_message_id, ''), CAST(m.id AS TEXT)) ASC"
		if !s.IsPostgreSQL() && unrestricted {
			plan.indexHint = " INDEXED BY idx_messages_sent_at"
		}
	} else if !s.IsPostgreSQL() && unrestricted && (q.DeletionScope == search.DeletionScopeActive || q.DeletionScope == "") {
		plan.indexHint = " INDEXED BY idx_messages_live_sent_at"
	}
	return plan
}

func (s *Store) cappedMessageSearchCount(ctx context.Context, plan messageSearchSQL, limit int) (int64, error) {
	var total int64
	args := append(append([]any{}, plan.args...), limit+1)
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT m.id FROM messages m "+plan.join+" WHERE "+plan.where+" LIMIT ?) matches", args...).Scan(&total)
	return total, err
}

// Broad operators pay a capped probe so operators matching up to an eighth
// of the archive run in time that follows their matches.
const searchOperatorShare = 8

func (s *Store) preferOperatorLookups(ctx context.Context, plan *messageSearchSQL) {
	if s.IsPostgreSQL() || len(plan.operators) == 0 || plan.operators[0].condition != 0 || sourcescope.IDs(ctx) != nil {
		return
	}
	var maxID int64
	if err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM messages").Scan(&maxID); err != nil {
		return
	}
	limit := maxID / searchOperatorShare
	best := -1
	for i, operator := range plan.operators {
		var count int64
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT DISTINCT message_id FROM ("+operator.matching+") LIMIT ?) AS matches",
			append(append([]any(nil), operator.args...), limit+1)...).Scan(&count); err != nil {
			return
		}
		if count <= limit {
			limit = count
			best = i
		}
	}
	if best >= 0 {
		operator := plan.operators[best]
		plan.conditions[operator.condition] = "m.id IN (" + operator.matching + ")"
	}
}

func messageSearchPageSQL(plan messageSearchSQL, offset, limit int) (string, []any) {
	rankColumn := ""
	innerOrder := plan.orderBy
	outerOrder := messageSearchDateOrder
	if plan.rank != "" {
		rankColumn = ", " + plan.rank + " AS search_rank"
		innerOrder = "search_rank, " + messageSearchDateOrder
		outerOrder = "page.search_rank, " + outerOrder
	}
	searchSQL := fmt.Sprintf(`
		SELECT
			m.id,
			m.source_id,
			COALESCE(m.source_message_id, '') as source_message_id,
			COALESCE(m.conversation_id, 0) as conversation_id,
			COALESCE(c.source_conversation_id, '') as source_conversation_id,
			COALESCE(m.subject, '') as subject,
			COALESCE(m.message_type, '') as message_type,
			%s,
			COALESCE(m.sent_at, m.received_at, m.internal_date) as sent_at,
			COALESCE(m.snippet, '') as snippet,
			m.has_attachments,
			m.hidden_text_present,
			m.size_estimate
		FROM (
			SELECT m.id%s FROM messages m%s
			%s
			WHERE %s
			ORDER BY %s
			LIMIT ? OFFSET ?
		) page
		JOIN messages m ON m.id = page.id
		LEFT JOIN message_recipients mr ON mr.id = (
			SELECT mr2.id FROM message_recipients mr2
			WHERE mr2.message_id = m.id AND mr2.recipient_type = 'from'
			ORDER BY mr2.id LIMIT 1
		)
		LEFT JOIN participants p ON p.id = COALESCE(m.sender_id, mr.participant_id)
		LEFT JOIN conversations c ON c.id = m.conversation_id
		ORDER BY %s
	`, participantSummarySenderSQL, rankColumn, plan.indexHint, plan.join, plan.where, innerOrder, outerOrder)

	// Bind rank in the SELECT list before WHERE; ORDER BY reuses its alias.
	args := make([]any, 0, len(plan.args)+len(plan.orderArgs)+2)
	args = append(args, plan.orderArgs...)
	args = append(args, plan.args...)
	args = append(args, limit, offset)
	return searchSQL, args
}

// searchMessagesQueryImpl runs the actual query. The ftsAvailable flag lets
// the existing runtime FTS-error fallback retry through subject and snippet.
func (s *Store) searchMessagesQueryImpl(
	ctx context.Context, q *search.Query, offset, limit int, ftsAvailable bool,
) ([]APIMessage, int64, error) {
	return s.searchMessagesQueryWithThreshold(ctx, q, offset, limit, ftsAvailable, MaxExploreCandidateMessageIDs)
}

func (s *Store) searchMessagesQueryWithThreshold(ctx context.Context, q *search.Query, offset, limit int, ftsAvailable bool, threshold int) ([]APIMessage, int64, error) {
	plan := s.buildMessageSearchSQL(ctx, q, ftsAvailable)
	// Count query.
	countSQL := fmt.Sprintf(`
		SELECT COUNT(*)
		FROM messages m
		%s
		WHERE %s
	`, plan.join, plan.where)

	var (
		total              int64
		countErr, queryErr error
		messages           []APIMessage
		ids                []int64
	)
	scanErr := RunIndependentReads(ctx, s.db.DB,
		func(ctx context.Context) error {
			countErr = s.db.QueryRowContext(ctx, countSQL, plan.args...).Scan(&total)
			return nil
		},
		func(ctx context.Context) error {
			pagePlan := plan
			if plan.fts {
				rankedCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				var cappedTotal int64
				var probeErr, rankedQueryErr error
				var rankedMessages []APIMessage
				var rankedIDs []int64
				rankedScanErr := RunIndependentReads(ctx, s.db.DB,
					func(ctx context.Context) error {
						cappedTotal, probeErr = s.cappedMessageSearchCount(ctx, plan, threshold)
						if probeErr != nil || cappedTotal > int64(threshold) {
							cancel()
						}
						return nil
					},
					func(context.Context) error {
						searchSQL, resultArgs := messageSearchPageSQL(plan, offset, limit)
						rows, err := s.db.QueryContext(rankedCtx, searchSQL, resultArgs...)
						if err != nil {
							rankedQueryErr = err
							return nil
						}
						defer func() { _ = rows.Close() }()
						rankedMessages, rankedIDs, err = scanMessageRows(rows)
						return err
					},
				)
				if probeErr != nil {
					queryErr = probeErr
					return nil
				}
				if cappedTotal > int64(threshold) {
					pagePlan = s.newestMessageSearchPlan(ctx, q, ftsAvailable, false)
				} else {
					messages, ids, queryErr = rankedMessages, rankedIDs, rankedQueryErr
					return rankedScanErr
				}
			}
			searchSQL, resultArgs := messageSearchPageSQL(pagePlan, offset, limit)
			rows, err := s.db.QueryContext(ctx, searchSQL, resultArgs...)
			if err != nil {
				queryErr = err
				return nil
			}
			defer func() { _ = rows.Close() }()
			messages, ids, err = scanMessageRows(rows)
			return err
		},
	)
	// FTS5 not available -- fall back if we used it. Skip the fallback when
	// the context was cancelled: the error is the abort we asked for, not an
	// FTS capability problem, and re-running would ignore it.
	if (countErr != nil || queryErr != nil) && plan.fts && ctx.Err() == nil {
		return s.searchMessagesQueryNoFTS(ctx, q, offset, limit)
	}
	if countErr != nil {
		return nil, 0, fmt.Errorf("count search results: %w", countErr)
	}
	if queryErr != nil {
		return nil, 0, queryErr
	}
	if scanErr != nil {
		return nil, 0, scanErr
	}

	if len(ids) > 0 {
		if err := s.batchPopulateContext(ctx, messages, ids); err != nil {
			return nil, 0, err
		}
	}

	return messages, total, nil
}

// searchMessagesQueryNoFTS retries the query with the LIKE-based text
// branch. Used when the FTS path errored at runtime even though the
// startup probe said FTS5 was available; passing ftsAvailable=false
// forces the subject+snippet LIKE branch in searchMessagesQueryImpl.
func (s *Store) searchMessagesQueryNoFTS(
	ctx context.Context, q *search.Query, offset, limit int,
) ([]APIMessage, int64, error) {
	return s.searchMessagesQueryImpl(ctx, q, offset, limit, false)
}

// recipientLookup combines message IDs from both address sources.
// PostgreSQL collects them in an array. SQLite probes for selectivity.
func recipientLookup(role, match, eligible, storedMatch string, exact, postgres bool) string {
	const rows = "SELECT mr2.message_id FROM message_recipients mr2"
	main, stored := rows, rows
	if !postgres {
		main += " INDEXED BY idx_message_recipients_participant"
		if !exact {
			// SQLite otherwise scans all recipients for a fragment.
			stored = main
		}
	}
	return fmt.Sprintf(`%s WHERE mr2.recipient_type = '%s' AND mr2.participant_id IN
		(SELECT p2.id FROM participants p2 WHERE %s AND %s)
		UNION ALL %s WHERE %s`, main, role, match, eligible, stored, storedMatch)
}

// recipientAddressMatch returns participant and stored-address predicates,
// whether the lookup is exact, and the argument shared by both predicates.
func (s *Store) recipientAddressMatch(role, addr string) (string, string, bool, any) {
	rows := `mr2.recipient_type = '` + role + `' AND `
	addr = strings.ToLower(addr)
	lower := s.dialect.UnicodeLowerExpression
	if condition, pattern, ok := search.DottedAddressMatch("p2.email_address", addr, lower); ok {
		stored, _, _ := search.DottedAddressMatch("TRIM(mr2.email_address)", addr, lower)
		return condition, rows + stored + " AND " + search.MissingEmailSet("participants", "mr2.participant_id"), false, pattern
	}
	if address, err := search.ParseAccountAddress(addr); err == nil {
		return "LOWER(p2.email_address) = ?", rows + `mr2.email_address IS NOT NULL AND TRIM(mr2.email_address) <> ''
 AND LOWER(TRIM(mr2.email_address)) = ? AND ` + search.MissingEmail("participants", "mr2.participant_id"), true, address
	}
	return `LOWER(p2.email_address) LIKE ? ESCAPE '\'`, rows + `LOWER(TRIM(mr2.email_address)) LIKE ? ESCAPE '\' AND ` + search.MissingEmailSet("participants", "mr2.participant_id"), false, "%" + escapeLike(addr) + "%"
}

// escapeLike escapes SQL LIKE special characters (%, _) so they are
// matched literally. The escaped string should be used with ESCAPE '\'.
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// searchMessagesLike is a fallback search using LIKE with batch-loaded
// recipients and labels. Wraps both sides in LOWER for PG portability —
// SQLite's ASCII LIKE is case-insensitive by default but PG's is strict.
func (s *Store) searchMessagesLike(query string, offset, limit int) ([]APIMessage, int64, error) {
	likePattern := "%" + escapeLike(strings.ToLower(query)) + "%"

	countQuery := fmt.Sprintf(`
		SELECT COUNT(*) FROM messages
		WHERE %s
		AND (LOWER(subject) LIKE ? ESCAPE '\' OR LOWER(snippet) LIKE ? ESCAPE '\')
	`, LiveMessagesWhere("", true)+" AND "+FullMessageWhere("messages"))
	var total int64
	if err := s.db.QueryRow(countQuery, likePattern, likePattern).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count search results: %w", err)
	}

	searchQuery := fmt.Sprintf(`
		SELECT
			m.id,
			m.source_id,
			COALESCE(m.source_message_id, '') as source_message_id,
			COALESCE(m.conversation_id, 0) as conversation_id,
			COALESCE(c.source_conversation_id, '') as source_conversation_id,
			COALESCE(m.subject, '') as subject,
			COALESCE(m.message_type, '') as message_type,
			%s,
			COALESCE(m.sent_at, m.received_at, m.internal_date) as sent_at,
			COALESCE(m.snippet, '') as snippet,
			m.has_attachments,
			m.hidden_text_present,
			m.size_estimate
		FROM messages m
		LEFT JOIN message_recipients mr ON mr.id = (
			SELECT mr2.id FROM message_recipients mr2
			WHERE mr2.message_id = m.id AND mr2.recipient_type = 'from'
			ORDER BY mr2.id LIMIT 1
		)
		LEFT JOIN participants p ON p.id = COALESCE(m.sender_id, mr.participant_id)
		LEFT JOIN conversations c ON c.id = m.conversation_id
		WHERE %s
		AND (LOWER(m.subject) LIKE ? ESCAPE '\' OR LOWER(m.snippet) LIKE ? ESCAPE '\')
		ORDER BY COALESCE(m.sent_at, m.received_at, m.internal_date) DESC, m.id DESC
		LIMIT ? OFFSET ?
	`, participantSummarySenderSQL, LiveMessagesWhere("m", true)+" AND "+FullMessageWhere("m"))

	rows, err := s.db.Query(searchQuery, likePattern, likePattern, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	messages, ids, err := scanMessageRows(rows)
	if err != nil {
		return nil, 0, err
	}

	if len(ids) == 0 {
		return messages, total, nil
	}

	// Batch-load recipients and labels
	if err := s.batchPopulate(messages, ids); err != nil {
		return nil, 0, err
	}

	return messages, total, nil
}

// nullableTimestamp is a sql.Scanner that accepts time.Time (pgx/v5
// stdlib for TIMESTAMP/TIMESTAMPTZ), string, []byte (SQLite for
// computed COALESCE expressions whose declared datetime affinity is
// lost), and nil. The sql.NullTime path that previously covered both
// drivers is not sufficient for SQLite: when SELECT COALESCE(...) is
// used over datetime columns, go-sqlite3 may surface the value as
// TEXT because the COALESCE result has no column type info, and
// NullTime's Scan rejects strings.
type nullableTimestamp struct {
	Time  time.Time
	Valid bool
}

// Scan implements sql.Scanner. Strings and []byte are parsed via
// parseSQLiteTime which already enumerates every layout SQLite emits;
// unparseable values are treated as "not valid" rather than a hard
// error so a single malformed row does not abort an entire listing.
func (n *nullableTimestamp) Scan(src any) error {
	if src == nil {
		n.Time, n.Valid = time.Time{}, false
		return nil
	}
	switch v := src.(type) {
	case time.Time:
		n.Time, n.Valid = v.UTC(), !v.IsZero()
		return nil
	case string:
		t := parseSQLiteTime(v)
		n.Time, n.Valid = t, !t.IsZero()
		return nil
	case []byte:
		t := parseSQLiteTime(string(v))
		n.Time, n.Valid = t, !t.IsZero()
		return nil
	default:
		return fmt.Errorf("nullableTimestamp: unsupported scan type %T", src)
	}
}

// requiredTimestamp rejects missing or malformed values. Feed watermarks are
// cursor state, so silently treating corruption as a zero timestamp would make
// consumers replay or skip data.
type requiredTimestamp struct {
	Time time.Time
}

func (r *requiredTimestamp) Scan(src any) error {
	var timestamp nullableTimestamp
	if err := timestamp.Scan(src); err != nil {
		return fmt.Errorf("content_changed_at: %w", err)
	}
	if !timestamp.Valid {
		return errors.New("content_changed_at is NULL or is not a valid timestamp")
	}
	r.Time = timestamp.Time
	return nil
}

// scanMessageRows scans the standard message row set
// (id, source_id, source_message_id, conversation_id, source_conversation_id, subject,
// message_type, from_display, from_email, from_name, from_phone, sent_at,
// snippet, has_attachments, hidden_text_present, size_estimate). All SELECT statements that feed
// this scanner must produce the same column order.
// Timestamps go through nullableTimestamp because the sent_at column
// is a COALESCE(m.sent_at, m.received_at, m.internal_date) computed
// expression with no declared datetime type, which on SQLite can come
// back as TEXT and trip sql.NullTime.Scan. pgx/v5 still delivers
// time.Time, which nullableTimestamp also handles.
func scanMessageRows(rows *loggedRows) ([]APIMessage, []int64, error) {
	var messages []APIMessage
	var ids []int64
	for rows.Next() {
		var m APIMessage
		var sentAt nullableTimestamp
		err := rows.Scan(
			&m.ID,
			&m.SourceID,
			&m.SourceMessageID,
			&m.ConversationID,
			&m.SourceConversationID,
			&m.Subject,
			&m.MessageType,
			&m.From,
			&m.FromEmail,
			&m.FromName,
			&m.FromPhone,
			&sentAt,
			&m.Snippet,
			&m.HasAttachments,
			&m.HiddenTextPresent,
			&m.SizeEstimate,
		)
		if err != nil {
			return nil, nil, err
		}
		if sentAt.Valid {
			m.SentAt = sentAt.Time
		}
		messages = append(messages, m)
		ids = append(ids, m.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate messages: %w", err)
	}
	return messages, ids, nil
}

// parseSQLiteTime shares the parser used by SQLite's exact instant key.
func parseSQLiteTime(s string) time.Time { return sqliteutil.ParseTime(s) }

// batchPopulate batch-loads recipients and labels for a slice of messages.
func (s *Store) batchPopulate(messages []APIMessage, ids []int64) error {
	return s.batchPopulateContext(context.Background(), messages, ids)
}

// batchPopulateContext is the context-aware form of batchPopulate. Request
// paths pass the request context so recipient/label hydration is cancelled
// (and the request_id carried on the context reaches the SQL logger) alongside
// the count/result queries, instead of running to completion on a background
// context after the request budget is exceeded.
func (s *Store) batchPopulateContext(ctx context.Context, messages []APIMessage, ids []int64) error {
	var recipientMap, ccMap, bccMap map[int64][]ParticipantDisplay
	var labelMap map[int64][]string
	recipients := func(dest *map[int64][]ParticipantDisplay, recipientType string) func(context.Context) error {
		return func(ctx context.Context) error {
			var err error
			*dest, err = s.batchGetRecipients(ctx, ids, recipientType)
			return err
		}
	}
	if err := RunIndependentReads(ctx, s.db.DB,
		recipients(&recipientMap, "to"),
		recipients(&ccMap, "cc"),
		recipients(&bccMap, "bcc"),
		func(ctx context.Context) error {
			var err error
			labelMap, err = s.batchGetLabels(ctx, ids)
			return err
		},
	); err != nil {
		return err
	}
	for i := range messages {
		messages[i].ToParticipants = recipientMap[messages[i].ID]
		messages[i].To = recipientDisplays(messages[i].ToParticipants)
		messages[i].Cc = recipientDisplays(ccMap[messages[i].ID])
		messages[i].Bcc = recipientDisplays(bccMap[messages[i].ID])
		messages[i].Labels = labelMap[messages[i].ID]
	}
	return nil
}

// batchQueryIDChunk caps how many message ids batchGetRecipients and
// batchGetLabels bind into a single IN-list statement. SQLite refuses a
// statement carrying more than 32766 bound parameters by default, and one id
// is one parameter here; eval's FTS mode over-fetches a ranked page well past
// that at a large -n (the same over-fetch plan documented on rankedKeys).
// Mirrors messageSummaryIDChunk in internal/query — same limit, same cause,
// a different package's copy of the batch-hydration pattern.
const batchQueryIDChunk = 500

// batchGetRecipients loads recipients for multiple messages, chunked to stay
// under the SQLite bound-parameter ceiling.
func (s *Store) batchGetRecipients(ctx context.Context, messageIDs []int64, recipientType string) (map[int64][]ParticipantDisplay, error) {
	if len(messageIDs) == 0 {
		return map[int64][]ParticipantDisplay{}, nil
	}
	result := make(map[int64][]ParticipantDisplay, len(messageIDs))
	for start := 0; start < len(messageIDs); start += batchQueryIDChunk {
		end := min(start+batchQueryIDChunk, len(messageIDs))
		if err := s.fetchRecipientsInto(ctx, messageIDs[start:end], recipientType, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// fetchRecipientsInto runs one chunk's IN-list query and merges its rows
// into result, keyed by message id. Every id belongs to exactly one chunk,
// so no key is ever written by more than one call.
func (s *Store) fetchRecipientsInto(
	ctx context.Context, messageIDs []int64, recipientType string, result map[int64][]ParticipantDisplay,
) error {
	placeholders := make([]string, len(messageIDs))
	args := make([]any, 0, len(messageIDs)+1)
	for i, id := range messageIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	args = append(args, recipientType)

	query := fmt.Sprintf(`
		SELECT mr.message_id, p.id, %s, COALESCE(p.domain, ''),
		       EXISTS (SELECT 1 FROM participant_links l WHERE l.participant_a = p.id OR l.participant_b = p.id)
		FROM message_recipients mr
		JOIN participants p ON p.id = mr.participant_id
		WHERE mr.message_id IN (%s) AND mr.recipient_type = ?
	`, participantDisplaySQL, strings.Join(placeholders, ","))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("batch get recipients: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var msgID int64
		var recipient ParticipantDisplay
		var domain string
		var hasIdentityLink bool
		if err := rows.Scan(&msgID, &recipient.ParticipantID, &recipient.Display, &domain, &hasIdentityLink); err != nil {
			return fmt.Errorf("scan recipient: %w", err)
		}
		if !hasIdentityLink && calevent.IsRoomAttendee("@"+domain, false) {
			recipient.ParticipantID = 0
		}
		if recipient.Display != "" {
			result[msgID] = append(result[msgID], recipient)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate recipients: %w", err)
	}
	return nil
}

// batchGetLabels loads labels for multiple messages, chunked to stay under
// the SQLite bound-parameter ceiling.
func (s *Store) batchGetLabels(ctx context.Context, messageIDs []int64) (map[int64][]string, error) {
	if len(messageIDs) == 0 {
		return map[int64][]string{}, nil
	}
	result := make(map[int64][]string, len(messageIDs))
	for start := 0; start < len(messageIDs); start += batchQueryIDChunk {
		end := min(start+batchQueryIDChunk, len(messageIDs))
		if err := s.fetchLabelsInto(ctx, messageIDs[start:end], result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// fetchLabelsInto runs one chunk's IN-list query and merges its rows into
// result, keyed by message id.
func (s *Store) fetchLabelsInto(ctx context.Context, messageIDs []int64, result map[int64][]string) error {
	placeholders := make([]string, len(messageIDs))
	args := make([]any, 0, len(messageIDs))
	for i, id := range messageIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}

	query := fmt.Sprintf(`
		SELECT ml.message_id, l.name
		FROM message_labels ml
		JOIN labels l ON l.id = ml.label_id
		WHERE ml.message_id IN (%s)
	`, strings.Join(placeholders, ","))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("batch get labels: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var msgID int64
		var name string
		if err := rows.Scan(&msgID, &name); err != nil {
			return fmt.Errorf("scan label: %w", err)
		}
		result[msgID] = append(result[msgID], name)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate labels: %w", err)
	}
	return nil
}

// Single-message helpers (still used by GetMessage for single PK lookups)

func (s *Store) getRecipients(ctx context.Context, messageID int64, recipientType string) ([]string, error) {
	query := fmt.Sprintf(`
		SELECT %s
		FROM message_recipients mr
		JOIN participants p ON p.id = mr.participant_id
		WHERE mr.message_id = ? AND mr.recipient_type = ?
	`, participantDisplaySQL)
	rows, err := s.db.QueryContext(ctx, query, messageID, recipientType)
	if err != nil {
		return nil, fmt.Errorf("get recipients: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var recipients []string
	for rows.Next() {
		var display string
		if err := rows.Scan(&display); err != nil {
			return nil, fmt.Errorf("scan recipient: %w", err)
		}
		if display != "" {
			recipients = append(recipients, display)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate recipients: %w", err)
	}
	return recipients, nil
}

// GetMessageRecipientsContext returns structured recipient relationships for a
// message. Importers use this when provider identity lookup is temporarily
// degraded and replacing an already verified relationship would lose data.
func (s *Store) GetMessageRecipientsContext(
	ctx context.Context, messageID int64, recipientType string,
) ([]MessageRecipient, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			mr.participant_id,
			COALESCE(NULLIF(mr.email_address, ''), NULLIF(p.email_address, ''), ''),
			COALESCE(mr.email_address, ''),
			COALESCE(NULLIF(TRIM(mr.display_name), ''), NULLIF(TRIM(p.display_name), ''), '')
		FROM message_recipients mr
		JOIN participants p ON p.id = mr.participant_id
		WHERE mr.message_id = ? AND mr.recipient_type = ?
		ORDER BY mr.id
	`, messageID, recipientType)
	if err != nil {
		return nil, fmt.Errorf("get structured recipients: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var recipients []MessageRecipient
	for rows.Next() {
		var recipient MessageRecipient
		if err := rows.Scan(
			&recipient.ParticipantID, &recipient.EmailAddress, &recipient.EnvelopeAddress, &recipient.DisplayName,
		); err != nil {
			return nil, fmt.Errorf("scan structured recipient: %w", err)
		}
		if strings.TrimSpace(recipient.EmailAddress) != "" {
			recipients = append(recipients, recipient)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate structured recipients: %w", err)
	}
	return recipients, nil
}

// ChangedMessage is one row of the content-change feed. Every field is a column
// of `messages`, but the feed's fields and the watermark's columns are not the
// same set: sender_id and metadata move the watermark without appearing in the
// public feed, and id and content_changed_at appear without moving it — the first is
// immutable identity and the second is the watermark itself. source_id moves
// the watermark when archive ownership changes during consolidation. See
// MessagesContentColumns. Labels and recipients live in child tables the
// watermark does not cover and are deliberately absent: a consumer handed them
// here would cache them stale forever.
// SenderID (with From-recipient fallback) and IsFromMe are internal filter
// inputs, not public feed fields.
// Direction is not tracked and may change without moving the watermark.
type ChangedMessage struct {
	SenderID int64
	// SentByOwner is false for an email that only has the owner's address as its
	// sender, if the source marks sent mail and did not mark this message.
	SentByOwner         bool
	ID                  int64
	SourceID            int64
	SourceMessageID     string
	ConversationID      int64
	MessageType         string
	ListID              *string
	Subject             string
	Snippet             string
	SentAt              *time.Time
	ReceivedAt          *time.Time
	InternalDate        *time.Time
	SizeEstimate        int64
	HasAttachments      bool
	AttachmentCount     int
	DeletedAt           *time.Time
	DeletedFromSourceAt *time.Time
	ContentChangedAt    time.Time
}

// ChangedMessagePage is what the feed returns. ServerTime is the DATABASE's
// clock at query time, for the caller's overlap arithmetic — read from the
// database, not from the Go process: on PostgreSQL the watermarks come from the
// database server, and comparing them against a possibly-skewed application
// clock makes the overlap advice meaningless. It is populated on an empty page
// too, which is why the feed cannot simply return a slice: a caught-up consumer
// gets no rows, and there would be nothing left to derive it from.
//
// CompleteThrough is the instant the page is complete through: every change
// committed strictly before it, at or after the requested cursor, is REACHABLE
// — in this page, or in one of the pages that follow it from this page's
// cursor. It is a bound on the feed, not a cursor, and the difference matters
// whenever the page filled: a consumer that resumes from CompleteThrough
// instead of from the last row's (ContentChangedAt, ID) skips everything
// between the two. It is the page's upper bound
// (Dialect.WatermarkBounds.CommitBound), never after ServerTime, and the gap
// between the two is how stale the bound is — the oldest in-flight write
// transaction's own age on PostgreSQL, and on SQLite the age of the last proof
// that the database was quiescent, which is an upper bound on that age rather
// than a measurement of it (see WatermarkBounds). An empty page carries the
// bound too, and that is the point: without it a feed held back by a long
// transaction is indistinguishable from a caught-up one.
//
// A zero CompleteThrough means no bound has been established at all — the store
// has never yet proved that anything has committed (see
// SQLiteDialect.ReadWatermarkBounds). Such a page is empty by construction. It
// is a state, not an instant: do not subtract it from ServerTime.
type ChangedMessagePage struct {
	Messages        []ChangedMessage
	ServerTime      time.Time
	CompleteThrough time.Time
}

// ChangedMessagesCursor is a position in the content-change feed: the point the
// next page starts from.
//
// It has two shapes, and the difference is not cosmetic. ChangedMessagesAfter
// resumes a walk that stopped part-way through an instant, so it names a row
// and must EXCLUDE it. ChangedMessagesFrom names an instant and must INCLUDE
// every row stamped there, whatever its id.
//
// The second one is a shape rather than a magic id value because no id value
// can express it. The keyset tiebreak is `id > n`, and there is no int64 that
// sorts below every legal id: `id` is SQLite's INTEGER PRIMARY KEY — the rowid
// — and BIGINT on PostgreSQL, and the schema constrains it no further, so 0,
// negatives, and math.MinInt64 itself are all legal (the backfill tests seed
// both ends of the range deliberately). Any sentinel value would silently drop
// the row that happened to carry it, which is the failure this feed exists to
// rule out.
//
// The zero value is the start of the archive: the start of the zero instant,
// which sorts at or below every stored watermark.
type ChangedMessagesCursor struct {
	at time.Time
	// afterID is meaningful only when afterRow is set; the constructors are
	// the only way to set either, so no caller can build the half-state where
	// an id is carried but not honoured.
	afterID  int64
	afterRow bool
}

// ChangedMessagesFrom returns the position at the START of at: every row
// stamped at that instant is still ahead of it.
func ChangedMessagesFrom(at time.Time) ChangedMessagesCursor {
	return ChangedMessagesCursor{at: at}
}

// ChangedMessagesAfter returns the position just after the row (at, id), which
// is what a consumer resumes from when a page ended mid-instant.
func ChangedMessagesAfter(at time.Time, id int64) ChangedMessagesCursor {
	return ChangedMessagesCursor{at: at, afterID: id, afterRow: true}
}

// At is the instant half of the position.
func (c ChangedMessagesCursor) At() time.Time { return c.at }

// AfterID reports the id half of the position, and whether there is one: a
// position at the start of an instant has none, and that is the difference
// between including the rows stamped there and excluding some of them.
func (c ChangedMessagesCursor) AfterID() (int64, bool) { return c.afterID, c.afterRow }

// The feed page query omits the id tiebreak for a cursor at the start of an
// instant, so every id at that instant remains reachable.
//
// The lower bound is spelled `>= ? AND (> ? OR id > ?)` rather than the more
// obvious `> ? OR (= ? AND id > ?)`. The two select identical rows. Measured on
// SQLite 3.53.2, the OR form planned as a full index walk ("SCAN messages USING
// INDEX") while the >= form seeked ("SEARCH messages USING INDEX
// idx_messages_content_changed_at (content_changed_at>?)"); on SQLite 3.45.1
// both forms seeked. Plans vary by version and by table statistics — the
// small-table plan is the same either way, which is how the wrong predicate
// nearly shipped — so this is the form that has never been observed to scan,
// not a claim about every SQLite.
//
// The upper bound is not an optimisation, it is the correctness half: the page
// stops strictly below the oldest write that could still commit
// (WatermarkBounds.CommitBound), so the cursor cannot come to rest above a
// change that is stamped but not yet published by any write the bound can see
// (which writes those are: docs/api-server.md). Bounding at the database clock
// instead — which is what this query used to do — leaves the loss window open,
// because the clock says which instants have been REACHED and nothing about
// which are still open for COMMITS. See ListChangedMessages.
//
// One ordered messages scan; a scalar lookup resolves a missing sender from
// the first From recipient, as in the message list. No body hydration.
//
// No visibility filter (no LiveMessagesWhere): dedup-hidden and source-deleted
// rows are returned with their timestamps set, because a consumer mirroring the
// archive must learn about removals — and a row filtered out after the cursor
// passed it is indistinguishable from the end of a page.
func changedMessagesSelect(dialect Dialect) string {
	return `
	SELECT id, source_id, COALESCE(source_message_id,''), COALESCE(conversation_id,0),
	       COALESCE(message_type,''), list_id, COALESCE(subject,''), COALESCE(snippet,''),
	       sent_at, received_at, internal_date, COALESCE(size_estimate,0),
	       COALESCE(has_attachments,FALSE), COALESCE(attachment_count,0),
	       deleted_at, deleted_from_source_at, content_changed_at,
	       COALESCE(sender_id, (SELECT mr.participant_id FROM message_recipients mr
	           WHERE mr.message_id = messages.id AND mr.recipient_type = 'from'
	           ORDER BY mr.id LIMIT 1), 0),
	       COALESCE(is_from_me,FALSE) AND (COALESCE(NULLIF(message_type,''),'email') <> 'email' OR EXISTS (
	           SELECT 1 FROM sources src WHERE src.id = messages.source_id AND (NOT ` + sourceHasSentFolderSQL("src") + `
	             OR ` + rawEmailImportSQL("messages") + ` OR ` + sentConfirmedSQL(dialect, "", "messages", "src") + ` OR ` + outboundEvidenceExistsSQL("messages") + `)))
	FROM messages
	WHERE content_changed_at >= ?`
}

const changedMessagesBounds = `
	  AND content_changed_at < ?
	ORDER BY content_changed_at, id
	LIMIT ?`

// ListChangedMessages returns messages whose content changed at or after the
// given cursor, in (content_changed_at, id) order, along with the database's
// current clock reading.
//
// The cursor carries an id as well as an instant, not a timestamp alone:
// stamps have millisecond resolution on SQLite and rapid writes share one, so a
// plain `>` drops rows written in the same instant as the cursor and a plain
// `>=` returns that instant on every call. Comparing the pair walks the index
// once. A cursor at the START of an instant (ChangedMessagesFrom) carries no id
// and is compared on the instant alone, which is how every row stamped there —
// including the ones at id 0 and below, which are legal — stays reachable.
//
// The cursor is bound through Dialect.TimestampParam for both timestamp
// placeholders. Binding a time.Time straight through is silently wrong on
// SQLite: the driver serialises it as "2024-03-04 05:06:07+00:00" while the
// column holds "2024-03-04 05:06:07.000", which sorts BELOW it, so every row
// sharing the cursor's instant is skipped — only ever visible at page
// boundaries.
//
// The page also stops strictly below the instant returned as CompleteThrough,
// which is the oldest write that could still commit, NOT the database clock.
// The distinction is the difference between a feed that loses rows and one that
// does not. Both backends stamp the watermark when the statement runs and
// publish the row when its transaction commits, so a change can be stamped in
// an instant the clock has already left and become visible only later; a page
// bounded at the clock parks the consumer's cursor above it, and it then fails
// both arms of the lower bound on every future request. Measured before this
// bound existed: MarkMessagesDeletedFromReader, which deliberately holds one
// transaction across a streamed deletion run, lost all 40 of its tombstones on
// PostgreSQL against a consumer polling the way the handler does; plain
// autocommit writes lost rows in 3 runs out of 8; and on SQLite a
// same-millisecond write on a lower id that committed after a page was read was
// stranded permanently.
//
// Bounding below the oldest write that could still commit cannot lose a row
// whose transaction the bound can see, because every uncommitted stamp is at or
// above the start of the transaction that made it. A PostgreSQL prepared
// transaction is the write it cannot see: it holds its locks with no owning
// session, so no start time is observable for it (see pgWatermarkBoundsQuery in
// dialect_pg.go). Two costs come with it. The newest changes wait for the next
// poll, as before. And the feed stops advancing for as long as any write
// transaction stays open — a connection left idle in a transaction that has
// written to the message table holds the bound still. That is why
// CompleteThrough is on the page and published by the handler: a stalled feed
// must not look like a caught-up one. A writer connected as a different
// PostgreSQL role is inside the guarantee too, at the cost of a stall or a
// refusal rather than a loss (see PostgreSQLDialect.visibilityFloor). What
// remains outside the guarantee is enumerated in exactly one place,
// docs/api-server.md's delivery contract. This comment deliberately does not
// restate that list: it has been corrected in one copy and left false in
// another too many times.
//
// A limit of zero or less asks for no rows; that is not an error.
func (s *Store) ListChangedMessages(
	ctx context.Context, since ChangedMessagesCursor, limit int,
) (ChangedMessagePage, error) {
	if limit <= 0 {
		// No page was read, so there is nothing a server_time reading could
		// honestly say about how far the consumer is caught up.
		return ChangedMessagePage{}, nil
	}

	// Read the bounds BEFORE the snapshot or page query, in their own statement (constant
	// columns on the page query itself would vanish along with the rows on an
	// empty page). Before, not after: a change committed while the page query
	// runs may be invisible to that query's snapshot yet carry an earlier
	// stamp, and a consumer resuming from a reading taken afterwards would skip
	// it. A reading taken first is never later than the data it accompanies.
	//
	// PostgreSQL's bound read also verifies that `messages` resolves through the
	// connection's search_path. Keep it ahead of the NULL preflight so a missing
	// table produces that actionable diagnostic instead of a bare query error.
	var bounds WatermarkBounds
	var err error
	if snapshot, ok := ctx.Value(readSnapshotKey{}).(*readSnapshot); ok && snapshot.db == s.db.DB {
		if snapshot.bounds == nil {
			return ChangedMessagePage{}, errors.New("change feed snapshot has no captured bounds")
		}
		bounds = *snapshot.bounds
	} else {
		bounds, err = s.dialect.ReadWatermarkBounds(ctx, s.db.DB)
		if err != nil {
			return ChangedMessagePage{}, err
		}
	}

	// NULL watermarks are excluded by the range predicate and would otherwise
	// remain invisible forever. Detect legacy or manually-corrupted rows before
	// returning any page so consumers stop at a visible, repairable error.
	var nullWatermarkID int64
	scope, scopeArgs := sourceScopeClause(ctx, "source_id")
	err = s.db.QueryRowContext(ctx,
		`SELECT id FROM messages WHERE content_changed_at IS NULL`+scope+` LIMIT 1`, scopeArgs...,
	).Scan(&nullWatermarkID)
	if err == nil {
		return ChangedMessagePage{}, fmt.Errorf(
			"message %d has NULL content_changed_at", nullWatermarkID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ChangedMessagePage{}, fmt.Errorf("check message watermarks: %w", err)
	}

	cursor := s.dialect.TimestampParam(since.At())
	openInstant := s.dialect.TimestampParam(bounds.CommitBound)
	query, args := changedMessagesSelect(s.dialect), []any{cursor}
	if sinceID, ok := since.AfterID(); ok {
		query += ` AND (content_changed_at > ? OR id > ?)`
		args = append(args, cursor, sinceID)
	}
	query += scope + changedMessagesBounds
	args = append(args, scopeArgs...)
	args = append(args, openInstant, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return ChangedMessagePage{}, fmt.Errorf("list changed messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	page := ChangedMessagePage{ServerTime: bounds.Now, CompleteThrough: bounds.CommitBound}
	for rows.Next() {
		var m ChangedMessage
		// Every timestamp goes through nullableTimestamp: SQLite hands back
		// TEXT for values the driver cannot coerce, and sql.NullTime rejects
		// strings.
		var sentAt, receivedAt, internalDate nullableTimestamp
		var deletedAt, deletedFromSourceAt nullableTimestamp
		var listID sql.NullString
		var contentChangedAt requiredTimestamp
		if err := rows.Scan(
			&m.ID,
			&m.SourceID,
			&m.SourceMessageID,
			&m.ConversationID,
			&m.MessageType,
			&listID,
			&m.Subject,
			&m.Snippet,
			&sentAt,
			&receivedAt,
			&internalDate,
			&m.SizeEstimate,
			&m.HasAttachments,
			&m.AttachmentCount,
			&deletedAt,
			&deletedFromSourceAt,
			&contentChangedAt,
			&m.SenderID,
			&m.SentByOwner,
		); err != nil {
			return ChangedMessagePage{}, fmt.Errorf("scan changed message: %w", err)
		}
		m.SentAt = optionalTimestamp(sentAt)
		m.ReceivedAt = optionalTimestamp(receivedAt)
		if listID.Valid {
			m.ListID = new(listID.String)
		}
		m.InternalDate = optionalTimestamp(internalDate)
		m.DeletedAt = optionalTimestamp(deletedAt)
		m.DeletedFromSourceAt = optionalTimestamp(deletedFromSourceAt)
		m.ContentChangedAt = contentChangedAt.Time
		page.Messages = append(page.Messages, m)
	}
	if err := rows.Err(); err != nil {
		return ChangedMessagePage{}, fmt.Errorf("iterate changed messages: %w", err)
	}
	return page, nil
}

// optionalTimestamp converts a scanned nullableTimestamp to the pointer form the
// API structs use, copying the value so the pointer does not alias the scanner
// reused by the next row.
func optionalTimestamp(ts nullableTimestamp) *time.Time {
	if !ts.Valid {
		return nil
	}
	t := ts.Time
	return &t
}

func (s *Store) getLabels(ctx context.Context, messageID int64) ([]string, error) {
	query := `
		SELECT l.name
		FROM message_labels ml
		JOIN labels l ON l.id = ml.label_id
		WHERE ml.message_id = ?
	`
	rows, err := s.db.QueryContext(ctx, query, messageID)
	if err != nil {
		return nil, fmt.Errorf("get labels: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var labels []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan label: %w", err)
		}
		labels = append(labels, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate labels: %w", err)
	}
	return labels, nil
}
