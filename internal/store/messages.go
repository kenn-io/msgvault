package store

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/emailattribution"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/docbank/ledger"
	"go.kenn.io/msgvault/internal/store/rawmessage"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/textutil"
)

// querier is satisfied by both *sql.DB and *sql.Tx, allowing
// helpers to run inside or outside a transaction.
type querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

type contextStatementQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type boundQuerier struct {
	ctx context.Context
	q   contextStatementQuerier
}

func (q boundQuerier) Exec(query string, args ...any) (sql.Result, error) {
	return q.q.ExecContext(q.ctx, query, args...)
}

func (q boundQuerier) QueryRow(query string, args ...any) *sql.Row {
	return q.q.QueryRowContext(q.ctx, query, args...)
}

type contextQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

const recipientTypeFrom = "from"

// RecipientSet groups participant IDs, display names, and envelope
// addresses for one recipient type (from, to, cc, bcc). EmailAddresses
// carries the address as it appeared in the message envelope; unlike the
// participant row it resolves to, it never changes under participant
// merges. Writers without envelope addresses may leave it empty.
type RecipientSet struct {
	Type           string
	ParticipantIDs []int64
	DisplayNames   []string
	EmailAddresses []string
	IsRelayed      bool
}

// ParticipantPersistData describes one email participant to resolve inside a
// message persistence transaction.
type ParticipantPersistData struct {
	IdentifierType  string
	IdentifierValue string
	EmailAddress    string
	// PhoneNumber is an E.164 phone that identifies the participant when
	// EmailAddress is empty. It is backed by a participant_identifiers row of
	// type PhoneIdentifierType so owner attribution can match it.
	PhoneNumber string
	DisplayName string
	Domain      string
}

// PhoneIdentifierType is the participant_identifiers type for a phone number
// observed without a messaging service, such as a meeting attendee.
const PhoneIdentifierType = "phone"

// MessageDeliveryEvidence is provider-observed delivery state. A valid field
// enriches the archived message; an invalid field preserves existing evidence.
// Local read state is deliberately outside this type.
type MessageDeliveryEvidence struct {
	DeliveredAt sql.NullTime
	IsDelivered sql.NullBool
}

// MessagePersistData bundles everything needed to atomically
// persist a message and its related rows in a single transaction.
type MessagePersistData struct {
	// EmlxLedger publishes the occurrence and target only if the raw commits.
	EmlxLedger []SourceImportItem
	// Edited records a source edit atomically with the message.
	Edited bool
	// Reactions replaces the provider reaction snapshot when non-nil.
	Reactions *[]ReactionRef
	// ReactionsAdded reports new reaction identities after a successful persist.
	ReactionsAdded int64
	// Attachments adds or updates source parts without replacing archived rows.
	Attachments               []AttachmentWrite
	Message                   *Message
	Conversation              *ConversationPersistData
	Delivery                  *MessageDeliveryEvidence
	Metadata                  *sql.NullString
	References                *[]MessageImportReference
	BodyText                  sql.NullString
	BodyHTML                  sql.NullString
	RawMIME                   []byte
	RawFormat                 string
	ClearRawHistory           bool // Replace the raw payload without retaining any retracted content.
	Recipients                []RecipientSet
	LabelIDs                  []int64
	LabelRefs                 []MessageLabelRef
	PreserveLabels            bool
	MIMEAttachmentReplacement *[]AttachmentWrite
	FTS                       *FTSDoc
	// IndexStoredFTS indexes the persisted message body and stored recipients
	// inside the same transaction using upsertFTSOrUnsearchable when FTS is nil.
	IndexStoredFTS bool
	// OnFTSError handles a non-overflow FTS write error on backends where a
	// failed derived-index write does not abort the enclosing transaction
	// (SQLite). Returning nil keeps the message write; returning an error
	// aborts the transaction.
	OnFTSError  func(error) error
	SyncRunItem *SyncRunItem
}

// MessageIdentityGuard binds repair persistence to the exact archive row that
// was resolved before provider fetch and snapshot preparation.
type MessageIdentityGuard struct {
	ID              int64
	SourceID        int64
	SourceMessageID string
}

// RepairMessageTarget is one archive identity matched by a repair reference.
// Callers decide whether multiple rows make the user-supplied reference
// ambiguous before making any provider request.
type RepairMessageTarget struct {
	MessageIdentityGuard

	SourceType       string
	SourceIdentifier string
}

// GmailAuditRecipient is immutable envelope evidence for one archived row.
type GmailAuditRecipient struct {
	Type         string
	EmailAddress sql.NullString
}

// GmailAuditAttachment is MIME-owned attachment evidence. Provider-owned
// rows are deliberately excluded by StreamGmailAuditEvidencePageContext.
type GmailAuditAttachment struct {
	ContentHash   sql.NullString
	SourcePartKey sql.NullString
}

// GmailAuditEvidence contains the stored fields independently derivable from
// raw MIME. SenderID is intentionally absent because participant merges may
// rewrite it.
type GmailAuditEvidence struct {
	ID              int64
	SourceID        int64
	SourceMessageID string
	RFC822MessageID sql.NullString
	Subject         sql.NullString
	BodyText        sql.NullString
	BodyHTML        sql.NullString
	RawMIME         []byte
	RawMIMEPresent  bool
	RawMIMEError    string
	Recipients      []GmailAuditRecipient
	Attachments     []GmailAuditAttachment
}

// FindRepairMessageTargetsContext applies both interpretations of a repair
// reference: provider message ID always, and internal ID when the reference is
// a positive decimal integer. sourceID zero means no source scope.
func (s *Store) FindRepairMessageTargetsContext(
	ctx context.Context, reference string, sourceID int64,
) ([]RepairMessageTarget, error) {
	internalID := int64(-1)
	if parsed, err := strconv.ParseInt(reference, 10, 64); err == nil && parsed > 0 {
		internalID = parsed
	}
	rows, err := s.db.QueryContext(ctx, s.Rebind(`
		SELECT m.id, m.source_id, m.source_message_id, src.source_type, src.identifier
		FROM messages m
		JOIN sources src ON src.id = m.source_id
		WHERE (m.source_message_id = ? OR m.id = ?)
		  AND (? = 0 OR m.source_id = ?)
		ORDER BY m.id
	`), reference, internalID, sourceID, sourceID)
	if err != nil {
		return nil, fmt.Errorf("find repair message targets: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var targets []RepairMessageTarget
	for rows.Next() {
		var target RepairMessageTarget
		if err := rows.Scan(
			&target.ID, &target.SourceID, &target.SourceMessageID,
			&target.SourceType, &target.SourceIdentifier,
		); err != nil {
			return nil, fmt.Errorf("scan repair message target: %w", err)
		}
		targets = append(targets, target)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate repair message targets: %w", err)
	}
	return targets, nil
}

// GmailAuditMaxRawMIMEBytes bounds how much stored raw MIME one Gmail audit
// evidence record may decompress to. A record above the cap is reported as
// inconclusive (RawMIMEError) instead of being fully materialized: raw
// storage has no size limit, so unbounded decompression of one record — let
// alone a whole page of them — could exhaust memory on a corrupt or hostile
// archive.
const GmailAuditMaxRawMIMEBytes = 64 << 20

var errGmailAuditRawMIMETooLarge = fmt.Errorf(
	"stored raw MIME exceeds the %d-byte Gmail audit decompression limit", int64(GmailAuditMaxRawMIMEBytes))

// StreamGmailAuditEvidencePageContext loads one ascending internal-ID keyset
// page of Gmail audit evidence and streams each record to handle. The keyset
// page query stays lightweight — it selects only internal IDs — and the ID
// page plus every per-record load (message row, body, raw MIME, recipients,
// MIME-owned attachments) run inside one read snapshot spanning the whole
// page, so a concurrently committed repair can never split one page across
// two database states. Only one record is materialized at a time: handle
// receives and may release each record before the next one loads, and raw
// decompression is bounded by GmailAuditMaxRawMIMEBytes, so peak memory
// tracks one message rather than the page size. It returns the number of IDs
// the keyset page selected (not the number of records handle accepted).
// Every query is read-only; sourceID zero audits all Gmail sources.
func (s *Store) StreamGmailAuditEvidencePageContext(
	ctx context.Context, sourceID, afterID int64, limit int,
	handle func(GmailAuditEvidence) error,
) (int, error) {
	if limit <= 0 {
		return 0, errors.New("gmail audit page limit must be positive")
	}
	if handle == nil {
		return 0, errors.New("gmail audit evidence handler is required")
	}
	pageSize := 0
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		ids, err := s.gmailAuditPageIDsTx(ctx, tx, sourceID, afterID, limit)
		if err != nil {
			return err
		}
		for _, id := range ids {
			evidence, err := s.loadGmailAuditEvidenceTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if err := handle(evidence); err != nil {
				return err
			}
		}
		pageSize = len(ids)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return pageSize, nil
}

// gmailAuditPageIDsTx selects one ascending internal-ID keyset page of Gmail
// messages. It reads only the messages.id column so the page query itself
// never materializes bodies or raw MIME.
func (s *Store) gmailAuditPageIDsTx(
	ctx context.Context, tx *loggedTx, sourceID, afterID int64, limit int,
) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT m.id
		FROM messages m
		JOIN sources src ON src.id = m.source_id AND src.source_type = 'gmail'
		WHERE m.id > ? AND (? = 0 OR m.source_id = ?)
		AND COALESCE(m.message_type, '') <> 'calendar_event'
		ORDER BY m.id
		LIMIT ?
	`, afterID, sourceID, sourceID, limit)
	if err != nil {
		return nil, fmt.Errorf("list Gmail audit evidence: %w", err)
	}
	defer func() { _ = rows.Close() }()

	ids := make([]int64, 0, limit)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan Gmail audit evidence ID: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Gmail audit evidence: %w", err)
	}
	return ids, nil
}

// loadGmailAuditEvidenceTx loads one message's full evidence record — message
// row, body, raw MIME, recipients, and MIME-owned attachments — on the
// snapshot transaction the page shares.
func (s *Store) loadGmailAuditEvidenceTx(
	ctx context.Context, tx *loggedTx, id int64,
) (GmailAuditEvidence, error) {
	var item GmailAuditEvidence
	var rawMessageID sql.NullInt64
	var compressed []byte
	var rawFormat sql.NullString
	var compression sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT m.id, m.source_id, m.source_message_id, m.rfc822_message_id,
		       m.subject, mb.body_text, mb.body_html,
		       mr.message_id, mr.raw_data, mr.raw_format, mr.compression
		FROM messages m
		LEFT JOIN message_bodies mb ON mb.message_id = m.id
		LEFT JOIN message_raw mr ON mr.message_id = m.id
		WHERE m.id = ?
	`, id).Scan(
		&item.ID, &item.SourceID, &item.SourceMessageID,
		&item.RFC822MessageID, &item.Subject, &item.BodyText, &item.BodyHTML,
		&rawMessageID, &compressed, &rawFormat, &compression,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return item, fmt.Errorf("gmail audit evidence %d vanished inside the page snapshot", id)
	}
	if err != nil {
		return item, fmt.Errorf("scan Gmail audit evidence: %w", err)
	}
	item.RawMIMEPresent = rawMessageID.Valid
	if item.RawMIMEPresent {
		if !rawFormat.Valid || rawFormat.String != "mime" {
			item.RawMIMEError = fmt.Sprintf("stored raw format %q is not MIME", rawFormat.String)
		} else {
			raw, _, decodeErr := rawmessage.DecodeBounded(
				compressed, compression, GmailAuditMaxRawMIMEBytes, errGmailAuditRawMIMETooLarge)
			if decodeErr != nil {
				item.RawMIMEError = fmt.Sprintf("decode stored raw MIME: %v", decodeErr)
			} else {
				item.RawMIME = raw
			}
		}
	}

	recipientRows, err := tx.QueryContext(ctx, `
		SELECT recipient_type, email_address
		FROM message_recipients
		WHERE message_id = ?
		ORDER BY recipient_type, id
	`, id)
	if err != nil {
		return item, fmt.Errorf("list Gmail audit recipients: %w", err)
	}
	for recipientRows.Next() {
		var recipient GmailAuditRecipient
		if err := recipientRows.Scan(&recipient.Type, &recipient.EmailAddress); err != nil {
			_ = recipientRows.Close()
			return item, fmt.Errorf("scan Gmail audit recipient: %w", err)
		}
		item.Recipients = append(item.Recipients, recipient)
	}
	if err := recipientRows.Err(); err != nil {
		_ = recipientRows.Close()
		return item, fmt.Errorf("iterate Gmail audit recipients: %w", err)
	}
	if err := recipientRows.Close(); err != nil {
		return item, fmt.Errorf("close Gmail audit recipients: %w", err)
	}

	attachmentRows, err := tx.QueryContext(ctx, `
		SELECT content_hash, source_part_key
		FROM attachments
		WHERE message_id = ? AND source_attachment_id IS NULL
		  AND NOT EXISTS (
			SELECT 1 FROM source_merge_preserved_attachments marker
			WHERE marker.attachment_id = attachments.id
		  )
		ORDER BY id
	`, id)
	if err != nil {
		return item, fmt.Errorf("list Gmail audit attachments: %w", err)
	}
	for attachmentRows.Next() {
		var attachment GmailAuditAttachment
		if err := attachmentRows.Scan(&attachment.ContentHash, &attachment.SourcePartKey); err != nil {
			_ = attachmentRows.Close()
			return item, fmt.Errorf("scan Gmail audit attachment: %w", err)
		}
		item.Attachments = append(item.Attachments, attachment)
	}
	if err := attachmentRows.Err(); err != nil {
		_ = attachmentRows.Close()
		return item, fmt.Errorf("iterate Gmail audit attachments: %w", err)
	}
	if err := attachmentRows.Close(); err != nil {
		return item, fmt.Errorf("close Gmail audit attachments: %w", err)
	}
	return item, nil
}

// MessageLabelRef carries provider label identity and its current descriptor
// so repair can resolve the label catalog in the message transaction.
type MessageLabelRef struct {
	SourceLabelID string
	Info          LabelInfo
}

// ConversationPersistData optionally makes conversation identity, title, and
// membership part of PersistMessage's transaction. When absent, PersistMessage
// uses Message.ConversationID as before. A nil Participants slice carries no
// membership snapshot, so existing conversation membership is preserved. A
// non-nil slice authoritatively replaces the roster unless
// PreserveExistingParticipants requests additive merge semantics.
type ConversationPersistData struct {
	SourceConversationID         string
	ConversationType             string
	Title                        string
	Participants                 []ConversationParticipantRef
	PreserveExistingType         bool
	PreserveExistingParticipants bool
}

// Message represents a message in the database.
type Message struct {
	ID               int64
	ConversationID   int64
	SourceID         int64
	SourceMessageID  string
	RFC822MessageID  sql.NullString // RFC822 Message-ID header for cross-mailbox dedup
	ListID           sql.NullString // RFC 2919 List-Id header for email list membership
	MessageType      string         // "email"
	SentAt           sql.NullTime
	ReceivedAt       sql.NullTime
	InternalDate     sql.NullTime
	SenderID         sql.NullInt64
	ReplyToMessageID sql.NullInt64
	IsFromMe         bool
	// IsSent is whether the message left the sender; invalid keeps the stored value.
	IsSent sql.NullBool
	// IdentityDerivedIsFromMe reports that IsFromMe came from a confirmed
	// account identity rather than a source-native sent-by-me signal.
	IdentityDerivedIsFromMe bool
	Subject                 sql.NullString
	Snippet                 sql.NullString
	SizeEstimate            int64
	HasAttachments          bool
	AttachmentCount         int
	// PreserveAttachmentStats keeps existing counts when attachments are written separately.
	PreserveAttachmentStats bool
	// ReplaceRFC822MessageID allows an upsert to replace an existing nonempty
	// RFC Message-ID (for example when refreshing a legacy draft upon delivery).
	ReplaceRFC822MessageID bool
	DeletedAt              sql.NullTime
	ArchivedAt             time.Time
}

// MessageMetadataRecord is the archive identity and optional provider metadata
// for one message returned by MessageMetadataBatch or SourceMessageMetadata.
type MessageMetadataRecord struct {
	ID       int64
	Metadata sql.NullString
	// SourceMessageMetadata also returns the conversation and edit state.
	SourceConversationID sql.NullString
	Edited               bool
}

// MessageWithRawMetadata identifies an archived message and the RFC822
// identity stored with its raw MIME.
type MessageWithRawMetadata struct {
	ID              int64
	RFC822MessageID sql.NullString
}

// MessageRelationTarget is the identity needed to authorize a provider-side
// relation such as an edit without loading the target body.
type MessageRelationTarget struct {
	ConversationID int64
	SenderID       sql.NullInt64
}

// GetMessageRelationTarget reads relation authorization fields by primary key.
func (s *Store) GetMessageRelationTarget(ctx context.Context, messageID int64) (MessageRelationTarget, error) {
	var target MessageRelationTarget
	err := s.db.QueryRowContext(ctx, `
		SELECT conversation_id, sender_id
		FROM messages
		WHERE id = ?
	`, messageID).Scan(&target.ConversationID, &target.SenderID)
	if err != nil {
		return MessageRelationTarget{}, fmt.Errorf("get message relation target %d: %w", messageID, err)
	}
	return target, nil
}

// UnresolvedMessageReply is a message whose provider metadata may contain a
// durable source reply reference but whose generic reply link is still NULL.
// Importers decode their own metadata shape and call SetReplyTo once the
// referenced message has arrived.
type UnresolvedMessageReply struct {
	MessageID       int64
	SourceMessageID string
	Metadata        string
}

// MboxKeyByHash finds the earliest key for a message's raw MIME hash.
func (s *Store) MboxKeyByHash(ctx context.Context, sourceID int64, hash string) (string, error) {
	if len(hash) != 64 || strings.Trim(hash, "0123456789abcdef") != "" {
		return "", fmt.Errorf("invalid mbox hash: %q", hash)
	}
	lower := mboxKeyPrefix(hash)
	last := hash[len(hash)-1] + 1
	upper := lower[:len(lower)-1] + string(last)
	// Hex bounds require byte ordering, regardless of the database collation.
	column := `source_message_id` + dbcore.BytewiseCollation(s.IsPostgreSQL())
	var key string
	err := s.db.QueryRowContext(ctx, s.Rebind(`SELECT source_message_id FROM messages
		WHERE source_id = ? AND source_message_id LIKE 'mbox-%' AND `+column+` >= ? AND `+column+` < ? ORDER BY id LIMIT 1`), sourceID, lower, upper).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("find mbox key: %w", err)
	}
	return key, nil
}

func mboxKeyPrefix(hash string) string { return "mbox-" + hash }

// MboxKeySuffix ends keys and saving markers whose hash covers only the message.
// Without it, the hash also covers the blank line that ends the entry in the file.
const MboxKeySuffix = "-m"

// MboxMessageKey returns the source key for a message in an MBOX file.
func MboxMessageKey(hash string, seq int64) string {
	return fmt.Sprintf("%s-%d%s", mboxKeyPrefix(hash), seq, MboxKeySuffix)
}

// MboxKeyCoversBlankLine reports whether an earlier version wrote the key.
func MboxKeyCoversBlankLine(key string) bool {
	return key != "" && !strings.HasSuffix(key, MboxKeySuffix)
}

// MessageExistsBatch checks which message IDs already exist in the database.
// Returns a map of source_message_id -> internal message_id for existing messages.
func (s *Store) MessageExistsBatch(sourceID int64, sourceMessageIDs []string) (map[string]int64, error) {
	return s.MessageExistsBatchContext(context.Background(), sourceID, sourceMessageIDs)
}

// MessageExistsBatchContext honors cancellation during MessageExistsBatch.
func (s *Store) MessageExistsBatchContext(ctx context.Context, sourceID int64, sourceMessageIDs []string) (map[string]int64, error) {
	if len(sourceMessageIDs) == 0 {
		return make(map[string]int64), nil
	}

	result := make(map[string]int64)
	err := queryInChunksContext(ctx, s.db, sourceMessageIDs, []any{sourceID},
		`SELECT source_message_id, id FROM messages WHERE source_id = ? AND source_message_id IN (%s)`,
		func(rows *sqltrace.Rows) error {
			var srcID string
			var id int64
			if err := rows.Scan(&srcID, &id); err != nil {
				return err
			}
			result[srcID] = id
			return nil
		})
	if err != nil {
		return nil, err
	}
	keyByRequestedID(s, result, sourceMessageIDs)
	return result, nil
}

// StoredMessage is the stored output of one message, for importers that
// compare a freshly derived message before rewriting it.
type StoredMessage struct {
	ID             int64
	ConversationID int64
	SenderID       sql.NullInt64
	SourceIsFromMe sql.NullBool
	IsSent         sql.NullBool
	Subject        sql.NullString
	MessageType    string
	SentAt         sql.NullTime
	InternalDate   sql.NullTime
	Snippet        sql.NullString
	SizeEstimate   int64
	HasAttachments bool
	// ReplyToMessageID is the linked parent, NULL when none is linked.
	ReplyToMessageID sql.NullInt64
	// DeletedFromSourceAt is set when the message was tombstoned at the source.
	DeletedFromSourceAt sql.NullTime
	// Raw is nil when the message has no readable raw payload in the requested
	// format.
	Raw []byte
}

// Matches reports whether the stored columns and raw payload equal the derived message.
func (stored StoredMessage) Matches(message *Message, raw []byte) bool {
	return stored.ConversationID == message.ConversationID &&
		stored.SenderID == message.SenderID &&
		stored.SourceIsFromMe.Valid && stored.SourceIsFromMe.Bool == message.IsFromMe &&
		stored.MessageType == message.MessageType &&
		sameStoredInstant(stored.SentAt, message.SentAt) &&
		sameStoredInstant(stored.InternalDate, message.InternalDate) &&
		stored.Snippet.Valid == message.Snippet.Valid &&
		(stored.Snippet == message.Snippet || stored.Snippet.String == dbcore.PostgresText(message.Snippet.String)) &&
		stored.SizeEstimate == message.SizeEstimate &&
		bytes.Equal(stored.Raw, raw)
}

// sameStoredInstant ignores differences below the microsecond PostgreSQL keeps.
func sameStoredInstant(stored, derived sql.NullTime) bool {
	if stored.Valid != derived.Valid {
		return false
	}
	return !stored.Valid || stored.Time.Sub(derived.Time).Abs() < time.Microsecond
}

// StoredMessagesContext returns the stored output of the given source
// messages, keyed by source_message_id. Bodies are left out; read them one
// message at a time with MessageContentMatchesContext.
func (s *Store) StoredMessagesContext(
	ctx context.Context, sourceID int64, rawFormat string, sourceMessageIDs []string,
) (map[string]StoredMessage, error) {
	result := make(map[string]StoredMessage, len(sourceMessageIDs))
	err := queryInChunksContext(ctx, s.db, sourceMessageIDs, []any{rawFormat, sourceID}, `
		SELECT m.source_message_id, m.id, m.conversation_id, m.sender_id,
		       m.source_is_from_me, m.is_sent, m.subject, COALESCE(m.message_type, ''), m.sent_at,
		       m.internal_date, m.snippet, COALESCE(m.size_estimate, 0),
		       COALESCE(m.has_attachments, FALSE), m.reply_to_message_id,
		       m.deleted_from_source_at, r.raw_data, r.compression
		FROM messages m
		LEFT JOIN message_raw r ON r.message_id = m.id AND r.raw_format = ?
		WHERE m.source_id = ? AND m.source_message_id IN (%s)`,
		func(rows *sqltrace.Rows) error {
			var sourceMessageID string
			var stored StoredMessage
			var raw []byte
			var compression sql.NullString
			if err := rows.Scan(
				&sourceMessageID, &stored.ID, &stored.ConversationID, &stored.SenderID,
				&stored.SourceIsFromMe, &stored.IsSent, &stored.Subject, &stored.MessageType, &stored.SentAt,
				&stored.InternalDate, &stored.Snippet, &stored.SizeEstimate,
				&stored.HasAttachments, &stored.ReplyToMessageID,
				&stored.DeletedFromSourceAt, &raw, &compression,
			); err != nil {
				return err
			}
			if raw != nil {
				decoded, err := rawmessage.Decode(raw, compression)
				switch {
				case errors.Is(err, rawmessage.ErrInvalid):
					// Leave Raw nil so the caller rewrites the unreadable payload.
				case err != nil:
					return fmt.Errorf("decode raw for message %d: %w", stored.ID, err)
				default:
					stored.Raw = decoded
				}
			}
			result[sourceMessageID] = stored
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("load stored messages: %w", err)
	}
	keyByRequestedID(s, result, sourceMessageIDs)
	return result, nil
}

// ArchivedMessageRaw identifies one archived message and its decoded raw payload.
type ArchivedMessageRaw struct {
	MessageID       int64
	SourceMessageID string
	Raw             []byte
}

// ListArchivedMessagesRawPageContext returns up to limit archived messages for
// sourceID with m.id > afterMessageID that carry rawFormat data, ordered by
// m.id ASC, excluding archive-only copies moved from merged sources.
func (s *Store) ListArchivedMessagesRawPageContext(
	ctx context.Context, sourceID int64, rawFormat string, afterMessageID int64, limit int,
) ([]ArchivedMessageRaw, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.id, m.source_message_id, r.raw_data, r.compression
		FROM messages m
		JOIN message_raw r ON r.message_id = m.id AND r.raw_format = ?
		WHERE m.source_id = ?
		  AND m.id > ?
		  AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages am WHERE am.message_id = m.id)
		ORDER BY m.id ASC
		LIMIT ?`,
		rawFormat, sourceID, afterMessageID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list archived messages raw page: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := make([]ArchivedMessageRaw, 0, limit)
	for rows.Next() {
		var item ArchivedMessageRaw
		var raw []byte
		var compression sql.NullString
		if err := rows.Scan(&item.MessageID, &item.SourceMessageID, &raw, &compression); err != nil {
			return nil, fmt.Errorf("scan archived message raw: %w", err)
		}
		if raw != nil {
			decoded, err := rawmessage.Decode(raw, compression)
			switch {
			case errors.Is(err, rawmessage.ErrInvalid):
				// Leave Raw nil so callers skip unreadable payloads.
			case err != nil:
				return nil, fmt.Errorf("decode raw for message %d: %w", item.MessageID, err)
			default:
				item.Raw = decoded
			}
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate archived messages raw page: %w", err)
	}
	return result, nil
}

// ArchivedConversationMessage is one archived message in a conversation with
// its decoded raw payload, current sent_at timestamp, and current reply link.
type ArchivedConversationMessage struct {
	MessageID        int64
	SourceMessageID  string
	SentAt           sql.NullTime
	ReplyToMessageID sql.NullInt64
	Raw              []byte
}

// ListConversationArchivedMessagesRawContext returns all archived messages with
// rawFormat payloads in a single conversation, ordered by m.id ASC.
func (s *Store) ListConversationArchivedMessagesRawContext(
	ctx context.Context, sourceID, conversationID int64, rawFormat string,
) ([]ArchivedConversationMessage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.id, m.source_message_id, m.sent_at, m.reply_to_message_id, r.raw_data, r.compression
		FROM messages m
		JOIN message_raw r ON r.message_id = m.id AND r.raw_format = ?
		WHERE m.source_id = ?
		  AND m.conversation_id = ?
		  AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages am WHERE am.message_id = m.id)
		ORDER BY m.id ASC`,
		rawFormat, sourceID, conversationID,
	)
	if err != nil {
		return nil, fmt.Errorf("list conversation archived messages raw: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var result []ArchivedConversationMessage
	for rows.Next() {
		var item ArchivedConversationMessage
		var raw []byte
		var compression sql.NullString
		if err := rows.Scan(&item.MessageID, &item.SourceMessageID, &item.SentAt, &item.ReplyToMessageID, &raw, &compression); err != nil {
			return nil, fmt.Errorf("scan conversation archived message raw: %w", err)
		}
		if raw != nil {
			decoded, err := rawmessage.Decode(raw, compression)
			switch {
			case errors.Is(err, rawmessage.ErrInvalid):
				// Leave Raw nil so callers skip unreadable payloads.
			case err != nil:
				return nil, fmt.Errorf("decode raw for message %d: %w", item.MessageID, err)
			default:
				item.Raw = decoded
			}
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate conversation archived messages raw: %w", err)
	}
	return result, nil
}

// MessageRecipientRow is one stored row in message_recipients, including
// participants without an email address (such as phone-only contacts).
type MessageRecipientRow struct {
	ParticipantID    int64
	EnvelopeAddress  string
	ParticipantEmail string
	DisplayName      string
}

// ListMessageRecipientRowsContext returns every stored message_recipients row
// of recipientType for messageID without filtering out addressless participants.
func (s *Store) ListMessageRecipientRowsContext(
	ctx context.Context, messageID int64, recipientType string,
) ([]MessageRecipientRow, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			mr.participant_id,
			COALESCE(mr.email_address, ''),
			COALESCE(p.email_address, ''),
			COALESCE(mr.display_name, '')
		FROM message_recipients mr
		LEFT JOIN participants p ON p.id = mr.participant_id
		WHERE mr.message_id = ? AND mr.recipient_type = ?
		ORDER BY mr.id ASC`,
		messageID, recipientType,
	)
	if err != nil {
		return nil, fmt.Errorf("list message recipient rows: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []MessageRecipientRow
	for rows.Next() {
		var row MessageRecipientRow
		if err := rows.Scan(&row.ParticipantID, &row.EnvelopeAddress, &row.ParticipantEmail, &row.DisplayName); err != nil {
			return nil, fmt.Errorf("scan message recipient row: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate message recipient rows: %w", err)
	}
	return out, nil
}

// ListConversationMessageIDsWithRecipientTypeContext returns message IDs in a
// conversation that currently have at least one recipient row of recipientType.
func (s *Store) ListConversationMessageIDsWithRecipientTypeContext(
	ctx context.Context, sourceID, conversationID int64, recipientType string,
) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.id
		FROM messages m
		WHERE m.source_id = ?
		  AND m.conversation_id = ?
		  AND EXISTS (
			SELECT 1 FROM message_recipients mr
			WHERE mr.message_id = m.id AND mr.recipient_type = ?
		  )
		ORDER BY m.id ASC`,
		sourceID, conversationID, recipientType,
	)
	if err != nil {
		return nil, fmt.Errorf("list conversation messages with recipient type: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan conversation message id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate conversation message ids: %w", err)
	}
	return ids, nil
}

// MessageContentMatchesContext reports whether one message's stored body and
// search document are what PersistMessage would write for bodyText, a NULL
// HTML body and doc. The search check is skipped when FTS is unavailable,
// matching PersistMessage.
func (s *Store) MessageContentMatchesContext(
	ctx context.Context, messageID int64, bodyText sql.NullString, doc FTSDoc,
) (bool, error) {
	return s.messageContentMatches(ctx, messageID, bodyText, &doc, false)
}

// StoredMessageContentMatchesContext is MessageContentMatchesContext for
// messages written with IndexStoredFTS: the search document must be the one
// built from the stored rows.
func (s *Store) StoredMessageContentMatchesContext(
	ctx context.Context, messageID int64, bodyText sql.NullString,
) (bool, error) {
	return s.messageContentMatches(ctx, messageID, bodyText, nil, false)
}

// TolerantStoredMessageContentMatchesContext is StoredMessageContentMatchesContext
// accepting omitted empty message_bodies rows from earlier imports.
func (s *Store) TolerantStoredMessageContentMatchesContext(
	ctx context.Context, messageID int64, bodyText sql.NullString,
) (bool, error) {
	return s.messageContentMatches(ctx, messageID, bodyText, nil, true)
}

// TolerantMessageContentMatchesContext accepts omitted empty bodies and rebuilt search documents.
func (s *Store) TolerantMessageContentMatchesContext(
	ctx context.Context, messageID int64, bodyText sql.NullString, doc FTSDoc,
) (bool, error) {
	return s.messageContentMatches(ctx, messageID, bodyText, &doc, true)
}

func (s *Store) messageContentMatches(
	ctx context.Context, messageID int64, bodyText sql.NullString, doc *FTSDoc, tolerant bool,
) (bool, error) {
	var storedText, storedHTML sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT body_text, body_html FROM message_bodies WHERE message_id = ?`,
		messageID,
	).Scan(&storedText, &storedHTML)
	if errors.Is(err, sql.ErrNoRows) {
		if !tolerant || bodyText.String != "" {
			return false, nil
		}
		storedText = bodyText
	} else if err != nil {
		return false, fmt.Errorf("read message body: %w", err)
	}
	if s.IsPostgreSQL() {
		bodyText.String = dbcore.PostgresText(bodyText.String)
	}
	if storedText != bodyText || storedHTML.Valid {
		return false, nil
	}
	if !s.FTS5Available() {
		return true, nil
	}
	q := boundQuerier{ctx: ctx, q: s.db}
	if doc != nil {
		doc.MessageID = messageID
		matches, err := s.dialect.FTSMatches(q, *doc)
		if s.dialect.IsFTSValueTooLargeError(err) {
			return ftsMessageUnsearchable(q, messageID)
		}
		if err != nil {
			return false, fmt.Errorf("compare search document: %w", err)
		}
		if matches || !tolerant {
			return matches, nil
		}
	}
	derived, err := s.loadDerivedEmailText(q, messageID)
	if err != nil {
		return false, err
	}
	derived.fts.Body = bodyText.String
	matches, err := s.dialect.FTSMatches(q, derived.fts)
	if s.dialect.IsFTSValueTooLargeError(err) {
		return ftsMessageUnsearchable(q, messageID)
	}
	return matches, err
}

// MessageSourceIDsInSnowflakeInterval returns canonical decimal source IDs in
// the exact numeric interval (lower, upper] for one source and conversation.
// Snowflakes are compared as decimal strings so values above signed int64 are
// ordered correctly on both SQLite and PostgreSQL.
func (s *Store) MessageSourceIDsInSnowflakeInterval(
	sourceID, conversationID int64, lower, upper string,
) ([]string, error) {
	canonicalLower, err := canonicalDecimal(lower)
	if err != nil {
		return nil, fmt.Errorf("invalid lower snowflake: %w", err)
	}
	canonicalUpper, err := canonicalDecimal(upper)
	if err != nil {
		return nil, fmt.Errorf("invalid upper snowflake: %w", err)
	}
	if compareCanonicalDecimals(canonicalLower, canonicalUpper) > 0 {
		return nil, errors.New("invalid snowflake interval: lower exceeds upper")
	}
	if canonicalLower == canonicalUpper {
		return nil, nil
	}

	query, args := buildSnowflakeIntervalQuery(
		sourceID, conversationID, canonicalLower, canonicalUpper, true, false, 0,
	)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var sourceMessageIDs []string
	for rows.Next() {
		var sourceMessageID string
		if err := rows.Scan(&sourceMessageID); err != nil {
			return nil, err
		}
		canonical, err := canonicalDecimal(sourceMessageID)
		if err != nil || canonical != sourceMessageID {
			continue
		}
		sourceMessageIDs = append(sourceMessageIDs, sourceMessageID)
	}
	return sourceMessageIDs, rows.Err()
}

// MaxMessageSourceIDInSnowflakeInterval returns the numerically greatest
// canonical decimal source ID in (lower, upper] without materializing the
// interval. An empty interval returns an empty string.
func (s *Store) MaxMessageSourceIDInSnowflakeInterval(
	sourceID, conversationID int64, lower, upper string,
) (string, error) {
	return s.MaxMessageSourceIDInSnowflakeIntervalContext(context.Background(), sourceID, conversationID, lower, upper)
}

// MaxMessageSourceIDInSnowflakeIntervalContext honors cancellation during MaxMessageSourceIDInSnowflakeInterval.
func (s *Store) MaxMessageSourceIDInSnowflakeIntervalContext(ctx context.Context,
	sourceID, conversationID int64, lower, upper string,
) (string, error) {
	page, err := s.MessageSourceIDsInSnowflakeIntervalPageContext(ctx,
		sourceID, conversationID, lower, upper, "", 1,
	)
	if err != nil || len(page) == 0 {
		return "", err
	}
	return page[0], nil
}

// MessageSourceIDsInSnowflakeIntervalPage returns one descending numeric
// keyset page from (lower, upper]. before is an optional exclusive cursor.
func (s *Store) MessageSourceIDsInSnowflakeIntervalPage(
	sourceID, conversationID int64, lower, upper, before string, limit int,
) ([]string, error) {
	return s.MessageSourceIDsInSnowflakeIntervalPageContext(context.Background(), sourceID, conversationID, lower, upper, before, limit)
}

// MessageSourceIDsInSnowflakeIntervalPageContext honors cancellation during MessageSourceIDsInSnowflakeIntervalPage.
func (s *Store) MessageSourceIDsInSnowflakeIntervalPageContext(ctx context.Context,
	sourceID, conversationID int64, lower, upper, before string, limit int,
) ([]string, error) {
	canonicalLower, err := canonicalDecimal(lower)
	if err != nil {
		return nil, fmt.Errorf("invalid lower snowflake: %w", err)
	}
	canonicalUpper, err := canonicalDecimal(upper)
	if err != nil {
		return nil, fmt.Errorf("invalid upper snowflake: %w", err)
	}
	if compareCanonicalDecimals(canonicalLower, canonicalUpper) > 0 {
		return nil, errors.New("invalid snowflake interval: lower exceeds upper")
	}
	if limit <= 0 {
		return nil, errors.New("invalid snowflake page limit")
	}

	upperBound := canonicalUpper
	upperInclusive := true
	if before != "" {
		canonicalBefore, beforeErr := canonicalDecimal(before)
		if beforeErr != nil {
			return nil, fmt.Errorf("invalid before snowflake: %w", beforeErr)
		}
		if compareCanonicalDecimals(canonicalBefore, canonicalLower) <= 0 {
			return []string{}, nil
		}
		if compareCanonicalDecimals(canonicalBefore, canonicalUpper) <= 0 {
			upperBound = canonicalBefore
			upperInclusive = false
		}
	}
	if canonicalLower == upperBound {
		return []string{}, nil
	}

	query, args := buildSnowflakeIntervalQuery(
		sourceID, conversationID, canonicalLower, upperBound, upperInclusive, true, limit,
	)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	result := make([]string, 0, limit)
	for rows.Next() {
		var sourceMessageID string
		if err := rows.Scan(&sourceMessageID); err != nil {
			return nil, err
		}
		canonical, err := canonicalDecimal(sourceMessageID)
		if err == nil && canonical == sourceMessageID {
			result = append(result, sourceMessageID)
		}
	}
	return result, rows.Err()
}

// buildSnowflakeIntervalQuery emits an index-friendly range query backed by
// idx_messages_source_conversation_snowflake. Fixed-length intervals use an
// equality predicate on LENGTH so both SQLite and PostgreSQL seek directly on
// all four index columns; cross-length intervals combine length bounds with
// row-value comparisons so PostgreSQL pushes the full tuple bound into the
// B-tree Index Cond and SQLite uses a covering range scan without sorting.
func buildSnowflakeIntervalQuery(
	sourceID, conversationID int64,
	canonicalLower, canonicalUpper string,
	upperInclusive, descending bool,
	limit int,
) (string, []any) {
	upperOp := "<"
	if upperInclusive {
		upperOp = "<="
	}
	lowerLen := len(canonicalLower)
	upperLen := len(canonicalUpper)

	var query string
	var args []any
	if lowerLen == upperLen {
		orderBy := "ORDER BY source_message_id"
		if descending {
			orderBy = "ORDER BY source_message_id DESC"
		}
		query = `
		SELECT source_message_id
		FROM messages
		WHERE source_id = ?
		  AND conversation_id = ?
		  AND LENGTH(source_message_id) = ?
		  AND source_message_id > ?
		  AND source_message_id ` + upperOp + ` ?
		` + orderBy
		args = []any{sourceID, conversationID, lowerLen, canonicalLower, canonicalUpper}
	} else {
		orderBy := "ORDER BY LENGTH(source_message_id), source_message_id"
		if descending {
			orderBy = "ORDER BY LENGTH(source_message_id) DESC, source_message_id DESC"
		}
		query = `
		SELECT source_message_id
		FROM messages
		WHERE source_id = ?
		  AND conversation_id = ?
		  AND LENGTH(source_message_id) >= ?
		  AND LENGTH(source_message_id) <= ?
		  AND (LENGTH(source_message_id), source_message_id) > (?, ?)
		  AND (LENGTH(source_message_id), source_message_id) ` + upperOp + ` (?, ?)
		` + orderBy
		args = []any{
			sourceID, conversationID,
			lowerLen, upperLen,
			lowerLen, canonicalLower,
			upperLen, canonicalUpper,
		}
	}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	return query, args
}

func canonicalDecimal(value string) (string, error) {
	if value == "" {
		return "", errors.New("value is empty")
	}
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return "", errors.New("value must contain only decimal digits")
		}
	}
	canonical := strings.TrimLeft(value, "0")
	if canonical == "" {
		return "0", nil
	}
	return canonical, nil
}

func compareCanonicalDecimals(left, right string) int {
	if len(left) < len(right) {
		return -1
	}
	if len(left) > len(right) {
		return 1
	}
	return strings.Compare(left, right)
}

// MessageMetadataBatch looks up archive IDs and provider metadata for messages
// from one source. Importers use this instead of issuing one metadata query per
// known item while filtering provider search pages.
func (s *Store) MessageMetadataBatch(
	ctx context.Context, sourceID int64, sourceMessageIDs []string,
) (map[string]MessageMetadataRecord, error) {
	if len(sourceMessageIDs) == 0 {
		return make(map[string]MessageMetadataRecord), nil
	}

	result := make(map[string]MessageMetadataRecord)
	err := queryInChunksContext(ctx, s.db, sourceMessageIDs, []any{sourceID},
		`SELECT source_message_id, id, metadata
		 FROM messages
		 WHERE source_id = ? AND source_message_id IN (%s)`,
		func(rows *sqltrace.Rows) error {
			var sourceMessageID string
			var record MessageMetadataRecord
			if err := rows.Scan(&sourceMessageID, &record.ID, &record.Metadata); err != nil {
				return err
			}
			result[sourceMessageID] = record
			return nil
		})
	if err != nil {
		return nil, err
	}
	keyByRequestedID(s, result, sourceMessageIDs)
	return result, nil
}

// SourceMessageMetadata loads the archive identity and provider metadata of
// every message from one source in a single query. Importers whose source
// message IDs embed occurrence numbers derived from the current export's row
// count use this to reconcile rows against the complete archived set instead
// of probing unbounded higher IDs with one query per candidate group. The
// result is keyed by source_message_id, holds no message bodies, and stays
// linear in the archived messages of the source.
func (s *Store) SourceMessageMetadata(ctx context.Context, sourceID int64) (map[string]MessageMetadataRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.source_message_id, m.id, m.metadata, c.source_conversation_id, COALESCE(m.is_edited, FALSE)
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE m.source_id = ?`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("load source message metadata: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := make(map[string]MessageMetadataRecord)
	for rows.Next() {
		var sourceMessageID string
		var record MessageMetadataRecord
		if err := rows.Scan(
			&sourceMessageID, &record.ID, &record.Metadata, &record.SourceConversationID, &record.Edited,
		); err != nil {
			return nil, fmt.Errorf("scan source message metadata: %w", err)
		}
		result[sourceMessageID] = record
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate source message metadata: %w", err)
	}
	return result, nil
}

// ListUnresolvedMessageReplies returns provider messages that still need a
// reply-linking pass. A portable textual key check bounds the candidate set;
// the provider remains authoritative for JSON decoding and validation.
func (s *Store) ListUnresolvedMessageReplies(sourceID int64, messageType string) ([]UnresolvedMessageReply, error) {
	return s.listUnresolvedMessageReplies(sourceID, messageType, 0, 0)
}

// ListUnresolvedMessageRepliesAfter returns one bounded keyset page. Callers
// can resolve large provider archives without retaining every candidate's JSON
// metadata in memory at once.
func (s *Store) ListUnresolvedMessageRepliesAfter(
	sourceID int64, messageType string, afterID int64, limit int,
) ([]UnresolvedMessageReply, error) {
	return s.ListUnresolvedMessageRepliesAfterContext(context.Background(), sourceID, messageType, afterID, limit, 0)
}

// ListUnresolvedMessageRepliesAfterContext honors cancellation during ListUnresolvedMessageRepliesAfter.
func (s *Store) ListUnresolvedMessageRepliesAfterContext(ctx context.Context,
	sourceID int64, messageType string, afterID int64, limit int, conversationID int64,
) ([]UnresolvedMessageReply, error) {
	if limit <= 0 {
		return nil, errors.New("list unresolved message replies: limit must be positive")
	}
	return s.listUnresolvedMessageRepliesContext(ctx, sourceID, messageType, afterID, limit, conversationID)
}

func (s *Store) listUnresolvedMessageReplies(
	sourceID int64, messageType string, afterID int64, limit int,
) ([]UnresolvedMessageReply, error) {
	return s.listUnresolvedMessageRepliesContext(context.Background(), sourceID, messageType, afterID, limit, 0)
}

// listUnresolvedMessageRepliesContext honors cancellation during listUnresolvedMessageReplies.
func (s *Store) listUnresolvedMessageRepliesContext(ctx context.Context,
	sourceID int64, messageType string, afterID int64, limit int, conversationID int64,
) ([]UnresolvedMessageReply, error) {
	limitClause := ""
	args := []any{sourceID, messageType, afterID}
	conversationClause := ""
	if conversationID != 0 {
		conversationClause = " AND conversation_id = ?"
		args = append(args, conversationID)
	}
	if limit > 0 {
		limitClause = " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, source_message_id, metadata
		FROM messages
		WHERE source_id = ?
		  AND message_type = ?
		  AND id > ?
		  AND reply_to_message_id IS NULL
		  AND metadata IS NOT NULL
		  AND CAST(metadata AS TEXT) LIKE '%"referenced_message_id"%'
		`+conversationClause+` ORDER BY id`+limitClause,
		args...)
	if err != nil {
		return nil, fmt.Errorf("list unresolved message replies: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var unresolved []UnresolvedMessageReply
	for rows.Next() {
		var reply UnresolvedMessageReply
		if err := rows.Scan(&reply.MessageID, &reply.SourceMessageID, &reply.Metadata); err != nil {
			return nil, fmt.Errorf("scan unresolved message reply: %w", err)
		}
		unresolved = append(unresolved, reply)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate unresolved message replies: %w", err)
	}
	return unresolved, nil
}

// SetMessageMetadata writes the messages.metadata JSON/JSONB column for an
// already-persisted message. The column exists in both dialects (schema.sql:
// `metadata JSON`, schema_pg.sql: `metadata JSONB`) but the hot upsertMessageSQL
// path never writes it, so non-email importers that need structured per-message
// metadata (e.g. calendar events: end/all_day/status/recurrence) call this
// immediately after UpsertMessage returns the id. Passing an invalid
// sql.NullString writes SQL NULL, clearing the column. The dialect supplies the
// JSONB cast on PG (?::JSONB) and a bare ? on SQLite, so a JSON string binds in
// both backends.
func (s *Store) SetMessageMetadata(messageID int64, metadata sql.NullString) error {
	return s.SetMessageMetadataContext(context.Background(), messageID, metadata)
}

// SetMessageMetadataContext honors cancellation during SetMessageMetadata.
func (s *Store) SetMessageMetadataContext(ctx context.Context, messageID int64, metadata sql.NullString) error {
	return s.setMessageMetadataContext(ctx, messageID, metadata, nil)
}

// ReplaceReactionsAndMetadataContext commits a reaction snapshot and its provider evidence together.
func (s *Store) ReplaceReactionsAndMetadataContext(ctx context.Context, messageID int64, reactions []ReactionRef, metadata sql.NullString) error {
	return s.setMessageMetadataContext(ctx, messageID, metadata, &reactions)
}

func (s *Store) setMessageMetadataContext(ctx context.Context, messageID int64, metadata sql.NullString, reactions *[]ReactionRef) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockMeetingEvidenceWith(ctx, tx, messageID); err != nil {
			return err
		}
		if err := s.requireSyncMessageSourceTx(boundQuerier{ctx: ctx, q: tx}, messageID); err != nil {
			return err
		}
		if err := setMessageMetadataWith(boundQuerier{ctx: ctx, q: tx}, s.dialect, messageID, metadata); err != nil {
			return err
		}
		if reactions != nil {
			if _, err := s.replaceReactionsWith(ctx, tx, messageID, *reactions); err != nil {
				return err
			}
		}
		if err := s.refreshMeetingProjectionWith(ctx, tx, messageID); err != nil {
			return err
		}
		return s.refreshCalendarEventProjectionWith(ctx, tx, messageID)
	})
}

func setMessageMetadataWith(q querier, dialect Dialect, messageID int64, metadata sql.NullString) error {
	_, err := q.Exec(fmt.Sprintf(`
		UPDATE messages
		SET metadata = %s
		WHERE id = ?
	`, dialect.JSONBindExpr()), metadata, messageID)
	if err != nil {
		return fmt.Errorf("set message metadata (id=%d): %w", messageID, err)
	}
	return err
}

// GetMessageMetadata reads the messages.metadata column for a message. It is
// the read counterpart to SetMessageMetadata; importers use it to merge a flag
// into existing metadata (e.g. flipping a calendar event to status=cancelled)
// without losing the rest of the stored JSON. Returns an invalid NullString when
// the column is NULL.
func (s *Store) GetMessageMetadata(messageID int64) (sql.NullString, error) {
	return s.GetMessageMetadataContext(context.Background(), messageID)
}

// GetMessageMetadataContext honors cancellation during GetMessageMetadata.
func (s *Store) GetMessageMetadataContext(ctx context.Context, messageID int64) (sql.NullString, error) {
	var meta sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT metadata FROM messages WHERE id = ?`, messageID).Scan(&meta)
	if err != nil {
		return sql.NullString{}, fmt.Errorf("get message metadata (id=%d): %w", messageID, err)
	}
	return meta, nil
}

// GetMessageIDByRFC822ID returns the internal ID of a message
// with the given RFC822 Message-ID for this source, or 0 if
// no match exists.
func (s *Store) GetMessageIDByRFC822ID(ctx context.Context, sourceID int64, rfc822ID string) (int64, error) {
	ids, err := s.GetMessageIDsByRFC822ID(ctx, sourceID, rfc822ID)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	return ids[0], nil
}

// Unary plus keeps SQLite on the Message-ID index before the archive has statistics.
const messageIDsByRFC822IDQuery = `SELECT id FROM messages
		 WHERE +source_id = ? AND rfc822_message_id = ?
		   AND NOT EXISTS (
		     SELECT 1 FROM source_merge_archive_only_messages am
		     WHERE am.message_id = messages.id
		   ) ORDER BY id`

// GetMessageIDsByRFC822ID returns current rows in archive order, including reused IDs.
func (s *Store) GetMessageIDsByRFC822ID(ctx context.Context, sourceID int64, rfc822ID string) ([]int64, error) {
	return dbcore.QueryIDs(ctx, s.db, nil, messageIDsByRFC822IDQuery, sourceID, rfc822ID)
}

// RFC822MessageIDsContext returns the Message-IDs of current email copies.
func (s *Store) RFC822MessageIDsContext(ctx context.Context, ids []int64) (map[int64]string, error) {
	result := make(map[int64]string)
	err := queryInChunksContext(ctx, s.db, ids, nil, `SELECT m.id, m.rfc822_message_id FROM messages m
		WHERE m.id IN (%s) AND COALESCE(m.message_type, '') IN ('', 'email') AND m.rfc822_message_id IS NOT NULL
		AND m.rfc822_message_id <> '' AND NOT EXISTS (
			SELECT 1 FROM source_merge_archive_only_messages am WHERE am.message_id = m.id
		)`, func(rows *sqltrace.Rows) error {
		var id int64
		var messageID string
		if err := rows.Scan(&id, &messageID); err != nil {
			return err
		}
		result[id] = messageID
		return nil
	})
	return result, err
}

// RejectArchiveOnlyDeletionTargetsContext prevents a staged provider deletion
// from treating a namespaced history ID as a current provider ID after source
// merge. Unknown IDs are left to the provider's normal not-found handling.
func (s *Store) RejectArchiveOnlyDeletionTargetsContext(
	ctx context.Context, sourceID int64, sourceMessageIDs []string,
) error {
	if sourceID <= 0 || len(sourceMessageIDs) == 0 {
		return nil
	}
	found := false
	err := queryInChunksContext(ctx, s.db, sourceMessageIDs, []any{sourceID}, `
		SELECT m.source_message_id
		FROM messages m
		WHERE m.source_id = ? AND m.source_message_id IN (%s)
		  AND EXISTS (
		    SELECT 1 FROM source_merge_archive_only_messages am
		    WHERE am.message_id = m.id
		  )`, func(rows *sqltrace.Rows) error {
		var ignored string
		if err := rows.Scan(&ignored); err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil {
		return fmt.Errorf("check deletion targets against source merge history: %w", err)
	}
	if found {
		return ErrArchiveOnlyDeletionTarget
	}
	return nil
}

// GetMessageSourceID returns the provider-specific identifier for a message.
func (s *Store) GetMessageSourceID(ctx context.Context, messageID int64) (string, error) {
	var sourceMessageID string
	err := s.db.QueryRowContext(ctx,
		`SELECT source_message_id FROM messages WHERE id = ?`,
		messageID,
	).Scan(&sourceMessageID)
	return sourceMessageID, err
}

// RekeyMessageSourceID changes a provider-specific identifier only while it
// still has the value observed by the caller.
func (s *Store) RekeyMessageSourceID(
	ctx context.Context,
	messageID int64,
	expectedSourceMessageID, newSourceMessageID string,
) (bool, error) {
	var rekeyed bool
	write := func(q querier) error {
		if err := s.requireSyncMessageSourceTx(q, messageID); err != nil {
			return err
		}
		result, err := q.Exec(
			`UPDATE messages SET source_message_id = ?
			 WHERE id = ? AND source_message_id = ?`,
			newSourceMessageID, messageID, expectedSourceMessageID)
		if err != nil {
			return fmt.Errorf("rekey message source ID: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("read rekeyed row count: %w", err)
		}
		rekeyed = affected == 1
		return nil
	}
	if s.syncGeneration == nil {
		err := write(boundQuerier{ctx: ctx, q: s.db})
		return rekeyed, err
	}
	err := s.withTxContext(ctx, func(tx *loggedTx) error { return write(boundQuerier{ctx: ctx, q: tx}) })
	return rekeyed, err
}

// UpdateMessageOnDedup updates an existing message's composite ID
// and labels when a cross-mailbox RFC822 dedup match is found.
// This ensures future syncs recognize the message under its new
// mailbox|uid key and don't re-download it.
func (s *Store) UpdateMessageOnDedup(
	ctx context.Context,
	messageID int64, newSourceMessageID string,
	labelIDs []int64,
) (bool, error) {
	return s.updateMessageOnDedup(
		ctx,
		messageID, newSourceMessageID, labelIDs, true)
}

// UpdateMessageOnPartialDedup updates an existing message's composite ID and
// merges newly observed labels. It is used when the new ID is authoritative
// but the scan did not observe every mailbox membership.
func (s *Store) UpdateMessageOnPartialDedup(
	ctx context.Context,
	messageID int64, newSourceMessageID string,
	labelIDs []int64,
) (bool, error) {
	return s.updateMessageOnDedup(
		ctx,
		messageID, newSourceMessageID, labelIDs, false)
}

func (s *Store) updateMessageOnDedup(
	ctx context.Context,
	messageID int64, newSourceMessageID string,
	labelIDs []int64, replaceLabels bool,
) (bool, error) {
	var changed bool
	err := s.withMessageAttributionTxContext(ctx, messageID, func(tx *loggedTx) error {
		if err := s.requireSyncMessageSourceTx(boundQuerier{ctx: ctx, q: tx}, messageID); err != nil {
			return err
		}
		var currentSourceMessageID string
		if err := tx.QueryRowContext(
			ctx,
			`SELECT source_message_id FROM messages WHERE id = ?`,
			messageID,
		).Scan(&currentSourceMessageID); err != nil {
			return fmt.Errorf("get source_message_id: %w", err)
		}

		sourceIDChanged := currentSourceMessageID != newSourceMessageID
		if sourceIDChanged {
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE messages SET source_message_id = ?
				 WHERE id = ?`,
				newSourceMessageID, messageID,
			); err != nil {
				return fmt.Errorf("update source_message_id: %w", err)
			}
		}

		labelsChanged, err := s.reconcileMessageLabelsTxContext(
			ctx,
			tx, messageID, labelIDs, replaceLabels)
		if err != nil {
			return err
		}
		changed = sourceIDChanged || labelsChanged
		return nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// MigrateSourceMessageID rewrites a legacy source_message_id to a new value
// for one conversation. If the new ID already exists, dependents are repointed
// and the legacy row is removed so future imports converge on the new key.
// Migration preserves the deletion mark until the importer observes live content.
// It reports whether either message ID already existed.
func (s *Store) MigrateSourceMessageID(ctx context.Context, sourceID, conversationID int64, legacySourceMessageID, newSourceMessageID string) (bool, error) {
	if legacySourceMessageID == "" || legacySourceMessageID == newSourceMessageID {
		return false, nil
	}
	if err := s.requireSyncSource(sourceID); err != nil {
		return false, err
	}
	var existed bool
	// Deleting a legacy copy and repointing its replies can lower activity in
	// several rooms, so this marks them under the shared policy fence.
	err := s.withConversationPolicySharedTx(ctx, nil, func(tx *loggedTx) error {
		var newID int64
		err := tx.QueryRowContext(
			ctx,
			`SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`,
			sourceID, newSourceMessageID,
		).Scan(&newID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("find migrated message id: %w", err)
		}
		if err == nil {
			existed = true

			var legacyID int64
			legacyErr := tx.QueryRowContext(
				ctx,
				`SELECT id FROM messages
				 WHERE source_id = ? AND conversation_id = ? AND source_message_id = ?`,
				sourceID, conversationID, legacySourceMessageID,
			).Scan(&legacyID)
			if legacyErr != nil && !errors.Is(legacyErr, sql.ErrNoRows) {
				return fmt.Errorf("find legacy message id: %w", legacyErr)
			}
			var rooms []int64
			if legacyErr == nil {
				replyRows, err := tx.QueryContext(ctx, `SELECT conversation_id FROM messages WHERE reply_to_message_id = ? AND conversation_id IS NOT NULL`, legacyID)
				if err != nil {
					return fmt.Errorf("find legacy reply rooms: %w", err)
				}
				rooms, err = scanInt64Rows(replyRows)
				if closeErr := replyRows.Close(); err == nil {
					err = closeErr
				}
				if err != nil {
					return fmt.Errorf("find legacy reply rooms: %w", err)
				}
				rooms = append(rooms, conversationID)
				if _, err = tx.ExecContext(
					ctx,
					`UPDATE messages SET reply_to_message_id = ?
					 WHERE reply_to_message_id = ?`,
					newID, legacyID,
				); err != nil {
					return fmt.Errorf("repoint legacy replies: %w", err)
				}
				if err := s.copyLoopDecisionTx(ctx, tx, legacyID, newID); err != nil {
					return fmt.Errorf("transfer legacy loop decision: %w", err)
				}
			}

			if err := s.preservePurgedMeetingDecisions(ctx, tx, `source_id = ? AND conversation_id = ? AND source_message_id = ?`, sourceID, conversationID, legacySourceMessageID); err != nil {
				return fmt.Errorf("preserve meeting decisions: %w", err)
			}
			deleted, err := tx.ExecContext(
				ctx,
				`DELETE FROM messages
				 WHERE source_id = ? AND conversation_id = ? AND source_message_id = ?`,
				sourceID, conversationID, legacySourceMessageID,
			)
			if err != nil {
				return fmt.Errorf("delete legacy source_message_id: %w", err)
			}
			deletedRows, err := deleted.RowsAffected()
			if err != nil {
				return fmt.Errorf("count deleted legacy messages: %w", err)
			}
			// Teams rereads land here for every message already on its new key,
			// so only scan evidence when a legacy row was actually removed.
			if deletedRows > 0 {
				if err := s.eraseDeletedMessageEvidence(ctx, tx.callerTransaction()); err != nil {
					return err
				}
			}
			if legacyErr == nil && !s.IsPostgreSQL() {
				if _, err := tx.ExecContext(ctx, `INSERT INTO cache_related_change_journal (dataset, message_id) VALUES ('message_facts', ?)`, legacyID); err != nil {
					return fmt.Errorf("record deleted legacy message: %w", err)
				}
			}
			return markConversationPolicyActivitiesDirtyWith(boundQuerier{ctx: ctx, q: tx}, rooms)
		}

		result, err := tx.ExecContext(
			ctx,
			`UPDATE messages
			 SET source_message_id = ?
			 WHERE source_id = ? AND conversation_id = ? AND source_message_id = ?`,
			newSourceMessageID, sourceID, conversationID, legacySourceMessageID,
		)
		if err != nil {
			return fmt.Errorf("migrate source_message_id: %w", err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count migrated messages: %w", err)
		}
		existed = rows > 0
		return nil
	})
	return existed, err
}

// MessageExistsWithRawBatch checks which message IDs already exist in the database
// and have raw MIME data stored.
// Returns a map of source_message_id -> internal message_id.
func (s *Store) MessageExistsWithRawBatch(sourceID int64, sourceMessageIDs []string) (map[string]int64, error) {
	return s.MessageExistsWithRawBatchContext(context.Background(), sourceID, sourceMessageIDs)
}

// MessageExistsWithRawBatchContext honors cancellation during MessageExistsWithRawBatch.
func (s *Store) MessageExistsWithRawBatchContext(ctx context.Context, sourceID int64, sourceMessageIDs []string) (map[string]int64, error) {
	if len(sourceMessageIDs) == 0 {
		return make(map[string]int64), nil
	}

	result := make(map[string]int64)
	err := queryInChunksContext(ctx, s.db, sourceMessageIDs, []any{sourceID},
		`SELECT m.source_message_id, m.id
		 FROM messages m
		 JOIN message_raw mr ON mr.message_id = m.id
		 WHERE m.source_id = ? AND m.source_message_id IN (%s)`,
		func(rows *sqltrace.Rows) error {
			var srcID string
			var id int64
			if err := rows.Scan(&srcID, &id); err != nil {
				return err
			}
			result[srcID] = id
			return nil
		})
	if err != nil {
		return nil, err
	}
	keyByRequestedID(s, result, sourceMessageIDs)
	return result, nil
}

// MessageMetadataWithRawBatch returns identity metadata for messages that
// already have raw MIME stored.
func (s *Store) MessageMetadataWithRawBatch(
	ctx context.Context, sourceID int64,
	sourceMessageIDs []string,
) (map[string]MessageWithRawMetadata, error) {
	result := make(map[string]MessageWithRawMetadata)
	if len(sourceMessageIDs) == 0 {
		return result, nil
	}

	err := queryInChunksContext(
		ctx,
		s.db,
		sourceMessageIDs,
		[]any{sourceID},
		`SELECT m.source_message_id, m.id, m.rfc822_message_id
		 FROM messages m
		 JOIN message_raw mr ON mr.message_id = m.id
		 WHERE m.source_id = ? AND m.source_message_id IN (%s)`,
		func(rows *sqltrace.Rows) error {
			var sourceMessageID string
			var metadata MessageWithRawMetadata
			if err := rows.Scan(
				&sourceMessageID,
				&metadata.ID,
				&metadata.RFC822MessageID,
			); err != nil {
				return err
			}
			result[sourceMessageID] = metadata
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	keyByRequestedID(s, result, sourceMessageIDs)
	return result, nil
}

// MarkedSourceMessageIDsBatchContext returns marked source message IDs from a
// provider listing page, including rows whose raw MIME is missing.
func (s *Store) MarkedSourceMessageIDsBatchContext(
	ctx context.Context, sourceID int64, sourceMessageIDs []string,
) (map[string]struct{}, error) {
	result := make(map[string]struct{})
	if len(sourceMessageIDs) == 0 {
		return result, nil
	}

	err := queryInChunksContext(ctx, s.db, sourceMessageIDs, []any{sourceID}, `
		SELECT source_message_id
		FROM messages
		WHERE source_id = ? AND deleted_from_source_at IS NOT NULL
		  AND source_message_id IN (%s)`,
		func(rows *sqltrace.Rows) error {
			var sourceMessageID string
			if err := rows.Scan(&sourceMessageID); err != nil {
				return err
			}
			result[sourceMessageID] = struct{}{}
			return nil
		})
	if err != nil {
		return nil, err
	}
	keyByRequestedID(s, result, sourceMessageIDs)
	return result, nil
}

// EnsureConversation gets or creates a conversation (thread) for a message.
// Concurrent first-inserts converge via INSERT ... ON CONFLICT DO NOTHING
// RETURNING id followed by a lookup. The conflict path deliberately issues no
// UPDATE, not even a no-op SET: the SQLite activity conversation trigger fires
// on every conversations UPDATE, so a per-message no-op upsert would requeue
// the whole thread once per synced message — quadratic queue churn on a large
// thread.
func (s *Store) EnsureConversation(ctx context.Context, sourceID int64, sourceConversationID, title string) (int64, error) {
	sourceConversationID = s.indexableThreadKey(sourceConversationID)
	return s.ensureConversationPolicyContext(ctx, sourceID, sourceConversationID, "email_thread", title, true)
}

func ensureConversation(
	q querier, dialect Dialect, sourceID int64, sourceConversationID, title string,
) (int64, error) {
	now := dialect.Now()
	var id int64
	err := q.QueryRow(fmt.Sprintf(`
		INSERT INTO conversations (source_id, source_conversation_id, conversation_type, title, created_at, updated_at)
		VALUES (?, ?, 'email_thread', ?, %s, %s)
		ON CONFLICT (source_id, source_conversation_id) DO NOTHING
		RETURNING id
	`, now, now), sourceID, sourceConversationID, title).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err := q.QueryRow(
		`SELECT id FROM conversations WHERE source_id = ? AND source_conversation_id = ?`,
		sourceID, sourceConversationID,
	).Scan(&id); err != nil {
		return 0, fmt.Errorf("ensure conversation %d/%q: %w",
			sourceID, sourceConversationID, err)
	}
	return id, nil
}

const messageUpsertConflictCoreSQL = `
	ON CONFLICT(source_id, source_message_id) DO UPDATE SET
		last_modified = excluded.last_modified,
		embed_gen = CASE
			WHEN COALESCE(messages.subject, '') <> COALESCE(excluded.subject, '')
				OR COALESCE(messages.message_type, '') <> COALESCE(excluded.message_type, '')
				OR messages.conversation_id <> excluded.conversation_id THEN NULL
			ELSE messages.embed_gen
		END,
		embedding_revision = messages.embedding_revision + CASE
			WHEN COALESCE(messages.subject, '') <> COALESCE(excluded.subject, '')
				OR COALESCE(messages.message_type, '') <> COALESCE(excluded.message_type, '')
				OR messages.conversation_id <> excluded.conversation_id THEN 1
			ELSE 0
		END,
		message_type = excluded.message_type,
		conversation_id = excluded.conversation_id,
		list_id = excluded.list_id,
		sent_at = excluded.sent_at,
		received_at = excluded.received_at,
		internal_date = excluded.internal_date,
		sender_id = excluded.sender_id,
		is_from_me = excluded.is_from_me,
		source_is_from_me = excluded.source_is_from_me,
		identity_is_from_me = excluded.identity_is_from_me,
		subject = excluded.subject,
		snippet = excluded.snippet,
		size_estimate = excluded.size_estimate,`

// upsertMessageSQL returns the message upsert SQL with dialect-specific timestamp.
// The attribution CTE runs before this transaction writes any 'from' envelope
// snapshot, so it uses the no-envelope fallback of
// messageIdentityAttributionMatch; refreshMessageAttributionWith later settles
// rows whose envelope disagrees.
func upsertMessageSQL(now string) string {
	return fmt.Sprintf(`
	WITH attribution AS (
		SELECT
			CAST(? AS BOOLEAN) AS source_is_from_me,
			(
				CAST(? AS BOOLEAN)
				OR `+senderOwnerFallback(bigintParam, bigintParam)+`
			) AS identity_is_from_me
	)
	INSERT INTO messages (
		conversation_id, source_id, source_message_id,
		rfc822_message_id, list_id, message_type,
		sent_at, received_at, internal_date, sender_id,
		reply_to_message_id,
		is_from_me, source_is_from_me, identity_is_from_me,
		subject, snippet, size_estimate,
		has_attachments, attachment_count, archived_at, last_modified, is_sent
	)
	SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
	       (source_is_from_me OR identity_is_from_me),
	       source_is_from_me, identity_is_from_me,
	       ?, ?, ?, ?, ?, %[1]s, %[1]s, COALESCE(CAST(? AS BOOLEAN), TRUE)
	FROM attribution
	WHERE TRUE`+messageUpsertConflictCoreSQL+`
		rfc822_message_id = CASE
			WHEN (CAST(? AS BOOLEAN) OR NOT COALESCE(messages.is_sent, TRUE))
				AND NULLIF(excluded.rfc822_message_id, '') IS NOT NULL
				THEN excluded.rfc822_message_id
			ELSE COALESCE(NULLIF(messages.rfc822_message_id, ''), excluded.rfc822_message_id)
		END,
		has_attachments = CASE WHEN ? THEN messages.has_attachments ELSE excluded.has_attachments END,
		attachment_count = CASE WHEN ? THEN messages.attachment_count ELSE excluded.attachment_count END,
		is_sent = COALESCE(CAST(? AS BOOLEAN), messages.is_sent)`, now)
}

// UpsertMessage inserts or updates a message.
// Existing nonempty RFC Message-IDs are preserved except when refreshing an
// unsent draft with a nonempty replacement.
func (s *Store) UpsertMessage(msg *Message) (int64, error) {
	return s.UpsertMessageContext(context.Background(), msg)
}

// UpsertMessageContext honors cancellation during UpsertMessage.
func (s *Store) UpsertMessageContext(ctx context.Context, msg *Message) (int64, error) {
	id, _, err := s.UpsertMessageWithInsertStatusContext(ctx, msg)
	return id, err
}

// UpsertMessageWithInsertStatusContext also reports whether the message is new to incremental exports.
func (s *Store) UpsertMessageWithInsertStatusContext(ctx context.Context, msg *Message) (int64, bool, error) {
	var inserted bool
	if msg == nil {
		return 0, false, errors.New("upsert message requires a message")
	}
	if err := s.requireSyncSource(msg.SourceID); err != nil {
		return 0, false, err
	}
	var id int64
	err := s.withAttributionPolicyRetryTxContext(ctx, attributionLockForMessage(msg.SourceID, msg.MessageType), func(tx *loggedTx) error {
		if s.dialect.DriverName() != postgresDriverName {
			// Reserve the writer before upsertMessageWith reads prior journal state.
			if _, err := tx.ExecContext(ctx, `UPDATE embedding_change_clock SET sequence = sequence WHERE singleton = 1`); err != nil {
				return fmt.Errorf("lock message upsert: %w", err)
			}
		}
		var err error
		var priorType string
		id, inserted, priorType, err = s.upsertMessageWith(ctx, tx, msg)
		if err != nil {
			return err
		}
		if (!inserted && activityrecord.IsMeetingMessageType(priorType)) || activityrecord.IsMeetingMessageType(msg.MessageType) {
			if err := s.refreshMeetingProjectionWith(ctx, tx, id); err != nil {
				return err
			}
		}
		if (!inserted && priorType == messageTypeCalendarEvent) || msg.MessageType == messageTypeCalendarEvent {
			if err := s.refreshCalendarEventProjectionWith(ctx, tx, id); err != nil {
				return err
			}
		}
		if (!inserted && (IsEmailMessageType(priorType) || priorType == messageTypeCalendarEvent)) ||
			IsEmailMessageType(msg.MessageType) || msg.MessageType == messageTypeCalendarEvent {
			return s.refreshAccountAttributionAfterWriteTx(ctx, tx, id, deliveryInput{})
		}
		return nil
	})
	return id, inserted, err
}

func isBodylessMessageJournalCandidate(msg *Message) bool {
	return !msg.DeletedAt.Valid
}

type bodylessMessageJournalState struct {
	found          bool
	id             int64
	messageType    sql.NullString
	conversationID sql.NullInt64
	sentAt         sql.NullTime
	receivedAt     sql.NullTime
	internalDate   sql.NullTime
	senderID       sql.NullInt64
	sourceIsFromMe bool
	isSent         bool
	subject        sql.NullString
	journaled      bool
	hasBody        bool
	deleted        bool
}

// upsertMessageWith returns the ID, insertion flag, and prior type.
func (s *Store) upsertMessageWith(ctx context.Context, tx *loggedTx, msg *Message) (int64, bool, string, error) {
	q := boundQuerier{ctx: ctx, q: tx}
	d := s.dialect
	journalCandidate := isBodylessMessageJournalCandidate(msg)
	var prior bodylessMessageJournalState
	if journalCandidate {
		err := q.QueryRow(`
			SELECT m.id, m.message_type, m.conversation_id, m.sent_at, m.received_at, m.internal_date,
			       m.sender_id, COALESCE(m.source_is_from_me, FALSE), m.subject, COALESCE(m.is_sent, TRUE),
			       EXISTS (SELECT 1 FROM embedding_changes ec WHERE ec.message_id = m.id),
			       EXISTS (SELECT 1 FROM message_bodies mb WHERE mb.message_id = m.id),
			       (m.deleted_at IS NOT NULL OR m.deleted_from_source_at IS NOT NULL)
			FROM messages m WHERE m.source_id = ? AND m.source_message_id = ?`,
			msg.SourceID, msg.SourceMessageID).Scan(
			&prior.id, &prior.messageType, &prior.conversationID, &prior.sentAt, &prior.receivedAt,
			&prior.internalDate, &prior.senderID, &prior.sourceIsFromMe, &prior.subject, &prior.isSent, &prior.journaled, &prior.hasBody, &prior.deleted)
		switch {
		case err == nil:
			prior.found = true
		case errors.Is(err, sql.ErrNoRows):
		default:
			return 0, false, "", fmt.Errorf("read bodyless message journal state: %w", err)
		}
	}
	if !journalCandidate {
		err := q.QueryRow(`
			SELECT m.id, m.message_type, m.conversation_id, m.sent_at, m.received_at, m.internal_date,
			       m.sender_id, COALESCE(m.source_is_from_me, FALSE), COALESCE(m.is_sent, TRUE),
			       EXISTS (SELECT 1 FROM message_bodies mb WHERE mb.message_id = m.id),
			       (m.deleted_at IS NOT NULL OR m.deleted_from_source_at IS NOT NULL)
			FROM messages m WHERE m.source_id=? AND m.source_message_id=?`,
			msg.SourceID, msg.SourceMessageID).Scan(
			&prior.id, &prior.messageType, &prior.conversationID, &prior.sentAt, &prior.receivedAt,
			&prior.internalDate, &prior.senderID, &prior.sourceIsFromMe, &prior.isSent, &prior.hasBody, &prior.deleted)
		switch {
		case err == nil:
			prior.found = true
		case errors.Is(err, sql.ErrNoRows):
		default:
			return 0, false, "", err
		}
	}
	if prior.found && prior.conversationID.Valid && prior.conversationID.Int64 != msg.ConversationID {
		if err := s.carryMovedMessageOverridesTx(ctx, tx, []movedMessageRoom{{
			from: prior.conversationID.Int64,
			to:   msg.ConversationID,
		}}); err != nil {
			return 0, false, "", err
		}
	}
	sql := upsertMessageSQL(d.Now())
	sourceIsFromMe := msg.IsFromMe && !msg.IdentityDerivedIsFromMe
	identityIsFromMe := msg.IsFromMe && msg.IdentityDerivedIsFromMe
	args := []any{
		sourceIsFromMe, identityIsFromMe,
		msg.SenderID, msg.SourceID,
		msg.SenderID, msg.SourceID,
		msg.ConversationID, msg.SourceID, msg.SourceMessageID,
		msg.RFC822MessageID, msg.ListID, msg.MessageType,
		msg.SentAt, msg.ReceivedAt, msg.InternalDate, msg.SenderID,
		msg.ReplyToMessageID,
		msg.Subject, msg.Snippet, msg.SizeEstimate,
		msg.HasAttachments, msg.AttachmentCount, msg.IsSent,
		msg.ReplaceRFC822MessageID,
		msg.PreserveAttachmentStats, msg.PreserveAttachmentStats, msg.IsSent,
	}

	// Use RETURNING to avoid an extra SELECT per message when supported.
	var id int64
	err := q.QueryRow(sql+"\n\t\tRETURNING id\n\t", args...).Scan(&id)

	if err != nil {
		// SQLite < 3.35 does not support RETURNING. Fall back to an Exec + SELECT.
		if !d.IsReturningError(err) {
			return 0, false, "", err
		}

		if _, execErr := q.Exec(sql, args...); execErr != nil {
			return 0, false, "", execErr
		}

		if err := q.QueryRow(
			`SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`,
			msg.SourceID, msg.SourceMessageID,
		).Scan(&id); err != nil {
			return 0, false, "", err
		}
	}
	if journalCandidate && needsBodylessMessageJournal(prior, msg) {
		if err := appendBodylessMessageChange(q, d, id, prior, msg); err != nil {
			return 0, false, "", err
		}
		if prior.found {
			if err := coalesceLatestMessageChanges(q, d, id); err != nil {
				return 0, false, "", err
			}
		}
	}
	// Fresh SQLite message inserts intentionally have no activity INSERT
	// trigger: even an inert trigger compiles a subprogram into every INSERT and
	// opens a statement journal. Enqueue through the production write path
	// instead. INSERT OR IGNORE makes this compatible with the UPDATE trigger
	// (which has already advanced an existing row) and with archives that still
	// carry the old INSERT trigger during migration.
	if err := enqueueActivityProjectionMessage(q, d, id); err != nil {
		return 0, false, "", err
	}
	if err := enqueueChatMembers(q, msg.ConversationID); err != nil {
		return 0, false, "", err
	}
	if journalCandidate && !prior.found && d.DriverName() != postgresDriverName {
		if err := appendPersonSweepMessageInsert(q, d, id); err != nil {
			return 0, false, "", err
		}
	}
	if !prior.found {
		if err := markConversationPolicyActivitySinceWith(q, msg.ConversationID, id); err != nil {
			return 0, false, "", err
		}
		if err := scheduleConversationPolicyMoveCleanupWith(q, d, id, prior, msg); err != nil {
			return 0, false, "", err
		}
	} else {
		dirtyConvs, err := applyExistingMessagePostEffects(q, d, id, prior, msg, false, false)
		if err != nil {
			return 0, false, "", err
		}
		if len(dirtyConvs) > 0 {
			if err := markConversationPolicyActivitiesDirtyWith(q, dirtyConvs); err != nil {
				return 0, false, "", err
			}
		}
	}
	if prior.conversationID.Valid && prior.conversationID.Int64 != msg.ConversationID {
		if err := s.recomputeConversationStatsWith(q, "id = ?", prior.conversationID.Int64); err != nil {
			return 0, false, "", err
		}
	}
	return id, !prior.found, prior.messageType.String, nil
}

// applyExistingMessagePostEffects runs conversation-policy move cleanup,
// bodyless embedding-change journaling, sweep journaling of a newly sent
// message, and activity-dirty detection for an existing message row. Callers accumulate returned conversation IDs and flush
// them through markConversationPolicyActivitiesDirtyWith.
func applyExistingMessagePostEffects(
	q querier,
	d Dialect,
	id int64,
	prior bodylessMessageJournalState,
	msg *Message,
	runJournal bool,
	bodyEmbeddingChanged bool,
) ([]int64, error) {
	srcFrom := msg.IsFromMe && !msg.IdentityDerivedIsFromMe
	var dirtyConvs []int64
	if upsertMessageActivityChanged(prior, msg, srcFrom) {
		dirtyConvs = []int64{prior.conversationID.Int64, msg.ConversationID}
	}
	if err := scheduleConversationPolicyMoveCleanupWith(q, d, id, prior, msg); err != nil {
		return nil, err
	}
	if runJournal {
		if err := journalExistingMessageChange(q, d, id, prior, msg, bodyEmbeddingChanged); err != nil {
			return nil, err
		}
	}
	// is_sent is not a journaled content column, so no trigger reports a send.
	if !prior.isSent && msg.IsSent.Valid && msg.IsSent.Bool {
		if err := appendPersonSweepMessageInsert(q, d, id); err != nil {
			return nil, err
		}
	}
	return dirtyConvs, nil
}

func journalExistingMessageChange(
	q querier, d Dialect, id int64, prior bodylessMessageJournalState, msg *Message,
	bodyEmbeddingChanged bool,
) error {
	if needsBodylessMessageJournal(prior, msg) {
		if err := appendBodylessMessageChange(q, d, id, prior, msg); err != nil {
			return err
		}
		return coalesceLatestMessageChanges(q, d, id)
	}
	if bodyEmbeddingChanged {
		return coalesceLatestMessageChanges(q, d, id)
	}
	return nil
}

func upsertMessageActivityChanged(prior bodylessMessageJournalState, msg *Message, sourceIsFromMe bool) bool {
	return prior.conversationID != nullInt64(msg.ConversationID) ||
		!sameStoredInstant(prior.sentAt, msg.SentAt) ||
		!sameStoredInstant(prior.receivedAt, msg.ReceivedAt) ||
		!sameStoredInstant(prior.internalDate, msg.InternalDate) ||
		prior.senderID != msg.SenderID ||
		prior.sourceIsFromMe != sourceIsFromMe
}

func needsBodylessMessageJournal(prior bodylessMessageJournalState, msg *Message) bool {
	newSubject := ""
	if msg.Subject.Valid {
		newSubject = strings.TrimSpace(msg.Subject.String)
	}
	if !prior.found {
		return true
	}
	if prior.hasBody || prior.deleted {
		return false
	}
	priorSubject := ""
	if prior.subject.Valid {
		priorSubject = strings.TrimSpace(prior.subject.String)
	}
	if newSubject == "" {
		return priorSubject != ""
	}
	return !prior.journaled ||
		prior.conversationID != nullInt64(msg.ConversationID) ||
		!nullTimeEqual(prior.sentAt, msg.SentAt) ||
		!nullTimeEqual(prior.receivedAt, msg.ReceivedAt) ||
		!nullTimeEqual(prior.internalDate, msg.InternalDate) ||
		prior.senderID != msg.SenderID || prior.subject != msg.Subject
}

func appendBodylessMessageChange(
	q querier, dialect Dialect, messageID int64, prior bodylessMessageJournalState, msg *Message,
) error {
	kind := EmbeddingChangeMessageInsert
	oldType := sql.NullString{}
	oldConversation := sql.NullInt64{}
	oldSentAt := sql.NullTime{}
	if prior.found {
		kind = EmbeddingChangeMessageUpdate
		oldType = prior.messageType
		oldConversation = prior.conversationID
		oldSentAt = canonicalMessageTime(prior.sentAt, prior.receivedAt, prior.internalDate)
	}
	newType := sql.NullString{String: msg.MessageType, Valid: msg.MessageType != ""}
	newConversation := nullInt64(msg.ConversationID)
	newSentAt := canonicalMessageTime(msg.SentAt, msg.ReceivedAt, msg.InternalDate)
	if dialect.DriverName() == postgresDriverName {
		if _, err := q.Exec(`
			SELECT pg_advisory_xact_lock_shared(hashtextextended('msgvault.embedding_change_clock', 0)),
			       append_embedding_change(?, ?, ?, ?, ?, ?, ?, ?, NULL)`,
			string(kind), messageID, oldType, newType, oldConversation, newConversation, oldSentAt, newSentAt); err != nil {
			return fmt.Errorf("append PostgreSQL bodyless message journal: %w", err)
		}
		return nil
	}
	if _, err := q.Exec(`UPDATE embedding_change_clock SET sequence = sequence + 1 WHERE singleton = 1 AND enabled = TRUE`); err != nil {
		return fmt.Errorf("advance bodyless message journal: %w", err)
	}
	if _, err := q.Exec(`
		INSERT INTO embedding_changes (
			sequence, kind, message_id, old_message_type, new_message_type, old_conversation_id,
			new_conversation_id, old_sent_at, new_sent_at, participant_id
		)
		SELECT sequence, ?, ?, ?, ?, ?, ?, ?, ?, NULL
		FROM embedding_change_clock WHERE singleton = 1 AND enabled = TRUE`,
		string(kind), messageID, oldType, newType, oldConversation, newConversation, oldSentAt, newSentAt); err != nil {
		return fmt.Errorf("append SQLite bodyless message journal: %w", err)
	}
	return nil
}

func nullInt64(value int64) sql.NullInt64 {
	return sql.NullInt64{Int64: value, Valid: value != 0}
}

func canonicalMessageTime(values ...sql.NullTime) sql.NullTime {
	for _, value := range values {
		if value.Valid {
			return value
		}
	}
	return sql.NullTime{}
}

func nullTimeEqual(left, right sql.NullTime) bool {
	return left.Valid == right.Valid && (!left.Valid || left.Time.Equal(right.Time))
}

func enqueueActivityProjectionMessage(q querier, d Dialect, messageID int64) error {
	statement := d.InsertOrIgnore(`
		INSERT OR IGNORE INTO activity_projection_queue
			(message_id, revision, processed_revision)
		VALUES (?, 1, 0)`)
	if _, err := q.Exec(statement, messageID); err != nil {
		return fmt.Errorf("enqueue activity projection message %d: %w", messageID, err)
	}
	return nil
}

// enqueueConversationActivityProjectionTx marks one conversation for the
// activity projection. The marker commits with the caller's change, and the
// projection worker expands it into message rows in bounded chunks, so the
// caller's transaction never reads the room's history.
func (s *Store) enqueueConversationActivityProjectionTx(ctx context.Context, tx *loggedTx, conversationID int64) error {
	if conversationID <= 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, s.dialect.Rebind(`
		INSERT INTO activity_projection_conversation_queue (conversation_id) VALUES (?)
		ON CONFLICT (conversation_id) DO UPDATE SET after_message_id = 0`), conversationID)
	return err
}

// UpsertMessageBody stores the body text and HTML for a message in the separate message_bodies table.
func (s *Store) UpsertMessageBody(messageID int64, bodyText, bodyHTML sql.NullString) error {
	return s.UpsertMessageBodyContext(context.Background(), messageID, bodyText, bodyHTML)
}

// UpsertMessageBodyContext honors cancellation during UpsertMessageBody. The
// body write and its search and embedding invalidation commit together, so a
// cancelled call cannot leave a new body marked as already embedded.
func (s *Store) UpsertMessageBodyContext(ctx context.Context, messageID int64, bodyText, bodyHTML sql.NullString) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		// Lock before reading the prior body: SQLite cannot upgrade a deferred
		// WAL reader after another commit, and on PostgreSQL a concurrent
		// message write could change the body between this comparison and
		// the write, leaving the search document stale.
		if err := s.lockMeetingEvidenceWith(ctx, tx, messageID); err != nil {
			return fmt.Errorf("lock message body write: %w", err)
		}
		q := boundQuerier{ctx: ctx, q: tx}
		if s.syncGeneration != nil {
			if err := s.requireSyncMessageSourceTx(q, messageID); err != nil {
				return err
			}
		}
		return upsertMessageBody(q, s.dialect, s.FTS5Available(), messageID, bodyText, bodyHTML, false)
	})
}

func upsertMessageBody(
	q querier,
	dialect Dialect,
	ftsAvailable bool,
	messageID int64,
	bodyText, bodyHTML sql.NullString,
	inserted bool,
) error {
	if dialect.DriverName() == postgresDriverName {
		// Compare what will be stored, or odd characters look like a change.
		bodyText.String, bodyHTML.String = dbcore.PostgresText(bodyText.String), dbcore.PostgresText(bodyHTML.String)
	}
	var embeddingChanged, textChanged bool
	var err error
	if inserted {
		embeddingChanged = embeddingRevisionBodyValue(bodyText, bodyHTML) != embeddingRevisionBodyValue(sql.NullString{}, sql.NullString{})
		textChanged = nullStringValue(bodyText) != ""
	} else {
		embeddingChanged, textChanged, err = messageBodyChanges(q, messageID, bodyText, bodyHTML)
		if err != nil {
			return err
		}
	}
	if dialect.DriverName() != postgresDriverName {
		// The analytics cache projects schema.org records from bodies that
		// carry JSON-LD. Journal a body edit that adds, changes or removes one
		// so the next cache refresh re-reads that message.
		if _, err := q.Exec(`INSERT INTO cache_related_change_journal (dataset, message_id)
			SELECT 'message_records', ? WHERE EXISTS (
				SELECT 1 FROM message_bodies WHERE message_id = ?
				AND (body_text IS NOT ? OR body_html IS NOT ?)
				AND instr(lower(COALESCE(body_html, '')), 'application/ld+json') > 0
			) OR (instr(lower(?), 'application/ld+json') > 0 AND NOT EXISTS (
				SELECT 1 FROM message_bodies WHERE message_id = ? AND body_html IS ?
			))`, messageID, messageID, bodyText, bodyHTML, nullStringValue(bodyHTML), messageID, bodyHTML); err != nil {
			return fmt.Errorf("journal message records change: %w", err)
		}
	}
	// On PostgreSQL, search_fts lives on the messages row itself and starts NULL
	// for newly inserted rows. On SQLite without AUTOINCREMENT, a deleted
	// highest rowid could leave an orphan messages_fts entry, so still clear it.
	if (!inserted || dialect.DriverName() != postgresDriverName) && textChanged && ftsAvailable {
		// Invalidate before the body write: a missing index entry is
		// recoverable by backfill, while a stale entry could produce a false hit.
		if err := dialect.InvalidateFTSForMessage(q, messageID); err != nil {
			return fmt.Errorf("invalidate message FTS document: %w", err)
		}
	}
	_, err = q.Exec(`
		INSERT INTO message_bodies (message_id, body_text, body_html)
		VALUES (?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			body_text = excluded.body_text,
			body_html = excluded.body_html
	`, messageID, bodyText, bodyHTML)
	if err != nil {
		return err
	}
	hiddenTextPresent := bodyHTML.Valid && mime.HTMLHasHiddenText(bodyHTML.String)
	if !inserted || hiddenTextPresent {
		if _, err := q.Exec(`UPDATE messages SET hidden_text_present = ? WHERE id = ? AND hidden_text_present <> ?`,
			hiddenTextPresent, messageID, hiddenTextPresent); err != nil {
			return fmt.Errorf("update message hidden text flag: %w", err)
		}
	}
	if !embeddingChanged {
		return nil
	}
	if _, err = q.Exec(`UPDATE messages SET embed_gen = NULL, embedding_revision = embedding_revision + 1 WHERE id = ?`, messageID); err != nil {
		return err
	}
	return coalesceLatestMessageChanges(q, dialect, messageID)
}

// diffMessageBody reports whether a message_bodies row must be written and
// whether its embedding representation or plain text changed relative to prior.
func diffMessageBody(
	hasOld bool,
	oldText, oldHTML, newText, newHTML sql.NullString,
) (writeBody, embeddingChanged, textChanged bool) {
	if !hasOld {
		// A missing row embeds like an empty body, so compare against the
		// empty body's encoding rather than an empty string.
		return true,
			embeddingRevisionBodyValue(newText, newHTML) != embeddingRevisionBodyValue(sql.NullString{}, sql.NullString{}),
			nullStringValue(newText) != ""
	}
	return newText != oldText || newHTML != oldHTML,
		embeddingRevisionBodyValue(oldText, oldHTML) != embeddingRevisionBodyValue(newText, newHTML),
		nullStringValue(oldText) != nullStringValue(newText)
}

func messageBodyChanges(
	q querier,
	messageID int64,
	bodyText, bodyHTML sql.NullString,
) (embeddingChanged bool, textChanged bool, err error) {
	var oldText, oldHTML sql.NullString
	err = q.QueryRow(`
		SELECT body_text, body_html FROM message_bodies WHERE message_id = ?
	`, messageID).Scan(&oldText, &oldHTML)
	if errors.Is(err, sql.ErrNoRows) {
		_, embChanged, txtChanged := diffMessageBody(false, sql.NullString{}, sql.NullString{}, bodyText, bodyHTML)
		return embChanged, txtChanged, nil
	}
	if err != nil {
		return false, false, err
	}
	_, embChanged, txtChanged := diffMessageBody(true, oldText, oldHTML, bodyText, bodyHTML)
	return embChanged, txtChanged, nil
}

// embeddingRevisionBodyValue includes both the ordinary body selection and
// the contextual chat fallback used when body_text contains only ASCII
// whitespace. A change to either representation must invalidate old vectors.
func embeddingRevisionBodyValue(bodyText, bodyHTML sql.NullString) string {
	text := nullStringValue(bodyText)
	ordinary := embeddingBodyValue(bodyText, bodyHTML)
	contextual := ordinary
	if strings.Trim(text, " \t\n\r") == "" {
		contextual = mime.StripHTML(nullStringValue(bodyHTML))
	}
	return fmt.Sprintf("%d:%s%d:%s", len(ordinary), ordinary, len(contextual), contextual)
}

func embeddingBodyValue(bodyText, bodyHTML sql.NullString) string {
	if v := nullStringValue(bodyText); v != "" {
		return v
	}
	return mime.StripHTML(nullStringValue(bodyHTML))
}

func nullStringValue(ns sql.NullString) string {
	if !ns.Valid {
		return ""
	}
	return ns.String
}

// UpsertMessageRaw stores the compressed raw MIME data for a message.
func (s *Store) UpsertMessageRaw(messageID int64, rawData []byte) error {
	return s.UpsertMessageRawWithFormat(messageID, rawData, "mime")
}

const archiveRawSQL = `
	INSERT INTO message_raw_history (message_id, raw_data, raw_format, compression)
	SELECT message_id, raw_data, raw_format, compression FROM message_raw WHERE message_id = `

func upsertMessageRawWithFormat(q querier, messageID int64, rawData []byte, format string) error {
	return persistRaw(q, messageID, rawData, format, false)
}

func persistRaw(q querier, messageID int64, rawData []byte, format string, clearHistory bool) error {
	var compressed bytes.Buffer
	var encoder rawmessage.Encoder
	defer encoder.Release()
	if err := encoder.Compress(&compressed, rawData); err != nil {
		return err
	}

	if clearHistory {
		if _, err := q.Exec("DELETE FROM message_raw_history WHERE message_id = ?", messageID); err != nil {
			return fmt.Errorf("clear raw history: %w", err)
		}
	} else if err := archivePreviousRaw(q, messageID, compressed.Bytes(), rawData, format); err != nil {
		return err
	}
	_, err := q.Exec(`
		INSERT INTO message_raw (message_id, raw_data, raw_format, compression)
		VALUES (?, ?, ?, 'zlib')
		ON CONFLICT(message_id) DO UPDATE SET
			raw_data = excluded.raw_data,
			raw_format = excluded.raw_format,
			compression = excluded.compression
	`, messageID, compressed.Bytes(), format)
	return err
}

func archivePreviousRaw(q querier, messageID int64, compressed, rawData []byte, format string) error {
	// The caller holds the message lock. Skip fetching and decoding the old
	// blob when it is already the same zlib stream, regardless of format.
	var stored []byte
	var compression sql.NullString
	err := q.QueryRow(`
		SELECT raw_data, compression FROM message_raw
		WHERE message_id = ? AND (raw_data <> ? OR COALESCE(compression, '') <> 'zlib')
	`, messageID, compressed).Scan(&stored, &compression)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read previous raw payload: %w", err)
	}
	if err == nil && rawmessage.Changed(stored, compression, rawData, format) {
		if _, err := q.Exec(archiveRawSQL+"?", messageID); err != nil {
			return fmt.Errorf("archive previous raw payload: %w", err)
		}
	}

	return nil
}

// MessageRawVersion describes a superseded payload without exposing its bytes.
type MessageRawVersion struct {
	ReplacedAt time.Time `json:"replaced_at"`
	RawFormat  string    `json:"raw_format"`
}

// MessageRawVersionsContext lists earlier payloads for a visible message.
// IDs preserve replacement order even when several writes share a timestamp.
func MessageRawVersionsContext(ctx context.Context, db SQLReader, rebind func(string) string, id int64) ([]MessageRawVersion, error) {
	rows, err := db.QueryContext(ctx, rebind(`
		SELECT replaced_at, raw_format FROM message_raw_history
		WHERE message_id = ? ORDER BY replaced_at, id`), id)
	if err != nil {
		return nil, fmt.Errorf("list earlier raw versions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var versions []MessageRawVersion
	for rows.Next() {
		var v MessageRawVersion
		if err := rows.Scan(&v.ReplacedAt, &v.RawFormat); err != nil {
			return nil, err
		}
		versions = append(versions, v)
	}
	return versions, rows.Err()
}

// GetMessageRaw retrieves and decompresses the raw MIME data for a message.
func (s *Store) GetMessageRaw(messageID int64) ([]byte, error) {
	return s.GetMessageRawContext(context.Background(), messageID)
}

// GetMessageRawContext retrieves raw MIME using the caller's request context.
func (s *Store) GetMessageRawContext(ctx context.Context, messageID int64) ([]byte, error) {
	var compressed []byte
	var compression sql.NullString

	err := s.db.QueryRowContext(ctx, s.Rebind(`
		SELECT raw_data, compression FROM message_raw WHERE message_id = ?
	`), messageID).Scan(&compressed, &compression)
	if err != nil {
		return nil, err
	}

	return rawmessage.Decode(compressed, compression)
}

// GetMessageRawsContext decodes each selected raw message once; missing or invalid data is omitted.
func (s *Store) GetMessageRawsContext(ctx context.Context, ids []int64) (map[int64][]byte, error) {
	result := make(map[int64][]byte, len(ids))
	err := s.StreamMessageRawContext(ctx, ids, func(id int64, compressed []byte, compression string) {
		raw, err := rawmessage.Decode(compressed, sql.NullString{String: compression, Valid: compression != ""})
		if err == nil {
			result[id] = raw
		}
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// GetMessageBodyAndRawContext reads one message's body and MIME in the same
// snapshot, so callers can authorize the sender of the content they return.
func (s *Store) GetMessageBodyAndRawContext(ctx context.Context, messageID int64) (string, []byte, error) {
	var body, bodyHTML, compression sql.NullString
	var compressed []byte
	err := s.db.QueryRowContext(ctx, s.Rebind(`
		SELECT b.body_text, b.body_html, r.raw_data, r.compression
		FROM message_raw r
		LEFT JOIN message_bodies b ON b.message_id = r.message_id
		WHERE r.message_id = ?
	`), messageID).Scan(&body, &bodyHTML, &compressed, &compression)
	if err != nil {
		return "", nil, err
	}
	raw, err := rawmessage.Decode(compressed, compression)
	text := (&mime.Message{BodyText: body.String, BodyHTML: bodyHTML.String}).GetBodyText()
	return text, raw, err
}

// GetMessageSubjectContext reads the subject of one message.
func (s *Store) GetMessageSubjectContext(ctx context.Context, messageID int64) (string, error) {
	var subject sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT subject FROM messages WHERE id = ?`, messageID).Scan(&subject)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrMessageNotFound
	}
	return nullStringValue(subject), err
}

// MessageRerankText holds the minimal text fields a reranker needs per message.
type MessageRerankText struct {
	MessageType string
	Subject     string
	BodyText    string
	BodyHTML    string
}

// GetMessageRerankTextsContext loads subject and body fields for a bounded set
// of message IDs in a single primary-key lookup query, avoiding per-message
// recipient, label, and attachment hydration.
func (s *Store) GetMessageRerankTextsContext(ctx context.Context, ids []int64) (map[int64]MessageRerankText, error) {
	out := make(map[int64]MessageRerankText, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	query := `SELECT m.id, COALESCE(m.message_type, ''), COALESCE(m.subject, ''),
		COALESCE(mb.body_text, ''), COALESCE(mb.body_html, '')
		FROM messages m
		LEFT JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.id IN (` + strings.Join(placeholders, ",") + `)
		AND m.deleted_at IS NULL AND ` + FullMessageWhere("m")
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var item MessageRerankText
		if err := rows.Scan(&id, &item.MessageType, &item.Subject, &item.BodyText, &item.BodyHTML); err != nil {
			return nil, err
		}
		out[id] = item
	}
	return out, rows.Err()
}

// GetMessageBodyText returns the archived plain-text body for one message.
// A message without a body returns an empty string.
func (s *Store) GetMessageBodyText(ctx context.Context, messageID int64) (string, error) {
	var body sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT body_text FROM message_bodies WHERE message_id = ?
	`, messageID).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return nullStringValue(body), nil
}

// ScanMessageBodyTextBatch visits non-NULL plain text by message ID without
// holding a second copy of every matched body during import reconciliation.
func (s *Store) ScanMessageBodyTextBatch(ctx context.Context, ids []int64, visit func(int64, string)) error {
	err := queryInChunksContext(ctx, s.db, ids, nil,
		`SELECT message_id, body_text FROM message_bodies WHERE message_id IN (%s) AND body_text IS NOT NULL`,
		func(rows *sqltrace.Rows) error {
			var id int64
			var text string
			if err := rows.Scan(&id, &text); err != nil {
				return err
			}
			visit(id, text)
			return nil
		})
	if err != nil {
		return fmt.Errorf("load message body text: %w", err)
	}
	return nil
}

// GetMessageIsFromMe returns the baked account-attribution flag for a message.
func (s *Store) GetMessageIsFromMe(ctx context.Context, messageID int64) (bool, error) {
	var isFromMe bool
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(is_from_me, FALSE)
		FROM messages
		WHERE id = ?
	`, messageID).Scan(&isFromMe)
	return isFromMe, err
}

// ownerEmailMatch matches a nonblank email column to address case-insensitively.
func ownerEmailMatch(column, address string) string {
	return column + " IS NOT NULL AND TRIM(" + column + ") <> '' AND LOWER(" + column + ") = LOWER(" + address + ")"
}

// ownerIdentifierMatch matches an identifier to address: email identifiers
// case-insensitively when emailGuard (empty or " AND ...") holds, others
// byte-exact. Placeholder expressions bind in order of appearance.
func ownerIdentifierMatch(typeExpr, valueExpr, address, emailGuard string) string {
	return "((" + typeExpr + " = 'email'" + emailGuard + " AND LOWER(" + valueExpr + ") = LOWER(" + address + ")) OR (" +
		typeExpr + " <> 'email' AND " + valueExpr + " = " + address + "))"
}

// identifierWithoutPrimaryEmail is the emailGuard that consults an email
// identifier only when its participant (pi) has no primary email.
const identifierWithoutPrimaryEmail = ` AND NOT EXISTS (
	      SELECT 1 FROM participants p
	      WHERE p.id = pi.participant_id AND p.email_address IS NOT NULL AND TRIM(p.email_address) <> '')`

// OwnerParticipantIDsSQL selects participants matching identities from any account.
func OwnerParticipantIDsSQL() string {
	return `SELECT p.id FROM account_identities ai JOIN participants p ON ` + ownerEmailMatch("p.email_address", "ai.address") + `
	UNION
	SELECT pi.participant_id FROM account_identities ai JOIN participant_identifiers pi ON ` +
		ownerIdentifierMatch("pi.identifier_type", "pi.identifier_value", "ai.address", identifierWithoutPrimaryEmail)
}

// senderOwnerFallback matches a sender through its primary email, or through
// email identifiers only when it has no primary email. Placeholder
// expressions bind sender, source, sender, source.
func senderOwnerFallback(senderExpr, sourceExpr string) string {
	// Concatenation keeps SQLite from scanning the email index for every
	// participant with an address instead of looking this one up by ID.
	return `EXISTS (
	  SELECT 1
	  FROM account_identities ai
	  JOIN participants p ON p.id = ` + senderExpr + `
	  WHERE ai.source_id = ` + sourceExpr + `
	    AND ` + ownerEmailMatch("(p.email_address || '')", "ai.address") + `
	)
	OR EXISTS (
	  SELECT 1
	  FROM account_identities ai
	  JOIN participant_identifiers pi ON pi.participant_id = ` + senderExpr + `
	  WHERE ai.source_id = ` + sourceExpr + `
	    AND ` + ownerIdentifierMatch("pi.identifier_type", "pi.identifier_value", "ai.address", identifierWithoutPrimaryEmail) + `
	)`
}

const usableFromEnvelope = `mr.recipient_type = 'from' AND mr.email_address IS NOT NULL AND TRIM(mr.email_address) <> ''`

// messageIdentityAttributionMatch derives identity_is_from_me for one
// messages row. A non-empty 'from' envelope snapshot is authoritative: the
// sender's current participant aliases cannot reclassify that message after a
// participant merge. Legacy rows without an envelope use the sender's primary
// email and identifier rows with the same per-type case rules as identity
// matching. Envelope snapshots only contain email addresses, so non-email
// identities use the legacy fallback.
var messageIdentityAttributionMatch = fmt.Sprintf(`(
	EXISTS (
	  SELECT 1
	  FROM account_identities ai
	  JOIN message_recipients mr ON mr.message_id = messages.id
	  WHERE ai.source_id = messages.source_id
	    AND mr.recipient_type = 'from'
	    AND %s
	)
	OR (
	  NOT EXISTS (
	    SELECT 1
	    FROM message_recipients mr
	    WHERE mr.message_id = messages.id
	      AND `+usableFromEnvelope+`
	  )
	  AND (%s)
	)
)`, ownerEmailMatch("mr.email_address", "ai.address"), senderOwnerFallback("messages.sender_id", "messages.source_id"))

const messageSourceAttribution = `COALESCE(source_is_from_me, FALSE)`

// The scope predicate selects the rows; every refresh applies the same ownership rules.
var messageAttributionUpdate = fmt.Sprintf(`
	UPDATE messages
	SET identity_is_from_me = %[2]s,
	    is_from_me = (%[1]s OR %[2]s)
	WHERE %%s
	  AND (
	    identity_is_from_me <> %[2]s
	    OR is_from_me IS NULL
	    OR is_from_me <> (%[1]s OR %[2]s)
	  )
`, messageSourceAttribution, messageIdentityAttributionMatch)

func refreshSourceMessageAttributionContext(
	ctx context.Context,
	q contextQuerier,
	sourceID int64,
) error {
	_, err := q.ExecContext(ctx, fmt.Sprintf(messageAttributionUpdate, `source_id = ?`), sourceID)
	if err != nil {
		return fmt.Errorf("refresh source message attribution: %w", err)
	}
	return nil
}

func refreshParticipantMessageAttributionContext(
	ctx context.Context,
	q contextQuerier,
	participantIDs ...int64,
) error {
	ids := make([]int64, 0, len(participantIDs))
	for _, participantID := range participantIDs {
		if participantID != 0 {
			ids = append(ids, participantID)
		}
	}
	if len(ids) == 0 {
		return nil
	}

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, participantID := range ids {
		args[i] = participantID
	}
	_, err := q.ExecContext(ctx, fmt.Sprintf(messageAttributionUpdate, `sender_id IN (`+placeholders+`)`), args...)
	if err != nil {
		return fmt.Errorf("refresh participant message attribution: %w", err)
	}
	return nil
}

const identityEnvelopeSelection = `
	SELECT mr.message_id FROM message_recipients mr CROSS JOIN messages m
	WHERE m.id = mr.message_id AND m.source_id = ?
	  AND mr.recipient_type = 'from' AND LOWER(mr.email_address) IN (%s)
`

// Unary plus keeps SQLite on the sender index without statistics or with large chunks.
const identitySenderSelection = `
	SELECT m.id FROM messages m
	WHERE +m.source_id = ? AND m.sender_id IN (%s)
	  AND NOT EXISTS (
	      SELECT 1 FROM message_recipients mr
	      WHERE mr.message_id = m.id
	        AND ` + usableFromEnvelope + `
	  )
`

// Only changed addresses affect envelopes and legacy senders; other messages keep their attribution.
func refreshIdentityMessageAttributionContext(
	ctx context.Context,
	tx *loggedTx,
	sourceID int64,
	addresses []string,
	excludeSourceMessageID string,
) error {
	messageIDs := make(map[int64]struct{})
	scanID := func(rows *sqltrace.Rows) error {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		messageIDs[id] = struct{}{}
		return nil
	}
	// Database case folding must match messageIdentityAttributionMatch.
	if err := queryInChunksWithValueExprContext(ctx, tx, addresses, []any{sourceID}, identityEnvelopeSelection, "LOWER(?)", scanID); err != nil {
		return fmt.Errorf("resolve identity envelope messages: %w", err)
	}
	participants, err := participantIDsForAddressesContext(ctx, tx, addresses)
	if err != nil {
		return err
	}
	if err := queryInChunksContext(ctx, tx, participants, []any{sourceID}, identitySenderSelection, scanID); err != nil {
		return fmt.Errorf("resolve legacy identity sender messages: %w", err)
	}
	ids := make([]int64, 0, len(messageIDs))
	for id := range messageIDs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	update := fmt.Sprintf(messageAttributionUpdate, `(? = '' OR source_message_id <> ?) AND id IN (%s)`)
	if err := execInChunksContext(ctx, tx, ids, []any{excludeSourceMessageID, excludeSourceMessageID}, update); err != nil {
		return fmt.Errorf("refresh identity message attribution: %w", err)
	}
	return nil
}

// refreshMessageAttributionWith recomputes one message's identity attribution
// against its final recipient rows. persistMessageWith calls it after
// replacing recipients because the attribution CTE inside the message upsert
// runs before this transaction writes the 'from' envelope snapshot: a
// confirmed identity represented only there — the shape a participant merge
// leaves behind — would otherwise persist as unattributed, and re-persisting
// an already-repaired message would clear the flag its envelope had earned.
// The change guard keeps the common agreeing case write-free, so it fires no
// last_modified triggers.
func refreshMessageAttributionWith(q querier, messageID int64) error {
	_, err := q.Exec(fmt.Sprintf(messageAttributionUpdate, `id = ?`), messageID)
	if err != nil {
		return fmt.Errorf("refresh message attribution: %w", err)
	}
	return nil
}

// PersistMessage atomically stores a message and its requested related
// snapshots in one transaction. Existing email callers persist body, raw MIME,
// recipients, and labels; non-email callers can additionally include
// conversation state, metadata, provider raw data, and FTS.
func (s *Store) PersistMessage(data *MessagePersistData) (int64, error) {
	return s.PersistMessageContext(context.Background(), data)
}

// PersistMessageContext is the request-aware form of PersistMessage. Every
// statement in the transaction observes ctx, and cancellation rolls the full
// message snapshot back.
func (s *Store) PersistMessageContext(ctx context.Context, data *MessagePersistData) (int64, error) {
	if data == nil || data.Message == nil {
		return 0, errors.New("persist message requires a message")
	}
	return s.persistMessageWithParticipantsTransaction(
		ctx, attributionLockForMessage(data.Message.SourceID, data.Message.MessageType),
		nil, nil, func([]int64) *MessagePersistData { return data }, nil,
		s.persistMessageSnapshotAfter,
	)
}

func (s *Store) persistMessageSnapshotAfter(ctx context.Context, tx *loggedTx, data *MessagePersistData, id int64) error {
	q := boundQuerier{ctx: ctx, q: tx}
	if len(data.EmlxLedger) != 0 {
		if err := s.putEmlxLedgerItems(q, data.Message.SourceID, data.EmlxLedger); err != nil {
			return err
		}
	}
	if data.MIMEAttachmentReplacement != nil {
		if err := s.persistAttachmentSnapshotWith(q, id, data.MIMEAttachmentReplacement); err != nil {
			return err
		}
	}
	if len(data.Attachments) > 0 {
		for _, attachment := range data.Attachments {
			attachment = attachment.Normalized()
			if err := attachment.validate(); err != nil {
				return err
			}
			if err := s.upsertAttachmentRecord(q, id, attachment); err != nil {
				return err
			}
		}
		if err := recomputeMessageAttachmentStatsWith(q, id); err != nil {
			return err
		}
	}
	if data.Reactions != nil {
		added, err := s.replaceReactionsWith(ctx, tx, id, *data.Reactions)
		if err != nil {
			return err
		}
		data.ReactionsAdded = added
	}
	if data.Edited {
		return setMessageEditedStateWith(q, id, true)
	}
	return nil
}

// PersistMessagesContext stores each snapshot as PersistMessageContext does,
// all in one transaction: cancellation or any failure rolls the whole batch
// back.
func (s *Store) PersistMessagesContext(ctx context.Context, batch []*MessagePersistData) ([]int64, error) {
	var lock attributionLock
	for _, data := range batch {
		if data == nil || data.Message == nil {
			return nil, errors.New("persist message requires a message")
		}
		s.cleanPostgresMessage(data)
		lock.Sources = append(lock.Sources,
			attributionLockForMessage(data.Message.SourceID, data.Message.MessageType).Sources...)
	}
	ids := make([]int64, len(batch))
	calendarRaws := make([][]byte, len(batch))
	txCtx := ctx
	if s.IsPostgreSQL() && canBatchPersistMessagesPG(batch) {
		txCtx = withPGManualTxContext(ctx)
	}
	err := s.withAttributionPolicyRetryTxContext(txCtx, lock, func(tx *loggedTx) error {
		clear(ids)
		clear(calendarRaws)
		if s.IsPostgreSQL() && canBatchPersistMessagesPG(batch) {
			batchIDs, handled, err := s.persistMessagesBatchPG(ctx, tx, batch)
			if err != nil {
				return err
			}
			if handled {
				copy(ids, batchIDs)
				return nil
			}
		}
		for i, data := range batch {
			id, err := s.persistMessageWithParticipantsTx(
				ctx, tx, nil, nil, func([]int64) *MessagePersistData { return data }, nil, s.persistMessageSnapshotAfter,
			)
			if err != nil {
				return fmt.Errorf("persist message %s: %w", data.Message.SourceMessageID, err)
			}
			ids[i], calendarRaws[i] = id, emailCalendarRaw(data)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i, raw := range calendarRaws {
		if raw != nil {
			s.deriveEmailCalendarAfterCommit(ctx, ids[i], raw)
		}
	}
	return ids, nil
}

// emailCalendarRaw returns the raw MIME whose calendar invites a committed
// email write derives, or nil when the write has none.
func emailCalendarRaw(data *MessagePersistData) []byte {
	if IsEmailMessageType(data.Message.MessageType) &&
		(data.RawFormat == "" || data.RawFormat == emailLinkageRawFormat) && hasCalendarToken(data.RawMIME) {
		return data.RawMIME
	}
	return nil
}

// RelayedFromRecipient preserves the transport sender for an attributed author.
func RelayedFromRecipient(from mime.Address, id int64) RecipientSet {
	return RecipientSet{Type: recipientTypeFrom, ParticipantIDs: []int64{id}, DisplayNames: []string{textutil.EnsureUTF8(from.Name)}, EmailAddresses: []string{from.Email}, IsRelayed: true}
}

func (s *Store) persistAttachmentSnapshotWith(q querier, messageID int64, replacement *[]AttachmentWrite) error {
	if err := s.replaceMIMEAttachmentsWith(q, messageID, replacement); err != nil {
		return fmt.Errorf("persist attachments: %w", err)
	}
	if err := recomputeMessageAttachmentStatsWith(q, messageID); err != nil {
		return fmt.Errorf("recompute attachment stats: %w", err)
	}
	return nil
}

// PersistMessageWithParticipantsContext resolves participants and persists the
// message snapshot in one request-aware transaction. build receives IDs in the
// same order as participants and must return the snapshot that references them.
func (s *Store) PersistMessageWithParticipantsContext(
	ctx context.Context,
	participants []ParticipantPersistData,
	build func(participantIDs []int64) *MessagePersistData,
) (int64, error) {
	if build == nil {
		return 0, errors.New("persist message requires a participant builder")
	}
	// The source is known only after build runs, so this entry locks none.
	// Meeting archives are the only caller and meeting rows are not derived.
	return s.persistMessageWithParticipantsTransaction(ctx, attributionLock{}, nil, participants, build, nil, nil)
}

// PersistRepairMessageWithParticipantsContext atomically replaces one
// provider-authoritative message snapshot after revalidating the exact archive
// identity. A nil MIMEAttachmentReplacement preserves current attachment rows;
// a non-nil empty replacement removes every MIME-owned row and keeps rows with
// provider source_attachment_id provenance.
func (s *Store) PersistRepairMessageWithParticipantsContext(
	ctx context.Context,
	expected MessageIdentityGuard,
	participants []ParticipantPersistData,
	build func(participantIDs []int64) *MessagePersistData,
) (int64, error) {
	if build == nil {
		return 0, errors.New("persist repair message requires a participant builder")
	}
	beforeParticipants := func(ctx context.Context, tx *loggedTx) error {
		var actual MessageIdentityGuard
		err := tx.QueryRowContext(ctx, `
			SELECT id, source_id, source_message_id
			FROM messages WHERE id = ?`+s.dialect.SelectForUpdate(), expected.ID,
		).Scan(&actual.ID, &actual.SourceID, &actual.SourceMessageID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("repair message identity guard mismatch: target id %d not found", expected.ID)
		}
		if err != nil {
			return fmt.Errorf("read repair message identity guard: %w", err)
		}
		if actual != expected {
			return fmt.Errorf(
				"repair message identity guard mismatch: expected (%d, %d, %q), found (%d, %d, %q)",
				expected.ID, expected.SourceID, expected.SourceMessageID,
				actual.ID, actual.SourceID, actual.SourceMessageID,
			)
		}
		return nil
	}
	prepare := func(ctx context.Context, tx *loggedTx, data *MessagePersistData) (*MessagePersistData, error) {
		if data == nil || data.Message == nil {
			return nil, errors.New("persist repair message requires a message")
		}
		if data.Message.SourceID != expected.SourceID ||
			data.Message.SourceMessageID != expected.SourceMessageID {
			return nil, fmt.Errorf(
				"repair message snapshot identity mismatch: expected source (%d, %q), got (%d, %q)",
				expected.SourceID, expected.SourceMessageID,
				data.Message.SourceID, data.Message.SourceMessageID,
			)
		}
		labelIDs, removed, err := ensureMessageLabelRefsWith(
			boundQuerier{ctx: ctx, q: tx}, expected.SourceID, data.LabelRefs,
			labelFlipsTx(ctx, tx, expected.SourceID),
		)
		if err != nil {
			return nil, fmt.Errorf("resolve repair message labels: %w", err)
		}
		if removed {
			if err := s.bumpDerivedDataRevisionContext(ctx, tx, true); err != nil {
				return nil, err
			}
		}
		prepared := *data
		prepared.LabelIDs = labelIDs
		prepared.PreserveLabels = false
		return &prepared, nil
	}
	afterPersist := func(ctx context.Context, tx *loggedTx, data *MessagePersistData, messageID int64) error {
		if messageID != expected.ID {
			return fmt.Errorf(
				"repair message identity guard mismatch: persistence returned id %d, expected %d",
				messageID, expected.ID,
			)
		}
		q := boundQuerier{ctx: ctx, q: tx}
		// Explicit repairs replace provider-authoritative headers as well as content.
		if _, err := q.Exec(`UPDATE messages SET rfc822_message_id = ? WHERE id = ?`,
			data.Message.RFC822MessageID, messageID); err != nil {
			return fmt.Errorf("replace repair message RFC Message-ID: %w", err)
		}
		if err := s.persistAttachmentSnapshotWith(q, messageID, data.MIMEAttachmentReplacement); err != nil {
			return err
		}
		return clearAttachmentRepairDeferrals(q, messageID)
	}
	messageID, err := s.persistMessageWithParticipantsTransaction(
		ctx, attributionLock{Sources: []int64{expected.SourceID}},
		beforeParticipants, participants, build, prepare, afterPersist,
	)
	if err != nil {
		return 0, err
	}
	return messageID, nil
}

type messagePersistBeforeParticipants func(context.Context, *loggedTx) error
type messagePersistPrepare func(context.Context, *loggedTx, *MessagePersistData) (*MessagePersistData, error)
type messagePersistAfter func(context.Context, *loggedTx, *MessagePersistData, int64) error

// persistMessageWithParticipantsTransaction opens the persist transaction
// through the attribution entry. lock names what the caller already knows
// before the transaction; phone participants need the exclusive identity lock.
func (s *Store) persistMessageWithParticipantsTransaction(
	ctx context.Context,
	lock attributionLock,
	beforeParticipants messagePersistBeforeParticipants,
	participants []ParticipantPersistData,
	build func(participantIDs []int64) *MessagePersistData,
	prepare messagePersistPrepare,
	afterPersist messagePersistAfter,
) (int64, error) {
	for _, participant := range participants {
		if participant.IdentifierType != "" || (participant.EmailAddress == "" && participant.PhoneNumber != "") {
			lock = attributionLock{Exclusive: true}
			break
		}
	}
	var messageID int64
	var calendarRaw []byte
	wrappedAfterPersist := func(ctx context.Context, tx *loggedTx, data *MessagePersistData, id int64) error {
		if afterPersist != nil {
			if err := afterPersist(ctx, tx, data, id); err != nil {
				return err
			}
		}
		calendarRaw = emailCalendarRaw(data)
		return nil
	}
	err := s.withAttributionPolicyRetryTxContext(ctx, lock, func(tx *loggedTx) error {
		var err error
		messageID, err = s.persistMessageWithParticipantsTx(
			ctx, tx, beforeParticipants, participants, build, prepare, wrappedAfterPersist,
		)
		return err
	})
	if err == nil && calendarRaw != nil {
		s.deriveEmailCalendarAfterCommit(ctx, messageID, calendarRaw)
	}
	return messageID, err
}

// persistMessageWithParticipantsTx applies the participant and message
// persistence steps to an existing transaction. Lifecycle owners use this to
// publish a message and their ownership row in one commit.
func (s *Store) persistMessageWithParticipantsTx(
	ctx context.Context,
	tx *loggedTx,
	beforeParticipants messagePersistBeforeParticipants,
	participants []ParticipantPersistData,
	build func([]int64) *MessagePersistData,
	prepare messagePersistPrepare,
	afterPersist messagePersistAfter,
) (int64, error) {
	var messageID int64
	if s.dialect.DriverName() != postgresDriverName {
		// Reserve SQLite's writer slot before any prior-state or related
		// snapshot reads. Otherwise a concurrent commit can leave this
		// deferred WAL transaction unable to upgrade to a writer.
		if _, err := tx.ExecContext(ctx, `UPDATE embedding_change_clock SET sequence = sequence WHERE singleton = 1`); err != nil {
			return 0, fmt.Errorf("lock message persistence: %w", err)
		}
	}
	hasPhoneParticipant := false
	for idx, participant := range participants {
		if participant.EmailAddress == "" && participant.PhoneNumber == "" && (participant.IdentifierType == "" || strings.TrimSpace(participant.IdentifierValue) == "") {
			return 0, fmt.Errorf("ensure participant %d: an identity is required", idx)
		}
		if participant.EmailAddress == "" {
			hasPhoneParticipant = true
		}
	}
	if hasPhoneParticipant {
		// Phone participants write participant_identifiers, which participant
		// merges rewrite under the identity lock. Take it before the directory
		// lock, the same order MergeParticipants uses.
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return 0, err
		}
	}
	if len(participants) > 1 || hasPhoneParticipant {
		// Participant merges take the directory lock before rewriting
		// message rows. Keep the same order when a repair's preflight
		// callback locks its target message for identity revalidation.
		if err := s.lockParticipantDirectoryMutationTxContext(ctx, tx); err != nil {
			return 0, err
		}
	}
	if beforeParticipants != nil {
		if err := beforeParticipants(ctx, tx); err != nil {
			return 0, err
		}
	}
	q := boundQuerier{ctx: ctx, q: tx}
	participantIDs := make([]int64, len(participants))
	participantInserted := false
	for idx, participant := range participants {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var participantID int64
		var err error
		if participant.IdentifierType != "" {
			participantID, err = s.ensureParticipantByIdentifierTx(ctx, tx, participant.IdentifierType, participant.IdentifierValue, participant.DisplayName)
		} else if participant.EmailAddress == "" {
			participantID, _, err = s.ensureParticipantByPhoneTx(
				ctx, tx, participant.PhoneNumber, participant.DisplayName, PhoneIdentifierType,
			)
		} else {
			participantID, err = ensureParticipantWith(
				q,
				s.dialect,
				participant.EmailAddress,
				participant.DisplayName,
				participant.Domain,
				func() error {
					participantInserted = true
					return nil
				},
			)
		}
		if err != nil {
			return 0, fmt.Errorf("ensure participant %d: %w", idx, err)
		}
		participantIDs[idx] = participantID
	}
	if participantInserted {
		if err := s.bumpParticipantDisplayNameRevisionContext(ctx, tx); err != nil {
			return 0, err
		}
	}

	if err := ctx.Err(); err != nil {
		return 0, err
	}
	data := build(participantIDs)
	if data == nil || data.Message == nil {
		return 0, errors.New("persist message requires a message")
	}
	s.cleanPostgresMessage(data)
	if prepare != nil {
		var err error
		data, err = prepare(ctx, tx, data)
		if err != nil {
			return 0, err
		}
	}
	if err := s.requireSyncSource(data.Message.SourceID); err != nil {
		return 0, err
	}
	id, err := s.persistMessageWith(ctx, tx, data)
	if err != nil {
		return 0, err
	}
	if data.SyncRunItem != nil {
		if err := s.recordSyncRunItemWith(ctx, tx, *data.SyncRunItem); err != nil {
			return 0, err
		}
	}
	if afterPersist != nil {
		if err := afterPersist(ctx, tx, data, id); err != nil {
			return 0, err
		}
	}
	messageID = id
	return messageID, nil
}

func (s *Store) persistMessageWith(
	ctx context.Context,
	tx *loggedTx,
	data *MessagePersistData,
) (int64, error) {
	if data == nil || data.Message == nil {
		return 0, errors.New("persist message requires a message")
	}
	q := boundQuerier{ctx: ctx, q: tx}
	message := data.Message
	if data.Conversation != nil {
		conversationID, err := ensureConversationWithTypePolicy(
			q, s.dialect, data.Message.SourceID,
			s.indexableThreadKey(data.Conversation.SourceConversationID),
			data.Conversation.ConversationType,
			data.Conversation.Title,
			data.Conversation.PreserveExistingType,
		)
		if err != nil {
			return 0, fmt.Errorf("ensure conversation: %w", err)
		}
		if data.Conversation.Participants != nil {
			if data.Conversation.PreserveExistingParticipants {
				if err := mergeConversationParticipantsWith(q, s.dialect, conversationID, data.Conversation.Participants); err != nil {
					return 0, fmt.Errorf("merge conversation participants: %w", err)
				}
			} else if err := replaceConversationParticipantsTx(
				ctx, tx, s.dialect, conversationID, data.Conversation.Participants,
			); err != nil {
				return 0, fmt.Errorf("replace conversation participants: %w", err)
			}
		}
		messageCopy := *data.Message
		messageCopy.ConversationID = conversationID
		message = &messageCopy
	}

	messageID, inserted, priorType, err := s.upsertMessageWith(ctx, tx, message)
	if err != nil {
		return 0, fmt.Errorf("upsert message: %w", err)
	}
	if data.Delivery != nil {
		if err := setMessageDeliveryEvidenceWith(q, messageID, *data.Delivery); err != nil {
			return 0, fmt.Errorf("set delivery evidence: %w", err)
		}
	}
	if data.Metadata != nil {
		if err := setMessageMetadataWith(q, s.dialect, messageID, *data.Metadata); err != nil {
			return 0, fmt.Errorf("set metadata: %w", err)
		}
	}
	if data.References != nil {
		if s.dialect.DriverName() != postgresDriverName {
			if _, err := q.Exec(`INSERT INTO cache_related_change_journal (dataset, message_id) VALUES ('message_records', ?)`, messageID); err != nil {
				return 0, fmt.Errorf("journal imported records: %w", err)
			}
		}
		if err := replaceMessageReferences(q, messageID, *data.References); err != nil {
			return 0, fmt.Errorf("replace message references: %w", err)
		}
	}

	if err := upsertMessageBody(
		q, s.dialect, s.FTS5Available(), messageID, data.BodyText, data.BodyHTML, inserted,
	); err != nil {
		return 0, fmt.Errorf("upsert body: %w", err)
	}

	if len(data.RawMIME) > 0 {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		rawFormat := data.RawFormat
		if rawFormat == "" {
			rawFormat = "mime"
		}
		var rawErr error
		if data.ClearRawHistory {
			rawErr = persistRaw(q, messageID, data.RawMIME, rawFormat, true)
		} else {
			rawErr = upsertEmailRaw(q, messageID, data.RawMIME, rawFormat)
		}
		if rawErr != nil {
			return 0, fmt.Errorf("upsert raw: %w", rawErr)
		}
		// Only email has linkage, so other message types skip the refresh's lookups.
		if IsEmailMessageType(message.MessageType) {
			input := emailLinkageForRaw(rawFormat, data.RawMIME)
			input.emailChecked = true
			if _, err := s.refreshEmailLinkageTx(ctx, tx, messageID, input); err != nil {
				return 0, fmt.Errorf("refresh email linkage: %w", err)
			}
		}
	}

	// A new message already has its room's incremental hint from the upsert.
	for _, rs := range data.Recipients {
		change, err := s.replaceMessageRecipientsTx(ctx, tx, messageID, rs, inserted)
		if err != nil {
			return 0, fmt.Errorf("store %s recipients: %w", rs.Type, err)
		}
		if !inserted {
			if err := markRecipientActivityChangeWith(q, message.ConversationID, messageID, change); err != nil {
				return 0, fmt.Errorf("mark conversation policy dirty after %s recipients: %w", rs.Type, err)
			}
		}
	}

	// A newly inserted message without a caller-forced identity flag or usable
	// 'from' envelope already received its final attribution from upsertMessageWith.
	if !inserted || message.IdentityDerivedIsFromMe || hasUsableFromEnvelope(data.Recipients) {
		if err := refreshMessageAttributionWith(q, messageID); err != nil {
			return 0, err
		}
	}

	if (!inserted && activityrecord.IsMeetingMessageType(priorType)) || activityrecord.IsMeetingMessageType(message.MessageType) {
		if err := s.refreshMeetingProjectionWith(ctx, tx, messageID); err != nil {
			return 0, err
		}
	}
	if (!inserted && priorType == messageTypeCalendarEvent) || message.MessageType == messageTypeCalendarEvent {
		if err := s.refreshCalendarEventProjectionWith(ctx, tx, messageID); err != nil {
			return 0, err
		}
	}

	if !data.PreserveLabels {
		if err := replaceMessageLabelsTx(q, messageID, data.LabelIDs); err != nil {
			return 0, fmt.Errorf("store labels: %w", err)
		}
	}
	if (!inserted && (IsEmailMessageType(priorType) || priorType == messageTypeCalendarEvent)) ||
		IsEmailMessageType(message.MessageType) || message.MessageType == messageTypeCalendarEvent {
		delivery := deliveryInput{}
		switch {
		case len(data.RawMIME) > 0 && (data.RawFormat == "" || data.RawFormat == "mime"):
			delivery = deliveryFromMIME(data.RawMIME)
		case len(data.RawMIME) > 0:
			// A non-MIME payload replaced any stored MIME, so its delivery
			// evidence is gone.
			delivery = deliveryInput{parsed: &emailattribution.Headers{}}
		}
		if err := s.refreshAccountAttributionAfterWriteTx(ctx, tx, messageID, delivery); err != nil {
			return 0, err
		}
	}
	if s.FTS5Available() {
		var fts *FTSDoc
		if data.FTS != nil {
			doc := *data.FTS
			doc.MessageID = messageID
			if inserted {
				doc.voiceLoaded = true
			}
			fts = &doc
		} else if data.IndexStoredFTS {
			row, err := s.loadDerivedEmailText(q, messageID)
			if err != nil {
				return 0, fmt.Errorf("load stored message for search: %w", err)
			}
			row.fts.Body = row.body
			fts = &row.fts
		}
		if fts != nil {
			var ftsErr error
			if s.IsPostgreSQL() && data.FTS != nil && inserted && !ftsDocMayOverflowPG(*fts) {
				ftsErr = s.dialect.FTSUpsert(q, *fts)
			} else {
				_, ftsErr = s.upsertFTSOrUnsearchable(q, *fts)
			}
			if ftsErr != nil {
				if !s.IsPostgreSQL() && data.OnFTSError != nil {
					if ftsErr = data.OnFTSError(ftsErr); ftsErr != nil {
						return 0, fmt.Errorf("upsert fts: %w", ftsErr)
					}
				} else {
					return 0, fmt.Errorf("upsert fts: %w", ftsErr)
				}
			}
		}
	}
	return messageID, nil
}

func setMessageDeliveryEvidenceWith(q querier, messageID int64, evidence MessageDeliveryEvidence) error {
	if !evidence.DeliveredAt.Valid && !evidence.IsDelivered.Valid {
		return nil
	}
	_, err := q.Exec(`
		UPDATE messages SET
			delivered_at = CASE WHEN ? THEN ? ELSE delivered_at END,
			is_delivered = CASE WHEN ? THEN ? ELSE is_delivered END
		WHERE id = ?
	`,
		evidence.DeliveredAt.Valid, evidence.DeliveredAt,
		evidence.IsDelivered.Valid, evidence.IsDelivered,
		messageID,
	)
	return err
}

// Participant represents a person in the participants table.
type Participant struct {
	ID           int64
	EmailAddress sql.NullString
	DisplayName  sql.NullString
	Domain       sql.NullString
}

// EnsureParticipant gets or creates a participant by email. Atomic via
// INSERT … ON CONFLICT … DO NOTHING followed by an in-transaction lookup,
// so two goroutines (or two processes against PostgreSQL) cannot race
// between a SELECT-empty and the follow-up INSERT and both succeed — one
// would otherwise lose to the unique constraint on (email_address) with a
// 23505 error. Display name and domain are left untouched on conflict to
// preserve any hand-edited values.
func (s *Store) EnsureParticipant(email, displayName, domain string) (int64, error) {
	return s.EnsureParticipantContext(context.Background(), email, displayName, domain)
}

// EnsureParticipantContext is the request-aware form of EnsureParticipant.
func (s *Store) EnsureParticipantContext(
	ctx context.Context,
	email,
	displayName,
	domain string,
) (int64, error) {
	var id int64
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		var err error
		id, err = ensureParticipantWith(
			boundQuerier{ctx: ctx, q: tx},
			s.dialect,
			email,
			displayName,
			domain,
			func() error {
				return s.bumpParticipantDisplayNameRevisionContext(ctx, tx)
			},
		)
		return err
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

func ensureParticipantWith(
	q querier,
	dialect Dialect,
	email,
	displayName,
	domain string,
	onInsert func() error,
) (int64, error) {
	// Keep the resolved parent alive until message persistence commits,
	// without blocking the foreign-key checks of a concurrent chat refresh.
	lockClause := ""
	if dialect.DriverName() == postgresDriverName {
		lockClause = " FOR KEY SHARE"
	}
	// ON CONFLICT must mirror the partial unique index on
	// participants(email_address) WHERE email_address IS NOT NULL — both
	// PG and SQLite require the WHERE clause on the conflict target to
	// match the partial index exactly. INSERT ... DO NOTHING lets us use
	// RowsAffected to distinguish an actual insert from an idempotent retry.
	for range 3 {
		result, err := q.Exec(fmt.Sprintf(`
			INSERT INTO participants (email_address, display_name, domain, created_at, updated_at)
			VALUES (?, ?, ?, %s, %s)
			ON CONFLICT (email_address) WHERE email_address IS NOT NULL
				DO NOTHING
		`, dialect.Now(), dialect.Now()), email, displayName, domain)
		if err != nil {
			return 0, err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("check participant insert: %w", err)
		}
		if inserted > 0 && onInsert != nil {
			if err := onInsert(); err != nil {
				return 0, err
			}
		}
		var id int64
		err = q.QueryRow(
			`SELECT id FROM participants WHERE email_address = ?`+lockClause,
			email,
		).Scan(&id)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		// PostgreSQL does not retain a row lock after ON CONFLICT DO NOTHING.
		// A concurrent participant merge can therefore delete the conflicting
		// row before the SELECT. Retry so the ensure recreates the row instead
		// of leaking that transient gap to callers.
	}
	return 0, fmt.Errorf("ensure participant %q after concurrent deletion", email)
}

// EnsureParticipantsBatch gets or creates participants in batch.
// Returns a map of email -> participant ID.
func (s *Store) EnsureParticipantsBatch(ctx context.Context, addresses []mime.Address) (map[string]int64, error) {
	if len(addresses) == 0 {
		return make(map[string]int64), nil
	}

	result := make(map[string]int64)
	unique := make(map[string]mime.Address, len(addresses))
	for _, addr := range addresses {
		if addr.Email == "" {
			continue
		}
		if _, exists := unique[addr.Email]; !exists {
			unique[addr.Email] = addr
		}
	}
	if len(unique) == 0 {
		return result, nil
	}
	emails := make([]string, 0, len(unique))
	for email := range unique {
		emails = append(emails, email)
	}
	sort.Strings(emails)

	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockParticipantDirectoryMutationTxContext(
			ctx, tx,
		); err != nil {
			return err
		}
		inserted := false
		for _, email := range emails {
			addr := unique[email]
			id, err := ensureParticipantWith(
				boundQuerier{ctx: ctx, q: tx}, s.dialect, addr.Email, addr.Name, addr.Domain,
				func() error {
					inserted = true
					return nil
				},
			)
			if err != nil {
				return err
			}
			result[email] = id
		}
		if inserted {
			return s.bumpParticipantDisplayNameRevisionContext(ctx, tx)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ReplaceMessageRecipients replaces all recipients for a message atomically.
func (s *Store) ReplaceMessageRecipients(messageID int64, recipientType string, participantIDs []int64, displayNames []string) error {
	return s.ReplaceMessageRecipientsContext(context.Background(), messageID, recipientType, participantIDs, displayNames)
}

// ReplaceMessageRecipientsContext honors cancellation during ReplaceMessageRecipients.
func (s *Store) ReplaceMessageRecipientsContext(ctx context.Context, messageID int64, recipientType string, participantIDs []int64, displayNames []string) error {
	return s.ReplaceMessageRecipientSetContext(ctx, messageID, RecipientSet{
		Type: recipientType, ParticipantIDs: participantIDs, DisplayNames: displayNames,
	})
}

// ReplaceMessageRecipientSetContext replaces one recipient type while
// retaining the envelope addresses supplied by the source.
func (s *Store) ReplaceMessageRecipientSetContext(ctx context.Context, messageID int64, recipients RecipientSet) error {
	return s.withMessageAttributionTxContext(ctx, messageID, func(tx *loggedTx) error {
		if err := s.lockMessageForRecipientWrite(boundQuerier{ctx: ctx, q: tx}, messageID); err != nil {
			return err
		}
		if err := s.requireSyncMessageSourceTx(boundQuerier{ctx: ctx, q: tx}, messageID); err != nil {
			return err
		}
		change, err := s.replaceMessageRecipientsTx(ctx, tx, messageID, recipients, false)
		if err != nil {
			return err
		}
		if recipients.Type == recipientTypeFrom {
			// 'from' rows are attribution input: the message upsert's CTE could not
			// see the envelope rows this call just replaced, and importers on this
			// granular path never reach persistMessageWith's final recompute.
			if err := refreshMessageAttributionWith(boundQuerier{ctx: ctx, q: tx}, messageID); err != nil {
				return err
			}
		}
		if _, err := s.refreshAccountAttributionTx(ctx, tx, messageID, deliveryInput{}); err != nil {
			return err
		}
		if change == recipientActivityUnchanged {
			return nil
		}
		q := boundQuerier{ctx: ctx, q: tx}
		var room sql.NullInt64
		if err := q.QueryRow(`SELECT conversation_id FROM messages WHERE id=?`, messageID).Scan(&room); err != nil {
			return err
		}
		return markRecipientActivityChangeWith(q, room.Int64, messageID, change)
	})
}

func (s *Store) lockMessageForRecipientWrite(q querier, messageID int64) error {
	if lockSQL := s.dialect.RowWriterLockSQL("messages", "sender_id"); lockSQL != "" {
		if _, err := q.Exec(lockSQL, messageID); err != nil {
			return fmt.Errorf("lock message %d for recipient write: %w", messageID, err)
		}
	}
	var lockedID int64
	if err := q.QueryRow(`
		SELECT id FROM messages WHERE id = ?
	`+s.dialect.SelectForUpdate(), messageID).Scan(&lockedID); err != nil {
		return fmt.Errorf("lock message %d for recipient write: %w", messageID, err)
	}
	return nil
}

// recipientActivityChange says how a message's sender or mention set changed.
// Only a withdrawal can lower a room's activity.
type recipientActivityChange int

const (
	recipientActivityUnchanged recipientActivityChange = iota
	recipientActivityAdded
	recipientActivityWithdrawn
)

// markRecipientActivityChangeWith requests the rescan a recipient change
// needs. An addition can only raise activity, so a new-message scan that
// already covers messageID is enough; a withdrawal needs a full rescan.
func markRecipientActivityChangeWith(q querier, conversationID, messageID int64, change recipientActivityChange) error {
	switch change {
	case recipientActivityAdded:
		return markConversationPolicyMessageMutationDirtyWith(q, conversationID, messageID)
	case recipientActivityWithdrawn:
		return markConversationPolicyActivityDirtyWith(q, conversationID)
	default:
		return nil
	}
}

// replaceMessageRecipientsTx reports how the sender or mention set changed.
// A newly inserted message has no rows to compare or delete. Other rooms'
// contexts name participants from these rows, so a changed set invalidates them.
func (s *Store) replaceMessageRecipientsTx(ctx context.Context, tx *loggedTx, messageID int64, rs RecipientSet, inserted bool) (recipientActivityChange, error) {
	q := boundQuerier{ctx: ctx, q: tx}
	recipients := normalizedMessageRecipients(rs)
	var existing []messageRecipientRow
	if !inserted {
		var err error
		existing, err = loadMessageRecipientRowsTx(ctx, tx, messageID, rs.Type)
		if err != nil {
			return recipientActivityUnchanged, err
		}
		if sameMessageRecipientRows(existing, recipients) {
			return recipientActivityUnchanged, nil
		}
		if _, err := q.Exec(`
		DELETE FROM message_recipients WHERE message_id = ? AND recipient_type = `+textParam+`
	`, messageID, rs.Type); err != nil {
			return recipientActivityUnchanged, err
		}
	}

	change := recipientActivityUnchanged
	if rs.Type == recipientTypeFrom || rs.Type == "mention" {
		change = recipientActivityChangeOf(existing, recipients)
	}
	if err := s.invalidateMessageRecipientEvidenceTx(ctx, tx, messageID, existing, recipients); err != nil {
		return recipientActivityUnchanged, err
	}

	if len(recipients) == 0 {
		return change, nil
	}
	if !inserted {
		if err := enqueueChatMembersForMessage(q, messageID); err != nil {
			return recipientActivityUnchanged, err
		}
	}
	return change, insertMessageRecipientRowsTx(q, messageID, rs.Type, recipients)
}

// invalidateMessageRecipientEvidenceTx skips the check for a message that is
// not live and Full, since no context can show its recipient rows.
func (s *Store) invalidateMessageRecipientEvidenceTx(ctx context.Context, tx *loggedTx, messageID int64, before, after []messageRecipientRow) error {
	visible, err := s.liveFullMessageIDs(ctx, tx, []int64{messageID})
	if err != nil || len(visible) == 0 {
		return err
	}
	return s.invalidateRecipientEvidenceTx(ctx, tx, before, after)
}

// liveFullMessageIDs returns the given messages that are live and Full.
func (s *Store) liveFullMessageIDs(ctx context.Context, tx *loggedTx, ids []int64) (map[int64]struct{}, error) {
	where := `FROM messages m WHERE ` + FullMessageWhere("m") + ` AND ` + LiveMessagesWhere("m", true) + ` AND m.id `
	query, args := where+`= ANY(?::bigint[])`, []any{ids}
	if !s.IsPostgreSQL() {
		query, args = where+`IN (`+sqlPlaceholders(len(ids))+`)`, make([]any, len(ids))
		for i, id := range ids {
			args[i] = id
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT m.id `+query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	visible := make(map[int64]struct{}, len(ids))
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		visible[id] = struct{}{}
	}
	return visible, rows.Err()
}

// Start from the participant's rows and look up each message by ID. A plain
// or CROSS JOIN can walk every message when statistics record the table as
// empty. OFFSET 0 keeps SQLite from turning the EXISTS into a join.
func recipientSupportQuery(column string) string {
	return `SELECT NOT EXISTS (
		SELECT 1 FROM message_recipients r
		WHERE r.participant_id = ` + bigintParam + ` AND ` + column + ` = ` + textParam + `
		  AND EXISTS (
			SELECT 1 FROM messages m WHERE m.id = r.message_id
			  AND ` + FullMessageWhere("m") + ` AND ` + LiveMessagesWhere("m", true) + `
			LIMIT 1 OFFSET 0))`
}

// invalidateRecipientEvidenceTx rebuilds the contexts a recipient change can
// alter. A room's context shows a participant's name or address only while a
// live Full message's recipient row carries it, so a row matters only when it
// adds or removes the last such support. Call it with the old rows deleted
// and the new rows not yet inserted.
func (s *Store) invalidateRecipientEvidenceTx(ctx context.Context, tx *loggedTx, before, after []messageRecipientRow) error {
	var changed []int64
	for _, row := range symmetricRecipientRows(before, after) {
		for _, support := range []struct{ column, value string }{
			{"r.display_name", row.displayName},
			{"LOWER(r.email_address)", strings.ToLower(row.email)},
		} {
			if support.value == "" {
				continue
			}
			var unsupported bool
			if err := tx.QueryRowContext(ctx, recipientSupportQuery(support.column),
				row.participantID, support.value).Scan(&unsupported); err != nil {
				return err
			}
			if unsupported {
				changed = append(changed, row.participantID)
			}
		}
	}
	return s.invalidateContextualParticipantMessagesTx(ctx, tx, changed)
}

// symmetricRecipientRows lists the rows in one set but not the other,
// ignoring relay flags, which no context reads.
func symmetricRecipientRows(before, after []messageRecipientRow) []messageRecipientRow {
	type key struct {
		participantID int64
		name, email   string
	}
	counts := make(map[key]int)
	for _, row := range before {
		counts[key{row.participantID, row.displayName, row.email}]++
	}
	for _, row := range after {
		counts[key{row.participantID, row.displayName, row.email}]--
	}
	var out []messageRecipientRow
	for _, row := range slices.Concat(before, after) {
		if counts[key{row.participantID, row.displayName, row.email}] != 0 {
			out = append(out, row)
		}
	}
	return out
}

func insertMessageRecipientRowsTx(q boundQuerier, messageID int64, recipientType string, recipients []messageRecipientRow) error {
	return insertInChunks(q, chunkInsert{
		totalRows:    len(recipients),
		valuesPerRow: 6,
		prefix:       "INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name, email_address, is_relayed) VALUES ",
	}, func(start, end int) ([]string, []any) {
		values := make([]string, end-start)
		args := make([]any, 0, (end-start)*6)
		for i := start; i < end; i++ {
			values[i-start] = "(?, ?, ?, ?, ?, ?)"
			row := recipients[i]
			args = append(args, messageID, row.participantID, recipientType, row.displayName, nullIfEmpty(row.email), row.isRelayed)
		}
		return values, args
	})
}

func loadMessageRecipientRowsTx(ctx context.Context, tx *loggedTx, messageID int64, recipientType string) ([]messageRecipientRow, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT participant_id, COALESCE(display_name, ''), COALESCE(email_address, ''), COALESCE(is_relayed, FALSE)
		FROM message_recipients
		WHERE message_id = ? AND recipient_type = `+textParam+`
	`, messageID, recipientType)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []messageRecipientRow
	for rows.Next() {
		var row messageRecipientRow
		if err := rows.Scan(&row.participantID, &row.displayName, &row.email, &row.isRelayed); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func sameMessageRecipientRows(a, b []messageRecipientRow) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	counts := make(map[messageRecipientRow]int, len(a))
	for _, r := range a {
		counts[r]++
	}
	for _, r := range b {
		if counts[r] == 0 {
			return false
		}
		counts[r]--
	}
	return true
}

func recipientActivityChangeOf(before, after []messageRecipientRow) recipientActivityChange {
	type activityKey struct {
		participantID int64
		email         string
	}
	keys := func(rows []messageRecipientRow) map[activityKey]struct{} {
		set := make(map[activityKey]struct{}, len(rows))
		for _, r := range rows {
			set[activityKey{r.participantID, strings.ToLower(strings.TrimSpace(r.email))}] = struct{}{}
		}
		return set
	}
	old, next := keys(before), keys(after)
	for k := range old {
		if _, ok := next[k]; !ok {
			return recipientActivityWithdrawn
		}
	}
	if len(next) > len(old) {
		return recipientActivityAdded
	}
	return recipientActivityUnchanged
}

type messageRecipientRow struct {
	participantID int64
	displayName   string
	email         string
	isRelayed     bool
}

func normalizedMessageRecipients(rs RecipientSet) []messageRecipientRow {
	// Collapse duplicates within this set. The table holds at most one row
	// per (message_id, participant_id, recipient_type, normalized envelope
	// address) — idx_message_recipients_envelope — so an exact repeat in one
	// call (a calendar event listing the same attendee twice) is redundant
	// and would otherwise trip the unique index and abort the entire write,
	// while the same participant under two envelope aliases keeps one row
	// per alias. The first occurrence's display name wins per row.
	type recipientRowKey struct {
		participantID int64
		email         string
	}
	seen := make(map[recipientRowKey]struct{}, len(rs.ParticipantIDs))
	rows := make([]messageRecipientRow, 0, len(rs.ParticipantIDs))
	for i, pid := range rs.ParticipantIDs {
		email := ""
		if i < len(rs.EmailAddresses) {
			email = rs.EmailAddresses[i]
		}
		key := recipientRowKey{participantID: pid, email: strings.ToLower(email)}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		name := ""
		if i < len(rs.DisplayNames) {
			name = rs.DisplayNames[i]
		}
		rows = append(rows, messageRecipientRow{pid, name, email, rs.IsRelayed})
	}

	return rows
}

// MessageRecipientsMatchContext compares the snapshots replaced by the supplied roles.
func (s *Store) MessageRecipientsMatchContext(ctx context.Context, messageID int64, sets []RecipientSet) (bool, error) {
	want := make(map[string][]messageRecipientRow, len(sets))
	for _, set := range sets {
		want[set.Type] = normalizedMessageRecipients(set)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT recipient_type, participant_id, COALESCE(display_name, ''), COALESCE(email_address, ''), is_relayed FROM message_recipients WHERE message_id = ? ORDER BY id`, messageID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	got := make(map[string][]messageRecipientRow, len(want))
	for rows.Next() {
		var role string
		var row messageRecipientRow
		if err := rows.Scan(&role, &row.participantID, &row.displayName, &row.email, &row.isRelayed); err != nil {
			return false, err
		}
		if _, supplied := want[role]; supplied {
			got[role] = append(got[role], row)
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for role, expected := range want {
		if !slices.Equal(got[role], expected) {
			return false, nil
		}
	}
	return true, nil
}

// Label represents a Gmail label.
type Label struct {
	ID            int64
	SourceID      sql.NullInt64
	SourceLabelID sql.NullString
	Name          string
	LabelType     sql.NullString
	SystemRole    sql.NullString
}

// LabelSystemRoleSent identifies a label whose provider metadata confirms it
// represents sent mail. It is deliberately independent of the display name.
const LabelSystemRoleSent = "sent"

// LabelSystemRoleDrafts identifies a label whose provider metadata confirms it
// holds unsent drafts.
const LabelSystemRoleDrafts = "drafts"

// EnsureLabel gets or creates a label, handling renames and ID changes.
// For batch operations prefer EnsureLabelsBatch which runs in a single
// transaction.
func (s *Store) EnsureLabel(
	ctx context.Context,
	sourceID int64,
	sourceLabelID, name, labelType string,
) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `
		SELECT l.id FROM labels l
		WHERE l.source_id = ? AND l.source_label_id = ? AND l.name = ? AND l.label_type = ?
		  AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_labels p WHERE p.label_id = l.id)
	`, sourceID, sourceLabelID, name, labelType).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	err = s.withAttributionTxContext(ctx, attributionLock{Sources: []int64{sourceID}}, func(tx *loggedTx) error {
		flips := labelFlipsTx(ctx, tx, sourceID)
		if err := flips.captureLabels([]string{sourceLabelID}, []string{name}); err != nil {
			return err
		}
		var removed bool
		var txErr error
		id, removed, txErr = ensureLabelWith(
			boundQuerier{ctx: ctx, q: tx}, sourceID, sourceLabelID, name, labelType, nil, flips,
		)
		if txErr != nil {
			return txErr
		}
		if removed {
			return s.bumpDerivedDataRevisionContext(ctx, tx, true)
		}
		return nil
	})
	return id, err
}

// ensureLabelWith is the core label-upsert logic, parameterised on the
// database handle so it works both standalone and inside a transaction.
// The handle is expected to be *loggedDB or *loggedTx so placeholder
// rebinding is applied automatically.
//
// Labels are identified by source_label_id (Gmail label ID) but have a
// UNIQUE constraint on (source_id, name). This function handles:
//   - Existing label found by source_label_id: updates name if renamed
//   - Name conflict with a deleted Gmail label (distinct non-empty
//     source_label_id on a Gmail source): removes the stale label and its
//     message associations so the new or renamed label does not inherit mail
//     from the deleted label
//   - Name conflict with an un-ID'd label (NULL/empty source_label_id, e.g.
//     from an import or source merge) or on non-Gmail sources: adopts or merges
//     the row in place by name
func ensureLabelWith(
	q querier,
	sourceID int64,
	sourceLabelID, name, labelType string,
	systemRole *string,
	flips *labelOutboundFlips,
) (int64, bool, error) {
	if err := preserveArchivedLabelName(q, sourceID, name); err != nil {
		return 0, false, err
	}
	// Look up by canonical identifier (Gmail label ID).
	var id int64
	var existingName string
	var existingType sql.NullString
	var existingRole sql.NullString
	err := q.QueryRow(`
		SELECT id, name, label_type, system_role FROM labels
		WHERE source_id = ? AND source_label_id = ?
	`, sourceID, sourceLabelID).Scan(&id, &existingName, &existingType, &existingRole)

	if err == nil {
		if existingName == name {
			if !existingType.Valid || existingType.String != labelType ||
				(systemRole != nil && !labelSystemRoleMatches(existingRole, *systemRole)) {
				if systemRole != nil {
					if _, err = q.Exec(`
						UPDATE labels SET label_type = ?, system_role = ?
						WHERE id = ?
					`, labelType, labelSystemRoleValue(*systemRole), id); err != nil {
						return 0, false, fmt.Errorf("update label type and role: %w", err)
					}
					return id, false, nil
				}
				if _, err = q.Exec(`
					UPDATE labels SET label_type = ?
					WHERE id = ?
				`, labelType, id); err != nil {
					return 0, false, fmt.Errorf("update label type: %w", err)
				}
			}
			return id, false, nil
		}
		// Label was renamed — update the name. If another row already claims
		// the target name, either drop it (a deleted Gmail label) or merge its
		// message-label associations into the canonical row.
		membershipsRemoved, err := mergeLabelByName(q, sourceID, name, id, flips)
		if err != nil {
			return 0, false, err
		}
		if systemRole != nil {
			if _, err = q.Exec(`
				UPDATE labels SET name = ?, label_type = ?, system_role = ?
				WHERE id = ?
			`, name, labelType, labelSystemRoleValue(*systemRole), id); err != nil {
				return 0, false, fmt.Errorf("update label name and role: %w", err)
			}
		} else if _, err = q.Exec(`
			UPDATE labels SET name = ?, label_type = ?
			WHERE id = ?
		`, name, labelType, id); err != nil {
			return 0, false, fmt.Errorf("update label name: %w", err)
		}
		return id, membershipsRemoved, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}

	// Not found by source_label_id. On Gmail, an existing row with this name
	// and a different non-empty provider ID belonged to a deleted Gmail label:
	// drop it and its stale memberships rather than attaching old mail to the
	// newly created label. Imported/merged rows without a provider ID are still
	// adopted in place below.
	membershipsRemoved := false
	if sourceLabelID != "" {
		var conflictID int64
		var conflictSourceLabelID sql.NullString
		err = q.QueryRow(`
			SELECT id, source_label_id FROM labels
			WHERE source_id = ? AND name = ?
		`, sourceID, name).Scan(&conflictID, &conflictSourceLabelID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, false, fmt.Errorf("find conflicting label: %w", err)
		}
		if err == nil && conflictSourceLabelID.Valid && conflictSourceLabelID.String != "" {
			isGmail, err := isGmailSource(q, sourceID)
			if err != nil {
				return 0, false, err
			}
			if isGmail {
				membershipsRemoved, err = dropDeletedGmailLabel(q, conflictID, flips)
				if err != nil {
					return 0, false, err
				}
			}
		}
	}

	// Upsert by name. Handles the case where a label with this name exists
	// from a previous import or with a NULL/empty source_label_id, or on
	// non-Gmail sources.
	if systemRole != nil {
		if _, err = q.Exec(`
			INSERT INTO labels (source_id, source_label_id, name, label_type, system_role)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(source_id, name) DO UPDATE SET
				source_label_id = excluded.source_label_id,
				label_type = excluded.label_type,
				system_role = excluded.system_role
		`, sourceID, sourceLabelID, name, labelType, labelSystemRoleValue(*systemRole)); err != nil {
			return 0, false, err
		}
	} else if _, err = q.Exec(`
		INSERT INTO labels (source_id, source_label_id, name, label_type)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(source_id, name) DO UPDATE SET
			source_label_id = excluded.source_label_id,
			label_type = excluded.label_type
	`, sourceID, sourceLabelID, name, labelType); err != nil {
		return 0, false, err
	}

	err = q.QueryRow(`
		SELECT id FROM labels WHERE source_id = ? AND name = ?
	`, sourceID, name).Scan(&id)
	if err != nil {
		return 0, false, err
	}
	return id, membershipsRemoved, nil
}

func isGmailSource(q querier, sourceID int64) (bool, error) {
	var sourceType string
	err := q.QueryRow(`SELECT source_type FROM sources WHERE id = ?`, sourceID).Scan(&sourceType)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read source type for source %d: %w", sourceID, err)
	}
	return sourceType == "gmail", nil
}

// dropDeletedGmailLabel removes a replaced Gmail label row and its stale
// message associations so a newly created or renamed label taking the same
// name does not inherit archived mail from the deleted label.
func dropDeletedGmailLabel(q querier, labelID int64, flips *labelOutboundFlips) (bool, error) {
	if err := flips.captureDeletedLabelMembers(labelID); err != nil {
		return false, err
	}
	res, err := q.Exec(`DELETE FROM message_labels WHERE label_id = ?`, labelID)
	if err != nil {
		return false, fmt.Errorf("delete stale label associations: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count deleted label associations: %w", err)
	}
	if _, err := q.Exec(`DELETE FROM labels WHERE id = ?`, labelID); err != nil {
		return false, fmt.Errorf("delete stale label: %w", err)
	}
	return affected > 0, nil
}

// preserveArchivedLabelName keeps merged role evidence separate when a live
// provider creates or renames a label to the same name. The marker, not the
// generated name, prevents later provider snapshots from adopting the row.
func preserveArchivedLabelName(q querier, sourceID int64, name string) error {
	var id int64
	err := q.QueryRow(`SELECT l.id FROM labels l
 WHERE l.source_id = ? AND l.name = ?
 AND EXISTS (SELECT 1 FROM source_merge_preserved_labels p WHERE p.label_id = l.id)`, sourceID, name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find archived label name: %w", err)
	}
	archiveName := fmt.Sprintf("msgvault-archive:%d:label:%d", sourceID, id)
	for {
		var used bool
		if err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM labels WHERE source_id = ? AND name = ?)`, sourceID, archiveName).Scan(&used); err != nil {
			return fmt.Errorf("check archived label name: %w", err)
		}
		if !used {
			break
		}
		archiveName += ":archive"
	}
	if _, err := q.Exec(`UPDATE labels SET name = ? WHERE id = ?`, archiveName, id); err != nil {
		return fmt.Errorf("preserve archived label name: %w", err)
	}
	return nil
}

func labelSystemRoleValue(systemRole string) any {
	if systemRole == "" {
		return nil
	}
	return systemRole
}

func labelSystemRoleMatches(existing sql.NullString, systemRole string) bool {
	if systemRole == "" {
		return !existing.Valid
	}
	return existing.Valid && existing.String == systemRole
}

// mergeLabelByName resolves a label with the given name (excluding keepID):
// on Gmail, a conflicting row with a non-empty provider ID belonged to a
// deleted Gmail label, so its stale memberships and row are dropped rather than
// reassigned onto keepID; otherwise (imported/un-ID'd labels or non-Gmail
// sources) its message-label associations are reassigned to keepID and the
// stale row is deleted. No-op if no conflicting label exists.
func mergeLabelByName(
	q querier, sourceID int64, name string, keepID int64, flips *labelOutboundFlips,
) (bool, error) {
	var conflictID int64
	var conflictSourceLabelID sql.NullString
	err := q.QueryRow(`
		SELECT id, source_label_id FROM labels
		WHERE source_id = ? AND name = ? AND id != ?
	`, sourceID, name, keepID).Scan(&conflictID, &conflictSourceLabelID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find conflicting label: %w", err)
	}
	if conflictSourceLabelID.Valid && conflictSourceLabelID.String != "" {
		isGmail, err := isGmailSource(q, sourceID)
		if err != nil {
			return false, err
		}
		if isGmail {
			return dropDeletedGmailLabel(q, conflictID, flips)
		}
	}
	// Drop associations that would conflict after reassignment (message
	// already linked to keepID). This is the portable equivalent of
	// SQLite's UPDATE OR IGNORE — done explicitly so PostgreSQL works the
	// same way.
	if _, err = q.Exec(`
		DELETE FROM message_labels
		WHERE label_id = ?
		AND message_id IN (
			SELECT message_id FROM message_labels WHERE label_id = ?
		)
	`, conflictID, keepID); err != nil {
		return false, fmt.Errorf("drop conflicting associations: %w", err)
	}
	// Reassign the remaining associations (no PK violations possible now).
	if _, err = q.Exec(`
		UPDATE message_labels SET label_id = ? WHERE label_id = ?
	`, keepID, conflictID); err != nil {
		return false, fmt.Errorf("reassign label associations: %w", err)
	}
	if _, err = q.Exec(`
		DELETE FROM labels WHERE id = ?
	`, conflictID); err != nil {
		return false, fmt.Errorf("delete conflicting label: %w", err)
	}
	return false, nil
}

// LabelInfo holds the name and type for a label to be ensured.
type LabelInfo struct {
	Name       string
	Type       string // "system" or "user"
	SystemRole string // trusted canonical role; empty clears any stale value
}

// IsSystemLabel returns true if the given Gmail label ID represents a system label.
func IsSystemLabel(sourceLabelID string) bool {
	switch sourceLabelID {
	case "INBOX", "SENT", "TRASH", "SPAM", "DRAFT", "UNREAD", "STARRED", "IMPORTANT":
		return true
	}
	return strings.HasPrefix(sourceLabelID, "CATEGORY_")
}

// EnsureLabelsBatch ensures all labels exist and returns a map of
// source_label_id -> internal ID. Runs in a single transaction with
// a two-phase rename to handle cross-renames safely (e.g. L1:Foo→Bar
// and L2:Bar→Foo in the same batch).
func (s *Store) EnsureLabelsBatch(
	ctx context.Context,
	sourceID int64, labels map[string]LabelInfo,
) (map[string]int64, error) {
	var result map[string]int64
	err := s.withAttributionTxContext(ctx, attributionLock{Sources: []int64{sourceID}}, func(tx *loggedTx) error {
		var removed bool
		var err error
		result, removed, err = ensureLabelsBatchWith(boundQuerier{ctx: ctx, q: tx}, sourceID, labels, labelFlipsTx(ctx, tx, sourceID))
		if err != nil {
			return err
		}
		if removed {
			return s.bumpDerivedDataRevisionContext(ctx, tx, true)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ensureLabelsBatchWith captures the outbound evidence of every label it can
// touch into flips, which the attribution entry applies before commit.
// It also reports whether stale message_labels rows were removed from replaced
// Gmail labels so the caller can advance derived_data_revision.
func ensureLabelsBatchWith(
	q querier, sourceID int64, labels map[string]LabelInfo, flips *labelOutboundFlips,
) (map[string]int64, bool, error) {
	sourceLabelIDs := make([]string, 0, len(labels))
	names := make([]string, 0, len(labels))
	for sourceLabelID, info := range labels {
		sourceLabelIDs = append(sourceLabelIDs, sourceLabelID)
		names = append(names, info.Name)
	}
	if err := flips.captureLabels(sourceLabelIDs, names); err != nil {
		return nil, false, err
	}
	result := make(map[string]int64, len(labels))
	// Phase 1: Move all renamed labels to temporary names so that cross-renames
	// do not merge labels that are both present in this snapshot.
	for sourceLabelID, info := range labels {
		var id int64
		var curName string
		err := q.QueryRow(`
			SELECT id, name FROM labels
			WHERE source_id = ? AND source_label_id = ?
		`, sourceID, sourceLabelID).Scan(&id, &curName)
		if errors.Is(err, sql.ErrNoRows) || curName == info.Name {
			continue
		}
		if err != nil {
			return nil, false, fmt.Errorf("check label %s: %w", sourceLabelID, err)
		}
		tempName := fmt.Sprintf("\x01__msgvault_pending_rename__%d", id)
		if _, err = q.Exec(`UPDATE labels SET name = ? WHERE id = ?`, tempName, id); err != nil {
			return nil, false, fmt.Errorf("clear name for label %s: %w", sourceLabelID, err)
		}
	}

	// Phase 2: Apply final descriptors. Any remaining name conflict belongs to
	// a label outside this snapshot. ensureLabelWith preserves archived roles
	// before reconciling ordinary provider name conflicts.
	membershipsRemoved := false
	for sourceLabelID, info := range labels {
		id, removed, err := ensureLabelWith(
			q, sourceID, sourceLabelID, info.Name, info.Type, &info.SystemRole, flips,
		)
		if err != nil {
			return nil, false, err
		}
		if removed {
			membershipsRemoved = true
		}
		result[sourceLabelID] = id
	}
	return result, membershipsRemoved, nil
}

func ensureMessageLabelRefsWith(
	q querier, sourceID int64, refs []MessageLabelRef, flips *labelOutboundFlips,
) ([]int64, bool, error) {
	labels := make(map[string]LabelInfo, len(refs))
	for _, ref := range refs {
		if ref.SourceLabelID == "" {
			return nil, false, errors.New("message label reference requires a source label ID")
		}
		labels[ref.SourceLabelID] = ref.Info
	}
	resolved, removed, err := ensureLabelsBatchWith(q, sourceID, labels, flips)
	if err != nil {
		return nil, false, err
	}
	ids := make([]int64, 0, len(refs))
	seen := make(map[int64]struct{}, len(refs))
	for _, ref := range refs {
		id := resolved[ref.SourceLabelID]
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids, removed, nil
}

// MessageLabelIDsContext returns the labels currently assigned to a message.
func (s *Store) MessageLabelIDsContext(ctx context.Context, messageID int64) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, s.Rebind(`SELECT label_id FROM message_labels WHERE message_id = ?`), messageID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// MessageLabelIDsBatchContext returns the label IDs assigned to each requested message.
func (s *Store) MessageLabelIDsBatchContext(ctx context.Context, messageIDs []int64) (map[int64][]int64, error) {
	labels := make(map[int64][]int64, len(messageIDs))
	err := queryInChunksContext(ctx, s.db, messageIDs, nil,
		`SELECT message_id, label_id FROM message_labels WHERE message_id IN (%s)`,
		func(rows *sqltrace.Rows) error {
			var messageID, labelID int64
			if err := rows.Scan(&messageID, &labelID); err != nil {
				return err
			}
			labels[messageID] = append(labels[messageID], labelID)
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("load message labels: %w", err)
	}
	return labels, nil
}

// MissingLabelIDs returns desired labels absent from the existing set.
func MissingLabelIDs(existing, desired []int64) []int64 {
	seen := make(map[int64]struct{}, len(existing)+len(desired))
	for _, id := range existing {
		seen[id] = struct{}{}
	}
	var missing []int64
	for _, id := range desired {
		if _, ok := seen[id]; !ok {
			missing = append(missing, id)
			seen[id] = struct{}{}
		}
	}
	return missing
}

// ReplaceMessageLabels replaces all labels for a message atomically.
func (s *Store) ReplaceMessageLabels(messageID int64, labelIDs []int64) error {
	ctx := context.Background()
	return s.withMessageAttributionTxContext(ctx, messageID, func(tx *loggedTx) error {
		return s.refreshAccountAttributionIfOutboundChangedTx(ctx, tx, messageID, func() error {
			return replaceMessageLabelsTx(tx, messageID, labelIDs)
		})
	})
}

// ReconcileMessageLabels replaces or merges labels and reports whether the
// persisted label set changed.
func (s *Store) ReconcileMessageLabels(
	ctx context.Context,
	messageID int64, labelIDs []int64, replace bool,
) (bool, error) {
	var changed bool
	err := s.withMessageAttributionTxContext(ctx, messageID, func(tx *loggedTx) error {
		var err error
		changed, err = s.reconcileMessageLabelsTxContext(
			ctx,
			tx, messageID, labelIDs, replace)
		return err
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// reconcileMessageLabelsTxContext reconciles a message's labels inside tx.
// Every statement carries ctx, so a cancelled caller interrupts the read and
// the write in flight rather than only between calls.
func (s *Store) reconcileMessageLabelsTxContext(
	ctx context.Context, tx *loggedTx, messageID int64, labelIDs []int64, replace bool,
) (bool, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT label_id FROM message_labels WHERE message_id = ?
	`, messageID)
	if err != nil {
		return false, err
	}

	existing := make(map[int64]struct{})
	var existingIDs []int64
	for rows.Next() {
		var labelID int64
		if err := rows.Scan(&labelID); err != nil {
			_ = rows.Close()
			return false, err
		}
		existing[labelID] = struct{}{}
		existingIDs = append(existingIDs, labelID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}

	desired := make(map[int64]struct{}, len(labelIDs))
	for _, labelID := range labelIDs {
		desired[labelID] = struct{}{}
	}

	if replace {
		changed := len(existing) != len(desired)
		if !changed {
			for labelID := range desired {
				if _, ok := existing[labelID]; !ok {
					changed = true
					break
				}
			}
		}
		if !changed {
			return false, nil
		}
		if err := s.refreshAccountAttributionIfOutboundChangedTx(ctx, tx, messageID, func() error {
			return replaceMessageLabelsTx(boundQuerier{ctx: ctx, q: tx}, messageID, labelIDs)
		}); err != nil {
			return false, err
		}
		return true, nil
	}

	missing := MissingLabelIDs(existingIDs, labelIDs)
	if len(missing) == 0 {
		return false, nil
	}
	if err := s.refreshAccountAttributionIfOutboundChangedTx(ctx, tx, messageID, func() error {
		return s.addMessageLabelsTx(boundQuerier{ctx: ctx, q: tx}, messageID, missing)
	}); err != nil {
		return false, err
	}
	return true, nil
}

func replaceMessageLabelsTx(tx querier, messageID int64, labelIDs []int64) error {
	_, err := tx.Exec(`
		DELETE FROM message_labels WHERE message_id = ?
	`, messageID)
	if err != nil {
		return err
	}

	if len(labelIDs) == 0 {
		return nil
	}

	return insertInChunks(tx, chunkInsert{
		totalRows:    len(labelIDs),
		valuesPerRow: 2,
		prefix:       "INSERT INTO message_labels (message_id, label_id) VALUES ",
	}, func(start, end int) ([]string, []any) {
		values := make([]string, end-start)
		args := make([]any, 0, (end-start)*2)
		for i := start; i < end; i++ {
			values[i-start] = "(?, ?)"
			args = append(args, messageID, labelIDs[i])
		}
		return values, args
	})
}

// AddMessageLabels adds labels to a message without removing existing ones.
// Uses INSERT OR IGNORE to skip labels that already exist.
func (s *Store) AddMessageLabels(ctx context.Context, messageID int64, labelIDs []int64) error {
	if len(labelIDs) == 0 {
		return nil
	}
	return s.withMessageAttributionTxContext(ctx, messageID, func(tx *loggedTx) error {
		changed, err := s.reconcileMessageLabelsTxContext(
			ctx,
			tx, messageID, labelIDs, false,
		)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
		return s.bumpDerivedDataRevisionContext(ctx, tx, true)
	})
}

func (s *Store) addMessageLabelsTx(
	tx querier, messageID int64, labelIDs []int64,
) error {
	return insertInChunks(tx, chunkInsert{
		totalRows:    len(labelIDs),
		valuesPerRow: 2,
		prefix:       s.dialect.InsertOrIgnorePrefix("INSERT OR IGNORE INTO message_labels (message_id, label_id) VALUES "),
		suffix:       s.dialect.InsertOrIgnoreSuffix(),
	}, func(start, end int) ([]string, []any) {
		values := make([]string, end-start)
		args := make([]any, 0, (end-start)*2)
		for i := start; i < end; i++ {
			values[i-start] = "(?, ?)"
			args = append(args, messageID, labelIDs[i])
		}
		return values, args
	})
}

// LinkMessageLabel links a single label to a message.
// Uses INSERT OR IGNORE — safe to call multiple times.
func (s *Store) LinkMessageLabel(ctx context.Context, messageID, labelID int64) error {
	return s.AddMessageLabels(ctx, messageID, []int64{labelID})
}

// RemoveMessageLabels removes specific labels from a message.
func (s *Store) RemoveMessageLabels(ctx context.Context, messageID int64, labelIDs []int64) error {
	if len(labelIDs) == 0 {
		return nil
	}
	return s.withMessageAttributionTxContext(ctx, messageID, func(tx *loggedTx) error {
		if err := s.requireSyncMessageSourceTx(boundQuerier{ctx: ctx, q: tx}, messageID); err != nil {
			return err
		}
		return s.refreshAccountAttributionIfOutboundChangedTx(ctx, tx, messageID, func() error {
			return execInChunksContext(ctx, tx, labelIDs, []any{messageID},
				`DELETE FROM message_labels WHERE message_id = ? AND label_id IN (%s)`)
		})
	})
}

// Reply repair takes the policy fence before source/sync and message locks.
// A policy refresh holds the exclusive fence while reading those messages and
// draining their activity hints, so the opposite order can deadlock.
// The writes read the prior link first, so a SQLite transaction can lose its
// snapshot to a concurrent commit; retry it then.
func (s *Store) withConversationPolicyReplyTx(ctx context.Context, sourceID int64, write func(*loggedTx) error) error {
	if sourceID > 0 {
		if err := s.requireSyncSource(sourceID); err != nil {
			return err
		}
	}
	return retryBusyWriteErr(ctx, s, "update message reply", func() error {
		return s.withConversationPolicySharedTx(ctx, func(tx *loggedTx) error {
			if s.syncGeneration != nil && sourceID > 0 {
				return s.lockSyncSourceTx(ctx, tx, sourceID)
			}
			return nil
		}, write)
	})
}

// withConversationPolicySharedTx runs write after taking the shared policy
// fence, then afterFence's locks. Writers that mark activity hints for many
// rooms must use it: a refresh drains those hints under the exclusive fence,
// and taking hint row locks first lets the two lock keys in opposite orders.
func (s *Store) withConversationPolicySharedTx(
	ctx context.Context, afterFence func(*loggedTx) error, write func(*loggedTx) error,
) error {
	if tx := writableSnapshot(ctx, s.db.DB); tx != nil && tx.conversationPolicyShared {
		// The enclosing transaction took the fence before its other locks.
		return s.withTxLockedContext(ctx, nil, afterFence, write)
	}
	if !s.IsPostgreSQL() {
		release, err := s.AcquireSQLiteConversationPolicyFence(ctx, ConversationPolicyShared)
		if err != nil {
			return err
		}
		defer release()
	}
	return s.withTxLockedContext(ctx, nil, func(tx *loggedTx) error {
		if s.IsPostgreSQL() {
			if err := s.LockPostgresConversationPolicyTx(ctx, tx.callerTransaction(), ConversationPolicyShared); err != nil {
				return err
			}
		}
		if afterFence != nil {
			return afterFence(tx)
		}
		return nil
	}, write)
}

// SetReplyTo links a channel reply to its parent by resolving the parent's
// source_message_id to its internal messages.id within the same source.
func (s *Store) SetReplyTo(sourceID int64, childSourceMessageID, parentSourceMessageID string) error {
	return s.SetReplyToContext(context.Background(), sourceID, childSourceMessageID, parentSourceMessageID)
}

// SetReplyToContext honors cancellation during SetReplyTo.
func (s *Store) SetReplyToContext(ctx context.Context, sourceID int64, childSourceMessageID, parentSourceMessageID string) error {
	return s.withConversationPolicyReplyTx(ctx, sourceID, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		var child int64
		var convID, priorReply sql.NullInt64
		err := q.QueryRow(`SELECT id, conversation_id, reply_to_message_id FROM messages WHERE source_id=? AND source_message_id=?`, sourceID, childSourceMessageID).Scan(&child, &convID, &priorReply)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var parent sql.NullInt64
		err = q.QueryRow(`SELECT id FROM messages WHERE source_id=? AND source_message_id=?`, sourceID, parentSourceMessageID).Scan(&parent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if priorReply == parent {
			return nil
		}
		_, err = q.Exec(`UPDATE messages SET reply_to_message_id=? WHERE id=?`, parent, child)
		if err != nil {
			return err
		}
		if !priorReply.Valid && parent.Valid {
			return markConversationPolicyMessageMutationDirtyWith(q, convID.Int64, child)
		}
		return markConversationPolicyActivityDirtyWith(q, convID.Int64)
	})
}

// SetMessageEdited marks a message as edited at the source. UpsertMessage
// does not write is_edited, so importers that observe an edit flag call this
// after upserting.
func (s *Store) SetMessageEdited(messageID int64) error {
	return s.SetMessageEditedContext(context.Background(), messageID)
}

// SetMessageEditedContext honors cancellation during SetMessageEdited.
func (s *Store) SetMessageEditedContext(ctx context.Context, messageID int64) error {
	return s.SetMessageEditedStateContext(ctx, messageID, true)
}

// SetMessageSizeEstimate replaces a message's size estimate after an importer
// changes its displayed text, such as when applying a provider edit.
func (s *Store) SetMessageSizeEstimate(ctx context.Context, messageID, sizeEstimate int64) error {
	return s.withSyncMessageWriteContext(ctx, messageID, func(q querier) error {
		_, err := q.Exec(`UPDATE messages SET size_estimate = ? WHERE id = ?`, sizeEstimate, messageID)
		return err
	})
}

// ReplaceMessageTextContext replaces a message's displayed text after a
// provider edit or the redaction of one. The text, size, edited flag and
// metadata commit together, so the metadata always names the edit shown.
func (s *Store) ReplaceMessageTextContext(ctx context.Context, messageID int64, body, snippet string, edited bool, metadata sql.NullString) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockMeetingEvidenceWith(ctx, tx, messageID); err != nil {
			return err
		}
		q := boundQuerier{ctx: ctx, q: tx}
		if err := s.requireSyncMessageSourceTx(q, messageID); err != nil {
			return err
		}
		var fts FTSDoc
		if s.FTS5Available() {
			row, err := s.loadDerivedEmailText(q, messageID)
			if err != nil {
				return fmt.Errorf("load stored message for search: %w", err)
			}
			row.fts.Body = body
			fts = row.fts
		}
		if err := s.updateMessageDerivedText(q, messageID, sql.NullString{String: body, Valid: body != ""}, sql.NullString{},
			sql.NullString{String: snippet, Valid: snippet != ""}, fts, s.dialect.FTSUpsert); err != nil {
			return err
		}
		if err := setMessageEditedStateWith(q, messageID, edited); err != nil {
			return err
		}
		// Matrix estimates include stored media, which an edit keeps.
		if err := recomputeMessageSizeEstimateWith(q, messageID); err != nil {
			return err
		}
		if err := setMessageMetadataWith(q, s.dialect, messageID, metadata); err != nil {
			return err
		}
		return s.refreshMeetingProjectionWith(ctx, tx, messageID)
	})
}

// SetMessageEditedState records whether the source's currently selected
// message version is an edit.
func (s *Store) SetMessageEditedState(messageID int64, edited bool) error {
	return s.SetMessageEditedStateContext(context.Background(), messageID, edited)
}

// SetMessageEditedStateContext honors cancellation during SetMessageEditedState.
func (s *Store) SetMessageEditedStateContext(ctx context.Context, messageID int64, edited bool) error {
	return s.withSyncMessageWriteContext(ctx, messageID, func(q querier) error {
		return setMessageEditedStateWith(q, messageID, edited)
	})
}

func setMessageEditedStateWith(q querier, messageID int64, edited bool) error {
	_, err := q.Exec(`UPDATE messages SET is_edited = ? WHERE id = ?`, edited, messageID)
	return err
}

// SetMessageReplyContext links a message to the message it replies to while
// preserving the scoped sync-generation fence of the writer.
func (s *Store) SetMessageReplyContext(ctx context.Context, messageID, replyToMessageID int64) error {
	return s.withConversationPolicyReplyTx(ctx, 0, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		if err := s.requireSyncMessageSourceTx(q, messageID); err != nil {
			return err
		}
		var convID, priorReply sql.NullInt64
		err := q.QueryRow(`SELECT conversation_id, reply_to_message_id FROM messages WHERE id=?`, messageID).Scan(&convID, &priorReply)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if priorReply.Valid && priorReply.Int64 == replyToMessageID {
			return nil
		}
		_, err = q.Exec(`UPDATE messages SET reply_to_message_id=? WHERE id=?`, replyToMessageID, messageID)
		if err != nil {
			return err
		}
		if !priorReply.Valid {
			return markConversationPolicyMessageMutationDirtyWith(q, convID.Int64, messageID)
		}
		return markConversationPolicyActivityDirtyWith(q, convID.Int64)
	})
}

// ClearMessageRepliesContext removes generic reply links from the supplied
// source messages. Importers use it before recomputing heuristic links from a
// complete provider snapshot, so a newly ambiguous relationship is not kept.
func (s *Store) ClearMessageRepliesContext(ctx context.Context, sourceID int64, messageIDs []int64) error {
	if len(messageIDs) == 0 {
		return nil
	}
	return s.withConversationPolicyReplyTx(ctx, sourceID, func(tx *loggedTx) error {
		var rooms []int64
		if err := queryInChunksContext(ctx, tx, messageIDs, []any{sourceID}, `SELECT conversation_id FROM messages WHERE source_id=? AND reply_to_message_id IS NOT NULL AND id IN (%s) GROUP BY conversation_id`, func(rows *sqltrace.Rows) error {
			var room sql.NullInt64
			if err := rows.Scan(&room); err != nil {
				return err
			}
			rooms = append(rooms, room.Int64)
			return nil
		}); err != nil {
			return err
		}
		if len(rooms) == 0 {
			return nil
		}
		if err := execInChunksContext(ctx, tx, messageIDs, []any{sourceID},
			`UPDATE messages SET reply_to_message_id = NULL WHERE source_id = ? AND reply_to_message_id IS NOT NULL AND id IN (%s)`); err != nil {
			return err
		}
		return markConversationPolicyActivitiesDirtyWith(boundQuerier{ctx: ctx, q: tx}, rooms)
	})
}

// MarkMessageDeleted marks a message as deleted from the source.
func (s *Store) MarkMessageDeleted(sourceID int64, sourceMessageID string) error {
	return s.MarkMessageDeletedContext(context.Background(), sourceID, sourceMessageID)
}

// MarkMessageDeletedContext honors cancellation during MarkMessageDeleted.
func (s *Store) MarkMessageDeletedContext(ctx context.Context, sourceID int64, sourceMessageID string) error {
	if err := s.requireSyncSource(sourceID); err != nil {
		return err
	}
	write := func(q querier) error {
		_, err := q.Exec(fmt.Sprintf(`
			UPDATE messages
			SET deleted_from_source_at = %s
			WHERE source_id = ? AND source_message_id = ? AND deleted_from_source_at IS NULL
		`, s.dialect.Now()), sourceID, sourceMessageID)
		return err
	}
	if s.syncGeneration == nil {
		return write(boundQuerier{ctx: ctx, q: s.db})
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error { return write(boundQuerier{ctx: ctx, q: tx}) })
}

// MarkMessageThreadDeletedContext marks a source message and every archived
// reply below it in the same source as deleted from source.
func (s *Store) MarkMessageThreadDeletedContext(ctx context.Context, sourceID int64, sourceMessageID string) error {
	if err := s.requireSyncSource(sourceID); err != nil {
		return err
	}
	write := func(q querier) error {
		_, err := q.Exec(fmt.Sprintf(`
			WITH RECURSIVE thread(id) AS (
				SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?
				UNION
				SELECT m.id FROM messages m JOIN thread ON m.reply_to_message_id = thread.id
				WHERE m.source_id = ?
			)
			UPDATE messages
			SET deleted_from_source_at = %s
			WHERE id IN (SELECT id FROM thread) AND deleted_from_source_at IS NULL
		`, s.dialect.Now()), sourceID, sourceMessageID, sourceID)
		return err
	}
	if s.syncGeneration == nil {
		return write(boundQuerier{ctx: ctx, q: s.db})
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error { return write(boundQuerier{ctx: ctx, q: tx}) })
}

// MessageDeletedFromSourceContext reports whether a source message is archived
// and marked deleted from its source.
func (s *Store) MessageDeletedFromSourceContext(ctx context.Context, sourceID int64, sourceMessageID string) (bool, error) {
	var deleted bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM messages
			WHERE source_id = ? AND source_message_id = ? AND deleted_from_source_at IS NOT NULL)`,
		sourceID, sourceMessageID).Scan(&deleted)
	if err != nil {
		return false, fmt.Errorf("read source deletion: %w", err)
	}
	return deleted, nil
}

// ClearMessageDeletedFromSource clears the upstream tombstone when a message
// reappears during a provider repair scan.
func (s *Store) ClearMessageDeletedFromSource(sourceID int64, sourceMessageID string) error {
	return s.ClearMessageDeletedFromSourceContext(context.Background(), sourceID, sourceMessageID)
}

// ClearMessageDeletedFromSourceContext honors cancellation during ClearMessageDeletedFromSource.
func (s *Store) ClearMessageDeletedFromSourceContext(ctx context.Context, sourceID int64, sourceMessageID string) error {
	if err := s.requireSyncSource(sourceID); err != nil {
		return err
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		return s.clearMessageDeletedFromSourceTx(ctx, tx, `source_id = ? AND source_message_id = ?`, sourceID, sourceMessageID)
	})
}

// ClearMessagesDeletedFromSourceBatchContext clears stale source-deletion marks
// for multiple messages in one transaction.
func (s *Store) ClearMessagesDeletedFromSourceBatchContext(ctx context.Context, sourceID int64, sourceMessageIDs []string) error {
	if len(sourceMessageIDs) == 0 {
		return nil
	}
	if err := s.requireSyncSource(sourceID); err != nil {
		return err
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		if s.IsPostgreSQL() {
			_, err := tx.ExecContext(ctx,
				`UPDATE messages SET deleted_from_source_at = NULL
				 WHERE deleted_from_source_at IS NOT NULL AND source_id = ? AND source_message_id = ANY(?::text[])`,
				sourceID, sourceMessageIDs,
			)
			return err
		}
		for _, smid := range sourceMessageIDs {
			if err := s.clearMessageDeletedFromSourceTx(ctx, tx, `source_id = ? AND source_message_id = ?`, sourceID, smid); err != nil {
				return err
			}
		}
		return nil
	})
}

// clearMessageDeletedFromSourceTx clears one matching mark and invalidates cached facts.
func (s *Store) clearMessageDeletedFromSourceTx(ctx context.Context, tx *loggedTx, condition string, args ...any) error {
	var messageID int64
	err := tx.QueryRowContext(ctx, `UPDATE messages SET deleted_from_source_at = NULL WHERE deleted_from_source_at IS NOT NULL AND `+condition+` RETURNING id`, args...).Scan(&messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || s.IsPostgreSQL() {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO cache_related_change_journal (dataset, message_id) VALUES ('message_facts', ?)`, messageID)
	return err
}

// MarkMessagesDeletedBatch marks multiple messages as deleted from the source in a single transaction.
func (s *Store) MarkMessagesDeletedBatch(ctx context.Context, sourceID int64, sourceMessageIDs []string) error {
	if len(sourceMessageIDs) == 0 {
		return nil
	}
	if err := s.requireSyncSource(sourceID); err != nil {
		return err
	}
	write := func(q chunkQuerier) error {
		return execInChunksContext(ctx, q, sourceMessageIDs, []any{sourceID},
			fmt.Sprintf(`UPDATE messages SET deleted_from_source_at = %s WHERE source_id = ? AND source_message_id IN (%%s) AND deleted_from_source_at IS NULL`, s.dialect.Now()))
	}
	if s.syncGeneration == nil {
		return write(s.db)
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error { return write(tx) })
}

// ReconcileSourceMessageSnapshot tombstones locally live messages that are
// absent from one complete provider snapshot. The sync-scoped Store fences the
// current generation before reading or writing, and the transaction ensures an
// incomplete reconciliation cannot publish partial tombstones.
func (s *Store) ReconcileSourceMessageSnapshot(
	ctx context.Context, sourceID int64, present map[string]struct{},
) (int64, error) {
	return s.reconcileMessageSnapshot(ctx, sourceID, nil, present, nil)
}

// ReconcileConversationMessageSnapshot marks missing messages in one conversation.
func (s *Store) ReconcileConversationMessageSnapshot(
	ctx context.Context, sourceID, conversationID int64, present map[string]struct{},
) (int64, error) {
	return s.reconcileMessageSnapshot(ctx, sourceID, &conversationID, present, nil)
}

// ReconcileConversationMessageWindow marks only missing IDs covered by the read.
func (s *Store) ReconcileConversationMessageWindow(
	ctx context.Context, sourceID, conversationID int64, present map[string]struct{}, covered func(string) bool,
) (int64, error) {
	return s.reconcileMessageSnapshot(ctx, sourceID, &conversationID, present, covered)
}

func (s *Store) reconcileMessageSnapshot(
	ctx context.Context, sourceID int64, conversationID *int64, present map[string]struct{}, covered func(string) bool,
) (int64, error) {
	if present == nil {
		return 0, errors.New("reconcile source message snapshot: nil snapshot")
	}
	if err := s.requireSyncSource(sourceID); err != nil {
		return 0, err
	}
	present = s.withStoredIDs(present)

	var missing []string
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		query := `
			SELECT source_message_id
			FROM messages
			WHERE source_id = ?
			  AND deleted_at IS NULL
			  AND deleted_from_source_at IS NULL
			  AND NOT EXISTS (
			    SELECT 1 FROM source_merge_archive_only_messages am
			    WHERE am.message_id = messages.id
			  )
		`
		args := []any{sourceID}
		if conversationID != nil {
			query += ` AND conversation_id = ?`
			args = append(args, *conversationID)
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("reconcile source message snapshot: list live messages: %w", err)
		}
		for rows.Next() {
			var sourceMessageID string
			if err := rows.Scan(&sourceMessageID); err != nil {
				_ = rows.Close()
				return fmt.Errorf("reconcile source message snapshot: scan live message: %w", err)
			}
			if _, ok := present[sourceMessageID]; !ok && (covered == nil || covered(sourceMessageID)) {
				missing = append(missing, sourceMessageID)
			}
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("reconcile source message snapshot: close live messages: %w", err)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("reconcile source message snapshot: list live messages: %w", err)
		}
		if len(missing) == 0 {
			return nil
		}
		if err := execInChunksContext(ctx, tx, missing, []any{sourceID},
			fmt.Sprintf(`UPDATE messages SET deleted_from_source_at = %s WHERE source_id = ? AND source_message_id IN (%%s) AND deleted_from_source_at IS NULL`, s.dialect.Now())); err != nil {
			return fmt.Errorf("reconcile source message snapshot: mark missing messages: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return int64(len(missing)), nil
}

// MarkMessagesDeletedFromReader consumes newline-delimited source message IDs
// in bounded batches and commits all tombstones atomically. Any late reader or
// update failure rolls back earlier batches.
func (s *Store) MarkMessagesDeletedFromReader(sourceID int64, reader io.Reader, batchSize int) error {
	return s.MarkMessagesDeletedFromReaderContext(context.Background(), sourceID, reader, batchSize)
}

// MarkMessagesDeletedFromReaderContext honors cancellation during MarkMessagesDeletedFromReader.
func (s *Store) MarkMessagesDeletedFromReaderContext(ctx context.Context, sourceID int64, reader io.Reader, batchSize int) error {
	if reader == nil {
		return errors.New("mark messages deleted from reader: nil reader")
	}
	if batchSize <= 0 {
		return errors.New("mark messages deleted from reader: batch size must be positive")
	}
	if err := s.requireSyncSource(sourceID); err != nil {
		return err
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		batch := make([]string, 0, batchSize)
		flush := func() error {
			if len(batch) == 0 {
				return nil
			}
			if err := execInChunksContext(ctx, tx, batch, []any{sourceID},
				fmt.Sprintf(`UPDATE messages SET deleted_from_source_at = %s WHERE source_id = ? AND source_message_id IN (%%s) AND deleted_from_source_at IS NULL`, s.dialect.Now())); err != nil {
				return err
			}
			batch = batch[:0]
			return nil
		}

		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			messageID := scanner.Text()
			if messageID == "" {
				return errors.New("mark messages deleted from reader: empty source message ID")
			}
			batch = append(batch, messageID)
			if len(batch) == batchSize {
				if err := flush(); err != nil {
					return fmt.Errorf("mark messages deleted from reader: update: %w", err)
				}
			}
		}
		if err := scanner.Err(); err != nil {
			return fmt.Errorf("mark messages deleted from reader: %w", err)
		}
		if err := flush(); err != nil {
			return fmt.Errorf("mark messages deleted from reader: update: %w", err)
		}
		return nil
	})
}

// MarkMessageDeletedByGmailID marks a message as deleted by its Gmail ID.
// This is used by the deletion executor which only has the Gmail message ID.
// Both remote trash and permanent deletion are recorded locally by setting
// deleted_from_source_at; the archived message row is never removed.
//
// This compatibility entry point is intentionally unscoped. New deletion
// execution resolves a manifest source and uses
// MarkMessageDeletedBySourceMessageID instead.
func (s *Store) MarkMessageDeletedByGmailID(ctx context.Context, permanent bool, gmailID string) error {
	return s.MarkMessageDeletedBySourceMessageID(ctx, 0, permanent, gmailID)
}

// MarkMessageDeletedBySourceMessageID marks only the message belonging to
// sourceID. A zero sourceID retains the legacy unscoped behavior for version-1
// deletion manifests.
func (s *Store) MarkMessageDeletedBySourceMessageID(ctx context.Context, sourceID int64, _ bool, gmailID string) error {
	sourceClause := ""
	args := []any{gmailID}
	if sourceID > 0 {
		sourceClause = " AND source_id = ?"
		args = append(args, sourceID)
	}
	_, err := s.db.ExecContext(ctx, fmt.Sprintf(`
		UPDATE messages
		SET deleted_from_source_at = %s
		WHERE source_message_id = ?%s AND deleted_from_source_at IS NULL
	`, s.dialect.Now(), sourceClause), args...)
	return err
}

// MarkMessagesDeletedByGmailIDBatch marks multiple messages as deleted by their Gmail IDs
// in batched UPDATE statements. Much faster than individual MarkMessageDeletedByGmailID calls
// because it issues one UPDATE per chunk instead of one per message.
//
// Uses best-effort semantics: if a chunk fails, it falls back to individual updates
// for that chunk and continues with remaining chunks. Returns the first error encountered
// (if any) after processing all IDs.
//
// This compatibility entry point is intentionally unscoped. New deletion
// execution uses MarkMessagesDeletedBySourceMessageIDBatch.
func (s *Store) MarkMessagesDeletedByGmailIDBatch(ctx context.Context, gmailIDs []string) error {
	return s.MarkMessagesDeletedBySourceMessageIDBatch(ctx, 0, gmailIDs)
}

// MarkMessagesDeletedBySourceMessageIDBatch scopes batch archive marking to
// sourceID. A zero sourceID preserves legacy version-1 behavior.
func (s *Store) MarkMessagesDeletedBySourceMessageIDBatch(ctx context.Context, sourceID int64, gmailIDs []string) error {
	if len(gmailIDs) == 0 {
		return nil
	}

	const chunkSize = 500
	var firstErr error

	for i := 0; i < len(gmailIDs); i += chunkSize {
		end := min(i+chunkSize, len(gmailIDs))
		chunk := gmailIDs[i:end]

		placeholders := make([]string, len(chunk))
		args := make([]any, 0, len(chunk)+1)
		for j, id := range chunk {
			placeholders[j] = "?"
			args = append(args, id)
		}
		sourceClause := ""
		if sourceID > 0 {
			sourceClause = " AND source_id = ?"
			args = append(args, sourceID)
		}

		query := fmt.Sprintf(
			`UPDATE messages SET deleted_from_source_at = %s WHERE source_message_id IN (%s)%s AND deleted_from_source_at IS NULL`,
			s.dialect.Now(), strings.Join(placeholders, ","), sourceClause)

		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			// Fall back to individual updates for this chunk
			for _, id := range chunk {
				s.MarkMessageDeletedBySourceMessageID(ctx, sourceID, false, id) //nolint:errcheck,gosec // best-effort
			}
		}
	}

	return firstErr
}

// HasMessagesForSource includes hidden messages and those deleted from the source.
func (s *Store) HasMessagesForSource(ctx context.Context, sourceID int64) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE source_id = ?)`, sourceID).Scan(&exists)
	return exists, err
}

// CountMessagesForSource returns the count of messages for a specific source (account).
func (s *Store) CountMessagesForSource(sourceID int64) (int64, error) {
	return s.CountMessagesForSourceContext(context.Background(), sourceID)
}

// CountMessagesForSourceContext is the request-aware form of
// CountMessagesForSource.
func (s *Store) CountMessagesForSourceContext(ctx context.Context, sourceID int64) (int64, error) {
	var count int64
	scope, scopeArgs := s.incomingScopeClause(ctx, "messages.id", "messages.source_id")
	args := append([]any{sourceID}, scopeArgs...)
	err := s.db.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT COUNT(*) FROM messages WHERE source_id = ? AND %s%s
	`, LiveMessagesWhere("", true), scope), args...).Scan(&count)
	return count, err
}

// CountMessagesWithRaw returns the count of messages that have raw MIME stored.
func (s *Store) CountMessagesWithRaw(ctx context.Context, sourceID int64) (int64, error) {
	var count int64
	err := s.db.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT COUNT(*) FROM messages m
		JOIN message_raw mr ON m.id = mr.message_id
		WHERE m.source_id = ? AND %s AND %s
	`, LiveMessagesWhere("m", true), SourceNativeMessagesWhere("m", "sources")), sourceID).Scan(&count)
	return count, err
}

// CountMessagesPerMailbox returns a map of mailbox name to message count
// for a given source. It counts live messages grouped by their label name
// using the message_labels/labels join. Only messages with labels appear
// in the result (messages without any folder/label mapping are excluded).
func (s *Store) CountMessagesPerMailbox(sourceID int64) (map[string]int64, error) {
	result := make(map[string]int64)
	rows, err := s.db.Query(fmt.Sprintf(`
		SELECT l.name, COUNT(DISTINCT m.id)
		  FROM messages m
		  JOIN message_labels ml ON ml.message_id = m.id
		  JOIN labels l ON l.id = ml.label_id
		 WHERE m.source_id = ? AND l.source_id = ? AND %s
		 GROUP BY l.name
	`, LiveMessagesWhere("", true)), sourceID, sourceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		var count int64
		if err := rows.Scan(&name, &count); err != nil {
			return nil, err
		}
		result[name] = count
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// GetRandomMessageIDs returns a random sample of message IDs for a source.
func (s *Store) GetRandomMessageIDs(ctx context.Context, sourceID int64, limit int) ([]int64, error) {
	live := LiveMessagesWhere("", true) + " AND " + SourceNativeMessagesWhere("messages", "sources")
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT id FROM messages
		WHERE source_id = ? AND %s
		ORDER BY RANDOM()
		LIMIT ?
	`, live), sourceID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// UpsertFTS inserts or updates the FTS index for a message.
// Indexing is a no-op if FTS is not available, but sync-scoped views still
// enforce the generation fence and message ownership before skipping the write.
func (s *Store) UpsertFTS(messageID int64, subject, bodyText, fromAddr, toAddrs, ccAddrs string) error {
	return s.UpsertFTSContext(context.Background(), messageID, subject, bodyText, fromAddr, toAddrs, ccAddrs)
}

// UpsertFTSContext writes caller-supplied search fields, honoring cancellation.
// It propagates dialect errors, including PostgreSQL overflow, without the
// terminal policy used by PersistMessageContext. Earlier message commits are
// outside this write; warning or retry decisions belong to the caller.
// See docs/architecture/storage.md#full-text-index for the indexing contracts.
func (s *Store) UpsertFTSContext(ctx context.Context, messageID int64, subject, bodyText, fromAddr, toAddrs, ccAddrs string) error {
	doc := FTSDoc{
		MessageID: messageID,
		Subject:   subject,
		Body:      bodyText,
		FromAddr:  fromAddr,
		ToAddrs:   toAddrs,
		CcAddrs:   ccAddrs,
	}
	return s.withSyncMessageWriteContext(ctx, messageID, func(q querier) error {
		if !s.FTS5Available() {
			return nil
		}
		return s.dialect.FTSUpsert(q, doc)
	})
}

// IndexStoredMessageContext fills or refreshes a message's search entry from stored
// rows. Unchanged entries are left alone, and unavailable FTS is a no-op.
// Load, comparison and upsert errors propagate, including PostgreSQL overflow
// while FTSMatches builds the expected vector. This entry does not use the
// savepoint/terminal policy of PersistMessageContext; callers own any warning.
func (s *Store) IndexStoredMessageContext(ctx context.Context, messageID int64) error {
	return s.IndexStoredMessageWithSenderNameContext(ctx, messageID, "")
}

// IndexStoredMessageWithSenderNameContext is IndexStoredMessageContext for a
// message whose sender name is kept only in its provider payload.
func (s *Store) IndexStoredMessageWithSenderNameContext(ctx context.Context, messageID int64, senderName string) error {
	return s.withSyncMessageWriteContext(ctx, messageID, func(q querier) error {
		if !s.FTS5Available() {
			return nil
		}
		row, err := s.loadDerivedEmailText(q, messageID)
		if err != nil {
			return fmt.Errorf("load stored message for search: %w", err)
		}
		row.fts.Body = row.body
		row.fts.FromAddr = ftsSenderWithName(senderName, row.fts.FromAddr)
		matches, err := s.dialect.FTSMatches(q, row.fts)
		if err != nil {
			return fmt.Errorf("compare stored search entry: %w", err)
		}
		if matches {
			return nil
		}
		return s.dialect.FTSUpsert(q, row.fts)
	})
}

// RefreshStoredMessageFTSContext refreshes a message's search entry from stored
// rows using PersistMessageContext's savepoint-protected overflow policy:
// recognized PostgreSQL tsvector overflows retain a terminal unsearchable
// marker while other errors propagate.
func (s *Store) RefreshStoredMessageFTSContext(ctx context.Context, messageID int64) error {
	return s.withSourceMaintenanceGateContext(ctx, func(tx *loggedTx) error {
		return s.refreshStoredMessageFTSTx(boundQuerier{ctx: ctx, q: tx}, messageID, false)
	})
}

func (s *Store) refreshStoredMessageFTSTx(q querier, messageID int64, skipCurrent bool) error {
	if err := s.requireSyncMessageSourceTx(q, messageID); err != nil {
		return err
	}
	if !s.FTS5Available() {
		return nil
	}
	row, err := s.loadDerivedEmailText(q, messageID)
	if err != nil {
		return fmt.Errorf("load stored message for search: %w", err)
	}
	row.fts.Body = row.body
	// Comparing an oversized document would abort a PostgreSQL transaction.
	if skipCurrent && (!s.IsPostgreSQL() || !ftsDocMayOverflowPG(row.fts)) {
		current, err := s.dialect.FTSMatches(q, row.fts)
		if err != nil {
			return fmt.Errorf("compare stored search entry: %w", err)
		}
		if current {
			return nil
		}
	}
	_, err = s.upsertFTSOrUnsearchable(q, row.fts)
	return err
}

// senderFTSRefreshPageSize bounds the messages RefreshPhoneSenderFTSContext
// reindexes in one transaction.
const senderFTSRefreshPageSize = 500

// RefreshPhoneSenderFTSContext refreshes the search entries of messageType
// messages sent by phone, for a sender name learned after they were indexed.
// Each page commits on its own, so a long history holds no long write lock.
// Current entries are left alone, so a caller can repeat an interrupted run.
func (s *Store) RefreshPhoneSenderFTSContext(ctx context.Context, phone, messageType string) error {
	return s.refreshPhoneSenderFTSPages(ctx, phone, messageType, senderFTSRefreshPageSize)
}

func (s *Store) refreshPhoneSenderFTSPages(ctx context.Context, phone, messageType string, pageSize int) error {
	if !s.FTS5Available() {
		return nil
	}
	// A sender's name applies in every source, and an entry only repeats stored
	// rows, so a sync that owns one source still refreshes the others.
	s = s.withoutSyncScope()
	var afterID int64
	for {
		var ids []int64
		err := s.withSourceMaintenanceGateContext(ctx, func(tx *loggedTx) error {
			rows, err := tx.QueryContext(ctx, `
				SELECT id FROM messages
				WHERE sender_id = (SELECT id FROM participants WHERE phone_number = ?) AND message_type = ? AND id > ?
				ORDER BY id LIMIT ?`, phone, messageType, afterID, pageSize)
			if err != nil {
				return fmt.Errorf("find messages from sender: %w", err)
			}
			ids, err = scanInt64Rows(rows)
			if err := errors.Join(err, rows.Close()); err != nil {
				return fmt.Errorf("find messages from sender: %w", err)
			}
			q := boundQuerier{ctx: ctx, q: tx}
			for _, id := range ids {
				if err := s.refreshStoredMessageFTSTx(q, id, true); err != nil {
					return fmt.Errorf("index message %d: %w", id, err)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(ids) < pageSize {
			return nil
		}
		afterID = ids[len(ids)-1]
	}
}

// BackfillFTS fills missing search entries from existing message data on SQLite.
// PostgreSQL also refreshes entries with an old indexing version.
// Processes in batches to avoid blocking for minutes on large archives.
// The progress callback (if non-nil) is called after each batch with
// (position in ID range, total ID range). Each batch is committed
// independently so partial progress is preserved if interrupted.
// Returns the number of rows inserted. No-op if FTS5 is not available.
//
// Existing entries remain searchable while missing entries are filled. Callers
// recovering from malformed FTS5 shadow tables should use RebuildFTS instead.
func (s *Store) BackfillFTS(progress func(done, total int64)) (int64, error) {
	return s.BackfillFTSContext(context.Background(), progress)
}

// BackfillFTSContext is the request-aware form of BackfillFTS.
func (s *Store) BackfillFTSContext(
	ctx context.Context,
	progress func(done, total int64),
) (int64, error) {
	if !s.FTS5Available() {
		return 0, nil
	}
	return s.backfillFTSMissingContext(ctx, progress)
}

func (s *Store) backfillFTSMissingContext(
	ctx context.Context,
	progress func(done, total int64),
) (int64, error) {
	minID, maxID, err := s.messageIDRangeContext(ctx)
	if err != nil {
		return 0, err
	}
	if maxID == 0 {
		return 0, nil
	}

	batchSQL, err := s.dialect.FTSBackfillMissingBatchSQL(ctx, s.db.DB)
	if err != nil {
		return 0, err
	}
	return s.backfillFTSRangeContext(ctx, batchSQL, minID, maxID, progress)
}

// RebuildFTS fully recreates the FTS index from the underlying message
// tables. Unlike BackfillFTS, this drops and recreates
// the FTS table itself so malformed FTS5 shadow tables are fully replaced.
//
// Ignores the cached fts5Available flag: a corrupt shadow table causes the
// availability probe to fail, which is precisely the symptom this method
// exists to recover from. On successful completion, fts5Available is set to
// true. Returns an error if the binary was built without FTS5 support.
func (s *Store) RebuildFTS(progress func(done, total int64)) (int64, error) {
	return s.RebuildFTSContext(context.Background(), progress)
}

// RebuildFTSContext is the request-aware form of RebuildFTS.
func (s *Store) RebuildFTSContext(
	ctx context.Context,
	progress func(done, total int64),
) (int64, error) {
	// runMaintenance disables the pool-wide 30s statement_timeout for the
	// schema teardown/rebuild. On PG, FTSRebuildSchema runs a full-table
	// `UPDATE messages SET search_fts = NULL` plus a GIN rebuild over a
	// populated table — both can exceed
	// 30s on a large archive and would cancel the rebuild-fts recovery command
	// with SQLSTATE 57014 (finding S1). On SQLite the reset SQL is "" so this
	// is an ordinary transaction around the DROP/CREATE of messages_fts.
	if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
		return s.dialect.FTSRebuildSchema(ctx, tx)
	}); err != nil {
		return 0, err
	}

	minID, maxID, err := s.messageIDRangeContext(ctx)
	if err != nil {
		return 0, err
	}
	if maxID == 0 {
		s.setFTS5Available(true)
		return 0, nil
	}

	indexed, err := s.backfillFTSRangeContext(ctx, s.dialect.FTSBackfillBatchSQL(), minID, maxID, progress)
	if err != nil {
		return indexed, err
	}
	s.setFTS5Available(true)
	return indexed, nil
}

// messageIDRangeContext returns (minID, maxID) using MIN/MAX B-tree lookups
// rather than COUNT(*), which would scan the whole table.
func (s *Store) messageIDRangeContext(ctx context.Context) (int64, int64, error) {
	var minID, maxID int64
	err := s.db.QueryRowContext(ctx,
		"SELECT COALESCE(MIN(id),0), COALESCE(MAX(id),0) FROM messages",
	).Scan(&minID, &maxID)
	if err != nil {
		return 0, 0, fmt.Errorf("get message ID range: %w", err)
	}
	return minID, maxID, nil
}

// backfillFTSRangeContext indexes messages with id in [minID, maxID] in batches
// using the supplied full or missing-only query. Each batch is committed
// independently so partial progress is preserved if interrupted.
func (s *Store) backfillFTSRangeContext(
	ctx context.Context,
	batchSQL string,
	minID, maxID int64,
	progress func(done, total int64),
) (int64, error) {
	const batchSize = 5000
	idRange := maxID - minID + 1
	var indexed int64
	cursor := minID

	for cursor <= maxID {
		batchEnd := cursor + batchSize
		n, err := s.backfillFTSBatchContext(ctx, batchSQL, cursor, batchEnd)
		if err != nil {
			// Only the specific PG tsvector-overflow error (a single
			// pathological row whose body exceeds PostgreSQL's tsvector
			// limit) is recoverable by retrying the batch row by row and
			// skipping the offending row(s). EVERY OTHER error (dead
			// connection, a non-size SQLSTATE, etc.) is systemic — it would
			// hit every row and silently skip the whole archive —
			// so it must ABORT and propagate, not be masked as success.
			if !s.dialect.IsFTSValueTooLargeError(err) {
				return indexed, err
			}
			n, err = s.backfillFTSRowByRowContext(ctx, batchSQL, cursor, batchEnd)
			if err != nil {
				return indexed, err
			}
		}
		indexed += n
		cursor = batchEnd

		if progress != nil {
			pos := min(cursor-minID, idRange)
			progress(pos, idRange)
		}
	}
	return indexed, nil
}

// backfillFTSRowByRow re-runs the batch backfill one message id at a time over
// [fromID, toID), called only after a whole-batch failure that was classified
// as the recoverable PG tsvector-overflow error. A row is skipped (with a
// logged warning naming the id) ONLY when its per-row failure is itself the
// tsvector-overflow error; any OTHER per-row error aborts and is returned so a
// systemic failure cannot be swallowed. Returns the number of rows indexed.
//
// A skipped row is NOT left with search_fts NULL or an obsolete
// indexing_version: either state means "needs backfill", so leaving a
// permanently-unindexable row stale would make backfill re-run forever,
// re-hitting the same overflow each time. Instead the row is marked with a
// non-NULL empty tsvector at the current layout version; the row is correctly
// unsearchable (an empty vector matches nothing). This skip write is PG-only —
// the overflow error is PG-specific (IsFTSValueTooLargeError is always false on
// SQLite), so the PG-syntax empty-tsvector literal is safe.
func (s *Store) backfillFTSRowByRowContext(
	ctx context.Context,
	batchSQL string,
	fromID, toID int64,
) (int64, error) {
	var indexed int64
	for id := fromID; id < toID; id++ {
		n, err := s.backfillFTSBatchContext(ctx, batchSQL, id, id+1)
		if err != nil {
			if !s.dialect.IsFTSValueTooLargeError(err) {
				return indexed, err
			}
			// Mark the overflow row terminal with a non-NULL empty tsvector so
			// FTSNeedsBackfill stops flagging it and backfill cannot loop on it
			// forever. Keep the warning so the skipped id is still logged.
			slog.Warn("skipping message in FTS backfill",
				slog.Int64("message_id", id),
				slog.Any("error", err))
			if uerr := markFTSMessageUnsearchable(boundQuerier{ctx: ctx, q: s.db}, id); uerr != nil {
				return indexed, fmt.Errorf("mark FTS-overflow row %d terminal: %w", id, uerr)
			}
			continue
		}
		indexed += n
	}
	return indexed, nil
}

// backfillFTSBatchErrHook is a test-only seam: when non-nil it is consulted
// before each batch's UPDATE, and a non-nil return forces backfillFTSBatch to
// fail for the given id range. It lets tests exercise backfillFTSRowByRow's
// skip-and-continue fallback deterministically without depending on a body that
// happens to overflow PostgreSQL's tsvector limit after the LEFT cap. Nil (and
// thus a no-op) in production; only export_test.go ever sets it, and it is
// per-Store: see the field's declaration on Store.

// backfillFTSBatch inserts FTS rows for messages with id in [fromID, toID).
//
// Each batch runs under runMaintenance so the pool-wide 30s statement_timeout
// is disabled for the batch: a 5000-row tsvector rewrite can exceed 30s on a
// large archive (finding S1). Each batch remains its own committed transaction,
// preserving the existing "partial progress is preserved if interrupted"
// semantics. No-op timeout reset on SQLite.
func (s *Store) backfillFTSBatchContext(
	ctx context.Context,
	batchSQL string,
	fromID, toID int64,
) (int64, error) {
	if s.backfillFTSBatchErrHook != nil {
		if err := s.backfillFTSBatchErrHook(fromID, toID); err != nil {
			return 0, err
		}
	}
	var affected int64
	err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
		if s.IsPostgreSQL() {
			var err error
			affected, err = s.backfillPostgresFTS(ctx, tx, batchSQL, fromID, toID)
			return err
		}
		result, err := tx.ExecContext(ctx, batchSQL, fromID, toID)
		if err != nil {
			return err
		}
		if affected, err = result.RowsAffected(); err != nil || affected == 0 {
			return err
		}
		return s.indexSQLiteBeeperSenders(ctx, tx, fromID, toID)
	})
	return affected, err
}

const latestConversationPreviewSubquery = `(SELECT snippet FROM messages
	WHERE conversation_id = conversations.id
	  AND deleted_at IS NULL
	ORDER BY COALESCE(sent_at, received_at, internal_date) DESC NULLS LAST, id DESC
	LIMIT 1)`

// RecomputeConversationStats updates the denormalized stats columns on all conversations
// belonging to the given source. It recomputes message_count, participant_count,
// last_message_at, and last_message_preview from the current table state.
// Safe to call multiple times — always produces the same result (idempotent).
func (s *Store) RecomputeConversationStats(sourceID int64) error {
	return s.RecomputeConversationStatsContext(context.Background(), sourceID)
}

// RecomputeConversationStatsContext updates the denormalized stats columns on
// all conversations belonging to the given source and honors ctx while
// waiting for the database and executing the update.
func (s *Store) RecomputeConversationStatsContext(ctx context.Context, sourceID int64) error {
	if err := s.requireSyncSource(sourceID); err != nil {
		return err
	}
	write := func(q querier) error {
		return s.recomputeConversationStatsWith(q, "source_id = ?", sourceID)
	}
	if s.syncGeneration != nil {
		return s.withTxContext(ctx, func(tx *loggedTx) error {
			return write(boundQuerier{ctx: ctx, q: tx})
		})
	}
	return write(boundQuerier{ctx: ctx, q: s.db})
}

// RecomputeConversationStatsForMessage updates the denormalized stats only for
// the conversation containing messageID.
func (s *Store) RecomputeConversationStatsForMessage(messageID int64) error {
	return s.RecomputeConversationStatsForMessageContext(context.Background(), messageID)
}

// RecomputeConversationStatsForMessageContext is the request-aware form of
// RecomputeConversationStatsForMessage.
func (s *Store) RecomputeConversationStatsForMessageContext(ctx context.Context, messageID int64) error {
	write := func(q querier) error {
		if err := s.requireSyncMessageSourceTx(q, messageID); err != nil {
			return err
		}
		return s.recomputeConversationStatsWith(q,
			"id = (SELECT conversation_id FROM messages WHERE id = ?)", messageID)
	}
	if s.syncGeneration != nil {
		return s.withTxContext(ctx, func(tx *loggedTx) error {
			return write(boundQuerier{ctx: ctx, q: tx})
		})
	}
	return write(boundQuerier{ctx: ctx, q: s.db})
}

// RecomputeConversationStatsForConversationContext refreshes one touched chat,
// including partial imports that stopped before the source finished syncing.
func (s *Store) RecomputeConversationStatsForConversationContext(ctx context.Context, conversationID int64) error {
	write := func(q querier) error {
		if err := s.requireSyncConversationSourceTx(q, conversationID); err != nil {
			return err
		}
		return s.recomputeConversationStatsWith(q, "id = ?", conversationID)
	}
	if s.syncGeneration != nil {
		return s.withTxContext(ctx, func(tx *loggedTx) error {
			return write(boundQuerier{ctx: ctx, q: tx})
		})
	}
	return write(boundQuerier{ctx: ctx, q: s.db})
}

func (s *Store) recomputeConversationStatsWith(q querier, whereClause string, arg any) error {
	// Avoid a self-join: SQLite may scan all conversations for each source row.
	const messageCount = `(SELECT COUNT(*) FROM messages WHERE conversation_id = conversations.id AND deleted_at IS NULL)`
	const participantCount = `(SELECT COUNT(*) FROM conversation_participants WHERE conversation_id = conversations.id)`
	const lastMessageAt = `(SELECT MAX(COALESCE(sent_at, received_at, internal_date)) FROM messages WHERE conversation_id = conversations.id AND deleted_at IS NULL)`
	_, err := q.Exec(fmt.Sprintf(`
		UPDATE conversations
		SET message_count = %s,
			participant_count = %s,
			last_message_at = %s,
			last_message_preview = %s
		WHERE %s
		  AND (
			conversations.message_count IS DISTINCT FROM %s
			OR conversations.participant_count IS DISTINCT FROM %s
			OR conversations.last_message_at IS DISTINCT FROM %s
			OR conversations.last_message_preview IS DISTINCT FROM %s
		  )
	`, messageCount, participantCount, lastMessageAt, latestConversationPreviewSubquery, whereClause,
		messageCount, participantCount, lastMessageAt, latestConversationPreviewSubquery), arg)
	if err != nil {
		return fmt.Errorf("recompute conversation stats: %w", err)
	}
	return nil
}

// RecomputeConversationPreviewIfMatches refreshes one denormalized preview
// from current message state only if it still equals expected. It returns
// whether the guarded row was updated.
func (s *Store) RecomputeConversationPreviewIfMatches(ctx context.Context, conversationID int64, expected string) (bool, error) {
	result, err := s.db.ExecContext(ctx, s.Rebind(fmt.Sprintf(`UPDATE conversations
		SET last_message_preview = %s
		WHERE id = ? AND last_message_preview = ?`, latestConversationPreviewSubquery)),
		conversationID, expected)
	if err != nil {
		return false, fmt.Errorf("recompute conversation preview: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read recomputed conversation preview count: %w", err)
	}
	return updated > 0, nil
}

// ForEachTeamsHostedContentBody invokes fn with (messageID, bodyHTML) for every
// message of the given source whose HTML body contains a hostedContents URL, so
// callers can re-fetch inline media.
func (s *Store) ForEachTeamsHostedContentBody(ctx context.Context, sourceID int64, fn func(messageID int64, bodyHTML string) error) error {
	return s.forEachHostedContentBody(ctx, `
		SELECT mb.message_id, mb.body_html
		FROM message_bodies mb
		JOIN messages m ON m.id = mb.message_id
		WHERE m.source_id = ?
		  AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages am WHERE am.message_id = m.id)
		  AND mb.body_html LIKE '%hostedContents%'
	`, sourceID, fn)
}

// ForEachTeamsIncompleteHostedContentBody is like ForEachTeamsHostedContentBody
// but yields only messages whose number of distinct hostedContents references
// in body_html exceeds the count of inline image files already stored for them
// — i.e. messages whose inline media was not fully downloaded (transient fetch
// failures). Policy-skipped markers are yielded only when the current policy
// now permits them, or when a participant limit is configured but no
// authoritative roster is archived — the importer re-resolves membership
// before it evaluates the threshold. Used to retry just actionable gaps
// instead of re-fetching everything or repeatedly walking unchanged
// exclusions.
func (s *Store) ForEachTeamsIncompleteHostedContentBody(
	ctx context.Context,
	sourceID int64,
	policy attachmentpolicy.Policy,
	fn func(messageID int64, bodyHTML string) error,
) error {
	type bodyRow struct {
		id             int64
		body           string
		hostedRefCount int
	}
	var buf []bodyRow

	rows, err := s.db.QueryContext(ctx, `
		SELECT mb.message_id, mb.body_html,
		       (SELECT COUNT(*) FROM attachments a
		        WHERE a.message_id = mb.message_id
		          AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = a.id)
		          AND a.storage_path NOT LIKE 'http%' AND a.storage_path != ''
		          AND a.content_hash != ''),
		       EXISTS (
		         SELECT 1 FROM attachments a
		         WHERE a.message_id = mb.message_id
		           AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = a.id)
		           AND a.source_attachment_id LIKE 'teams:inline:%'
		           AND COALESCE(a.content_hash, '') = ''
		       )
		FROM message_bodies mb
		JOIN messages m ON m.id = mb.message_id
		WHERE m.source_id = ?
		  AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages am WHERE am.message_id = m.id)
		  AND mb.body_html LIKE '%hostedContents%'
	`, sourceID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var messageID int64
		var bodyHTML sql.NullString
		var localAttachmentRows int
		var hasUnstoredMarker bool
		if err := rows.Scan(&messageID, &bodyHTML, &localAttachmentRows, &hasUnstoredMarker); err != nil {
			_ = rows.Close()
			return err
		}
		if !bodyHTML.Valid || bodyHTML.String == "" {
			continue
		}
		hostedRefCount := countDistinctHostedContentRefs(bodyHTML.String)
		if hostedRefCount > localAttachmentRows || hasUnstoredMarker {
			buf = append(buf, bodyRow{id: messageID, body: bodyHTML.String, hostedRefCount: hostedRefCount})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, r := range buf {
		refs, err := s.MessageTeamsInlineAttachments(ctx, r.id)
		if err != nil {
			return err
		}
		eligible := r.hostedRefCount > len(refs)
		var membership ConversationMembership
		membershipPolicy := policy
		membershipLoaded := false
		for _, ref := range refs {
			if ref.ContentHash != "" {
				continue
			}
			if attachmentpolicy.RetryEligible(ref.State) {
				eligible = true
				break
			}
			if ref.State != attachmentpolicy.StateSkipped {
				continue
			}
			if !membershipLoaded {
				membership, err = s.AttachmentConversationMembershipContext(ctx, r.id)
				if err != nil {
					return err
				}
				membershipLoaded = true
				if !membership.RosterArchived && policy.MaxParticipants > 0 {
					// No authoritative roster is archived, so the accumulated
					// participant count cannot decide the threshold. Yield the
					// message and let the importer re-resolve membership before
					// it evaluates the policy; the other rules still apply here.
					membershipPolicy.MaxParticipants = 0
				}
			}
			if membershipPolicy.Allows(membership.Conversation, int64(ref.Size)) {
				eligible = true
				break
			}
		}
		if !eligible {
			continue
		}
		if err := fn(r.id, r.body); err != nil {
			return err
		}
	}
	return nil
}

var teamsHostedContentURLRe = regexp.MustCompile(`https?://[^"'\s)]+/hostedContents/[^"'\s)]+/\$value`)

func countDistinctHostedContentRefs(bodyHTML string) int {
	refs := teamsHostedContentURLRe.FindAllString(bodyHTML, -1)
	if len(refs) == 0 {
		return 0
	}
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		seen[ref] = struct{}{}
	}
	return len(seen)
}

// forEachHostedContentBody runs query (a single ? = sourceID, selecting
// message_id, body_html) and invokes fn per row. The matching rows are read
// fully and the read cursor is closed BEFORE any callback runs: callers
// typically write (e.g. UpsertAttachment) inside fn, and holding a streaming
// read cursor open across those writes pins a second pooled connection and
// contends for SQLite's single writer ("database is locked"). Returning an
// error from fn stops iteration and is returned.
func (s *Store) forEachHostedContentBody(ctx context.Context, query string, sourceID int64, fn func(messageID int64, bodyHTML string) error) error {
	type bodyRow struct {
		id   int64
		body string
	}
	var buf []bodyRow

	rows, err := s.db.QueryContext(ctx, query, sourceID)
	if err != nil {
		return err
	}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		var messageID int64
		var bodyHTML sql.NullString
		if err := rows.Scan(&messageID, &bodyHTML); err != nil {
			_ = rows.Close()
			return err
		}
		if !bodyHTML.Valid || bodyHTML.String == "" {
			continue
		}
		buf = append(buf, bodyRow{id: messageID, body: bodyHTML.String})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	// Release the read cursor (and its connection) before the write callbacks.
	if err := rows.Close(); err != nil {
		return err
	}

	for _, r := range buf {
		if err := fn(r.id, r.body); err != nil {
			return err
		}
	}
	return nil
}

// EnsureConversationWithType gets or creates a conversation with an
// explicit conversation_type. Unlike EnsureConversation (which hardcodes
// 'email_thread'), this accepts the type as a parameter, making it
// suitable for WhatsApp and other messaging platforms.
//
// Concurrent first-inserts converge via INSERT ... ON CONFLICT DO UPDATE
// RETURNING id. On conflict, conversation_type is overwritten with the
// caller's value and title is overwritten only when the caller supplies
// a non-empty title — preserves the prior behavior of not blanking out
// stored titles when re-syncs pass an empty value.
func (s *Store) EnsureConversationWithType(sourceID int64, sourceConversationID, conversationType, title string) (int64, error) {
	return s.EnsureConversationWithTypeContext(context.Background(), sourceID, sourceConversationID, conversationType, title)
}

// EnsureConversationWithTypeContext honors cancellation during EnsureConversationWithType.
func (s *Store) EnsureConversationWithTypeContext(ctx context.Context, sourceID int64, sourceConversationID, conversationType, title string) (int64, error) {
	return s.ensureConversationPolicyContext(ctx, sourceID, sourceConversationID, conversationType, title, false)
}

func (s *Store) ensureConversationPolicyContext(ctx context.Context, sourceID int64, providerID, conversationType, title string, legacy bool) (int64, error) {
	if err := s.requireSyncSource(sourceID); err != nil {
		return 0, err
	}
	if id, ok, err := s.ensureClassifiedConversationContext(ctx, sourceID, providerID, conversationType, title, legacy); err != nil || ok {
		return id, err
	}
	// Classifying a new room takes the exclusive policy lock. A transaction
	// that already holds the shared lock would wait on itself.
	if tx := writableSnapshot(ctx, s.db.DB); tx != nil && tx.conversationPolicyShared {
		return 0, errors.New("create a new conversation before its source write transaction")
	}
	var id int64
	err := s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
		var err error
		if legacy {
			id, err = ensureConversation(boundQuerier{ctx: ctx, q: tx}, s.dialect, sourceID, providerID, title)
		} else {
			id, err = ensureConversationWithType(boundQuerier{ctx: ctx, q: tx}, s.dialect, sourceID, providerID, conversationType, title)
		}
		if err != nil {
			return err
		}
		settings, _, err := s.conversationPolicySettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		_, err = s.refreshConversationPolicyTx(ctx, tx, settings, time.Now(), conversationPolicyRefreshPlan{ids: []int64{id}})
		return err
	})
	return id, err
}

// ensureClassifiedConversationContext updates an existing conversation under
// the shared policy fence when the update cannot change eligibility, so a
// re-synced thread does not wait for long analytical reads. Eligibility reads
// only policy rows and source types, never the conversation type or title.
// A room that still needs its first policy row reports !ok and takes the
// exclusive path, which classifies it in the same transaction.
func (s *Store) ensureClassifiedConversationContext(ctx context.Context, sourceID int64, providerID, conversationType, title string, legacy bool) (int64, bool, error) {
	// A new conversation always needs the exclusive path. Check outside any
	// transaction so creation pays no extra transaction; the shared
	// transaction below re-checks everything it relies on.
	var exists bool
	if err := s.db.QueryRowContext(ctx, s.Rebind(`SELECT EXISTS(SELECT 1 FROM conversations
		WHERE source_id = ? AND source_conversation_id = ?)`), sourceID, providerID).Scan(&exists); err != nil {
		return 0, false, fmt.Errorf("check existing conversation: %w", err)
	}
	if !exists {
		return 0, false, nil
	}
	var id int64
	var ok bool
	err := s.withConversationPolicySharedTx(ctx, func(tx *loggedTx) error {
		if s.IsPostgreSQL() {
			return nil
		}
		// Reserve the SQLite writer before reading. A deferred transaction
		// whose read snapshot predates another commit cannot upgrade to a
		// write, and fails at once instead of waiting.
		if _, err := tx.ExecContext(ctx, `UPDATE embedding_change_clock SET sequence = sequence WHERE singleton = 1`); err != nil {
			return fmt.Errorf("reserve writer for conversation update: %w", err)
		}
		return nil
	}, func(tx *loggedTx) error {
		var classified bool
		var priorTitle string
		var sourceType, sourceIdentifier, priorType string
		err := tx.QueryRowContext(ctx, `SELECT c.id,
			EXISTS(SELECT 1 FROM conversation_policy p WHERE p.conversation_id = c.id),
			src.source_type, src.identifier, c.conversation_type, COALESCE(c.title, '')
			FROM conversations c JOIN sources src ON src.id = c.source_id
			WHERE c.source_id = ? AND c.source_conversation_id = ?`, sourceID, providerID).
			Scan(&id, &classified, &sourceType, &sourceIdentifier, &priorType, &priorTitle)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("find conversation for policy fast path: %w", err)
		}
		if !classified {
			if conversationpolicy.Supported(sourceType) {
				return nil
			}
			settings, _, err := s.conversationPolicySettingsTx(ctx, tx)
			if err != nil {
				return err
			}
			for _, override := range settings.Overrides {
				if override.SourceType == sourceType && override.SourceIdentifier == sourceIdentifier && override.ConversationID == providerID {
					return nil
				}
			}
		}
		if s.ensureConversationFastPathHook != nil {
			s.ensureConversationFastPathHook()
		}
		// Even a no-op SQLite upsert advances the AUTOINCREMENT counter.
		if legacy || (priorType == conversationType && (title == "" || title == priorTitle)) {
			ok = true
			return nil
		}
		q := boundQuerier{ctx: ctx, q: tx}
		id, err = ensureConversationWithType(q, s.dialect, sourceID, providerID, conversationType, title)
		if err != nil {
			return err
		}
		ok = true
		// A Beeper self proof is valid only for the room type it was observed
		// in, so a type change can change the room's attributed activity.
		if priorType != conversationType {
			return markConversationPolicyActivityDirtyWith(q, id)
		}
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return id, ok, nil
}

// SetConversationTitle applies an explicit provider title, including removal.
func (s *Store) SetConversationTitle(ctx context.Context, sourceID, conversationID int64, title string) error {
	if err := s.requireSyncSource(sourceID); err != nil {
		return err
	}
	write := func(q querier) error {
		_, err := q.Exec(fmt.Sprintf(`UPDATE conversations SET title = ?, updated_at = %s
			WHERE id = ? AND source_id = ? AND COALESCE(title, '') <> ?`, s.dialect.Now()),
			title, conversationID, sourceID, title)
		return err
	}
	if s.syncGeneration != nil {
		return s.withTxContext(ctx, func(tx *loggedTx) error { return write(boundQuerier{ctx: ctx, q: tx}) })
	}
	return write(boundQuerier{ctx: ctx, q: s.db})
}

func ensureConversationWithType(q querier, dialect Dialect, sourceID int64, sourceConversationID, conversationType, title string) (int64, error) {
	return ensureConversationWithTypePolicy(q, dialect, sourceID, sourceConversationID, conversationType, title, false)
}

func ensureConversationWithTypePolicy(
	q querier, dialect Dialect, sourceID int64, sourceConversationID, conversationType, title string,
	preserveExistingType bool,
) (int64, error) {
	now := dialect.Now()
	var id int64
	if preserveExistingType {
		err := q.QueryRow(fmt.Sprintf(`
			INSERT INTO conversations (source_id, source_conversation_id, conversation_type, title, created_at, updated_at)
			VALUES (?, ?, ?, ?, %s, %s)
			ON CONFLICT (source_id, source_conversation_id) DO UPDATE
			SET title = CASE WHEN EXCLUDED.title IS NOT NULL AND EXCLUDED.title != ''
			                 THEN EXCLUDED.title ELSE conversations.title END,
			    updated_at = %s
			WHERE EXCLUDED.title IS NOT NULL AND EXCLUDED.title != ''
			  AND COALESCE(conversations.title, '') <> EXCLUDED.title
			RETURNING id
		`, now, now, now), sourceID, sourceConversationID, conversationType, title).Scan(&id)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if err := q.QueryRow(
			`SELECT id FROM conversations WHERE source_id = ? AND source_conversation_id = ?`,
			sourceID, sourceConversationID,
		).Scan(&id); err != nil {
			return 0, fmt.Errorf("ensure conversation %d/%q: %w", sourceID, sourceConversationID, err)
		}
		return id, nil
	}
	// The conflict UPDATE only fires when it would change something. The
	// SQLite activity conversation trigger requeues every message in the
	// conversation on ANY conversations UPDATE, so an unconditional upsert
	// would replay whole threads once per persisted message. A filtered
	// conflict emits no RETURNING row, hence the lookup fallback.
	err := q.QueryRow(fmt.Sprintf(`
		INSERT INTO conversations (source_id, source_conversation_id, conversation_type, title, created_at, updated_at)
		VALUES (?, ?, ?, ?, %s, %s)
		ON CONFLICT (source_id, source_conversation_id) DO UPDATE
		SET conversation_type = EXCLUDED.conversation_type,
		    title = CASE WHEN EXCLUDED.title IS NOT NULL AND EXCLUDED.title != ''
		                 THEN EXCLUDED.title ELSE conversations.title END,
		    updated_at = %s
		WHERE conversations.conversation_type <> EXCLUDED.conversation_type
		   OR (EXCLUDED.title IS NOT NULL AND EXCLUDED.title != ''
		       AND COALESCE(conversations.title, '') <> EXCLUDED.title)
		RETURNING id
	`, now, now, now), sourceID, sourceConversationID, conversationType, title).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err := q.QueryRow(
		`SELECT id FROM conversations WHERE source_id = ? AND source_conversation_id = ?`,
		sourceID, sourceConversationID,
	).Scan(&id); err != nil {
		return 0, fmt.Errorf("ensure conversation %d/%q: %w",
			sourceID, sourceConversationID, err)
	}
	return id, nil
}

// EnsureParticipantByPhone gets or creates a participant by phone number.
// Phone must start with "+" (E.164 format). Returns an error for empty or
// invalid phone numbers to prevent database pollution.
// Also creates a participant_identifiers row with the given identifierType
// (e.g., "whatsapp", "imessage", "google_voice").
func (s *Store) EnsureParticipantByPhone(ctx context.Context, phone, displayName, identifierType string) (int64, error) {
	id, _, err := s.EnsureNamedParticipantByPhone(ctx, phone, displayName, identifierType)
	return id, err
}

// EnsureNamedParticipantByPhone is EnsureParticipantByPhone for callers that
// indexed messages before they knew the sender's name. named reports that an
// existing participant without a name took displayName.
func (s *Store) EnsureNamedParticipantByPhone(ctx context.Context, phone, displayName, identifierType string) (id int64, named bool, err error) {
	err = s.withAttributionTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		var err error
		id, named, err = s.ensureParticipantByPhoneTx(ctx, tx, phone, displayName, identifierType)
		return err
	})
	if err != nil {
		return 0, false, err
	}
	return id, named, nil
}

// EnsurePhoneParticipantContext gets or creates a participant for an E.164
// phone observed without a messaging service, such as a meeting attendee.
func (s *Store) EnsurePhoneParticipantContext(ctx context.Context, phone, displayName string) (int64, error) {
	var id int64
	err := s.withAttributionTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		var err error
		id, _, err = s.ensureParticipantByPhoneTx(ctx, tx, phone, displayName, PhoneIdentifierType)
		return err
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// EnsurePhoneParticipantFromSourceContext is EnsurePhoneParticipantContext
// for a number read from one source's message. The number is recorded as that
// source's observation, so the source supports exactly this number for the
// participant, whatever identifier row carries it, until the source is deleted.
func (s *Store) EnsurePhoneParticipantFromSourceContext(ctx context.Context, sourceID int64, phone, displayName string) (int64, error) {
	id, err := s.EnsurePhoneParticipantContext(ctx, phone, displayName)
	if err != nil {
		return 0, err
	}
	sourceRef := "message_sender"
	if _, err := s.RecordContactObservationContext(ctx, id, ParticipantContactObservationInput{
		SourceID: &sourceID, AddressKind: ContactAddressPhone, OriginalValue: phone,
		Envelope: ValueEnvelopeInput{Source: ProvenanceArchiveObservation, SourceRef: &sourceRef},
	}); err != nil {
		return 0, fmt.Errorf("record message sender phone for participant %d: %w", id, err)
	}
	return id, nil
}

// ensureParticipantByPhoneTx is EnsureParticipantByPhone inside a caller's
// transaction. It also reports whether an existing participant without a name
// took displayName. The caller holds the identity-mutation lock.
func (s *Store) ensureParticipantByPhoneTx(
	ctx context.Context, tx *loggedTx, phone, displayName, identifierType string,
) (int64, bool, error) {
	if phone == "" {
		return 0, false, errors.New("phone number is required")
	}
	if !strings.HasPrefix(phone, "+") {
		// Name the rule, not the number: errors reach logs and API responses.
		return 0, false, errors.New("phone number must be in E.164 format (starting with +)")
	}

	// The conflict target mirrors the partial unique index on
	// participants(phone_number) WHERE phone_number IS NOT NULL exactly,
	// which is required by both PG and SQLite for partial-index ON CONFLICT
	// to bind. INSERT ... DO NOTHING lets the actual insert be distinguished
	// from an existing participant; a guarded UPDATE then reports whether an
	// existing blank display name was really filled.
	var id int64
	displayNameChanged := false
	err := func() error {
		now := s.dialect.Now()
		for range 3 {
			insertResult, err := tx.ExecContext(ctx, fmt.Sprintf(`
				INSERT INTO participants (phone_number, display_name, created_at, updated_at)
				VALUES (?, ?, %s, %s)
				ON CONFLICT (phone_number) WHERE phone_number IS NOT NULL
					DO NOTHING
			`, now, now), phone, displayName)
			if err != nil {
				return fmt.Errorf("insert participant by phone: %w", err)
			}
			inserted, err := insertResult.RowsAffected()
			if err != nil {
				return fmt.Errorf("check participant by phone insert: %w", err)
			}
			if inserted > 0 {
				if err := s.bumpParticipantDisplayNameRevisionContext(ctx, tx); err != nil {
					return err
				}
			}
			if inserted == 0 && displayName != "" {
				updateResult, err := tx.ExecContext(ctx, `
					UPDATE participants SET display_name = ?
					WHERE phone_number = ?
					  AND COALESCE(NULLIF(TRIM(display_name), ''), '') = ''
					  AND ? != ''
					  AND (display_name IS NULL OR display_name <> ?)
				`, displayName, phone, displayName, displayName)
				if err != nil {
					return fmt.Errorf("backfill participant by phone: %w", err)
				}
				displayNameChanged, err = s.bumpParticipantDisplayNameRevisionIfChangedContext(ctx, tx, updateResult)
				if err != nil {
					return err
				}
			}
			lookupErr := tx.QueryRowContext(ctx,
				`SELECT id FROM participants WHERE phone_number = ?`+s.dialect.SelectForUpdate(),
				phone,
			).Scan(&id)
			if lookupErr == nil {
				break
			}
			if !errors.Is(lookupErr, sql.ErrNoRows) {
				return fmt.Errorf("lookup participant by phone: %w", lookupErr)
			}
		}
		if id == 0 {
			return errors.New("ensure participant by phone after concurrent deletion")
		}

		// Ensure a participant_identifiers row exists for this identifierType
		// and attach service/scope metadata whenever the importer namespace is
		// unambiguous. A repeat call repairs metadata but does not repoint the
		// identifier away from its existing participant.
		classificationColumns, err := s.participantIdentifierClassificationColumnsTx(ctx, tx)
		if err != nil {
			return err
		}
		finish := func(result sql.Result) error {
			if result != nil {
				if err := s.bumpParticipantIdentifierRevisionIfChanged(ctx, tx, result); err != nil {
					return err
				}
			}
			if identifierType != PhoneIdentifierType {
				// Drop the generic row only once this participant really
				// holds another row for the number; the insert above can
				// yield to another participant's identifier.
				removed, err := tx.ExecContext(ctx, `DELETE FROM participant_identifiers
					WHERE participant_id = ? AND identifier_type = ? AND identifier_value = ?
					  AND EXISTS (SELECT 1 FROM participant_identifiers other
						WHERE other.participant_id = ? AND other.identifier_value = ?
						  AND other.identifier_type <> ?)`,
					id, PhoneIdentifierType, phone, id, phone, PhoneIdentifierType)
				if err != nil {
					return fmt.Errorf("replace generic phone identifier: %w", err)
				}
				if err := s.bumpParticipantIdentifierRevisionIfChanged(ctx, tx, removed); err != nil {
					return err
				}
			}
			if !displayNameChanged {
				return nil
			}
			return s.invalidateParticipantPersonEnrichmentTx(
				ctx, tx, id)
		}
		// One identifier row per number keeps profiles from listing it twice.
		// Owner attribution matches any identifier value, so the generic
		// phone row is written only when no service row already carries the
		// number, and a service row replaces it (see finish).
		if identifierType == PhoneIdentifierType {
			var existing int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM participant_identifiers
				WHERE participant_id = ? AND identifier_value = ?`, id, phone).Scan(&existing); err != nil {
				return fmt.Errorf("check participant identifiers: %w", err)
			}
			if existing > 0 {
				return finish(nil)
			}
		}
		if !classificationColumns {
			result, err := tx.ExecContext(ctx, `INSERT INTO participant_identifiers (
					participant_id, identifier_type, identifier_value, is_primary
				) VALUES (?, ?, ?, TRUE)
				ON CONFLICT (identifier_type, identifier_value) DO NOTHING`,
				id, identifierType, phone)
			if err != nil {
				return fmt.Errorf("insert participant identifier: %w", err)
			}
			return finish(result)
		}
		serviceSlug, scopeKind, scopeValue := participantIdentifierClassificationValues(
			identifierType, phone,
		)
		result, err := tx.ExecContext(ctx, `INSERT INTO participant_identifiers (
				participant_id, identifier_type, identifier_value, is_primary,
				service_id, scope_kind, scope_value
			) VALUES (?, ?, ?, TRUE,
				(SELECT id FROM communication_services WHERE slug = ?), ?, ?)
			ON CONFLICT (identifier_type, identifier_value) DO UPDATE SET
				service_id = COALESCE(excluded.service_id, participant_identifiers.service_id),
				scope_kind = CASE WHEN excluded.service_id IS NOT NULL
					THEN excluded.scope_kind ELSE participant_identifiers.scope_kind END,
				scope_value = CASE WHEN excluded.service_id IS NOT NULL
					THEN excluded.scope_value ELSE participant_identifiers.scope_value END
			WHERE excluded.service_id IS NOT NULL AND (
				participant_identifiers.service_id IS NULL OR
				participant_identifiers.service_id <> excluded.service_id OR
				(participant_identifiers.scope_kind IS NULL AND
					excluded.scope_kind IS NOT NULL) OR
				(participant_identifiers.scope_kind IS NOT NULL AND
					excluded.scope_kind IS NULL) OR
				participant_identifiers.scope_kind <> excluded.scope_kind OR
				(participant_identifiers.scope_value IS NULL AND
					excluded.scope_value IS NOT NULL) OR
				(participant_identifiers.scope_value IS NOT NULL AND
					excluded.scope_value IS NULL) OR
				participant_identifiers.scope_value <> excluded.scope_value
			)`,
			id, identifierType, phone, serviceSlug, scopeKind, scopeValue)
		if err != nil {
			return fmt.Errorf("insert participant identifier: %w", err)
		}
		return finish(result)
	}()
	if err != nil {
		return 0, false, err
	}

	return id, displayNameChanged, nil
}

// SplitConversationParticipantContext moves an imported placeholder's archived
// history to a conversation-specific address, including messages absent on replay.
func (s *Store) SplitConversationParticipantContext(ctx context.Context, sourceID, convID int64, email string, addr mime.Address) error {
	return s.withAttributionTxContext(ctx, attributionLock{Sources: []int64{sourceID}}, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		if err := s.requireSyncConversationSourceTx(q, convID); err != nil {
			return err
		}
		var oldID int64
		err := q.QueryRow("SELECT id FROM participants WHERE email_address = ?", email).Scan(&oldID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		rows, err := tx.QueryContext(ctx, `SELECT id FROM messages m WHERE conversation_id = ? AND (
			sender_id = ? OR EXISTS (SELECT 1 FROM message_recipients WHERE message_id=m.id AND participant_id=?)
			OR EXISTS (SELECT 1 FROM reactions WHERE message_id=m.id AND participant_id=?)) ORDER BY id`, convID, oldID, oldID, oldID)
		if err != nil {
			return err
		}
		ids, err := scanInt64Rows(rows)
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			var member bool
			if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM conversation_participants WHERE conversation_id=? AND participant_id=?)`, convID, oldID).Scan(&member); err != nil || !member {
				return err
			}
		}
		newID, err := ensureParticipantWith(q, s.dialect, addr.Email, addr.Name, addr.Domain, func() error {
			return s.bumpParticipantDisplayNameRevisionContext(ctx, tx)
		})
		if err != nil {
			return err
		}
		if err := repointSplitMembershipWith(q, convID, oldID, newID); err != nil {
			return err
		}
		for _, id := range ids {
			if err := s.lockMessageForRecipientWrite(q, id); err != nil {
				return err
			}
			if _, err := q.Exec(`UPDATE messages SET sender_id=? WHERE id=? AND sender_id=?`, newID, id, oldID); err != nil {
				return err
			}
			if err := repointSplitRecipientsWith(q, id, oldID, newID, addr.Email); err != nil {
				return err
			}
			if _, err := q.Exec(`DELETE FROM reactions WHERE message_id=? AND participant_id=? AND EXISTS (
				SELECT 1 FROM reactions r2 WHERE r2.message_id=reactions.message_id AND r2.participant_id=?
				AND r2.reaction_type=reactions.reaction_type AND r2.reaction_value=reactions.reaction_value)`, id, oldID, newID); err != nil {
				return err
			}
			if _, err := q.Exec(`UPDATE reactions SET participant_id=? WHERE message_id=? AND participant_id=?`, newID, id, oldID); err != nil {
				return err
			}
			if err := refreshMessageAttributionWith(q, id); err != nil {
				return err
			}
			if err := s.refreshStoredMessageFTSTx(q, id, false); err != nil {
				return err
			}
		}
		return s.bumpDerivedDataRevisionContext(ctx, tx)
	})
}

// repointSplitMembershipWith moves one chat membership to newID. As in
// mergeParticipantsTx, it first drops the old row where the new one exists: an
// older release importing a repaired archive adds the placeholder back.
func repointSplitMembershipWith(q querier, convID, oldID, newID int64) error {
	if _, err := q.Exec(`DELETE FROM conversation_participants WHERE conversation_id=? AND participant_id=? AND EXISTS (
		SELECT 1 FROM conversation_participants c2 WHERE c2.conversation_id=conversation_participants.conversation_id
		AND c2.participant_id=?)`, convID, oldID, newID); err != nil {
		return err
	}
	_, err := q.Exec(`UPDATE conversation_participants SET participant_id=? WHERE conversation_id=? AND participant_id=?`, newID, convID, oldID)
	return err
}

// repointSplitRecipientsWith does the same for one message's recipients. Every
// moved row takes the new address, so rows collide by recipient type alone.
func repointSplitRecipientsWith(q querier, messageID, oldID, newID int64, email string) error {
	if _, err := q.Exec(`DELETE FROM message_recipients WHERE message_id=? AND participant_id=? AND EXISTS (
		SELECT 1 FROM message_recipients m2 WHERE m2.message_id=message_recipients.message_id
		AND m2.participant_id=? AND m2.recipient_type=message_recipients.recipient_type)`, messageID, oldID, newID); err != nil {
		return err
	}
	_, err := q.Exec(`UPDATE message_recipients SET participant_id=?, email_address=? WHERE message_id=? AND participant_id=?`, newID, email, messageID, oldID)
	return err
}

// MergeParticipants repoints every reference from the old participant to the
// new one — messages, reactions, recipients, conversation membership, and
// identifiers — deduplicating where unique constraints would collide, then
// deletes the old participant row. Used when an importer discovers that two
// participant rows are the same person.
func (s *Store) MergeParticipants(oldID, newID int64) error {
	return s.MergeParticipantsContext(context.Background(), oldID, newID)
}

// MergeParticipantsContext honors cancellation during MergeParticipants.
func (s *Store) MergeParticipantsContext(ctx context.Context, oldID, newID int64) error {
	if oldID == newID || oldID == 0 || newID == 0 {
		return nil
	}
	// The exclusive attribution entry takes the identity row before the sync
	// fence, serializing the curated binding check with promotion and
	// link/unlink mutations before this transaction repoints any references.
	return s.withAttributionTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		return s.mergeParticipantsTx(ctx, tx, oldID, newID)
	})
}

// mergeParticipantsTx retains the caller's policy and exclusive attribution
// ownership while repairing the complete participant identity and history.
func (s *Store) mergeParticipantsTx(ctx context.Context, tx *loggedTx, oldID, newID int64) error {
	if err := s.lockParticipantDirectoryMutationTxContext(
		ctx, tx,
	); err != nil {
		return err
	}
	if err := s.lockParticipantObservationMergeTx(
		ctx, tx, oldID, newID,
	); err != nil {
		return err
	}
	if err := s.verifyParticipantsExistTxContext(ctx, tx, oldID, newID); err != nil {
		return err
	}
	edges, err := s.loadComponentEdgesTxContext(ctx, tx, oldID, newID)
	if err != nil {
		return err
	}
	personID, unionMembers, err := s.personForClusterUnionTx(
		ctx, tx, oldID, newID, edges,
	)
	if err != nil {
		return err
	}
	personRevisionBumped := false
	if personID != 0 {
		changed, err := s.mergePersonBindingsTx(
			ctx, tx, personID, oldID, newID, unionMembers)
		if err != nil {
			return err
		}
		if changed {
			if err := s.advanceCardDAVAutomaticBindingBaselineTx(ctx, tx, personID); err != nil {
				return err
			}

			if err := s.bumpPersonRevisionsTx(
				ctx, tx, personID); err != nil {
				return err
			}
			personRevisionBumped = true
		}
	}

	// The merge must not lose contact metadata: fill gaps on the survivor
	// from the absorbed row, carrying the email's analytics domain with it.
	// Email and phone are UNIQUE, so the absorbed row must release each
	// value before the survivor can take it.
	var oldEmail, oldDomain, oldPhone, oldName sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT NULLIF(email_address, ''), NULLIF(domain, ''), NULLIF(phone_number, ''), CASE WHEN NULLIF(TRIM(COALESCE(display_name, '')), '') IS NOT NULL THEN display_name END FROM participants WHERE id = ?`, oldID).
		Scan(&oldEmail, &oldDomain, &oldPhone, &oldName); err != nil {
		return err
	}
	var survivorName sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT CASE WHEN NULLIF(TRIM(COALESCE(display_name, '')), '') IS NOT NULL THEN display_name END FROM participants WHERE id = ?`, newID).
		Scan(&survivorName); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE participants SET email_address = NULL, phone_number = NULL WHERE id = ?`, oldID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE participants SET
			email_address = COALESCE(NULLIF(email_address, ''), ?),
			domain        = COALESCE(NULLIF(domain, ''), ?),
			phone_number  = COALESCE(NULLIF(phone_number, ''), ?),
			display_name  = CASE WHEN NULLIF(TRIM(COALESCE(display_name, '')), '') IS NULL THEN ? ELSE display_name END
		WHERE id = ?`, oldEmail, oldDomain, oldPhone, oldName, newID); err != nil {
		return err
	}
	if oldName.Valid && !survivorName.Valid {
		if err := s.bumpParticipantDisplayNameRevisionContext(ctx, tx); err != nil {
			return err
		}
	}
	// Repointing senders and recipients can change which messages count
	// as the account owner's, so rooms holding them need a full rescan.
	roomRows, err := tx.QueryContext(ctx, `
		SELECT conversation_id FROM messages WHERE sender_id = ? AND conversation_id IS NOT NULL
		UNION
		SELECT m.conversation_id FROM message_recipients mr JOIN messages m ON m.id = mr.message_id
		WHERE mr.participant_id = ? AND mr.recipient_type IN ('from','mention') AND m.conversation_id IS NOT NULL`, oldID, oldID)
	if err != nil {
		return err
	}
	mergedRooms, err := scanInt64Rows(roomRows)
	if closeErr := roomRows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := markConversationPolicyActivitiesDirtyWith(boundQuerier{ctx: ctx, q: tx}, mergedRooms); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET sender_id = ? WHERE sender_id = ?`, newID, oldID); err != nil {
		return err
	}
	// Drop old rows that would collide with an existing row of the new
	// participant, then repoint the remainder.
	if err := repointReactionSourceEvents(ctx, tx, oldID, newID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM reactions WHERE participant_id = ? AND EXISTS (
			SELECT 1 FROM reactions r2 WHERE r2.message_id = reactions.message_id
			  AND r2.participant_id = ? AND r2.reaction_type = reactions.reaction_type
			  AND r2.reaction_value = reactions.reaction_value)`, oldID, newID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE reactions SET participant_id = ? WHERE participant_id = ?`, newID, oldID); err != nil {
		return err
	}
	// Collide on the full unique key including the normalized envelope
	// address (idx_message_recipients_envelope), not just (message_id,
	// recipient_type): a row of the absorbed participant whose envelope
	// snapshot differs from every surviving row's must survive the
	// repoint, or the merge would destroy the immutable alias evidence
	// identity discovery classifies from.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM message_recipients WHERE participant_id = ? AND EXISTS (
			SELECT 1 FROM message_recipients m2 WHERE m2.message_id = message_recipients.message_id
			  AND m2.participant_id = ? AND m2.recipient_type = message_recipients.recipient_type
			  AND LOWER(COALESCE(m2.email_address, '')) = LOWER(COALESCE(message_recipients.email_address, '')))`, oldID, newID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE message_recipients SET participant_id = ? WHERE participant_id = ?`, newID, oldID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM conversation_participants WHERE participant_id = ? AND EXISTS (
			SELECT 1 FROM conversation_participants c2 WHERE c2.conversation_id = conversation_participants.conversation_id
			  AND c2.participant_id = ?)`, oldID, newID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE conversation_participants SET participant_id = ? WHERE participant_id = ?`, newID, oldID); err != nil {
		return err
	}
	if err := s.repointMessagingRouteParticipantsTx(ctx, tx, oldID, newID); err != nil {
		return err
	}
	// Identifier values are globally unique, so a plain repoint suffices.
	if _, err := tx.ExecContext(ctx, `UPDATE participant_identifiers SET participant_id = ? WHERE participant_id = ?`, newID, oldID); err != nil {
		return err
	}
	if oldEmail.Valid {
		// Preserve the absorbed primary email as an unscoped identifier. A
		// survivor with its own primary address cannot store this value in
		// email_address, and CardDAV reconciliation needs the alias to support
		// transferred bindings.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO participant_identifiers (
				participant_id, identifier_type, identifier_value, is_primary
			) SELECT ?, 'email', ?, FALSE
			WHERE NOT EXISTS (SELECT 1 FROM participants WHERE id = ? AND LOWER(email_address) = LOWER(?))
			ON CONFLICT (identifier_type, identifier_value) DO NOTHING
		`, newID, oldEmail.String, newID, oldEmail.String); err != nil {
			return fmt.Errorf("preserve absorbed participant email: %w", err)
		}
		var retained bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM participants WHERE id = ? AND LOWER(email_address) = LOWER(?)) OR EXISTS (SELECT 1 FROM participant_identifiers WHERE participant_id = ? AND identifier_type = 'email' AND identifier_value = ?)`, newID, oldEmail.String, newID, oldEmail.String).Scan(&retained); err != nil {
			return err
		}
		if !retained {
			return fmt.Errorf("absorbed participant email belongs to another identity: %w: %w", ErrIdentifierAddressConflict, ErrPersonBindingConflict)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE source_import_items SET name = ? WHERE provider LIKE 'beeper-roster:%' AND name = ?`, strconv.FormatInt(newID, 10), strconv.FormatInt(oldID, 10)); err != nil {
		return err
	}
	if err := s.rewriteObservationsForMergeTx(
		ctx, tx, oldID, newID,
	); err != nil {
		return err
	}
	if err := s.rewriteIdentityMatchCandidatesForMergeTx(
		ctx, tx, oldID, newID, edges,
	); err != nil {
		return err
	}
	// Sender and identifier repoints can add or remove identity evidence.
	// Repair the primary-store provenance before committing the merge.
	if err := refreshParticipantMessageAttributionContext(
		ctx, tx, newID,
	); err != nil {
		return err
	}
	if err := s.refreshAccountAttributionForParticipantsTx(ctx, tx, []int64{oldID, newID}); err != nil {
		return err
	}
	// Repoint (and, if needed, restructure) any link edges referencing
	// oldID before the delete below drops them via ON DELETE CASCADE.
	if err := s.rewriteLinksForMergeContext(ctx, tx, oldID, newID); err != nil {
		return err
	}
	// Candidate and link endpoints must both reference the survivor before
	// unsupported generated matches are withdrawn. Otherwise an owned link
	// can evade cleanup because it still names the absorbed participant.
	if err := s.reconcileObservationIdentityMatchesForParticipantTxContext(
		ctx, tx, newID,
	); err != nil {
		return err
	}
	// Bump unconditionally, even when the merge touched no link edges:
	// absorbing a participant whose email matches a confirmed account
	// identity changes owner_participants' content (the baked dataset
	// still lists the deleted oldID), and the refresh this triggers is
	// cheap and idempotent, so it is not worth tracking that case
	// separately from the link-touching one.
	if _, err := s.bumpIdentityRevisionContext(ctx, tx); err != nil {
		return err
	}
	// Also bump the account-identity revision: the primary rows were
	// repaired above, but existing message Parquet shards still bake the
	// pre-merge attribution and require a full rebuild.
	if err := s.bumpAccountIdentityRevisionContext(ctx, tx); err != nil {
		return err
	}
	if err := s.bumpParticipantIdentifierRevision(ctx, tx); err != nil {
		return err
	}
	if err := rewritePersonMergeParticipantLineageTx(
		ctx, tx, oldID, newID,
	); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM participants WHERE id = ?`, oldID)
	if err != nil {
		return err
	}
	if personID != 0 {
		if err := s.publishPersonIdentityScopeChangesTx(
			ctx, tx, []int64{personID}); err != nil {
			return err
		}
		if personRevisionBumped {
			return s.invalidatePersonEnrichmentIdentitiesAfterRevisionTx(
				ctx, tx, personID)
		}
		return s.invalidatePersonEnrichmentIdentitiesTx(
			ctx, tx, personID)
	}
	return nil
}

// ParticipantByIdentifier returns the participant an identifier points at,
// with whether that participant carries a phone number (0 if none).
func (s *Store) ParticipantByIdentifier(identifierType, identifierValue string) (id int64, hasPhone bool, err error) {
	return s.ParticipantByIdentifierContext(context.Background(), identifierType, identifierValue)
}

// ParticipantByIdentifierContext honors cancellation during ParticipantByIdentifier.
func (s *Store) ParticipantByIdentifierContext(ctx context.Context, identifierType, identifierValue string) (id int64, hasPhone bool, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT p.id, COALESCE(p.phone_number, '') != ''
		FROM participant_identifiers pi
		JOIN participants p ON p.id = pi.participant_id
		WHERE pi.identifier_type = ? AND pi.identifier_value = ?
	`, identifierType, identifierValue).Scan(&id, &hasPhone)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return id, hasPhone, err
}

// ParticipantByPhoneContext returns the participant ID currently owning phone,
// or 0 when no participant has that phone_number.
func (s *Store) ParticipantByPhoneContext(ctx context.Context, phone string) (int64, error) {
	if phone == "" {
		return 0, nil
	}
	var id int64
	err := s.db.QueryRowContext(ctx, s.dialect.Rebind(`
		SELECT id FROM participants WHERE phone_number = ?
	`), phone).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// AdoptLegacyParticipantIdentifier atomically upgrades one legacy identifier
// to a scoped value. The legacy value is consumed on success, so another
// account cannot claim the same unscoped identifier after the first account
// adopts it. If the legacy owner already has a scoped identifier in the
// supplied namespace, the legacy row is removed and no participant is
// returned: its ownership is ambiguous and must not be reused.
//
// scopedPrefix is a provider-owned namespace marker (for example, "beeper:")
// used only to distinguish account-scoped identifiers from other identifiers
// of the same type, such as a phone value. The identity lock serializes this
// migration with other participant-identifier writers and source cleanup.
func (s *Store) AdoptLegacyParticipantIdentifier(
	ctx context.Context,
	identifierType, legacyValue, scopedValue, scopedPrefix string,
) (int64, error) {
	identifierType = strings.TrimSpace(identifierType)
	legacyValue = strings.TrimSpace(legacyValue)
	scopedValue = strings.TrimSpace(scopedValue)
	scopedPrefix = strings.TrimSpace(scopedPrefix)
	if identifierType == "" || legacyValue == "" || scopedValue == "" {
		return 0, errors.New("legacy participant identifier values are required")
	}
	if legacyValue == scopedValue {
		return 0, nil
	}

	var adoptedID int64
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		// Fast path for the common case where a concurrent import already
		// created the scoped identifier.
		var currentID int64
		lookupErr := tx.QueryRowContext(ctx, `
			SELECT participant_id FROM participant_identifiers
			WHERE identifier_type = ? AND identifier_value = ?
		`, identifierType, scopedValue).Scan(&currentID)
		if lookupErr == nil {
			return nil
		}
		if !errors.Is(lookupErr, sql.ErrNoRows) {
			return fmt.Errorf("lookup scoped participant identifier: %w", lookupErr)
		}

		// The write path must take the identity lock before touching
		// participant_identifiers. Re-check all rows after the lock because
		// another identity mutation may have completed while this call waited.
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		lookupErr = tx.QueryRowContext(ctx, `
			SELECT participant_id FROM participant_identifiers
			WHERE identifier_type = ? AND identifier_value = ?
		`, identifierType, scopedValue).Scan(&currentID)
		if lookupErr == nil {
			return nil
		}
		if !errors.Is(lookupErr, sql.ErrNoRows) {
			return fmt.Errorf("recheck scoped participant identifier: %w", lookupErr)
		}

		var legacyID int64
		lookup := `SELECT participant_id FROM participant_identifiers
			WHERE identifier_type = ? AND identifier_value = ?` + s.dialect.SelectForUpdate()
		lookupErr = tx.QueryRowContext(ctx, lookup, identifierType, legacyValue).Scan(&legacyID)
		if errors.Is(lookupErr, sql.ErrNoRows) {
			return nil
		}
		if lookupErr != nil {
			return fmt.Errorf("lookup legacy participant identifier: %w", lookupErr)
		}

		// A legacy participant may also own a phone identifier of the same
		// type. Only a second value in the provider's scoped namespace makes
		// the raw value ambiguous.
		var hasScoped bool
		if scopedPrefix != "" {
			if err := tx.QueryRowContext(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM participant_identifiers
					WHERE participant_id = ? AND identifier_type = ?
					  AND identifier_value <> ? AND identifier_value LIKE ?
				)
			`, legacyID, identifierType, legacyValue, scopedPrefix+"%").Scan(&hasScoped); err != nil {
				return fmt.Errorf("check legacy participant scoped identifiers: %w", err)
			}
		}
		if hasScoped {
			if _, err := tx.ExecContext(ctx, `DELETE FROM participant_identifiers
				WHERE identifier_type = ? AND identifier_value = ?`,
				identifierType, legacyValue); err != nil {
				return fmt.Errorf("remove ambiguous legacy participant identifier: %w", err)
			}
			if err := s.bumpParticipantIdentifierRevision(ctx, tx); err != nil {
				return err
			}
			return nil
		}

		if _, err := tx.ExecContext(ctx, `UPDATE participant_identifiers
			SET identifier_value = ?
			WHERE identifier_type = ? AND identifier_value = ?`,
			scopedValue, identifierType, legacyValue); err != nil {
			return fmt.Errorf("migrate legacy participant identifier: %w", err)
		}
		if err := s.bumpParticipantIdentifierRevision(ctx, tx); err != nil {
			return err
		}
		adoptedID = legacyID
		return nil
	})
	if err != nil {
		return 0, err
	}
	return adoptedID, nil
}

// AssociateParticipantIdentifierContext merges an address-free owner into pid
// and binds the identifier to the survivor in the same identity transaction.
func (s *Store) AssociateParticipantIdentifierContext(ctx context.Context, identifierType, identifierValue string, pid int64) (int64, error) {
	survivor := pid
	err := s.withAttributionTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		ctx := withWritableSnapshot(ctx, s.db.DB, tx)
		previous, exists, err := participantIdentifierTargetTx(ctx, tx, identifierType, identifierValue)
		if err != nil {
			return err
		}
		if exists && previous != pid {
			var bare bool
			if err := tx.QueryRowContext(ctx, `SELECT NULLIF(email_address, '') IS NULL AND NULLIF(phone_number, '') IS NULL FROM participants WHERE id = ?`, previous).Scan(&bare); err != nil {
				return err
			}
			if bare {
				if err := s.MergeParticipantsContext(ctx, previous, pid); err != nil {
					if !errors.Is(err, ErrPersonBindingConflict) {
						return err
					}
					survivor = previous
				}
			}
		}
		return s.SetParticipantIdentifierContext(ctx, survivor, identifierType, identifierValue)
	})
	if err != nil {
		return 0, err
	}
	return survivor, nil
}

// SetParticipantIdentifier points identifier (type, value) at participantID,
// creating the row or re-pointing an existing one (idempotent). Importers use
// it to persist alternate identifiers on an already-resolved participant so
// later runs unify instead of forking a new participant.
//
// Any write that actually changes the mapping bumps the participant-identifier
// revision: identifiers bake into the identity directory (relationship_people
// search values and the participant_identifiers Parquet export), and the
// derived-dataset refresh repairs that drift cheaply. When the changed
// identifier additionally matches a confirmed account-identity address, it is
// owner evidence: the mutation repairs affected messages in the primary store,
// while the analytics cache bakes it into owner_participants, the per-row
// is_owner flags of the relationship activity index, and the export-derived
// is_from_me flag in message shards. It therefore also bumps the identity and
// account-identity revisions the way MergeParticipants does, forcing the full
// rebuild that re-derives committed shards. No-op calls (the common importer
// re-run) bump nothing.
func (s *Store) SetParticipantIdentifier(participantID int64, identifierType, identifierValue string) error {
	return s.SetParticipantIdentifierContext(context.Background(), participantID, identifierType, identifierValue)
}

// SetParticipantIdentifierContext honors cancellation during SetParticipantIdentifier.
func (s *Store) SetParticipantIdentifierContext(ctx context.Context, participantID int64, identifierType, identifierValue string) error {
	identifierType = strings.TrimSpace(identifierType)
	identifierValue = strings.TrimSpace(identifierValue)
	if identifierType == "" || identifierValue == "" {
		return errors.New("identifier type and value are required")
	}
	// Fast path first, read-only and outside any write transaction: importer
	// re-runs hit the no-op case constantly, and it must not take any lock.
	noop := false
	if err := s.withTxOptionsContext(ctx, &sql.TxOptions{ReadOnly: true}, func(tx *loggedTx) error {
		existingParticipantID, exists, err := participantIdentifierTargetTx(
			ctx, tx, identifierType, identifierValue,
		)
		noop = exists && existingParticipantID == participantID
		return err
	}); err != nil || noop {
		return err
	}
	// The write path may bump the identity revision below (owner evidence),
	// so the exclusive attribution entry takes the identity row BEFORE the
	// sync fence and the participant_identifiers write: BeginExclusive takes
	// that row and then LOCK TABLE participant_identifiers, and the reverse
	// order would deadlock against a serialized source removal. Re-check the
	// no-op case under the lock: a concurrent call may have set the same
	// mapping while we waited.
	return s.withAttributionTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		return s.setParticipantIdentifierTx(ctx, tx, participantID, identifierType, identifierValue)
	})
}

func (s *Store) setParticipantIdentifierTx(ctx context.Context, tx *loggedTx, participantID int64, identifierType, identifierValue string) error {
	existingParticipantID, exists, err := participantIdentifierTargetTx(
		ctx, tx, identifierType, identifierValue,
	)
	if err != nil || (exists && existingParticipantID == participantID) {
		return err
	}
	serviceSlug, scopeKind, scopeValue := participantIdentifierClassificationValues(
		identifierType, identifierValue,
	)
	classificationColumns, err := s.participantIdentifierClassificationColumnsTx(ctx, tx)
	if err != nil {
		return err
	}
	var setErr error
	if classificationColumns {
		_, setErr = tx.ExecContext(ctx, `
			INSERT INTO participant_identifiers (
				participant_id, identifier_type, identifier_value, is_primary,
				service_id, scope_kind, scope_value
			) VALUES (?, ?, ?, FALSE,
				(SELECT id FROM communication_services WHERE slug = ?), ?, ?)
			ON CONFLICT (identifier_type, identifier_value) DO UPDATE SET
				participant_id = excluded.participant_id,
				service_id = COALESCE(excluded.service_id, participant_identifiers.service_id),
				scope_kind = CASE WHEN excluded.service_id IS NOT NULL
					THEN excluded.scope_kind ELSE participant_identifiers.scope_kind END,
				scope_value = CASE WHEN excluded.service_id IS NOT NULL
					THEN excluded.scope_value ELSE participant_identifiers.scope_value END
		`, participantID, identifierType, identifierValue,
			serviceSlug, scopeKind, scopeValue)
	} else {
		// Cache inspection can open a legacy archive before InitSchema adds
		// service metadata. Preserve that read/repair workflow; the v2
		// migration classifies this row when the schema is initialized.
		_, setErr = tx.ExecContext(ctx, `
			INSERT INTO participant_identifiers (
				participant_id, identifier_type, identifier_value, is_primary
			) VALUES (?, ?, ?, FALSE)
			ON CONFLICT (identifier_type, identifier_value) DO UPDATE SET
				participant_id = excluded.participant_id
		`, participantID, identifierType, identifierValue)
	}
	if setErr != nil {
		return fmt.Errorf("set participant identifier: %w", setErr)
	}
	if err := s.bumpParticipantIdentifierRevision(ctx, tx); err != nil {
		return err
	}
	var ownerEvidence bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM account_identities ai WHERE `+ownerIdentifierMatch("?", "?", "ai.address", "")+`)
	`, identifierType, identifierValue, identifierType, identifierValue).Scan(&ownerEvidence); err != nil {
		return fmt.Errorf("check identifier owner evidence: %w", err)
	}
	if !ownerEvidence {
		// Slack source owners also resolve through this mapping without an account identity.
		if identifierType == sourceTypeSlack {
			var sourceOwner bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sources WHERE source_type IN ('slack','slackdump') AND identifier=?)`, identifierValue).Scan(&sourceOwner); err != nil {
				return fmt.Errorf("check Slack source owner: %w", err)
			}
			if sourceOwner {
				_, err := s.bumpIdentityRevisionContext(ctx, tx)
				return err
			}
		}
		return nil
	}
	if err := refreshParticipantMessageAttributionContext(
		ctx, tx, existingParticipantID, participantID,
	); err != nil {
		return err
	}
	if err := s.refreshAccountAttributionForParticipantsTx(ctx, tx, []int64{existingParticipantID, participantID}); err != nil {
		return err
	}
	if _, err := s.bumpIdentityRevisionContext(ctx, tx); err != nil {
		return err
	}
	return s.bumpAccountIdentityRevisionContext(ctx, tx)
}

// ParticipantEmailRepair is one maintenance rewrite of a participant's
// email_address (encoding repair).
type ParticipantEmailRepair struct {
	ParticipantID int64
	EmailAddress  string
}

// RepairParticipantEmailAddresses applies one maintenance batch of email
// rewrites and settles ownership-derived state IN THE SAME TRANSACTION. The
// email is an attribution and activity-ownership surface: a repaired address
// can start or stop matching a confirmed account identity, so the persisted
// message attribution of the touched participants is re-derived and both
// identity revisions advance — activity projection and published caches key
// staleness on those revisions and would otherwise never reproject. Atomicity
// is the recovery story: the rewrite makes the address valid UTF-8, so a
// rerun's scan can never rediscover a row whose rewrite committed without
// its refresh, and a failed batch rolls back entirely and stays discoverable.
func (s *Store) RepairParticipantEmailAddresses(ctx context.Context, repairs []ParticipantEmailRepair) error {
	if len(repairs) == 0 {
		return nil
	}
	return s.withAttributionTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		participantIDs := make([]int64, 0, len(repairs))
		for _, repair := range repairs {
			result, err := tx.ExecContext(
				ctx,
				`UPDATE participants SET email_address = ? WHERE id = ?
				 AND (email_address IS NULL OR email_address <> ?)`,
				repair.EmailAddress, repair.ParticipantID, repair.EmailAddress,
			)
			if err != nil {
				return fmt.Errorf(
					"repair participant email %d: %w", repair.ParticipantID, err)
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return fmt.Errorf("check participant email %d repair: %w", repair.ParticipantID, err)
			}
			if changed > 0 {
				participantIDs = append(participantIDs, repair.ParticipantID)
			}
		}
		const chunkSize = 500
		for start := 0; start < len(participantIDs); start += chunkSize {
			end := min(start+chunkSize, len(participantIDs))
			if err := refreshParticipantMessageAttributionContext(
				ctx, tx, participantIDs[start:end]...,
			); err != nil {
				return err
			}
			if err := s.refreshAccountAttributionForParticipantsTx(ctx, tx, participantIDs[start:end]); err != nil {
				return err
			}
		}
		if _, err := s.bumpIdentityRevisionContext(ctx, tx); err != nil {
			return err
		}
		if err := s.bumpAccountIdentityRevisionContext(ctx, tx); err != nil {
			return err
		}
		return s.invalidateParticipantPersonEnrichmentTx(
			ctx, tx, participantIDs...)
	})
}

func (s *Store) participantIdentifierClassificationColumnsTx(
	ctx context.Context, tx *loggedTx,
) (bool, error) {
	var count int
	query := `SELECT COUNT(*) FROM pragma_table_info('participant_identifiers')
		WHERE name IN ('service_id', 'scope_kind', 'scope_value')`
	if s.IsPostgreSQL() {
		query = `SELECT COUNT(*) FROM information_schema.columns
			WHERE table_schema = current_schema()
			  AND table_name = 'participant_identifiers'
			  AND column_name IN ('service_id', 'scope_kind', 'scope_value')`
	}
	if err := tx.QueryRowContext(ctx, query).Scan(&count); err != nil {
		return false, fmt.Errorf("inspect participant identifier classification schema: %w", err)
	}
	return count == 3, nil
}

// participantIdentifierTargetTx returns the participant currently owning an
// identifier, if any, without taking any lock.
func participantIdentifierTargetTx(
	ctx context.Context, tx *loggedTx,
	identifierType,
	identifierValue string,
) (int64, bool, error) {
	var existingID int64
	err := tx.QueryRowContext(ctx, `
		SELECT participant_id FROM participant_identifiers
		WHERE identifier_type = ? AND identifier_value = ?
	`, identifierType, identifierValue).Scan(&existingID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("lookup participant identifier: %w", err)
	}
	return existingID, err == nil, nil
}

func (s *Store) EnsureParticipantByIdentifier(identifierType, identifierValue, displayName string) (int64, error) {
	return s.EnsureParticipantByIdentifierContext(context.Background(), identifierType, identifierValue, displayName)
}

// EnsureParticipantByIdentifierContext honors cancellation during EnsureParticipantByIdentifier.
func (s *Store) EnsureParticipantByIdentifierContext(ctx context.Context, identifierType, identifierValue, displayName string) (int64, error) {
	return s.EnsureParticipantByIdentifierWithFallbackContext(ctx, identifierType, identifierValue, "", displayName)
}

// EnsureParticipantByIdentifierWithFallbackContext reuses a fallback only
// when the preferred identifier is absent. Only the preferred one is created.
func (s *Store) EnsureParticipantByIdentifierWithFallbackContext(ctx context.Context, identifierType, identifierValue, fallback, displayName string) (int64, error) {
	identifierType = strings.TrimSpace(identifierType)
	identifierValue = strings.TrimSpace(identifierValue)
	if identifierType == "" {
		return 0, errors.New("identifier type is required")
	}
	if identifierValue == "" {
		return 0, errors.New("identifier value is required")
	}

	var participantID int64
	err := s.withAttributionTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		var err error
		participantID, err = s.ensureParticipantByIdentifierTx(ctx, tx, identifierType, identifierValue, displayName, fallback)
		return err
	})
	if err != nil {
		return 0, err
	}
	return participantID, nil
}

// ParticipantIdentifier names one participant by a non-email identifier.
type ParticipantIdentifier struct {
	Type        string
	Value       string
	DisplayName string
}

// EnsureParticipantsByIdentifierContext resolves each identifier in order, as
// EnsureParticipantByIdentifierContext does, in one transaction. It returns
// one participant ID per identifier.
func (s *Store) EnsureParticipantsByIdentifierContext(ctx context.Context, identifiers []ParticipantIdentifier) ([]int64, error) {
	if len(identifiers) == 0 {
		return nil, nil
	}
	cleaned := make([]ParticipantIdentifier, len(identifiers))
	for i, identifier := range identifiers {
		identifier.Type = strings.TrimSpace(identifier.Type)
		identifier.Value = strings.TrimSpace(identifier.Value)
		if identifier.Type == "" {
			return nil, errors.New("identifier type is required")
		}
		if identifier.Value == "" {
			return nil, errors.New("identifier value is required")
		}
		cleaned[i] = identifier
	}
	ids := make([]int64, len(cleaned))
	err := s.withAttributionTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		for i, identifier := range cleaned {
			var err error
			ids[i], err = s.ensureParticipantByIdentifierTx(ctx, tx, identifier.Type, identifier.Value, identifier.DisplayName)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

func (s *Store) ensureParticipantByIdentifierTx(ctx context.Context, tx *loggedTx, identifierType, identifierValue, displayName string, fallback ...string) (participantID int64, err error) {
	query := `
		SELECT participant_id FROM participant_identifiers
		WHERE identifier_type = ? AND identifier_value = ?`
	args := []any{identifierType, identifierValue}
	if len(fallback) != 0 && fallback[0] != "" {
		query = `
			SELECT participant_id FROM participant_identifiers
			WHERE identifier_type = ? AND identifier_value IN (?, ?)
			ORDER BY CASE WHEN identifier_value = ? THEN 0 ELSE 1 END LIMIT 1`
		args = append(args, fallback[0], identifierValue)
	}
	err = tx.QueryRowContext(ctx, query, args...).Scan(&participantID)
	if err == nil {
		if displayName != "" {
			result, err := tx.ExecContext(ctx, `
				UPDATE participants SET display_name = ?
				WHERE id = ? AND (display_name IS NULL OR display_name = '')
			`, displayName, participantID)
			if err != nil {
				return participantID, fmt.Errorf("backfill participant display name: %w", err)
			}
			changed, err := s.bumpParticipantDisplayNameRevisionIfChangedContext(ctx, tx, result)
			if err != nil {
				return participantID, err
			}
			if changed {
				return participantID, s.invalidateParticipantPersonEnrichmentTx(
					ctx, tx, participantID)
			}
		}
		return participantID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return participantID, fmt.Errorf("lookup participant identifier: %w", err)
	}

	now := s.dialect.Now()
	if err := tx.QueryRowContext(ctx, fmt.Sprintf(`
		INSERT INTO participants (display_name, created_at, updated_at)
		VALUES (?, %s, %s)
		RETURNING id
	`, now, now), displayName).Scan(&participantID); err != nil {
		return participantID, fmt.Errorf("insert participant: %w", err)
	}
	if err := s.bumpParticipantDisplayNameRevisionContext(ctx, tx); err != nil {
		return participantID, err
	}
	classificationColumns, err := s.participantIdentifierClassificationColumnsTx(ctx, tx)
	if err != nil {
		return participantID, err
	}
	if !classificationColumns {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO participant_identifiers (
				participant_id, identifier_type, identifier_value, display_value, is_primary
			) VALUES (?, ?, ?, ?, TRUE)
		`, participantID, identifierType, identifierValue, identifierValue)
		if err != nil {
			return participantID, fmt.Errorf("insert participant identifier: %w", err)
		}
	} else {
		serviceSlug, scopeKind, scopeValue := participantIdentifierClassificationValues(
			identifierType, identifierValue,
		)
		_, err = tx.ExecContext(ctx, `
			INSERT INTO participant_identifiers (
				participant_id, identifier_type, identifier_value, display_value,
				is_primary, service_id, scope_kind, scope_value
			) VALUES (?, ?, ?, ?, TRUE,
				(SELECT id FROM communication_services WHERE slug = ?), ?, ?)
		`, participantID, identifierType, identifierValue, identifierValue,
			serviceSlug, scopeKind, scopeValue)
		if err != nil {
			return participantID, fmt.Errorf("insert participant identifier: %w", err)
		}
	}
	return participantID, s.bumpParticipantIdentifierRevision(ctx, tx)
}

// UpdateParticipantDisplayNameByPhone updates the display_name for an existing
// participant identified by phone number. Only updates if display_name is currently
// empty. Returns true if a participant was found and updated, false if not found
// or name was already set. Does NOT create new participants.
func (s *Store) UpdateParticipantDisplayNameByPhone(ctx context.Context, phone, displayName string) (bool, error) {
	if phone == "" || displayName == "" {
		return false, nil
	}

	var updated bool
	var namedParticipantIDs []int64
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		participantIDs, err := s.participantIdentityUpdateIDsTx(ctx, tx,
			`SELECT id FROM participants
			 WHERE phone_number = ? AND (display_name IS NULL OR display_name = '')`, phone)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE participants SET display_name = ?, updated_at = %s
			WHERE phone_number = ? AND (display_name IS NULL OR display_name = '')
		`, s.dialect.Now()), displayName, phone)
		if err != nil {
			return err
		}
		updated, err = s.bumpParticipantDisplayNameRevisionIfChangedContext(ctx, tx, result)
		if err != nil {
			return err
		}
		if updated {
			if err := s.invalidateParticipantPersonEnrichmentTx(
				ctx, tx, participantIDs...,
			); err != nil {
				return err
			}
		}
		namedParticipantIDs, err = s.participantIdentityUpdateIDsTx(ctx, tx,
			`SELECT id FROM participants WHERE phone_number = ? AND display_name = ?`, phone, displayName)
		return err
	})
	if err != nil {
		return false, err
	}
	if err := s.recordVCardParticipantDisplayNameObservations(namedParticipantIDs, displayName); err != nil {
		return false, err
	}
	return updated, nil
}

// UpdateImessageParticipantDisplayNameByPhone backfills display_name for
// an iMessage-imported participant, treating the legacy "display_name =
// phone_number" placeholder as empty. Earlier versions of import-imessage
// stored the raw phone string as display_name, which the regular
// UpdateParticipantDisplayNameByPhone update guard refuses to overwrite.
//
// Updates only when display_name is NULL/empty or equals phone_number,
// AND the participant has an "imessage" identifier — so contact-driven
// names from other sources (Gmail, WhatsApp, Google Voice) are preserved.
// Returns true if a participant was updated.
func (s *Store) UpdateImessageParticipantDisplayNameByPhone(ctx context.Context, phone, displayName string) (bool, error) {
	if phone == "" || displayName == "" {
		return false, nil
	}

	var updated bool
	var namedParticipantIDs []int64
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		participantIDs, err := s.participantIdentityUpdateIDsTx(ctx, tx, `SELECT id FROM participants
			WHERE phone_number = ?
			  AND (display_name IS NULL OR display_name = '' OR display_name = phone_number)
			  AND (display_name IS NULL OR display_name <> ?)
			  AND EXISTS (
			      SELECT 1 FROM participant_identifiers pi
			      WHERE pi.participant_id = participants.id
			        AND pi.identifier_type = 'imessage'
			  )`, phone, displayName)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE participants SET display_name = ?, updated_at = %s
			WHERE phone_number = ?
			  AND (display_name IS NULL OR display_name = '' OR display_name = phone_number)
			  AND (display_name IS NULL OR display_name <> ?)
			  AND EXISTS (
			      SELECT 1 FROM participant_identifiers pi
			      WHERE pi.participant_id = participants.id
			        AND pi.identifier_type = 'imessage'
			  )
		`, s.dialect.Now()), displayName, phone, displayName)
		if err != nil {
			return err
		}
		updated, err = s.bumpParticipantDisplayNameRevisionIfChangedContext(ctx, tx, result)
		if err != nil {
			return err
		}
		if updated {
			if err := s.invalidateParticipantPersonEnrichmentTx(
				ctx, tx, participantIDs...,
			); err != nil {
				return err
			}
		}
		namedParticipantIDs, err = s.participantIdentityUpdateIDsTx(ctx, tx, `SELECT id FROM participants
			WHERE phone_number = ? AND display_name = ?
			  AND EXISTS (SELECT 1 FROM participant_identifiers pi
			    WHERE pi.participant_id = participants.id AND pi.identifier_type = 'imessage')`, phone, displayName)
		return err
	})
	if err != nil {
		return false, err
	}
	if err := s.recordVCardParticipantDisplayNameObservations(namedParticipantIDs, displayName); err != nil {
		return false, err
	}
	return updated, nil
}

// RetitleImessageChats refreshes generated titles on apple_messages
// conversations whose stored title is still based on raw phone/email
// handles but whose participants now have real display_names.
//
// Direct-chat titles are updated when the title exactly matches the
// other participant's phone or email. Group-chat titles are updated only
// when the title matches the importer-generated "Alice, Bob +N more"
// shape, preserving named group chats from Messages.app.
//
// Returns the number of conversations whose title was changed.
func (s *Store) RetitleImessageChats(ctx context.Context) (int64, error) {
	direct, err := s.retitleImessageDirectChats(ctx)
	if err != nil {
		return 0, err
	}
	groups, err := s.retitleImessageGroupChats(ctx)
	if err != nil {
		return 0, err
	}
	return direct + groups, nil
}

func (s *Store) retitleImessageDirectChats(ctx context.Context) (int64, error) {
	result, err := s.db.ExecContext(ctx, fmt.Sprintf(`
		UPDATE conversations
		SET title = (
		    SELECT p.display_name
		    FROM conversation_participants cp
		    JOIN participants p ON p.id = cp.participant_id
		    WHERE cp.conversation_id = conversations.id
		      AND p.display_name IS NOT NULL AND p.display_name != ''
		      AND p.display_name != COALESCE(p.phone_number, '')
		      AND LOWER(p.display_name) != LOWER(COALESCE(p.email_address, ''))
		      AND (
		          (p.phone_number IS NOT NULL AND p.phone_number != ''
		              AND conversations.title = p.phone_number)
		          OR (p.email_address IS NOT NULL AND p.email_address != ''
		              AND LOWER(conversations.title) = LOWER(p.email_address))
		      )
		    ORDER BY p.id
		    LIMIT 1
		),
		updated_at = %s
		WHERE conversation_type = 'direct_chat'
		  AND source_id IN (SELECT id FROM sources WHERE source_type = 'apple_messages')
		  AND EXISTS (
		      SELECT 1
		      FROM conversation_participants cp
		      JOIN participants p ON p.id = cp.participant_id
		      WHERE cp.conversation_id = conversations.id
		        AND p.display_name IS NOT NULL AND p.display_name != ''
		        AND p.display_name != COALESCE(p.phone_number, '')
		        AND LOWER(p.display_name) != LOWER(COALESCE(p.email_address, ''))
		        AND (
		            (p.phone_number IS NOT NULL AND p.phone_number != ''
		                AND conversations.title = p.phone_number)
		            OR (p.email_address IS NOT NULL AND p.email_address != ''
		                AND LOWER(conversations.title) = LOWER(p.email_address))
		        )
		  )
	`, s.dialect.Now()))
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) retitleImessageGroupChats(ctx context.Context) (int64, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, title
		FROM conversations
		WHERE conversation_type = 'group_chat'
		  AND source_id IN (SELECT id FROM sources WHERE source_type = 'apple_messages')
		  AND title IS NOT NULL AND title != ''
	`)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()

	type groupConversation struct {
		id    int64
		title string
	}
	var groups []groupConversation
	for rows.Next() {
		var group groupConversation
		if err := rows.Scan(&group.id, &group.title); err != nil {
			return 0, err
		}
		groups = append(groups, group)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	var updated int64
	for _, group := range groups {
		participants, err := s.imessageTitleParticipants(ctx, group.id)
		if err != nil {
			return updated, err
		}
		if len(participants) == 0 {
			continue
		}

		newTitle := buildImessageGroupTitle(participants)
		if newTitle == "" || newTitle == group.title {
			continue
		}
		candidates := generatedImessageGroupTitleCandidates(participants)
		if _, ok := candidates[group.title]; !ok {
			continue
		}

		result, err := s.db.ExecContext(ctx, fmt.Sprintf(`
			UPDATE conversations SET title = ?, updated_at = %s
			WHERE id = ? AND title = ?
		`, s.dialect.Now()), newTitle, group.id, group.title)
		if err != nil {
			return updated, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return updated, err
		}
		updated += n
	}
	return updated, nil
}

type imessageTitleParticipant struct {
	displayName string
	phone       string
	email       string
}

func (s *Store) imessageTitleParticipants(ctx context.Context, conversationID int64) ([]imessageTitleParticipant, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			COALESCE(NULLIF(p.display_name, ''), ''),
			COALESCE(NULLIF(p.phone_number, ''), ''),
			COALESCE(NULLIF(p.email_address, ''), '')
		FROM conversation_participants cp
		JOIN participants p ON p.id = cp.participant_id
		WHERE cp.conversation_id = ?
		  AND COALESCE(p.email_address, '') != 'me@imessage.local'
		  AND COALESCE(p.display_name, '') != 'Me'
		ORDER BY p.id
	`, conversationID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var participants []imessageTitleParticipant
	for rows.Next() {
		var p imessageTitleParticipant
		if err := rows.Scan(&p.displayName, &p.phone, &p.email); err != nil {
			return nil, err
		}
		participants = append(participants, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return participants, nil
}

func generatedImessageGroupTitleCandidates(participants []imessageTitleParticipant) map[string]struct{} {
	candidates := make(map[string]struct{})
	shown := min(3, len(participants))
	if shown == 0 {
		return candidates
	}

	var walk func(int, []string)
	walk = func(index int, labels []string) {
		if index == shown {
			candidates[formatImessageGroupTitle(labels, len(participants))] = struct{}{}
			return
		}

		rawLabel := participants[index].rawTitleLabel()
		walk(index+1, append(labels, rawLabel))

		displayLabel := participants[index].displayTitleLabel()
		if displayLabel != rawLabel {
			walk(index+1, append(labels, displayLabel))
		}
	}
	walk(0, nil)
	return candidates
}

func buildImessageGroupTitle(participants []imessageTitleParticipant) string {
	shown := min(3, len(participants))
	if shown == 0 {
		return ""
	}
	labels := make([]string, 0, shown)
	for _, p := range participants[:shown] {
		labels = append(labels, p.displayTitleLabel())
	}
	return formatImessageGroupTitle(labels, len(participants))
}

func formatImessageGroupTitle(labels []string, total int) string {
	if len(labels) == 0 {
		return ""
	}
	title := strings.Join(labels, ", ")
	if total > len(labels) {
		title += fmt.Sprintf(" +%d more", total-len(labels))
	}
	return title
}

func (p imessageTitleParticipant) displayTitleLabel() string {
	if p.hasRealDisplayName() {
		return p.displayName
	}
	return p.rawTitleLabel()
}

func (p imessageTitleParticipant) rawTitleLabel() string {
	if p.phone != "" {
		return p.phone
	}
	if p.email != "" {
		return p.email
	}
	if p.displayName != "" {
		return p.displayName
	}
	return "?"
}

func (p imessageTitleParticipant) hasRealDisplayName() bool {
	if p.displayName == "" {
		return false
	}
	if p.phone != "" && p.displayName == p.phone {
		return false
	}
	return p.email == "" || !strings.EqualFold(p.displayName, p.email)
}

// UpdateParticipantDisplayNameByEmail updates the display_name for an
// existing participant identified by email address. Only updates if
// display_name is currently empty. Returns true if a participant was
// found and updated, false if not found or name was already set. Does
// NOT create new participants. The lookup is case-insensitive. The name is
// recorded as an independently imported contact.
func (s *Store) UpdateParticipantDisplayNameByEmail(ctx context.Context, email, displayName string) (bool, error) {
	return s.updateParticipantDisplayNameByEmail(ctx, email, displayName, nil)
}

// UpdateParticipantDisplayNameFromSourceContext is
// UpdateParticipantDisplayNameByEmail for a sender name read from a message
// that sourceID imported. The name's support belongs to that source, so
// deleting the source removes it.
func (s *Store) UpdateParticipantDisplayNameFromSourceContext(ctx context.Context, sourceID int64, email, displayName string) (bool, error) {
	return s.updateParticipantDisplayNameByEmail(ctx, email, displayName, &sourceID)
}

func (s *Store) updateParticipantDisplayNameByEmail(ctx context.Context, email, displayName string, sourceID *int64) (bool, error) {
	if email == "" || displayName == "" {
		return false, nil
	}

	var updated bool
	var namedParticipantIDs []int64
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		participantIDs, err := s.participantIdentityUpdateIDsTx(ctx, tx,
			`SELECT id FROM participants
			 WHERE LOWER(email_address) = LOWER(?)
			   AND (display_name IS NULL OR display_name = '')`, email)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE participants SET display_name = ?, updated_at = %s
			WHERE LOWER(email_address) = LOWER(?) AND (display_name IS NULL OR display_name = '')
		`, s.dialect.Now()), displayName, email)
		if err != nil {
			return err
		}
		updated, err = s.bumpParticipantDisplayNameRevisionIfChangedContext(ctx, tx, result)
		if err != nil {
			return err
		}
		if updated {
			if err := s.invalidateParticipantPersonEnrichmentTx(
				ctx, tx, participantIDs...,
			); err != nil {
				return err
			}
		}
		namedParticipantIDs, err = s.participantIdentityUpdateIDsTx(ctx, tx,
			`SELECT id FROM participants
			 WHERE LOWER(email_address) = LOWER(?) AND display_name = ?`, email, displayName)
		return err
	})
	if err != nil {
		return false, err
	}
	if sourceID != nil {
		err = s.recordSourceParticipantDisplayNameObservations(ctx, *sourceID, namedParticipantIDs, displayName)
	} else {
		err = s.recordVCardParticipantDisplayNameObservations(namedParticipantIDs, displayName)
	}
	if err != nil {
		return false, err
	}
	return updated, nil
}

func (s *Store) participantIdentityUpdateIDsTx(
	ctx context.Context,
	tx *loggedTx, query string, args ...any,
) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, query+` ORDER BY id`+s.dialect.SelectForUpdate(), args...)
	if err != nil {
		return nil, fmt.Errorf("lock participant identity updates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	participantIDs := make([]int64, 0)
	for rows.Next() {
		var participantID int64
		if err := rows.Scan(&participantID); err != nil {
			return nil, fmt.Errorf("scan participant identity update: %w", err)
		}
		participantIDs = append(participantIDs, participantID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate participant identity updates: %w", err)
	}
	return participantIDs, nil
}

func (s *Store) recordVCardParticipantDisplayNameObservations(participantIDs []int64, displayName string) error {
	for _, participantID := range participantIDs {
		_, err := s.RecordContactObservationContext(context.Background(), participantID, ParticipantContactObservationInput{
			AddressKind:   ContactAddressDisplayName,
			OriginalValue: displayName,
			Envelope:      ValueEnvelopeInput{Source: ProvenanceVCardImport},
		})
		if err != nil {
			return fmt.Errorf("record vCard display name for participant %d: %w", participantID, err)
		}
	}
	return nil
}

// recordSourceParticipantDisplayNameObservations records a message sender's
// name as an observation of the source that imported the message.
func (s *Store) recordSourceParticipantDisplayNameObservations(ctx context.Context, sourceID int64, participantIDs []int64, displayName string) error {
	sourceRef := "message_sender"
	for _, participantID := range participantIDs {
		_, err := s.RecordContactObservationContext(ctx, participantID, ParticipantContactObservationInput{
			SourceID: &sourceID, AddressKind: ContactAddressDisplayName, OriginalValue: displayName,
			Envelope: ValueEnvelopeInput{Source: ProvenanceArchiveObservation, SourceRef: &sourceRef},
		})
		if err != nil {
			return fmt.Errorf("record message sender name for participant %d: %w", participantID, err)
		}
	}
	return nil
}

// EnsureConversationParticipant adds a participant to a conversation.
// Uses INSERT OR IGNORE to be idempotent.
func (s *Store) EnsureConversationParticipant(conversationID, participantID int64, role string) error {
	return s.EnsureConversationParticipantContext(context.Background(), conversationID, participantID, role)
}

// EnsureConversationParticipantContext honors cancellation during EnsureConversationParticipant.
func (s *Store) EnsureConversationParticipantContext(ctx context.Context, conversationID, participantID int64, role string) error {
	write := func(q querier) error {
		if err := s.requireSyncConversationSourceTx(q, conversationID); err != nil {
			return err
		}
		_, err := q.Exec(s.dialect.InsertOrIgnore(fmt.Sprintf(`INSERT OR IGNORE INTO conversation_participants (conversation_id, participant_id, role, joined_at)
			VALUES (?, ?, ?, %s)`, s.dialect.Now())), conversationID, participantID, role)
		return err
	}
	if s.syncGeneration == nil {
		return write(boundQuerier{ctx: ctx, q: s.db})
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error { return write(boundQuerier{ctx: ctx, q: tx}) })
}

// ConversationParticipantRef identifies one current member of a conversation.
type ConversationParticipantRef struct {
	ParticipantID int64
	Role          string
}

func mergeConversationParticipantsWith(
	q querier, dialect Dialect, conversationID int64, participants []ConversationParticipantRef,
) error {
	for _, participant := range participants {
		if participant.ParticipantID == 0 {
			continue
		}
		if _, err := q.Exec(fmt.Sprintf(`
			INSERT INTO conversation_participants (conversation_id, participant_id, role, joined_at)
			VALUES (?, ?, ?, %s)
			ON CONFLICT (conversation_id, participant_id) DO UPDATE SET role = excluded.role
			WHERE conversation_participants.role IS DISTINCT FROM excluded.role`, dialect.Now()),
			conversationID, participant.ParticipantID, participant.Role); err != nil {
			return err
		}
	}
	return nil
}

// ConversationParticipantsContext lists the archived membership for a conversation.
func (s *Store) ConversationParticipantsContext(ctx context.Context, conversationID int64) ([]ConversationParticipantRef, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT participant_id, COALESCE(role, '') FROM conversation_participants WHERE conversation_id = ? ORDER BY participant_id`, conversationID)
	if err != nil {
		return nil, err
	}
	var members []ConversationParticipantRef
	for rows.Next() {
		var member ConversationParticipantRef
		if err := rows.Scan(&member.ParticipantID, &member.Role); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		members = append(members, member)
	}
	return members, errors.Join(rows.Err(), rows.Close())
}

// LookupConversationIDContext returns the conversation ID for a source and
// provider conversation ID without creating a row when absent.
func (s *Store) LookupConversationIDContext(ctx context.Context, sourceID int64, sourceConversationID string) (int64, bool, error) {
	var id int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM conversations WHERE source_id = ? AND source_conversation_id = ?`,
		sourceID, sourceConversationID,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// ConversationMessageSender summarizes one archived sender in a conversation.
type ConversationMessageSender struct {
	ParticipantID int64
	HasFromMe     bool
}

// ConversationMessageSendersContext lists each non-null sender_id across
// archived messages in a conversation and whether any of their messages are
// currently attributed to the owner.
func (s *Store) ConversationMessageSendersContext(ctx context.Context, conversationID int64) ([]ConversationMessageSender, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sender_id, MAX(CASE WHEN COALESCE(is_from_me, FALSE) THEN 1 ELSE 0 END)
		FROM messages
		WHERE conversation_id = ? AND sender_id IS NOT NULL
		GROUP BY sender_id
		ORDER BY sender_id`, conversationID)
	if err != nil {
		return nil, err
	}
	var senders []ConversationMessageSender
	for rows.Next() {
		var sender ConversationMessageSender
		var fromMe int
		if err := rows.Scan(&sender.ParticipantID, &fromMe); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		sender.HasFromMe = fromMe != 0
		senders = append(senders, sender)
	}
	return senders, errors.Join(rows.Err(), rows.Close())
}

// ApplyBeeperRosterMemberContext commits current ownership and its receipt together.
func (s *Store) ApplyBeeperRosterMemberContext(ctx context.Context, sourceID, conversationID int64, identifier, role, provider, checksum string) (int64, error) {
	if err := s.requireSyncSource(sourceID); err != nil {
		return 0, err
	}
	var participantID int64
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		before, err := beginConversationParticipantJournal(q, s.dialect)
		if err != nil {
			return err
		}
		if err := s.requireSyncConversationSourceTx(q, conversationID); err != nil {
			return err
		}
		query := `SELECT participant_id FROM participant_identifiers WHERE identifier_type = 'beeper' AND identifier_value = ?`
		if s.dialect.DriverName() == postgresDriverName {
			query += ` FOR SHARE`
		}
		if err := q.QueryRow(query, identifier).Scan(&participantID); err != nil {
			return err
		}
		if err := mergeConversationParticipantsWith(q, s.dialect, conversationID, []ConversationParticipantRef{{ParticipantID: participantID, Role: role}}); err != nil {
			return err
		}
		if err := consolidateConversationParticipantJournal(q, s.dialect, conversationID, before); err != nil {
			return err
		}
		return s.writeBeeperRosterReceipt(q, sourceID, provider, identifier, checksum, participantID)
	})
	return participantID, err
}

func (s *Store) writeBeeperRosterReceipt(q querier, sourceID int64, provider, identifier, checksum string, owner int64) error {
	if checksum == "" {
		return nil
	}
	_, err := q.Exec(fmt.Sprintf(`INSERT INTO source_import_items (source_id, provider, provider_id, name, checksum, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 'pending', %s, %s) ON CONFLICT(source_id, provider, provider_id) DO UPDATE SET name = excluded.name, checksum = excluded.checksum, status = excluded.status, updated_at = %s`, s.dialect.Now(), s.dialect.Now(), s.dialect.Now()), sourceID, provider, identifier, strconv.FormatInt(owner, 10), BeeperRosterReceiptChecksum(checksum, owner))
	return err
}

// BeeperRosterRichPrefix marks receipts based on a phone number or email.
const BeeperRosterRichPrefix = "rich:"

// BeeperRosterReceiptChecksum binds the consumed inputs to their current owner.
func BeeperRosterReceiptChecksum(inputs string, owner int64) string {
	prefix := ""
	if strings.HasPrefix(inputs, BeeperRosterRichPrefix) {
		prefix = BeeperRosterRichPrefix
	}
	return prefix + fmt.Sprintf("%x", sha256.Sum256([]byte(inputs+":"+strconv.FormatInt(owner, 10))))
}

// BeeperRosterOwnersContext reads current identifier owners in bounded queries.
func (s *Store) BeeperRosterOwnersContext(ctx context.Context, identifiers []string) (map[string]int64, error) {
	owners := make(map[string]int64, len(identifiers))
	err := queryInChunksContext(ctx, s.db, identifiers, nil, `SELECT identifier_value, participant_id FROM participant_identifiers WHERE identifier_type = 'beeper' AND identifier_value IN (%s)`, func(rows *sqltrace.Rows) error {
		var key string
		var id int64
		if err := rows.Scan(&key, &id); err != nil {
			return err
		}
		owners[key] = id
		return nil
	})
	keyByRequestedID(s, owners, identifiers)
	return owners, err
}

// RemoveBeeperRosterMemberContext removes one stale member from a scoped room.
func (s *Store) RemoveBeeperRosterMemberContext(ctx context.Context, conversationID, participantID int64) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		before, err := beginConversationParticipantJournal(q, s.dialect)
		if err != nil {
			return err
		}
		if err := s.requireSyncConversationSourceTx(q, conversationID); err != nil {
			return err
		}
		if _, err := q.Exec(`DELETE FROM conversation_participants WHERE conversation_id = ? AND participant_id = ?`, conversationID, participantID); err != nil {
			return err
		}
		return consolidateConversationParticipantJournal(q, s.dialect, conversationID, before)
	})
}

// ReplaceConversationParticipants atomically replaces a conversation's
// membership with a complete source snapshot.
func (s *Store) ReplaceConversationParticipants(conversationID int64, participants []ConversationParticipantRef) error {
	return s.ReplaceConversationParticipantsContext(context.Background(), conversationID, participants)
}

// ReplaceConversationParticipantsContext honors cancellation during ReplaceConversationParticipants.
func (s *Store) ReplaceConversationParticipantsContext(ctx context.Context, conversationID int64, participants []ConversationParticipantRef) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.requireSyncConversationSourceTx(boundQuerier{ctx: ctx, q: tx}, conversationID); err != nil {
			return err
		}
		return replaceConversationParticipantsTx(
			ctx, tx, s.dialect, conversationID, participants,
		)
	})
}

// ConversationPeopleContext lists everybody who is a member of a conversation,
// or who wrote or reacted in it, with the shared name and address.
func (s *Store) ConversationPeopleContext(ctx context.Context, conversationID int64) (map[int64]mime.Address, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, COALESCE(display_name, ''), COALESCE(email_address, '') FROM participants
		WHERE id IN (SELECT participant_id FROM conversation_participants WHERE conversation_id = ?
			UNION SELECT sender_id FROM messages WHERE conversation_id = ?
			UNION SELECT participant_id FROM reactions WHERE message_id IN (SELECT id FROM messages WHERE conversation_id = ?))`,
		conversationID, conversationID, conversationID)
	if err != nil {
		return nil, fmt.Errorf("list people of conversation: %w", err)
	}
	defer func() { _ = rows.Close() }()
	people := make(map[int64]mime.Address)
	for rows.Next() {
		var id int64
		var person mime.Address
		if err := rows.Scan(&id, &person.Name, &person.Email); err != nil {
			return nil, fmt.Errorf("scan person of conversation: %w", err)
		}
		people[id] = person
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list people of conversation: %w", err)
	}
	return people, nil
}

// MoveConversationParticipantContext gives everything that one participant has in
// a conversation to another.
func (s *Store) MoveConversationParticipantContext(ctx context.Context, conversationID, from, to int64) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		if err := s.requireSyncConversationSourceTx(q, conversationID); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT participant_id, COALESCE(role, 'member') FROM conversation_participants WHERE conversation_id = ?`, conversationID)
		if err != nil {
			return fmt.Errorf("list conversation members: %w", err)
		}
		members := []ConversationParticipantRef{{ParticipantID: to, Role: "member"}}
		for rows.Next() {
			var member ConversationParticipantRef
			if err := rows.Scan(&member.ParticipantID, &member.Role); err != nil {
				return errors.Join(err, rows.Close())
			}
			if member.ParticipantID != from && member.ParticipantID != to {
				members = append(members, member)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("list conversation members: %w", err)
		}
		const inConversation = ` AND message_id IN (SELECT id FROM messages WHERE conversation_id = ?)`
		for _, change := range []struct {
			query string
			args  []any
		}{
			{`UPDATE messages SET sender_id = ? WHERE sender_id = ? AND conversation_id = ?`, []any{to, from, conversationID}},
			{`UPDATE message_recipients SET participant_id = ? WHERE participant_id = ?` + inConversation + ` AND NOT EXISTS (
				SELECT 1 FROM message_recipients other WHERE other.message_id = message_recipients.message_id
				AND other.participant_id = ? AND other.recipient_type = message_recipients.recipient_type)`, []any{to, from, conversationID, to}},
			{`DELETE FROM message_recipients WHERE participant_id = ?` + inConversation, []any{from, conversationID}},
			{`UPDATE reactions SET participant_id = ? WHERE participant_id = ?` + inConversation + ` AND NOT EXISTS (
				SELECT 1 FROM reactions other WHERE other.message_id = reactions.message_id AND other.participant_id = ?
				AND other.reaction_type = reactions.reaction_type AND other.reaction_value = reactions.reaction_value)`, []any{to, from, conversationID, to}},
			{`DELETE FROM reactions WHERE participant_id = ?` + inConversation, []any{from, conversationID}},
		} {
			if _, err := q.Exec(change.query, change.args...); err != nil {
				return fmt.Errorf("move conversation member: %w", err)
			}
		}
		if err := replaceConversationParticipantsTx(ctx, tx, s.dialect, conversationID, members); err != nil {
			return err
		}
		return s.bumpDerivedDataRevisionContext(ctx, tx)
	})
}

func replaceConversationParticipantsTx(
	ctx context.Context,
	tx *loggedTx,
	dialect Dialect,
	conversationID int64,
	participants []ConversationParticipantRef,
) error {
	q := boundQuerier{ctx: ctx, q: tx}
	journalBefore, err := beginConversationParticipantJournal(q, dialect)
	if err != nil {
		return err
	}
	desired := make(map[int64]string, len(participants))
	for _, participant := range participants {
		if participant.ParticipantID == 0 {
			continue
		}
		desired[participant.ParticipantID] = participant.Role
	}
	ids := make([]int64, 0, len(desired))
	for participantID := range desired {
		ids = append(ids, participantID)
	}
	slices.Sort(ids)
	rows, err := tx.QueryContext(ctx, `
		SELECT participant_id FROM conversation_participants
		WHERE conversation_id = ? ORDER BY participant_id`, conversationID)
	if err != nil {
		return err
	}
	stale := make([]int64, 0)
	for rows.Next() {
		var participantID int64
		if err := rows.Scan(&participantID); err != nil {
			_ = rows.Close()
			return err
		}
		if _, keep := desired[participantID]; !keep {
			stale = append(stale, participantID)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := execInChunksContext(ctx, tx, stale, []any{conversationID}, `
		DELETE FROM conversation_participants
		WHERE conversation_id = ? AND participant_id IN (%s)`); err != nil {
		return err
	}
	for _, participantID := range ids {
		if _, err := q.Exec(fmt.Sprintf(`
			INSERT INTO conversation_participants (conversation_id, participant_id, role, joined_at)
			VALUES (?, ?, ?, %s)
			ON CONFLICT (conversation_id, participant_id) DO UPDATE SET role = excluded.role
			WHERE conversation_participants.role IS DISTINCT FROM excluded.role`, dialect.Now()),
			conversationID, participantID, desired[participantID]); err != nil {
			return err
		}
	}
	return consolidateConversationParticipantJournal(q, dialect, conversationID, journalBefore)
}

func beginConversationParticipantJournal(q querier, dialect Dialect) (int64, error) {
	// Acquire SQLite's writer slot before reading the journal snapshot.
	if dialect.DriverName() != postgresDriverName {
		if _, err := q.Exec(`UPDATE embedding_change_clock SET sequence = sequence WHERE singleton = 1`); err != nil {
			return 0, fmt.Errorf("lock conversation membership journal: %w", err)
		}
	}
	var before int64
	if err := q.QueryRow(`SELECT sequence FROM embedding_change_clock WHERE singleton = 1`).Scan(&before); err != nil {
		return 0, fmt.Errorf("read embedding change clock before membership snapshot: %w", err)
	}
	return before, nil
}

func consolidateConversationParticipantJournal(tx querier, dialect Dialect, conversationID, after int64) error {
	var retained sql.NullInt64
	err := tx.QueryRow(dialect.Rebind(`
		SELECT MAX(sequence) FROM embedding_changes
		WHERE sequence > ? AND kind = 'conversation_participant'
		  AND (old_conversation_id = ? OR new_conversation_id = ?)`),
		after, conversationID, conversationID).Scan(&retained)
	if err != nil {
		return fmt.Errorf("read membership journal snapshot: %w", err)
	}
	if !retained.Valid {
		return nil
	}
	if _, err := tx.Exec(dialect.Rebind(`
		DELETE FROM embedding_changes
		WHERE sequence > ? AND sequence <> ? AND kind = 'conversation_participant'
		  AND (old_conversation_id = ? OR new_conversation_id = ?)`),
		after, retained.Int64, conversationID, conversationID); err != nil {
		return fmt.Errorf("coalesce membership journal snapshot: %w", err)
	}
	if _, err := tx.Exec(dialect.Rebind(`
		UPDATE embedding_changes
		SET old_conversation_id = ?, new_conversation_id = ?, participant_id = NULL
		WHERE sequence = ?`), conversationID, conversationID, retained.Int64); err != nil {
		return fmt.Errorf("normalize membership journal snapshot: %w", err)
	}
	return nil
}

// UpsertReaction inserts or ignores a reaction.
func (s *Store) UpsertReaction(ctx context.Context, messageID, participantID int64, reactionType, reactionValue string, createdAt time.Time) error {
	write := func(q querier) error {
		if err := s.requireSyncMessageSourceTx(q, messageID); err != nil {
			return err
		}
		_, err := q.Exec(s.dialect.InsertOrIgnore(`INSERT OR IGNORE INTO reactions (message_id, participant_id, reaction_type, reaction_value, created_at)
			VALUES (?, ?, ?, ?, ?)`), messageID, participantID, reactionType, reactionValue, sql.NullTime{Time: createdAt, Valid: !createdAt.IsZero()})
		return err
	}
	if s.syncGeneration != nil {
		return s.withTxContext(ctx, func(tx *loggedTx) error { return write(boundQuerier{ctx: ctx, q: tx}) })
	}
	return write(boundQuerier{ctx: ctx, q: s.db})
}

// UpsertReactionWithSourceID inserts a reaction and records the provider event
// that produced it, so a later provider redaction can remove it by event ID.
func (s *Store) UpsertReactionWithSourceID(ctx context.Context, messageID, participantID int64, reactionType, reactionValue, sourceReactionID string, createdAt time.Time) error {
	write := func(q querier) error {
		if err := s.requireSyncMessageSourceTx(q, messageID); err != nil {
			return err
		}
		// An event never changes. One that is archived keeps its reaction, also
		// when that was saved in a longer form than the value given now.
		var archived bool
		if err := q.QueryRow(`SELECT EXISTS (
			SELECT 1 FROM reaction_source_events rse JOIN reactions r ON r.id = rse.reaction_id
			WHERE rse.source_id = (SELECT source_id FROM messages WHERE id = ?)
			  AND rse.source_reaction_id = ? AND r.message_id = ?)`,
			messageID, sourceReactionID, messageID).Scan(&archived); err != nil {
			return err
		}
		if archived {
			return nil
		}
		if _, err := q.Exec(s.dialect.InsertOrIgnore(`INSERT OR IGNORE INTO reactions
			(message_id, participant_id, reaction_type, reaction_value, created_at)
			VALUES (?, ?, ?, ?, ?)`), messageID, participantID, reactionType, reactionValue, createdAt); err != nil {
			return err
		}
		_, err := q.Exec(s.dialect.InsertOrIgnore(`INSERT OR IGNORE INTO reaction_source_events
			(source_id, source_reaction_id, reaction_id)
			SELECT m.source_id, ?, r.id
			FROM reactions r
			JOIN messages m ON m.id = r.message_id
			WHERE r.message_id = ? AND r.participant_id = ?
			  AND r.reaction_type = ? AND r.reaction_value = ?`),
			sourceReactionID, messageID, participantID, reactionType, reactionValue)
		return err
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error { return write(boundQuerier{ctx: ctx, q: tx}) })
}

// DeleteReactionBySourceID forgets one provider reaction event in a
// conversation and removes the visible reaction once no event backs it.
func (s *Store) DeleteReactionBySourceID(ctx context.Context, sourceID, conversationID int64, sourceReactionID string) (bool, error) {
	deleted := false
	err := s.withSyncSourceWriteContext(ctx, sourceID, func(q querier) error {
		var reactionID int64
		err := q.QueryRow(`SELECT rse.reaction_id FROM reaction_source_events rse
			JOIN reactions r ON r.id = rse.reaction_id
			JOIN messages m ON m.id = r.message_id
			WHERE rse.source_id = ? AND rse.source_reaction_id = ? AND m.conversation_id = ?`,
			sourceID, sourceReactionID, conversationID).Scan(&reactionID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := q.Exec(`DELETE FROM reaction_source_events
			WHERE source_id = ? AND source_reaction_id = ?`, sourceID, sourceReactionID); err != nil {
			return err
		}
		deleted = true
		_, err = q.Exec(`DELETE FROM reactions
			WHERE id = ? AND NOT EXISTS (
				SELECT 1 FROM reaction_source_events WHERE reaction_id = ?
			)`, reactionID, reactionID)
		return err
	})
	return deleted, err
}

// repointReactionSourceEvents moves provider reaction event IDs from the
// absorbed participant's duplicate reactions to the surviving ones, before a
// participant merge deletes the duplicates.
func repointReactionSourceEvents(ctx context.Context, tx *loggedTx, loser, winner int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE reaction_source_events SET reaction_id = (
			SELECT r2.id FROM reactions r1 JOIN reactions r2
			  ON r2.message_id = r1.message_id AND r2.participant_id = ?
			 AND r2.reaction_type = r1.reaction_type AND r2.reaction_value = r1.reaction_value
			WHERE r1.id = reaction_source_events.reaction_id)
		WHERE reaction_id IN (
			SELECT r1.id FROM reactions r1 JOIN reactions r2
			  ON r2.message_id = r1.message_id AND r2.participant_id = ?
			 AND r2.reaction_type = r1.reaction_type AND r2.reaction_value = r1.reaction_value
			WHERE r1.participant_id = ?)`, winner, winner, loser)
	if err != nil {
		return fmt.Errorf("repoint reaction source events (loser=%d, winner=%d): %w", loser, winner, err)
	}
	return nil
}

// MessageIDByMetadataValue finds a message in a conversation whose top-level
// metadata key holds value, or returns 0.
func (s *Store) MessageIDByMetadataValue(ctx context.Context, conversationID int64, key, value string) (int64, error) {
	field := "json_extract(metadata, '$.' || ?)"
	if s.IsPostgreSQL() {
		field = "metadata ->> CAST(? AS TEXT)"
	}
	var messageID int64
	err := s.db.QueryRowContext(ctx, `SELECT id FROM messages
		WHERE conversation_id = ? AND `+field+` = ?
		ORDER BY id LIMIT 1`, conversationID, key, value).Scan(&messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("find message by metadata %s: %w", key, err)
	}
	return messageID, nil
}

type ReactionRef struct {
	ParticipantID int64
	Type          string
	Value         string
	CreatedAt     time.Time
}

// MessageReactionsBatchContext reads active reactions for messages.
func (s *Store) MessageReactionsBatchContext(ctx context.Context, ids []int64) (map[int64][]ReactionRef, error) {
	result := make(map[int64][]ReactionRef, len(ids))
	err := queryInChunksContext(ctx, s.db, ids, nil, `SELECT message_id, participant_id, reaction_type, reaction_value, created_at FROM reactions WHERE removed_at IS NULL AND message_id IN (%s)`, func(rows *sqltrace.Rows) error {
		var id int64
		var r ReactionRef
		var created sql.NullTime
		if err := rows.Scan(&id, &r.ParticipantID, &r.Type, &r.Value, &created); err != nil {
			return err
		}
		if created.Valid {
			r.CreatedAt = created.Time
		}
		result[id] = append(result[id], r)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("load message reactions: %w", err)
	}
	return result, nil
}

// ReactionMatches compares an archived reaction at the timestamp precision of the store.
func (s *Store) ReactionMatches(stored, desired ReactionRef) bool {
	if s.IsPostgreSQL() {
		desired.CreatedAt = desired.CreatedAt.Truncate(time.Microsecond)
	}
	return stored.ParticipantID == desired.ParticipantID && stored.Type == desired.Type &&
		stored.Value == desired.Value && stored.CreatedAt.Equal(desired.CreatedAt)
}

// ReplaceReactions replaces all reactions for a message atomically.
func (s *Store) ReplaceReactions(messageID int64, reactions []ReactionRef) error {
	return s.ReplaceReactionsContext(context.Background(), messageID, reactions)
}

// ReplaceReactionsContext honors cancellation during ReplaceReactions.
func (s *Store) ReplaceReactionsContext(ctx context.Context, messageID int64, reactions []ReactionRef) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		_, err := s.replaceReactionsWith(ctx, tx, messageID, reactions)
		return err
	})
}

type reactionIdentity struct {
	participant int64
	kind, value string
}

const (
	reactionUpsertSQL = `INSERT INTO reactions (message_id, participant_id, reaction_type, reaction_value, created_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT (message_id, participant_id, reaction_type, reaction_value)
		DO UPDATE SET created_at = excluded.created_at, removed_at = NULL
		WHERE reactions.created_at IS DISTINCT FROM excluded.created_at OR reactions.removed_at IS NOT NULL`
	reactionDeleteSQL = `DELETE FROM reactions WHERE message_id = ? AND participant_id = ? AND reaction_type = ? AND reaction_value = ?`
)

func diffReactions(existing map[reactionIdentity]bool, desired []ReactionRef) (upserts []ReactionRef, deletes []reactionIdentity, added int64) {
	seen := make(map[reactionIdentity]bool, len(desired))
	for _, r := range desired {
		key := reactionIdentity{r.ParticipantID, r.Type, r.Value}
		if r.ParticipantID == 0 || seen[key] {
			continue
		}
		seen[key] = true
		upserts = append(upserts, r)
		if !existing[key] {
			added++
		}
	}
	for key := range existing {
		if !seen[key] {
			deletes = append(deletes, key)
		}
	}
	return upserts, deletes, added
}

func (s *Store) replaceReactionsWith(ctx context.Context, tx *loggedTx, messageID int64, reactions []ReactionRef) (int64, error) {
	q := boundQuerier{ctx: ctx, q: tx}
	rows, err := tx.QueryContext(ctx, `SELECT participant_id, reaction_type, reaction_value FROM reactions WHERE message_id = ?`, messageID)
	if err != nil {
		return 0, err
	}
	existing := make(map[reactionIdentity]bool)
	for rows.Next() {
		var key reactionIdentity
		if err := rows.Scan(&key.participant, &key.kind, &key.value); err != nil {
			_ = rows.Close()
			return 0, err
		}
		existing[key] = true
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if s.IsPostgreSQL() {
		// The stored values are clean. Comparing them with others would delete
		// the reaction that was just written.
		reactions = slices.Clone(reactions)
		for i := range reactions {
			reactions[i].Type = dbcore.PostgresText(reactions[i].Type)
			reactions[i].Value = dbcore.PostgresText(reactions[i].Value)
		}
	}
	upserts, deletes, added := diffReactions(existing, reactions)
	for _, r := range upserts {
		if _, err := q.Exec(reactionUpsertSQL, messageID, r.ParticipantID, r.Type, r.Value, sql.NullTime{Time: r.CreatedAt, Valid: !r.CreatedAt.IsZero()}); err != nil {
			return 0, err
		}
	}
	for _, key := range deletes {
		if _, err := q.Exec(reactionDeleteSQL, messageID, key.participant, key.kind, key.value); err != nil {
			return 0, err
		}
	}
	return added, nil
}

// UpsertMessageRawWithFormat stores compressed raw data with an explicit format.
// Unlike UpsertMessageRaw (which hardcodes 'mime'), this accepts the format as a parameter.
func (s *Store) UpsertMessageRawWithFormat(messageID int64, rawData []byte, format string) error {
	return s.UpsertMessageRawWithFormatContext(context.Background(), messageID, rawData, format)
}

// UpsertMessageRawWithFormatContext honors cancellation during UpsertMessageRawWithFormat.
func (s *Store) UpsertMessageRawWithFormatContext(ctx context.Context, messageID int64, rawData []byte, format string) error {
	write := func(tx *loggedTx) error {
		if err := s.lockMeetingEvidenceWith(ctx, tx, messageID); err != nil {
			return err
		}
		if err := s.requireSyncMessageSourceTx(boundQuerier{ctx: ctx, q: tx}, messageID); err != nil {
			return err
		}
		replacesMIME := false
		if format != "mime" {
			var stored int
			err := tx.QueryRowContext(ctx,
				`SELECT 1 FROM message_raw WHERE message_id = ? AND raw_format = 'mime'`, messageID).Scan(&stored)
			switch {
			case err == nil:
				replacesMIME = true
			case !errors.Is(err, sql.ErrNoRows):
				return fmt.Errorf("read raw format of message %d: %w", messageID, err)
			}
			if replacesMIME && tx.attribution == nil {
				return errRawNeedsAttributionLock
			}
		}
		if err := upsertEmailRaw(boundQuerier{ctx: ctx, q: tx}, messageID, rawData, format); err != nil {
			return err
		}
		if format == "beeper_json" {
			if err := clearBeeperRawSourceMessageIDTx(ctx, tx, s.IsPostgreSQL(), messageID); err != nil {
				return err
			}
		}
		// Non-MIME raw has no linkage to derive, and only a replaced MIME payload
		// leaves keys to clear. Anything else would look the message type up for nothing.
		if format == "mime" || replacesMIME {
			if _, err := s.refreshEmailLinkageTx(ctx, tx, messageID, emailLinkageForRaw(format, rawData)); err != nil {
				return err
			}
		}
		if err := s.refreshMeetingProjectionWith(ctx, tx, messageID); err != nil {
			return err
		}
		if err := s.refreshCalendarEventProjectionWith(ctx, tx, messageID); err != nil {
			return err
		}
		switch {
		case format == "mime":
			return s.refreshAccountAttributionAfterWriteTx(ctx, tx, messageID, deliveryFromMIME(rawData))
		case replacesMIME:
			return s.refreshAccountAttributionAfterWriteTx(ctx, tx, messageID,
				deliveryInput{parsed: &emailattribution.Headers{}})
		}
		return nil
	}
	if format != "mime" {
		// Delivery evidence comes only from MIME, so a write that neither
		// stores MIME nor replaces it takes no attribution lock. One that
		// finds MIME to replace rolls back and retries holding the lock.
		err := s.withTxContext(ctx, write)
		if !errors.Is(err, errRawNeedsAttributionLock) {
			return err
		}
	}
	err := s.withMessageAttributionTxContext(ctx, messageID, write)
	if err == nil && format == emailLinkageRawFormat && hasCalendarToken(rawData) {
		s.deriveEmailCalendarAfterCommit(ctx, messageID, rawData)
	}
	return err
}

// errRawNeedsAttributionLock rolls back a non-MIME raw write that found MIME
// to replace, so it can retry holding the message's source lock.
var errRawNeedsAttributionLock = errors.New("raw write replaces MIME and needs the attribution lock")

// AttachmentPathsUniqueToSource returns local content and thumbnail paths for
// blobs referenced by sourceID and by no other source. Sharing is checked
// across both hash columns: a content blob used as another source's thumbnail
// (or vice versa) is preserved. Call this before removing the source so the cascade
// has not run yet.
func (s *Store) AttachmentPathsUniqueToSource(sourceID int64) ([]string, error) {
	return s.AttachmentPathsUniqueToSourceContext(context.Background(), sourceID)
}

func (s *Store) AttachmentPathsUniqueToSourceContext(ctx context.Context, sourceID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		WITH source_blob_paths(blob_hash, blob_path) AS (
		    SELECT a.content_hash, a.storage_path
		    FROM attachments a
		    JOIN messages m ON m.id = a.message_id
		    WHERE m.source_id = ?
		      AND a.content_hash IS NOT NULL AND a.content_hash != ''
		    UNION
		    SELECT a.thumbnail_hash, a.thumbnail_path
		    FROM attachments a
		    JOIN messages m ON m.id = a.message_id
		    WHERE m.source_id = ?
		      AND a.thumbnail_hash IS NOT NULL AND a.thumbnail_hash != ''
		)
		SELECT DISTINCT sb.blob_path
		FROM source_blob_paths sb
		WHERE sb.blob_path IS NOT NULL
		  AND sb.blob_path != ''
		  AND sb.blob_path NOT LIKE 'http://%'
		  AND sb.blob_path NOT LIKE 'https://%'
		  AND NOT EXISTS (
		      SELECT 1 FROM attachments a2
		      JOIN messages m2 ON m2.id = a2.message_id
		      WHERE m2.source_id != ?
		        AND (a2.content_hash = sb.blob_hash OR a2.thumbnail_hash = sb.blob_hash)
		  )
	`, sourceID, sourceID, sourceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		paths = append(paths, p)
	}
	return paths, rows.Err()
}

// IsAttachmentPathReferenced returns true if any attachment record still
// points to the given content or thumbnail path. Use this immediately before
// deleting a file to guard against a concurrent sync that added a new
// reference after the candidate list was collected.
func (s *Store) IsAttachmentPathReferenced(ctx context.Context, storagePath string) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM attachments WHERE storage_path = ? OR thumbnail_path = ?`,
		storagePath, storagePath,
	).Scan(&count)
	if err != nil {
		return true, err // fail safe: treat error as referenced
	}
	return count > 0, nil
}

// UpsertAttachment is the compatibility write path for callers without stable
// occurrence provenance. It fails closed to role unknown/legacy_api and keeps
// the legacy best-effort content-hash identity. New and source-aware writers
// use UpsertAttachmentRecord. `size` is widened to int64 at the bind boundary
// so 32-bit builds cannot truncate large attachments before the column (BIGINT
// on PG, INTEGER on SQLite).
//
// When contentHash is empty (the rare untyped-blob path used by some
// importers), the unique index does not cover the row; a best-effort
// (message_id, empty-hash) match is used to avoid trivial duplicates,
// but two concurrent empty-hash inserts on the same message may both
// succeed.
func (s *Store) UpsertAttachment(ctx context.Context, messageID int64, filename, mimeType, storagePath, contentHash string, size int) error {
	return s.UpsertAttachmentRecord(ctx, messageID, AttachmentWrite{
		Filename:    filename,
		MIMEType:    mimeType,
		StoragePath: storagePath,
		ContentHash: contentHash,
		Size:        int64(size),
		Role:        AttachmentRoleUnknown,
		RoleSource:  AttachmentRoleSourceLegacyAPI,
	})
}

// RecomputeMessageAttachmentStats refreshes the denormalized attachment flags
// on one message from its current attachment rows.
func (s *Store) RecomputeMessageAttachmentStats(messageID int64) error {
	return s.RecomputeMessageAttachmentStatsContext(context.Background(), messageID)
}

// RecomputeMessageAttachmentStatsContext honors cancellation during RecomputeMessageAttachmentStats.
func (s *Store) RecomputeMessageAttachmentStatsContext(ctx context.Context, messageID int64) error {
	write := func(q querier) error {
		if err := s.requireSyncMessageSourceTx(q, messageID); err != nil {
			return err
		}
		return recomputeMessageAttachmentStatsWith(q, messageID)
	}
	if s.syncGeneration == nil {
		return write(boundQuerier{ctx: ctx, q: s.db})
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error { return write(boundQuerier{ctx: ctx, q: tx}) })
}

// RecomputeMessageSizeEstimateContext includes stored attachments after a body edit.
func (s *Store) RecomputeMessageSizeEstimateContext(ctx context.Context, messageID int64) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		if err := s.requireSyncMessageSourceTx(q, messageID); err != nil {
			return err
		}
		return recomputeMessageSizeEstimateWith(q, messageID)
	})
}

func recomputeMessageSizeEstimateWith(q querier, messageID int64) error {
	var body sql.NullString
	err := q.QueryRow(`SELECT body_text FROM message_bodies WHERE message_id = ?`, messageID).Scan(&body)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read message body for size estimate: %w", err)
	}
	_, err = q.Exec(`UPDATE messages SET size_estimate = ? + (
		SELECT COALESCE(SUM(size), 0) FROM attachments
		WHERE message_id = ? AND content_hash IS NOT NULL AND content_hash != ''
	) WHERE id = ?`, len(body.String), messageID, messageID)
	return err
}

func recomputeMessageAttachmentStatsWith(q querier, messageID int64) error {
	_, err := updateMessageAttachmentStats(q, messageID)
	return err
}

// RepairMessageAttachmentStatsContext invalidates exports only when stored counts or flags change.
func (s *Store) RepairMessageAttachmentStatsContext(ctx context.Context, messageID int64) error {
	_, err := s.RepairMessageAttachmentStatsChangedContext(ctx, messageID)
	return err
}

// RepairMessageAttachmentStatsChangedContext repairs stored attachment counts
// and flags and reports whether the message row changed.
func (s *Store) RepairMessageAttachmentStatsChangedContext(ctx context.Context, messageID int64) (bool, error) {
	var changed bool
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		if err := s.requireSyncMessageSourceTx(q, messageID); err != nil {
			return err
		}
		result, err := updateMessageAttachmentStats(q, messageID)
		if err != nil {
			return err
		}
		if n, rowsErr := result.RowsAffected(); rowsErr == nil && n > 0 {
			changed = true
		}
		return s.invalidateChangedAttachments(ctx, tx, result)
	})
	return changed, err
}

func updateMessageAttachmentStats(q querier, messageID int64) (sql.Result, error) {
	return q.Exec(`
		WITH stats AS (
			SELECT COUNT(*) AS attachment_count
			FROM attachments
			WHERE message_id = ?
		)
		UPDATE messages
		SET has_attachments = stats.attachment_count > 0,
		    attachment_count = stats.attachment_count
		FROM stats
		WHERE messages.id = ?
		  AND (
		    messages.has_attachments IS DISTINCT FROM (stats.attachment_count > 0)
		    OR messages.attachment_count IS DISTINCT FROM stats.attachment_count
		  )
	`, messageID, messageID)
}

type AttachmentRef struct {
	Filename           string
	MimeType           string
	StoragePath        string
	ContentHash        string
	Size               int
	SourceAttachmentID string
	// Optional media metadata; zero values are stored as NULL.
	MediaType  string
	Width      int64
	Height     int64
	DurationMS int64
	// Metadata is importer-supplied JSON stored in attachments.attachment_metadata
	// (e.g. the source URL a link-preview attachment was forwarded from). Empty
	// stores NULL; callers own the shape and must supply valid JSON.
	Metadata      string
	Role          AttachmentRole
	RoleSource    AttachmentRoleSource
	SourcePartKey string
	ContentID     string
	// State and SkipReason distinguish unfinished fetches from deliberate policy exclusions.
	State      attachmentpolicy.DownloadState
	SkipReason attachmentpolicy.SkipReason
}

func (s *Store) replaceMessageAttachmentsWhereTx(
	tx *loggedTx, messageID int64, deleteWhere string,
	refs []AttachmentRef, deleteArgs ...any,
) error {
	return s.replaceMessageAttachmentsWhereTxContext(context.Background(), tx, messageID, deleteWhere, refs, deleteArgs...)
}

// Reconcile matching rows with refs. Retained source-part keys keep their row
// IDs so resync does not invalidate cached file listings. Refs with an empty
// StoragePath are skipped.
func (s *Store) replaceMessageAttachmentsWhereTxContext(ctx context.Context,
	tx *loggedTx, messageID int64, deleteWhere string,
	refs []AttachmentRef, deleteArgs ...any,
) error {
	writes := make([]AttachmentWrite, 0, len(refs))
	keys := make([]any, 0, len(refs))
	for _, ref := range refs {
		if ref.StoragePath == "" {
			continue
		}
		write := AttachmentWrite{
			Filename:           ref.Filename,
			MIMEType:           ref.MimeType,
			StoragePath:        ref.StoragePath,
			ContentHash:        ref.ContentHash,
			Size:               int64(ref.Size),
			SourceAttachmentID: ref.SourceAttachmentID,
			MediaType:          ref.MediaType,
			Width:              ref.Width,
			Height:             ref.Height,
			DurationMS:         ref.DurationMS,
			Metadata:           ref.Metadata,
			Role:               ref.Role,
			RoleSource:         ref.RoleSource,
			SourcePartKey:      ref.SourcePartKey,
			ContentID:          ref.ContentID,
			State:              ref.State,
			SkipReason:         ref.SkipReason,
		}.Normalized()
		if write.SourcePartKey == "" && write.SourceAttachmentID != "" {
			// Provider attachment IDs are already namespaced by every caller of
			// this replacement path. They are the stable occurrence identity;
			// unlike a content hash, they preserve two source parts with the
			// same bytes and keep hashless pending rows distinct.
			write.SourcePartKey = write.SourceAttachmentID
		}
		if err := write.validate(); err != nil {
			return err
		}
		if write.SourceAttachmentID != "" {
			// A provider ID already identifies the occurrence even if its row
			// predates source-part keys. Assign the key before removing stale
			// rows so the upsert can retain the existing file ID.
			if _, err := tx.ExecContext(ctx, `
				UPDATE attachments SET source_part_key = ?
				WHERE message_id = ? AND source_attachment_id = ? AND source_part_key IS NULL
				  AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = attachments.id)
			`, write.SourcePartKey, messageID, write.SourceAttachmentID); err != nil {
				return fmt.Errorf("assign provider attachment source-part key: %w", err)
			}
		}
		writes = append(writes, write)
		if write.SourcePartKey != "" {
			keys = append(keys, write.SourcePartKey)
		}
	}
	deleteQuery := `DELETE FROM attachments WHERE message_id = ? AND (` + deleteWhere + `)
		AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = attachments.id)`
	args := append([]any{messageID}, deleteArgs...)
	if len(keys) > 0 {
		deleteQuery += ` AND (source_part_key IS NULL OR source_part_key NOT IN (?` +
			strings.Repeat(`, ?`, len(keys)-1) + `))`
		args = append(args, keys...)
	}
	if _, err := tx.ExecContext(ctx, deleteQuery, args...); err != nil {
		return err
	}
	for _, write := range writes {
		if err := s.upsertAttachmentRecord(boundQuerier{ctx: ctx, q: tx}, messageID, write); err != nil {
			return err
		}
	}
	return nil
}

func nullIfEmpty(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

func nullIfZero(n int64) sql.NullInt64 {
	return sql.NullInt64{Int64: n, Valid: n != 0}
}

// ReplaceMessageInlineAttachments replaces Teams-managed inline media rows for
// a message. When preserveLegacy is false, it also removes legacy unmarked
// Teams inline rows produced before stable source attachment IDs were added.
// Callers preserve those rows while a current hosted-content replacement is
// excluded or unfinished, so an ordinary resync cannot detach archived media.
// URL-backed reference/recording attachments are always left untouched.
// The size estimate includes the stored body and downloaded attachment bytes.
func (s *Store) ReplaceMessageInlineAttachments(ctx context.Context, messageID int64, refs []AttachmentRef, preserveLegacy bool) error {
	deleteWhere := `source_attachment_id LIKE 'teams:inline:%'`
	if !preserveLegacy {
		deleteWhere += ` OR (
		  (source_attachment_id IS NULL OR source_attachment_id = '')
		  AND storage_path != ''
		  AND storage_path NOT LIKE 'http://%'
		  AND storage_path NOT LIKE 'https://%'
		  AND content_hash IS NOT NULL
		  AND content_hash != ''
		  AND COALESCE(filename, '') = ''
		  AND COALESCE(mime_type, '') = ''
		)`
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.replaceMessageAttachmentsWhereTxContext(ctx, tx, messageID, deleteWhere, refs); err != nil {
			return err
		}
		return recomputeMessageSizeEstimateWith(boundQuerier{ctx: ctx, q: tx}, messageID)
	})
}

// MessageTeamsInlineAttachments returns Teams-managed inline media rows keyed
// by their stable hosted-content source identifier.
func (s *Store) MessageTeamsInlineAttachments(ctx context.Context, messageID int64) (map[string]AttachmentRef, error) {
	return s.messageProviderAttachmentsContext(ctx, messageID, "teams:inline:")
}

// ReplaceMessageBeeperAttachments replaces Beeper-managed attachment rows for
// a message (rows whose source_attachment_id carries the "beeper:" prefix).
// Rows with a content hash are downloaded media; rows without one are
// pending-download markers whose storage_path holds the source asset URL, so
// a later retry pass can find and repair them.
func (s *Store) ReplaceMessageBeeperAttachments(messageID int64, refs []AttachmentRef) error {
	return s.ReplaceMessageBeeperAttachmentsContext(context.Background(), messageID, refs)
}

// ReplaceMessageBeeperAttachmentsContext honors cancellation during ReplaceMessageBeeperAttachments.
func (s *Store) ReplaceMessageBeeperAttachmentsContext(ctx context.Context, messageID int64, refs []AttachmentRef) error {
	return s.replaceMessageProviderAttachmentsContext(ctx, messageID, "beeper:", refs)
}

func (s *Store) beeperAttachmentMetadataChangedTx(
	ctx context.Context, tx *loggedTx, messageID int64, refs []AttachmentRef,
) (bool, error) {
	incoming := make(map[string]string, len(refs))
	for _, ref := range refs {
		if ref.StoragePath == "" || !strings.HasPrefix(ref.SourceAttachmentID, "beeper:") {
			continue
		}
		incoming[ref.SourceAttachmentID] = ref.Metadata
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT source_attachment_id
		FROM attachments
		WHERE message_id = ? AND source_attachment_id LIKE 'beeper:%'
		  AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = attachments.id)`, messageID)
	if err != nil {
		return false, fmt.Errorf("list existing Beeper attachment metadata: %w", err)
	}
	var existingIDs []string
	for rows.Next() {
		var sourceAttachmentID string
		if err := rows.Scan(&sourceAttachmentID); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("scan existing Beeper attachment metadata: %w", err)
		}
		existingIDs = append(existingIDs, sourceAttachmentID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("iterate existing Beeper attachment metadata: %w", err)
	}
	if err := rows.Close(); err != nil {
		return false, fmt.Errorf("close existing Beeper attachment metadata: %w", err)
	}
	if len(existingIDs) != len(incoming) {
		return true, nil
	}
	for _, sourceAttachmentID := range existingIDs {
		metadata, ok := incoming[sourceAttachmentID]
		if !ok {
			return true, nil
		}
		var same int
		if err := tx.QueryRowContext(ctx, fmt.Sprintf(`
			SELECT COUNT(*) FROM attachments
			WHERE message_id = ? AND source_attachment_id = ?
			  AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = attachments.id)
			  AND NOT (%s)`, s.dialect.JSONIsDistinctExpr("attachment_metadata")),
			messageID, sourceAttachmentID, nullIfEmpty(metadata)).Scan(&same); err != nil {
			return false, fmt.Errorf("compare existing Beeper attachment metadata: %w", err)
		}
		if same == 0 {
			return true, nil
		}
	}
	return false, nil
}

// MessageBeeperAttachments returns the message's existing Beeper-managed
// attachment rows keyed by source_attachment_id, so re-persisting a message
// can keep already-downloaded media without re-fetching it.
func (s *Store) MessageBeeperAttachments(ctx context.Context, messageID int64) (map[string]AttachmentRef, error) {
	return s.messageProviderAttachmentsContext(ctx, messageID, "beeper:")
}

// MessageProviderAttachments returns the message's rows whose
// source_attachment_id starts with prefix, keyed by that ID.
func (s *Store) MessageProviderAttachments(ctx context.Context, messageID int64, prefix string) (map[string]AttachmentRef, error) {
	return s.messageProviderAttachmentsContext(ctx, messageID, prefix)
}

// EndWaitingProviderAttachments ends a source's provider rows, keyed with
// prefix, still waiting for bytes on messages dated before before: unavailable
// when the provider never produced the recording, failed otherwise. It
// returns how many rows it ended. Calls queued for retry are excluded.
func (s *Store) EndWaitingProviderAttachments(ctx context.Context, sourceID int64, prefix string, before time.Time, retryIDs []string) (int64, error) {
	retries, err := json.Marshal(retryIDs)
	if err != nil {
		return 0, err
	}
	// A single JSON parameter also handles large first-sync retry queues.
	retryQuery := `SELECT value FROM json_each(?)`
	if s.IsPostgreSQL() {
		retryQuery = `SELECT value FROM jsonb_array_elements_text(CAST(? AS jsonb)) AS retry_id(value)`
	}
	var ended int64
	err = s.withSyncSourceWriteContext(ctx, sourceID, func(q querier) error {
		result, err := q.Exec(s.Rebind(`
		UPDATE attachments
		SET attachment_state = CASE WHEN attachment_skip_reason = ? THEN ? ELSE ? END,
		    attachment_skip_reason = CASE WHEN attachment_skip_reason = ? THEN ? ELSE ? END
		WHERE source_attachment_id LIKE ?
		  AND COALESCE(content_hash, '') = ''
		  AND (COALESCE(attachment_state, '') IN ('', ?) OR attachment_state = ? AND COALESCE(attachment_skip_reason, '') <> ?)
		  AND message_id IN (
		    SELECT id FROM messages
		    WHERE source_id = ? AND COALESCE(sent_at, received_at, internal_date) < ?
		      AND source_message_id NOT IN (`+retryQuery+`)
		  )
	`),
			attachmentpolicy.SkipSourceUnavailable, attachmentpolicy.StateUnavailable, attachmentpolicy.StateFailed,
			attachmentpolicy.SkipSourceUnavailable, attachmentpolicy.SkipSourceUnavailable, attachmentpolicy.SkipFetchFailure,
			prefix+"%",
			attachmentpolicy.StatePending, attachmentpolicy.StateFailed, attachmentpolicy.SkipFetchFailure,
			sourceID, before, string(retries),
		)
		if err != nil {
			return err
		}
		ended, err = result.RowsAffected()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("end waiting provider attachments: %w", err)
	}
	return ended, nil
}

// markFTSMessageUnsearchable shares the terminal PostgreSQL overflow policy.
func markFTSMessageUnsearchable(q querier, messageID int64) error {
	_, err := q.Exec(`UPDATE messages SET search_fts = ''::tsvector, search_fts_fields = NULL, indexing_version = ? WHERE id = ?`, CurrentFTSIndexingVersion, messageID)
	return err
}

// ftsMessageUnsearchable reports whether the PostgreSQL overflow policy
// already marked messageID.
func ftsMessageUnsearchable(q querier, messageID int64) (bool, error) {
	var terminal bool
	err := q.QueryRow(`SELECT COALESCE(search_fts = ''::tsvector AND indexing_version = ?, FALSE) FROM messages WHERE id = ?`, CurrentFTSIndexingVersion, messageID).Scan(&terminal)
	return terminal, err
}

// ReplaceMessageMatrixAttachments replaces Matrix-managed media occurrences.
func (s *Store) ReplaceMessageMatrixAttachments(ctx context.Context, messageID int64, refs []AttachmentRef) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.requireSyncMessageSourceTx(boundQuerier{ctx: ctx, q: tx}, messageID); err != nil {
			return err
		}
		if err := s.replaceMessageAttachmentsWhereTxContext(ctx, tx, messageID, `source_attachment_id LIKE ?`, refs, "matrix:%"); err != nil {
			return err
		}
		if err := recomputeMessageAttachmentStatsWith(boundQuerier{ctx: ctx, q: tx}, messageID); err != nil {
			return err
		}
		return recomputeMessageSizeEstimateWith(boundQuerier{ctx: ctx, q: tx}, messageID)
	})
}

// MessageMatrixAttachments returns Matrix-managed media keyed by MXC identity.
func (s *Store) MessageMatrixAttachments(ctx context.Context, messageID int64) (map[string]AttachmentRef, error) {
	return s.messageProviderAttachmentsContext(ctx, messageID, "matrix:")
}

// ArchivedRawMessage is one archived message paired with the verbatim provider
// payload stored for it, decompressed.
type ArchivedRawMessage struct {
	MessageID       int64
	ConversationID  int64
	SourceMessageID string
	RawData         []byte
	// RawDecodeError reports a corrupt compressed payload separately from SQL errors.
	RawDecodeError error
	// BodyText is the currently stored plain-text body, so a caller
	// re-deriving it can skip rows that would not change.
	BodyText string
	Snippet  string
	// stored is the stored text and search envelope read with the payload.
	stored derivedEmailText
	// rawFingerprint binds a scanned repair to its retained encoded MIME.
	rawFingerprint *[sha256.Size]byte
}

// ScanArchivedEmailContext returns a source's first retained MIME message with
// afterID < id <= throughID, read with its stored text and search envelope, or
// nil when none remains. Reading one row bounds memory for very large messages.
// An undecodable payload sets RawDecodeError; query failures return an error.
func (s *Store) ScanArchivedEmailContext(ctx context.Context, sourceID, afterID, throughID int64) (*ArchivedRawMessage, error) {
	item := &ArchivedRawMessage{}
	var raw []byte
	var compression sql.NullString
	dest := append([]any{&item.MessageID, &item.ConversationID, &raw, &compression}, item.stored.scanDest()...)
	err := s.db.QueryRowContext(ctx, s.archivedEmailScanSQL(), sourceID, afterID, throughID, "mime").Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil //nolint:nilnil // An exhausted archive scan has no row and no error.
	}
	if err != nil {
		return nil, fmt.Errorf("scan archived email: %w", err)
	}
	item.stored.fts.MessageID = item.MessageID
	item.stored.fts.voiceLoaded = true
	item.BodyText, item.Snippet = item.stored.body, item.stored.snippet
	item.decodeArchivedEmail(raw, compression)
	return item, nil
}

// archivedRawColumns and archivedRawFormatIs read message_raw through
// correlated primary-key lookups rather than a join, so messages stays the
// outer loop and the m.id order is the walk order. With a join, SQLite may
// drive from message_raw and sort the remaining range, or build a Bloom filter
// by reading every raw payload, on each call of a paged walk.
const (
	archivedRawColumns  = `(SELECT r.raw_data FROM message_raw r WHERE r.message_id = m.id), (SELECT r.compression FROM message_raw r WHERE r.message_id = m.id)`
	archivedRawFormatIs = `(SELECT r.raw_format FROM message_raw r WHERE r.message_id = m.id) = ?`
)

// archivedEmailScanSQL selects ScanArchivedEmailContext's next row. Its
// parameters are the source, afterID, throughID, and raw format.
func (s *Store) archivedEmailScanSQL() string {
	return `SELECT m.id, m.conversation_id, ` + archivedRawColumns + `, ` + s.derivedEmailTextColumns() + `
		FROM messages m
		LEFT JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_id = ? AND m.id > ? AND m.id <= ? AND ` + archivedRawFormatIs + `
		ORDER BY m.id
		LIMIT 1`
}

// archivedRawScanSQL pages ScanArchivedRawMessagesContext. Its parameters are
// the source, afterID, raw format, and limit.
const archivedRawScanSQL = `SELECT m.id, m.conversation_id, COALESCE(m.source_message_id, ''), ` + archivedRawColumns + `, COALESCE(b.body_text, ''), COALESCE(m.snippet, '')
		FROM messages m
		LEFT JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_id = ? AND m.id > ? AND ` + archivedRawFormatIs + `
		ORDER BY m.id
		LIMIT ?`

// archivedRawConversationScanSQL pages
// ScanArchivedRawMessagesForConversation. Its parameters are the source, the
// conversation's source and source_conversation_id, afterID, raw format, and
// limit.
const archivedRawConversationScanSQL = `SELECT m.id, m.conversation_id, COALESCE(m.source_message_id, ''), ` + archivedRawColumns + `
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE m.source_id = ? AND c.source_id = ?
		  AND c.source_conversation_id = ? AND m.id > ? AND ` + archivedRawFormatIs + `
		ORDER BY m.id
		LIMIT ?`

func (item *ArchivedRawMessage) decodeArchivedEmail(raw []byte, compression sql.NullString) {
	fingerprint := rawMIMEFingerprint(raw, compression)
	item.rawFingerprint = &fingerprint
	item.RawData, item.RawDecodeError = rawmessage.Decode(raw, compression)
}

// ScanArchivedRawMessages returns up to limit archived messages for a source
// whose raw payload is in the given format, ordered by message ID and starting
// after afterID. Paging by ID keeps a full-archive walk bounded in memory;
// callers loop until an empty batch comes back.
func (s *Store) ScanArchivedRawMessages(sourceID int64, format string, afterID int64, limit int) ([]ArchivedRawMessage, error) {
	return s.ScanArchivedRawMessagesContext(context.Background(), sourceID, format, afterID, limit)
}

// ScanArchivedRawMessagesContext honors cancellation during ScanArchivedRawMessages.
func (s *Store) ScanArchivedRawMessagesContext(ctx context.Context, sourceID int64, format string, afterID int64, limit int) ([]ArchivedRawMessage, error) {
	return s.scanArchivedRawMessages(ctx, sourceID, format, afterID, limit, false)
}

// ScanArchivedICSForRepairContext returns corrupt events with RawDecodeError so repair can count them.
func (s *Store) ScanArchivedICSForRepairContext(ctx context.Context, sourceID, afterID int64, limit int) ([]ArchivedRawMessage, error) {
	return s.scanArchivedRawMessages(ctx, sourceID, "ics", afterID, limit, true)
}

func (s *Store) scanArchivedRawMessages(ctx context.Context, sourceID int64, format string, afterID int64, limit int, tolerateCorruption bool) ([]ArchivedRawMessage, error) {
	rows, err := s.db.QueryContext(ctx, s.Rebind(archivedRawScanSQL), sourceID, afterID, format, limit)
	if err != nil {
		return nil, fmt.Errorf("scan archived raw messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ArchivedRawMessage
	for rows.Next() {
		var item ArchivedRawMessage
		var raw []byte
		var compression sql.NullString
		if err := rows.Scan(&item.MessageID, &item.ConversationID, &item.SourceMessageID, &raw, &compression, &item.BodyText, &item.Snippet); err != nil {
			return nil, err
		}
		if item.RawData, item.RawDecodeError = rawmessage.DecodeArchived(item.MessageID, raw, compression); item.RawDecodeError != nil && !tolerateCorruption {
			return nil, item.RawDecodeError
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ScanArchivedRawMessagesForConversation is the conversation-scoped variant
// used by consumers that only need provider payloads. It deliberately avoids
// joining message_bodies, so resolving a small slice of archive history does
// not read every stored body for the source.
func (s *Store) ScanArchivedRawMessagesForConversation(
	ctx context.Context,
	sourceID int64, sourceConversationID, format string, afterID int64, limit int,
) ([]ArchivedRawMessage, error) {
	rows, err := s.db.QueryContext(ctx, s.Rebind(archivedRawConversationScanSQL), sourceID, sourceID, sourceConversationID, afterID, format, limit)
	if err != nil {
		return nil, fmt.Errorf("scan archived raw messages for conversation: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ArchivedRawMessage
	for rows.Next() {
		var item ArchivedRawMessage
		var raw []byte
		var compression sql.NullString
		if err := rows.Scan(&item.MessageID, &item.ConversationID, &item.SourceMessageID, &raw, &compression); err != nil {
			return nil, err
		}
		if item.RawData, err = rawmessage.DecodeArchived(item.MessageID, raw, compression); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// UpdateMessageDerivedText atomically updates the text fields derived from one
// provider payload. A body, snippet, or FTS failure rolls the whole update
// back, so callers can safely retry every derived field together.
// It uses the direct FTS writer: overflow is an error, unlike email repair.
// fts.FromAddr is the payload's sender name; the stored sender is added to it.
func (s *Store) UpdateMessageDerivedText(
	ctx context.Context,
	messageID int64, bodyText, bodyHTML, snippet sql.NullString, fts FTSDoc,
) error {
	fts.MessageID = messageID
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		if s.FTS5Available() {
			row, err := s.loadDerivedEmailText(q, messageID)
			if err != nil {
				return fmt.Errorf("load stored message for search: %w", err)
			}
			fts.FromAddr = ftsSenderWithName(fts.FromAddr, row.fts.FromAddr)
		}
		return s.updateMessageDerivedText(q, messageID, bodyText, bodyHTML, snippet, fts, s.dialect.FTSUpsert)
	})
}

// RepairMessageBodyContext atomically updates a message's body, snippet, and
// canonical stored-envelope search index (falling back to unsearchable on FTS
// value overflow), used when repairing a previously missing long-text payload.
func (s *Store) RepairMessageBodyContext(
	ctx context.Context,
	messageID int64, bodyText, snippet sql.NullString,
) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		if err := s.requireSyncMessageSourceTx(q, messageID); err != nil {
			return err
		}
		var fts FTSDoc
		if s.FTS5Available() {
			row, err := s.loadDerivedEmailText(q, messageID)
			if err != nil {
				return fmt.Errorf("load stored message for search: %w", err)
			}
			row.fts.Body = bodyText.String
			fts = row.fts
		}
		upsert := func(q querier, doc FTSDoc) error {
			_, err := s.upsertFTSOrUnsearchable(q, doc)
			return err
		}
		return s.updateMessageDerivedText(q, messageID, bodyText, sql.NullString{}, snippet, fts, upsert)
	})
}

// RepairMessageSentAtContext fills a missing sent_at timestamp on an existing
// message while enforcing the writer's sync-generation fence and marking
// conversation activity dirty for downstream projections.
func (s *Store) RepairMessageSentAtContext(ctx context.Context, messageID int64, sentAt time.Time) error {
	if sentAt.IsZero() {
		return nil
	}
	return s.withConversationPolicyReplyTx(ctx, 0, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		if err := s.requireSyncMessageSourceTx(q, messageID); err != nil {
			return err
		}
		var convID sql.NullInt64
		var prior sql.NullTime
		err := q.QueryRow(`SELECT conversation_id, sent_at FROM messages WHERE id = ?`, messageID).Scan(&convID, &prior)
		if errors.Is(err, sql.ErrNoRows) || prior.Valid {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := q.Exec(`UPDATE messages SET sent_at = ? WHERE id = ?`, sentAt.UTC(), messageID); err != nil {
			return err
		}
		return markConversationPolicyMessageMutationDirtyWith(q, convID.Int64, messageID)
	})
}

// UpdateArchivedEmailTextContext atomically repairs body, snippet, and search
// for a row from ScanArchivedEmailContext while preserving its current envelope.
func (s *Store) UpdateArchivedEmailTextContext(ctx context.Context, item *ArchivedRawMessage, bodyText, bodyHTML, snippet sql.NullString) (bool, error) {
	matches, err := s.archivedEmailTextMatchesContext(ctx, item, bodyText, bodyHTML, snippet)
	if err != nil || matches {
		return false, err
	}
	var changed bool
	err = s.withTxContext(ctx, func(tx *loggedTx) (err error) {
		changed, err = s.writeDerivedEmailTextPendingRevision(ctx, tx, item, bodyText, bodyHTML, snippet)
		return err
	})
	return changed, err
}

func (s *Store) writeDerivedEmailTextPendingRevision(ctx context.Context, tx *loggedTx, item *ArchivedRawMessage, bodyText, bodyHTML, snippet sql.NullString) (bool, error) {
	changed, err := s.writeDerivedEmailText(ctx, tx, item, bodyText, bodyHTML, snippet)
	if err != nil || !changed {
		return changed, err
	}
	return changed, dbcore.SetMetadataValue(ctx, tx, pendingDerivedEmailRevisionKey, "1")
}

// backfillPostgresFTS locks and indexes bounded pages inside the batch transaction.
func (s *Store) backfillPostgresFTS(ctx context.Context, tx *loggedTx, query string, fromID, toID int64) (int64, error) {
	env := storedFTSEnvelopeSQL("STRING_AGG")
	lockSQL := `SELECT m.id FROM messages m WHERE m.id IN (` + query + `) ORDER BY m.id LIMIT 64 FOR UPDATE OF m`
	charCap := strconv.Itoa(maxFTSBodyChars)
	selectSQL := `SELECT m.id, LEFT(` + env.subject + `, ` + charCap + `), LEFT(COALESCE(b.body_text, ''), ` + charCap + `), LEFT(` + env.fromAddr + `, ` + charCap + `), LEFT(` + env.toAddrs + `, ` + charCap + `), LEFT(` + env.ccAddrs + `, ` + charCap + `), ` + voiceSearchSQL(true, "m.id") + `, r.raw_data, r.compression
		FROM messages m LEFT JOIN message_bodies b ON b.message_id = m.id LEFT JOIN message_raw r ON r.message_id = m.id AND r.raw_format = 'beeper_json' WHERE m.id = ANY(?::bigint[]) AND ` + postgresFTSStalePredicate("m.") + ` ORDER BY m.id`
	vector := pgFTSVectorFields("u.subject", "u.body", "u.sender", "u.to_addrs", "u.cc_addrs", "u.voice")
	updateSQL := `WITH u AS (SELECT * FROM unnest(?::bigint[], ?::text[], ?::text[], ?::text[], ?::text[], ?::text[], ?::text[], ?::text[]) AS x(id, subject, body, sender, to_addrs, cc_addrs, voice, fields)) UPDATE messages m SET search_fts = ` + vector + `, search_fts_fields = CASE WHEN u.fields::jsonb = 'null'::jsonb THEN NULL ELSE ARRAY(SELECT jsonb_array_elements_text(u.fields::jsonb)) END, indexing_version = ` + strconv.Itoa(CurrentFTSIndexingVersion) + ` FROM u WHERE m.id = u.id`
	var affected int64
	for fromID < toID {
		rows, err := tx.QueryContext(ctx, lockSQL, fromID, toID)
		if err != nil {
			return 0, err
		}
		lockedIDs, err := scanInt64Rows(rows)
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return 0, err
		}
		if len(lockedIDs) == 0 {
			break
		}
		// Read the envelope after locking, using a fresh READ COMMITTED snapshot.
		rows, err = tx.QueryContext(ctx, selectSQL, lockedIDs)
		if err != nil {
			return 0, err
		}
		var ids []int64
		var subjects, bodies, senders, tos, ccs, voices []string
		var canonicalFields []string
		bytes := 0
		for rows.Next() {
			var doc FTSDoc
			var raw []byte
			var compression sql.NullString
			if err := rows.Scan(&doc.MessageID, &doc.Subject, &doc.Body, &doc.FromAddr, &doc.ToAddrs, &doc.CcAddrs, &doc.voice, &raw, &compression); err != nil {
				_ = rows.Close()
				return 0, err
			}
			doc.FromAddr = beeperFTSSender(raw, compression, doc.FromAddr)
			doc, fields := preparePostgresFTSDoc(doc)
			encoded, err := json.Marshal(fields, json.FormatNilSliceAsNull(true))
			if err != nil {
				_ = rows.Close()
				return 0, err
			}
			size := len(doc.Subject) + len(doc.Body) + len(doc.FromAddr) + len(doc.ToAddrs) + len(doc.CcAddrs) + len(doc.voice) + len(encoded) + len(raw)
			if len(ids) > 0 && bytes+size > 4*1024*1024 {
				break
			}
			ids = append(ids, doc.MessageID)
			subjects = append(subjects, doc.Subject)
			bodies = append(bodies, doc.Body)
			senders = append(senders, doc.FromAddr)
			tos = append(tos, doc.ToAddrs)
			ccs = append(ccs, doc.CcAddrs)
			voices = append(voices, doc.voice)
			canonicalFields = append(canonicalFields, string(encoded))
			bytes += size
		}
		err = rows.Err()
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return 0, err
		}
		if len(ids) == 0 {
			fromID = lockedIDs[len(lockedIDs)-1] + 1
			continue
		}
		if _, err := tx.ExecContext(ctx, updateSQL, ids, subjects, bodies, senders, tos, ccs, voices, canonicalFields); err != nil {
			return 0, err
		}
		affected += int64(len(ids))
		fromID = ids[len(ids)-1] + 1
	}
	return affected, nil
}

// ParticipantFTSFields are the participant values storedFTSEnvelopeSQL reads
// for a chat message whose recipient rows carry no address of their own.
type ParticipantFTSFields struct {
	DisplayName      string
	SenderAddress    string
	RecipientAddress string
}

// ParticipantFTSFieldsContext returns the search fields of the given
// participants, for importers that build an FTSDoc before the rows exist.
func (s *Store) ParticipantFTSFieldsContext(ctx context.Context, participantIDs []int64) (map[int64]ParticipantFTSFields, error) {
	fields := make(map[int64]ParticipantFTSFields, len(participantIDs))
	err := queryInChunksContext(ctx, s.db, participantIDs, nil, `
		SELECT p.id, COALESCE(p.display_name, ''),
			TRIM(COALESCE(p.phone_number, '') || ' ' || COALESCE(p.email_address, '')),
			COALESCE(p.email_address, p.phone_number, '')
		FROM participants p WHERE p.id IN (%s)`,
		func(rows *sqltrace.Rows) error {
			var id int64
			var f ParticipantFTSFields
			if err := rows.Scan(&id, &f.DisplayName, &f.SenderAddress, &f.RecipientAddress); err != nil {
				return err
			}
			fields[id] = f
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("read participant search fields: %w", err)
	}
	return fields, nil
}

// ftsSenderWithName adds a provider's name for the sender to the stored one.
// It compares whole words, as search does: "JoAnn" does not cover "Ann".
func ftsSenderWithName(name, stored string) string {
	words := func(text string) string { return " " + strings.Join(strings.Fields(text), " ") + " " }
	if strings.TrimSpace(name) == "" || strings.Contains(words(stored), words(name)) {
		return stored
	}
	return strings.TrimSpace(name + " " + stored)
}

// indexSQLiteBeeperSenders adds the names kept only in Beeper payloads to the
// entries a SQLite backfill batch just wrote. PostgreSQL reads them inline.
func (s *Store) indexSQLiteBeeperSenders(ctx context.Context, tx *loggedTx, fromID, toID int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT r.message_id, r.raw_data, r.compression, f.from_addr
		FROM message_raw r JOIN messages_fts f ON f.rowid = r.message_id
		WHERE r.message_id >= ? AND r.message_id < ? AND r.raw_format = 'beeper_json'`, fromID, toID)
	if err != nil {
		return fmt.Errorf("load Beeper senders: %w", err)
	}
	defer func() { _ = rows.Close() }()
	senders := make(map[int64]string)
	for rows.Next() {
		var id int64
		var raw []byte
		var compression sql.NullString
		var stored string
		if err := rows.Scan(&id, &raw, &compression, &stored); err != nil {
			return fmt.Errorf("read Beeper sender: %w", err)
		}
		if sender := beeperFTSSender(raw, compression, stored); sender != stored {
			senders[id] = sender
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("load Beeper senders: %w", err)
	}
	for id, sender := range senders {
		if _, err := tx.ExecContext(ctx, `UPDATE messages_fts SET from_addr = ? WHERE rowid = ?`, sender, id); err != nil {
			return fmt.Errorf("index Beeper sender: %w", err)
		}
	}
	return nil
}

func beeperFTSSender(raw []byte, compression sql.NullString, fallback string) string {
	if len(raw) == 0 {
		return fallback
	}
	decoded, err := rawmessage.Decode(raw, compression)
	if err != nil {
		return fallback
	}
	var message struct {
		SenderName string `json:"senderName"`
	}
	if json.Unmarshal(decoded, &message) != nil {
		return fallback
	}
	return ftsSenderWithName(message.SenderName, fallback)
}

// derivedEmailText is a retained email's stored text and the search document
// FTSUpsert would write for its stored envelope.
type derivedEmailText struct {
	body, html, snippet string
	fts                 FTSDoc
}

func (row *derivedEmailText) matches(bodyText, bodyHTML, snippet sql.NullString) bool {
	return row.body == bodyText.String && row.html == bodyHTML.String && row.snippet == snippet.String
}

// derivedEmailTextColumns selects the columns scanned by derivedEmailText.scanDest
// from messages m joined to message_bodies b.
func (s *Store) derivedEmailTextColumns() string {
	aggregate := "GROUP_CONCAT"
	if s.IsPostgreSQL() {
		aggregate = "STRING_AGG"
	}
	envelope := storedFTSEnvelopeSQL(aggregate)
	return `COALESCE(b.body_text, ''), COALESCE(b.body_html, ''), COALESCE(m.snippet, ''), ` +
		envelope.subject + `, ` + envelope.fromAddr + `, ` + envelope.toAddrs + `, ` + envelope.ccAddrs + `, ` + voiceSearchSQL(s.IsPostgreSQL(), "m.id")
}

func (row *derivedEmailText) scanDest() []any {
	return []any{&row.body, &row.html, &row.snippet, &row.fts.Subject, &row.fts.FromAddr, &row.fts.ToAddrs, &row.fts.CcAddrs, &row.fts.voice}
}

func (s *Store) loadDerivedEmailText(q querier, messageID int64) (derivedEmailText, error) {
	row := derivedEmailText{fts: FTSDoc{MessageID: messageID}}
	err := q.QueryRow(`SELECT `+s.derivedEmailTextColumns()+`
		FROM messages m LEFT JOIN message_bodies b ON b.message_id = m.id WHERE m.id = `+bigintParam, messageID).
		Scan(row.scanDest()...)
	row.fts.voiceLoaded = err == nil
	return row, err
}

func (s *Store) archivedEmailTextMatchesContext(ctx context.Context, item *ArchivedRawMessage, bodyText, bodyHTML, snippet sql.NullString) (bool, error) {
	if item.rawFingerprint == nil {
		return false, errors.New("email repair requires a scanned MIME fingerprint")
	}
	return s.derivedEmailTextMatchesContext(ctx, item.stored, bodyText, bodyHTML, snippet)
}

func (s *Store) derivedEmailTextMatchesContext(ctx context.Context, row derivedEmailText, bodyText, bodyHTML, snippet sql.NullString) (bool, error) {
	if !row.matches(bodyText, bodyHTML, snippet) {
		return false, nil
	}
	if !s.FTS5Available() {
		return true, nil
	}
	q := boundQuerier{ctx: ctx, q: s.db}
	row.fts.Body = bodyText.String
	matches, err := s.dialect.FTSMatches(q, row.fts)
	if s.dialect.IsFTSValueTooLargeError(err) {
		return ftsMessageUnsearchable(q, row.fts.MessageID)
	}
	return matches, err
}

// writeDerivedEmailText indexes the new body with the envelope read under the
// message lock. Current text is not rewritten, and an overflow that is already
// terminal reports no change.
func (s *Store) writeDerivedEmailText(ctx context.Context, tx *loggedTx, item *ArchivedRawMessage, bodyText, bodyHTML, snippet sql.NullString) (bool, error) {
	if err := s.lockArchivedEmailTextContext(ctx, tx, item); err != nil {
		return false, fmt.Errorf("lock derived email write: %w", err)
	}
	q := boundQuerier{ctx: ctx, q: tx}
	row, err := s.loadArchivedEmailTextForWrite(q, item)
	if err != nil {
		return false, fmt.Errorf("load derived email envelope: %w", err)
	}
	row.fts.Body = bodyText.String
	if row.matches(bodyText, bodyHTML, snippet) {
		return s.upsertFTSOrUnsearchable(q, row.fts)
	}
	upsert := func(q querier, doc FTSDoc) error { _, err := s.upsertFTSOrUnsearchable(q, doc); return err }
	return true, s.updateMessageDerivedText(q, item.MessageID, bodyText, bodyHTML, snippet, row.fts, upsert)
}

// ErrArchivedEmailSnippetChanged requires a fresh scan before retrying a repair.
var ErrArchivedEmailSnippetChanged = errors.New("archived email snippet changed")

// loadArchivedEmailTextForWrite preserves provider snippets changed since the
// scan. The caller holds the message lock through this check and the writes.
func (s *Store) loadArchivedEmailTextForWrite(q querier, item *ArchivedRawMessage) (derivedEmailText, error) {
	row, err := s.loadDerivedEmailText(q, item.MessageID)
	if err != nil {
		return row, err
	}
	if row.snippet != item.stored.snippet {
		return row, fmt.Errorf("%w after repair scan: message %d", ErrArchivedEmailSnippetChanged, item.MessageID)
	}
	return row, nil
}

// lockArchivedEmailTextContext orders writes with sync and rejects stale MIME
// before any body, snippet, or search correction can replace the sync snapshot.
func (s *Store) lockArchivedEmailTextContext(ctx context.Context, tx *loggedTx, item *ArchivedRawMessage) error {
	if err := s.lockMeetingEvidenceWith(ctx, tx, item.MessageID); err != nil {
		return err
	}
	var raw []byte
	var compression sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT raw_data, compression FROM message_raw
		WHERE message_id = ? AND raw_format = 'mime'`+s.dialect.SelectForUpdate(), item.MessageID).Scan(&raw, &compression)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if errors.Is(err, sql.ErrNoRows) || rawMIMEFingerprint(raw, compression) != *item.rawFingerprint {
		return fmt.Errorf("message %d MIME changed after email repair scan", item.MessageID)
	}
	return nil
}

func (s *Store) updateMessageDerivedText(q querier, messageID int64, bodyText, bodyHTML, snippet sql.NullString, fts FTSDoc, upsertFTS func(querier, FTSDoc) error) error {
	if err := upsertMessageBody(q, s.dialect, s.FTS5Available(), messageID, bodyText, bodyHTML, false); err != nil {
		return fmt.Errorf("update derived message body: %w", err)
	}
	if _, err := q.Exec(`UPDATE messages SET snippet = ? WHERE id = ?`, snippet, messageID); err != nil {
		return fmt.Errorf("update derived message snippet: %w", err)
	}
	if s.FTS5Available() {
		if err := upsertFTS(q, fts); err != nil {
			return fmt.Errorf("update derived message FTS: %w", err)
		}
	}
	return nil
}

// hasUsableFromEnvelope reports whether any 'from' recipient set carries a
// non-blank email address matching usableFromEnvelope.
func hasUsableFromEnvelope(sets []RecipientSet) bool {
	for _, rs := range sets {
		if rs.Type != recipientTypeFrom {
			continue
		}
		for _, addr := range rs.EmailAddresses {
			if strings.TrimSpace(addr) != "" {
				return true
			}
		}
	}
	return false
}

// pgFTSSavepointThresholdBytes is a conservative lower bound below which
// PostgreSQL's 1 MiB tsvector limit cannot overflow, letting ordinary short
// messages skip SAVEPOINT / RELEASE SAVEPOINT round-trips.
const pgFTSSavepointThresholdBytes = 16 * 1024

func ftsDocMayOverflowPG(doc FTSDoc) bool {
	return len(doc.Subject)+len(doc.Body)+len(doc.FromAddr)+len(doc.ToAddrs)+len(doc.CcAddrs)+len(doc.voice) >= pgFTSSavepointThresholdBytes
}

// upsertFTSOrUnsearchable requires an existing transaction and isolates a
// PostgreSQL FTS attempt with derived_fts. Only IsFTSValueTooLargeError permits
// rolling back that attempt and recording a terminal empty vector; other errors
// propagate for the caller to roll back. It reports false if overflow finds an
// already terminal row, but still attempts indexing on every call.
func (s *Store) upsertFTSOrUnsearchable(q querier, doc FTSDoc) (bool, error) {
	if !s.IsPostgreSQL() {
		if err := s.dialect.FTSUpsert(q, doc); err != nil {
			return false, err
		}
		return true, nil
	}
	if _, err := q.Exec("SAVEPOINT derived_fts"); err != nil {
		return false, err
	}
	changed, err := true, s.dialect.FTSUpsert(q, doc)
	if s.dialect.IsFTSValueTooLargeError(err) {
		slog.Warn("marking message unsearchable after FTS overflow", "message_id", doc.MessageID, "error", err)
		changed, err = markFTSOverflowUnsearchable(q, doc.MessageID)
	}
	if err != nil {
		return false, err
	}
	_, err = q.Exec("RELEASE SAVEPOINT derived_fts")
	return changed, err
}

func markFTSOverflowUnsearchable(q querier, messageID int64) (bool, error) {
	if _, err := q.Exec("ROLLBACK TO SAVEPOINT derived_fts"); err != nil {
		return false, err
	}
	terminal, err := ftsMessageUnsearchable(q, messageID)
	if err != nil || terminal {
		return false, err
	}
	return true, markFTSMessageUnsearchable(q, messageID)
}

// ArchivedSourceMessageIDs returns the subset of sourceMessageIDs already
// archived for a source. Used to decide whether a page fetched from the
// provider contains anything new without re-persisting it first.
func (s *Store) ArchivedSourceMessageIDs(ctx context.Context, sourceID int64, sourceMessageIDs []string) (map[string]struct{}, error) {
	out := make(map[string]struct{})
	if len(sourceMessageIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(sourceMessageIDs))
	args := make([]any, 0, len(sourceMessageIDs)+1)
	args = append(args, sourceID)
	for i, id := range sourceMessageIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	query := s.Rebind(`SELECT source_message_id FROM messages WHERE source_id = ? AND source_message_id IN (` +
		strings.Join(placeholders, ",") + `)`)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("look up archived source message IDs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	keyByRequestedID(s, out, sourceMessageIDs)
	return out, rows.Err()
}

// SourceMessageRef locates an archived message at its source: the source
// message ID, its conversation's source ID, and the archived timestamp.
type SourceMessageRef struct {
	SourceMessageID string
	ChatID          string // conversations.source_conversation_id
	SentAt          time.Time
}

// ListRecentMessagesForSource returns refs of the source's most recently
// archived, non-tombstoned messages, for verifying that stored IDs still
// resolve to the same content at the source.
func (s *Store) ListRecentMessagesForSource(ctx context.Context, sourceID int64, limit int) ([]SourceMessageRef, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.source_message_id, c.source_conversation_id, m.sent_at
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE m.source_id = ? AND m.sent_at IS NOT NULL AND m.deleted_from_source_at IS NULL
 AND m.deleted_at IS NULL
 AND COALESCE(m.source_message_id, '') NOT LIKE 'msgvault-invalidated:%'
 AND COALESCE(m.source_message_id, '') NOT LIKE 'msgvault-archive:%'
 AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages am WHERE am.message_id = m.id)
		ORDER BY m.sent_at DESC, m.id DESC
		LIMIT ?
	`, sourceID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SourceMessageRef
	for rows.Next() {
		var ref SourceMessageRef
		if err := rows.Scan(&ref.SourceMessageID, &ref.ChatID, &ref.SentAt); err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

// ListBeeperPendingAttachmentMessages returns the messages of a beeper
// source that still have pending attachment markers, so a retry pass can
// re-fetch their media. Buffered (not a cursor callback): callers do slow
// network and write work per item, which must not hold a read cursor open.
func (s *Store) ListBeeperPendingAttachmentMessages(sourceID int64) ([]BeeperPendingAttachmentMessage, error) {
	return s.listPendingAttachmentMessages(sourceID, "beeper:")
}

// ListSlackRecentReplyThreadRoots returns the source_message_ids of thread
// roots in one conversation that have an archived REPLY sent at or after
// since. The archive is the index Slack does not provide: the maintenance
// rescan repairs recent messages by MESSAGE age, and a recent reply can
// hang under a root far older than any history window — selecting threads
// through the root's age alone leaves such replies unrepairable.
func (s *Store) ListSlackRecentReplyThreadRoots(sourceID, conversationID int64, since time.Time) ([]string, error) {
	return s.ListSlackRecentReplyThreadRootsContext(context.Background(), sourceID, conversationID, since)
}

// ListSlackRecentReplyThreadRootsContext honors cancellation during ListSlackRecentReplyThreadRoots.
func (s *Store) ListSlackRecentReplyThreadRootsContext(ctx context.Context, sourceID, conversationID int64, since time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.source_message_id
		FROM messages p
		WHERE p.source_id = ?
		  AND p.conversation_id = ?
		  AND EXISTS (
		      SELECT 1 FROM messages c
		      WHERE c.reply_to_message_id = p.id AND c.sent_at >= ?
		  )
		ORDER BY p.source_message_id
	`, sourceID, conversationID, since)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var roots []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		roots = append(roots, id)
	}
	return roots, rows.Err()
}

// ListSlackPendingAttachmentMessages returns the messages of a slack source
// that still have pending attachment markers. Metadata-only link rows
// (media_type "link") are deliberate non-downloads, and hashless
// duplicate-content alias rows resolving to a trusted local CAS path are
// downloaded (see normalizeSlackAttachmentRefs) — neither is pending work.
func (s *Store) ListSlackPendingAttachmentMessages(sourceID int64) ([]PendingAttachmentMessage, error) {
	rows, err := s.db.Query(`
		SELECT m.id, c.id, m.source_message_id, c.source_conversation_id,
		       a.storage_path, COALESCE(a.content_hash, ''), COALESCE(a.media_type, ''),
		       COALESCE(a.attachment_state, '')
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		JOIN attachments a ON a.message_id = m.id
		WHERE m.source_id = ?
		  AND a.source_attachment_id LIKE ?
		  AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages am WHERE am.message_id = m.id)
		  AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = a.id)
		ORDER BY m.id, a.id
	`, sourceID, "slack:%")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var pending []PendingAttachmentMessage
	var current PendingAttachmentMessage
	var haveCurrent, currentPending bool
	flushCurrent := func() {
		if haveCurrent && currentPending {
			pending = append(pending, current)
		}
	}
	for rows.Next() {
		var item PendingAttachmentMessage
		var ref AttachmentRef
		if err := rows.Scan(
			&item.MessageID, &item.ConversationID, &item.SourceMessageID, &item.ChatID,
			&ref.StoragePath, &ref.ContentHash, &ref.MediaType, &ref.State,
		); err != nil {
			return nil, err
		}
		if !haveCurrent || item.MessageID != current.MessageID {
			flushCurrent()
			current = item
			haveCurrent = true
			currentPending = false
		}
		if attachmentpolicy.RetryEligible(ref.State) && ref.MediaType != "link" &&
			ref.ContentHash == "" && !casAttachmentDownloaded(ref) {
			currentPending = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	flushCurrent()
	return pending, nil
}

// ReplaceMessageSlackAttachments replaces Slack-managed attachment rows for
// a message (rows whose source_attachment_id carries the "slack:" prefix).
// Stable Slack file IDs are persisted as source-part keys so every file keeps
// one row even when several files on a message have identical bytes.
func (s *Store) ReplaceMessageSlackAttachments(messageID int64, refs []AttachmentRef) error {
	return s.ReplaceMessageSlackAttachmentsContext(context.Background(), messageID, refs)
}

// ReplaceMessageSlackAttachmentsContext honors cancellation during ReplaceMessageSlackAttachments.
func (s *Store) ReplaceMessageSlackAttachmentsContext(ctx context.Context, messageID int64, refs []AttachmentRef) error {
	return s.replaceMessageProviderAttachmentsContext(ctx, messageID, "slack:", refs)
}

// MessageSlackAttachments returns the message's existing Slack-managed
// attachment rows keyed by source_attachment_id, so re-persisting a message
// can keep already-downloaded media without re-fetching it.
func (s *Store) MessageSlackAttachments(messageID int64) (map[string]AttachmentRef, error) {
	return s.MessageSlackAttachmentsContext(context.Background(), messageID)
}

// MessageSlackAttachmentsContext honors cancellation during MessageSlackAttachments.
func (s *Store) MessageSlackAttachmentsContext(ctx context.Context, messageID int64) (map[string]AttachmentRef, error) {
	refs, err := s.messageProviderAttachmentsContext(ctx, messageID, "slack:")
	if err != nil {
		return nil, err
	}
	for sourceAttachmentID, ref := range refs {
		if ref.ContentHash == "" {
			if pathHash, ok := dbcore.CASPathHash(ref.StoragePath); ok {
				ref.ContentHash = pathHash
				refs[sourceAttachmentID] = ref
			}
		}
	}
	return refs, nil
}

// MessagesWithSlackAttachmentsContext returns the subset of messageIDs that
// currently have at least one Slack attachment row.
func (s *Store) MessagesWithSlackAttachmentsContext(ctx context.Context, messageIDs []int64) (map[int64]bool, error) {
	if len(messageIDs) == 0 {
		return map[int64]bool{}, nil
	}
	db := ReadDBContext(ctx, s.db.DB)
	var rows *sql.Rows
	var err error
	if s.IsPostgreSQL() {
		rows, err = db.QueryContext(ctx, s.Rebind(
			`SELECT message_id FROM attachments WHERE message_id = ANY(?::bigint[]) AND source_attachment_id LIKE 'slack:%' GROUP BY message_id`),
			messageIDs,
		)
	} else {
		args := make([]any, len(messageIDs))
		for i, id := range messageIDs {
			args[i] = id
		}
		rows, err = db.QueryContext(ctx,
			`SELECT message_id FROM attachments WHERE message_id IN (`+sqlPlaceholders(len(messageIDs))+`) AND source_attachment_id LIKE 'slack:%' GROUP BY message_id`,
			args...,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("check Slack attachments batch: %w", err)
	}
	defer func() { _ = rows.Close() }()
	has := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan Slack attachment message id: %w", err)
		}
		has[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Slack attachment message ids: %w", err)
	}
	return has, nil
}

// ReplaceMessageLinkAttachments replaces URL-backed attachment rows for a message.
// It intentionally leaves content-addressed local attachment paths (for example
// downloaded inline media) untouched, and preserves Teams-managed inline marker
// rows (source_attachment_id 'teams:inline:%'), whose URL-backed storage_path
// records a durable pending/skipped/failed outcome, not a link attachment.
func (s *Store) ReplaceMessageLinkAttachments(messageID int64, refs []AttachmentRef) error {
	for _, ref := range refs {
		if ref.StoragePath != "" && !ledger.IsURLStoragePath(ref.StoragePath) {
			return errors.New("link attachment must have an http or https URL")
		}
	}
	return s.withTx(func(tx *loggedTx) error {
		before, err := readRecordingPointers(context.Background(), tx, messageID, "source_attachment_id, storage_path")
		if err != nil {
			return err
		}
		if err := s.replaceMessageAttachmentsWhereTx(tx, messageID,
			`(storage_path LIKE 'http://%' OR storage_path LIKE 'https://%')
			 AND COALESCE(source_attachment_id, '') NOT LIKE 'teams:inline:%'`, refs); err != nil {
			return err
		}
		after, err := readRecordingPointers(context.Background(), tx, messageID, "source_attachment_id, storage_path")
		if err != nil {
			return err
		}
		if !slices.Equal(before, after) {
			_, err = tx.Exec(`UPDATE messages SET content_changed_at = `+s.dialect.ContentChangedNow()+` WHERE id = ?`, messageID)
		}
		return err
	})
}

// RemoveTeamsFileLinksContext removes attachments and recordings of a Teams
// source that earlier versions stored although their link was not a web address.
func (s *Store) RemoveTeamsFileLinksContext(ctx context.Context, sourceID int64) error {
	const fileLink = `(source_attachment_id LIKE 'teams:link:%' OR source_attachment_id LIKE 'teams:recording:%')
		AND LOWER(storage_path) NOT LIKE 'http://%' AND LOWER(storage_path) NOT LIKE 'https://%'`
	rows, err := s.db.QueryContext(ctx, `SELECT m.id FROM messages m WHERE m.source_id = ?
		AND EXISTS (SELECT 1 FROM attachments WHERE message_id = m.id AND `+fileLink+`)`, sourceID)
	if err != nil {
		return fmt.Errorf("find Teams file links: %w", err)
	}
	ids, err := scanInt64Rows(rows)
	if err := errors.Join(err, rows.Close()); err != nil {
		return fmt.Errorf("find Teams file links: %w", err)
	}
	for _, id := range ids {
		if err := s.withTxContext(ctx, func(tx *loggedTx) error {
			if err := s.replaceMessageAttachmentsWhereTxContext(ctx, tx, id, fileLink, nil); err != nil {
				return err
			}
			return recomputeMessageAttachmentStatsWith(boundQuerier{ctx: ctx, q: tx}, id)
		}); err != nil {
			return fmt.Errorf("remove file links of Teams message %d: %w", id, err)
		}
	}
	return nil
}

// LabelIDContext finds a label by its provider ID within a source.
func (s *Store) LabelIDContext(ctx context.Context, sourceID int64, sourceLabelID string) (int64, error) {
	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM labels WHERE source_id = ? AND source_label_id = ?`, sourceID, sourceLabelID).Scan(&id); err != nil {
		return 0, fmt.Errorf("look up source label: %w", err)
	}
	return id, nil
}

// MessageIDsWithLabelContext returns source message IDs and archive IDs for
// messages in a label that have not been marked deleted at the source.
func (s *Store) MessageIDsWithLabelContext(ctx context.Context, sourceID, labelID int64) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.source_message_id, m.id FROM messages m
		JOIN message_labels ml ON ml.message_id = m.id
		WHERE m.source_id = ? AND ml.label_id = ? AND m.deleted_from_source_at IS NULL
		AND NOT EXISTS (
			SELECT 1 FROM source_merge_archive_only_messages marker
			WHERE marker.message_id = m.id
		)`, sourceID, labelID)
	if err != nil {
		return nil, fmt.Errorf("list messages in label: %w", err)
	}
	defer func() { _ = rows.Close() }()
	ids := map[string]int64{}
	for rows.Next() {
		var sourceMsgID string
		var id int64
		if err := rows.Scan(&sourceMsgID, &id); err != nil {
			return nil, fmt.Errorf("scan message in label: %w", err)
		}
		ids[sourceMsgID] = id
	}
	return ids, rows.Err()
}

// PhoneParticipantContext finds the one participant holding an E.164 phone,
// as its primary number or as an alias kept by a merge or service identifier.
// It never creates an identity from unconfirmed evidence. A missing phone, or
// one held by more than one participant, returns zero.
func (s *Store) PhoneParticipantContext(ctx context.Context, phone string) (int64, error) {
	id, err := s.soleAddressParticipantContext(ctx, `
		SELECT id FROM participants WHERE phone_number = ?
		UNION
		SELECT participant_id FROM participant_identifiers WHERE identifier_value = ?`, phone)
	if err != nil {
		return 0, fmt.Errorf("look up phone participant: %w", err)
	}
	return id, nil
}

// EmailParticipantContext finds the one participant holding an email address,
// as its primary address or as an alias, without creating identities from
// review-only evidence. A missing or ambiguous email returns zero.
func (s *Store) EmailParticipantContext(ctx context.Context, email string) (int64, error) {
	id, err := s.soleAddressParticipantContext(ctx, `
		SELECT id FROM participants WHERE LOWER(email_address) = LOWER(?)
		UNION
		SELECT participant_id FROM participant_identifiers WHERE LOWER(identifier_value) = LOWER(?)`, email)
	if err != nil {
		return 0, fmt.Errorf("look up email participant: %w", err)
	}
	return id, nil
}

func (s *Store) soleAddressParticipantContext(ctx context.Context, query, address string) (int64, error) {
	rows, err := s.db.QueryContext(ctx, query+` LIMIT 2`, address, address)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(ids) != 1 {
		return 0, nil
	}
	return ids[0], nil
}

// DiscordPinNoticeType is Discord's CHANNEL_PINNED_MESSAGE message type.
const DiscordPinNoticeType = 6

// ResolveDeferredMessageRepliesContext links archived replies whose metadata
// contains referenced_message_id once their parent is available. A Discord pin
// notice names the message it pinned there but does not reply to it.
func (s *Store) ResolveDeferredMessageRepliesContext(ctx context.Context, sourceID int64, messageType string, pageSize int) error {
	afterID := int64(0)
	for {
		unresolved, err := s.ListUnresolvedMessageRepliesAfterContext(ctx,
			sourceID, messageType, afterID, pageSize, 0,
		)
		if err != nil {
			return err
		}
		for _, reply := range unresolved {
			var metadata struct {
				ReferencedMessageID string `json:"referenced_message_id"`
				DiscordMessageType  int    `json:"discord_message_type"`
			}
			if err := json.Unmarshal([]byte(reply.Metadata), &metadata); err != nil {
				return fmt.Errorf("decode reply metadata for %s: %w", reply.SourceMessageID, err)
			}
			if metadata.ReferencedMessageID != "" && metadata.DiscordMessageType != DiscordPinNoticeType {
				if err := s.SetReplyToContext(ctx, sourceID, reply.SourceMessageID, metadata.ReferencedMessageID); err != nil {
					return fmt.Errorf("resolve deferred reply %s: %w", reply.SourceMessageID, err)
				}
			}
			afterID = reply.MessageID
		}
		if len(unresolved) < pageSize {
			return nil
		}
	}
}

// SetMessageSentContext corrects the delivery state from archived provider metadata.
func (s *Store) SetMessageSentContext(ctx context.Context, id int64, sent bool) error {
	_, err := s.db.ExecContext(ctx, s.Rebind("UPDATE messages SET is_sent = ? WHERE id = ?"), sent, id)
	return err
}

// SynctechMember is one member of a SyncTech conversation.
type SynctechMember struct {
	ConversationID, ParticipantID int64
	Address, DisplayName, Title   string
	MemberCount                   int
}

// SynctechMembers lists the members of every conversation in a source.
func (s *Store) SynctechMembers(ctx context.Context, sourceID int64) ([]SynctechMember, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id, p.id, COALESCE(NULLIF(p.phone_number, ''), (SELECT MIN(pi.identifier_value)
				FROM participant_identifiers pi WHERE pi.participant_id = p.id AND pi.identifier_type = 'synctech_sms'), ''),
			COALESCE(p.display_name, ''), COUNT(*) OVER (PARTITION BY c.id),
			COALESCE(c.title, '')
		FROM conversations c
		JOIN conversation_participants cp ON cp.conversation_id = c.id
		JOIN participants p ON p.id = cp.participant_id
		WHERE c.source_id = ?
		ORDER BY c.id, p.id`, sourceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var members []SynctechMember
	for rows.Next() {
		var m SynctechMember
		if err := rows.Scan(&m.ConversationID, &m.ParticipantID, &m.Address, &m.DisplayName, &m.MemberCount, &m.Title); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, rows.Err()
}
