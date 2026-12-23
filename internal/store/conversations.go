package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calevent"
	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/verification"
)

// ConversationWindow is a bounded, stable slice of full message details.
type ConversationWindow struct {
	Messages       []APIMessage
	AnchorPosition int64
	Total          int64
}

// ConversationInlineBodyBudget caps the cumulative body content (text + HTML,
// measured as SQL LENGTH — characters, a lower bound on UTF-8 bytes) inlined
// into a single conversation window. The anchor's body is always inlined;
// further messages are inlined in chronological order while they fit. Messages
// beyond the budget are returned with BodyOmitted set and no body so a thread
// of many large messages cannot exhaust daemon or client memory; callers fetch
// those bodies individually via the single-message lookup.
const ConversationInlineBodyBudget = 4 << 20

// ErrConversationAnchorOutsideRange is returned by
// GetConversationWindowContext when the anchor message exists in the
// conversation but falls outside the requested [start, end) time bounds.
// Callers should surface this as a client error rather than the generic
// "anchor not found" case, since the anchor is valid but the requested
// window excludes it.
var ErrConversationAnchorOutsideRange = errors.New("conversation anchor outside range")

// ConversationExists reports whether the containing conversation is present,
// independent of whether it currently has visible messages.
func (s *Store) ConversationExists(conversationID int64) (bool, error) {
	return s.ConversationExistsContext(context.Background(), conversationID)
}

// ConversationExistsContext is the context-aware existence check.
func (s *Store) ConversationExistsContext(ctx context.Context, conversationID int64) (bool, error) {
	scope, scopeArgs := sourceScopeClause(ctx, "source_id")
	var exists bool
	err := s.db.QueryRowContext(ctx, s.dialect.Rebind(
		`SELECT EXISTS (SELECT 1 FROM conversations WHERE id = ?`+scope+`)`,
	), append([]any{conversationID}, scopeArgs...)...).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check conversation: %w", err)
	}
	return exists, nil
}

// RemoveEmptySynctechConversation drops a displaced MMS chat unless it still holds messages or user data.
func (s *Store) RemoveEmptySynctechConversation(ctx context.Context, sourceID, conversationID int64) error {
	scope, args := sourceScopeClause(ctx, "source_id")
	_, err := s.db.ExecContext(ctx, s.Rebind(`DELETE FROM conversations WHERE source_id = ? AND id = ?
 AND NOT EXISTS (SELECT 1 FROM messages WHERE conversation_id = conversations.id)
 AND NOT EXISTS (SELECT 1 FROM chat_drafts WHERE conversation_id = conversations.id)
 AND NOT EXISTS (SELECT 1 FROM conversation_policy WHERE conversation_id = conversations.id)
 AND NOT EXISTS (SELECT 1 FROM source_merge_conversations WHERE conversation_id = conversations.id OR destination_conversation_id = conversations.id)`+scope), append([]any{sourceID, conversationID}, args...)...)
	return err
}

// ConversationTypeContext returns the archived chat type for a conversation.
func (s *Store) ConversationTypeContext(ctx context.Context, conversationID int64) (string, error) {
	var kind string
	scope, args := sourceScopeClause(ctx, "source_id")
	err := s.db.QueryRowContext(ctx, s.Rebind("SELECT conversation_type FROM conversations WHERE id = ?"+scope), append([]any{conversationID}, args...)...).Scan(&kind)
	return kind, err
}

// conversationRangeClause builds the optional time-bound SQL fragment for the
// conversation window, plus the matching bind args in the order
// they must appear (start before end). Either bound may be nil to leave that
// side unrestricted. The returned clause is empty when both bounds are nil.
func conversationRangeClause(start, end *time.Time) (clause string, args []any) {
	if start != nil {
		clause += " AND COALESCE(m.sent_at, m.received_at, m.internal_date) >= ?"
		args = append(args, *start)
	}
	if end != nil {
		clause += " AND COALESCE(m.sent_at, m.received_at, m.internal_date) < ?"
		args = append(args, *end)
	}
	return clause, args
}

// anchorTimestampInRangeContext reports whether anchorID belongs to
// conversationID (exists) and, if so, whether its timestamp
// (COALESCE(sent_at, received_at, internal_date)) falls within [start, end).
// dated reports SQL nullness independently of timestamp parsing.
// A nil bound leaves that side unrestricted. exists is false when the anchor
// is not a live message of the conversation, mirroring the visibility rules
// GetConversationWindowContext itself applies.
func (s *Store) anchorTimestampInRangeContext(
	ctx context.Context, conversationID, anchorID int64, start, end *time.Time,
) (inRange, exists, dated bool, err error) {
	scope, scopeArgs := sourceScopeClause(ctx, "m.source_id")
	query := fmt.Sprintf(`
		SELECT COALESCE(m.sent_at, m.received_at, m.internal_date),
			COALESCE(m.sent_at, m.received_at, m.internal_date) IS NOT NULL
		FROM messages m
		WHERE m.conversation_id = ? AND m.id = ? AND %s%s
	`, LiveMessagesWhere("m", false), scope)

	var ts nullableTimestamp
	scanErr := s.db.QueryRowContext(ctx, s.dialect.Rebind(query), append([]any{conversationID, anchorID}, scopeArgs...)...).Scan(&ts, &dated)
	if errors.Is(scanErr, sql.ErrNoRows) {
		return false, false, false, nil
	}
	if scanErr != nil {
		return false, false, false, fmt.Errorf("check conversation anchor range: %w", scanErr)
	}
	if !ts.Valid {
		return false, true, dated, nil
	}
	afterStart := start == nil || !ts.Time.Before(*start)
	beforeEnd := end == nil || ts.Time.Before(*end)
	return afterStart && beforeEnd, true, true, nil
}

const conversationTimelineKey = "COALESCE(m.sent_at, m.received_at, m.internal_date)"

type conversationWindowSegment struct {
	where   string
	args    []any
	undated bool
}

// Split the timeline at its NULL block so each segment can seek the index.
// SQLite sorts NULL first in ascending order; PostgreSQL sorts it last.
func (s *Store) conversationWindowSegments(ctx context.Context, conversationID, anchorID int64, dated, before bool, start, end *time.Time) []conversationWindowSegment {
	op := ">"
	if before {
		op = "<"
	}
	rangeClause, rangeArgs := conversationRangeClause(start, end)
	scope, scopeArgs := sourceScopeClause(ctx, "m.source_id")
	base := "m.conversation_id = ? AND " + LiveMessagesWhere("m", false) + rangeClause + scope
	args := append([]any{conversationID}, rangeArgs...)
	args = append(args, scopeArgs...)
	add := func(predicate string, undated bool, extra ...any) conversationWindowSegment {
		return conversationWindowSegment{base + " AND " + predicate, append(append([]any{}, args...), extra...), undated}
	}
	var near conversationWindowSegment
	if dated {
		// Keep the SQLite timestamp's stored representation inside SQL.
		anchorKey := "(SELECT COALESCE(sent_at, received_at, internal_date) FROM messages WHERE id = ?)"
		near = add(conversationTimelineKey+" "+op+"= "+anchorKey+" AND ("+conversationTimelineKey+" "+op+" "+anchorKey+" OR m.id "+op+" ?)", false, anchorID, anchorID, anchorID)
	} else {
		near = add(conversationTimelineKey+" IS NULL AND m.id "+op+" ?", true, anchorID)
	}
	segments := []conversationWindowSegment{near}
	nullsFirst := !s.IsPostgreSQL()
	if start == nil && end == nil && before == (dated == nullsFirst) {
		predicate := conversationTimelineKey + " IS NULL"
		if !dated {
			predicate = conversationTimelineKey + " IS NOT NULL"
		}
		segments = append(segments, add(predicate, dated))
	}
	return segments
}

func conversationSegmentCounts(segments []conversationWindowSegment) (string, []any) {
	counts := make([]string, 0, len(segments))
	var args []any
	for _, segment := range segments {
		counts = append(counts, "(SELECT COUNT(*) FROM messages m WHERE "+segment.where+")")
		args = append(args, segment.args...)
	}
	return strings.Join(counts, " + "), args
}

func (segment conversationWindowSegment) selection(direction string) string {
	order := "timeline " + direction + ", id " + direction
	if segment.undated {
		order = "id " + direction
	}
	return "SELECT m.id, " + conversationTimelineKey + " AS timeline FROM messages m WHERE " + segment.where +
		" ORDER BY " + order + " LIMIT ?"
}

func conversationSegmentSelection(segments []conversationWindowSegment, limit int, direction string) (string, []any) {
	queries := make([]string, 0, len(segments))
	var args []any
	order := " ORDER BY timeline " + direction + ", id " + direction
	for _, segment := range segments {
		queries = append(queries, "SELECT * FROM ("+segment.selection(direction)+") AS segment")
		args = append(args, segment.args...)
		args = append(args, limit)
	}
	return "SELECT id FROM (" + strings.Join(queries, " UNION ALL ") + ") AS side" + order + " LIMIT ?", append(args, limit)
}

// GetConversationWindow returns full details around anchor in chronological
// (sent timestamp, message ID) order. before and after are caller-validated
// bounds; the selected anchor is always included.
func (s *Store) GetConversationWindow(
	conversationID, anchorID int64, before, after int,
) (*ConversationWindow, error) {
	return s.GetConversationWindowContext(context.Background(), conversationID, anchorID, before, after, nil, nil)
}

// GetConversationWindowContext is the context-aware conversation reader.
// start and end optionally bound the window to messages with a timestamp
// (COALESCE(sent_at, received_at, internal_date)) in the half-open range
// [start, end); either or both may be nil to leave that side unbounded.
// When bounds are set, Total and AnchorPosition describe the bounded subset,
// so before/after and the
// caller-derived HasBefore/HasAfter are relative to the range rather than
// the full conversation. If the anchor exists in the conversation but its
// timestamp falls outside the bounds, ErrConversationAnchorOutsideRange is
// returned instead of an empty window.
func (s *Store) GetConversationWindowContext(
	ctx context.Context,
	conversationID, anchorID int64,
	before, after int,
	start, end *time.Time,
) (*ConversationWindow, error) {
	// Anchor validation, counts, selection, and hydration share one snapshot.
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	inRange, exists, dated, err := s.anchorTimestampInRangeContext(ctx, conversationID, anchorID, start, end)
	if err != nil {
		return nil, err
	}
	window := &ConversationWindow{Messages: []APIMessage{}}
	if !exists {
		return window, nil
	}
	if (start != nil || end != nil) && !inRange {
		return nil, ErrConversationAnchorOutsideRange
	}

	beforeSegments := s.conversationWindowSegments(ctx, conversationID, anchorID, dated, true, start, end)
	afterSegments := s.conversationWindowSegments(ctx, conversationID, anchorID, dated, false, start, end)
	beforeCount, beforeArgs := conversationSegmentCounts(beforeSegments)
	afterCount, afterArgs := conversationSegmentCounts(afterSegments)
	countArgs := beforeArgs
	countArgs = append(countArgs, afterArgs...)
	var preceding, following int64
	if err := s.db.QueryRowContext(ctx, s.dialect.Rebind("SELECT "+beforeCount+", "+afterCount), countArgs...).Scan(&preceding, &following); err != nil {
		return nil, fmt.Errorf("count conversation window: %w", err)
	}
	window.AnchorPosition = preceding + 1
	window.Total = preceding + 1 + following
	beforeSQL, beforeArgs := conversationSegmentSelection(beforeSegments, before, "DESC")
	afterSQL, afterArgs := conversationSegmentSelection(afterSegments, after, "ASC")
	query := fmt.Sprintf(`
		WITH selected AS (
			SELECT id FROM (%s) AS before_window
			UNION ALL SELECT id FROM messages WHERE id = ?
			UNION ALL SELECT id FROM (%s) AS after_window
		)
		SELECT
			m.id,
			m.source_id,
			COALESCE(m.source_message_id, ''),
			COALESCE(m.conversation_id, 0),
			COALESCE(c.source_conversation_id, ''), COALESCE(c.title, ''), COALESCE(c.conversation_type, ''),
			COALESCE(m.subject, ''),
			COALESCE(m.message_type, ''),
			%s,
			COALESCE(p.id, 0),
			EXISTS (SELECT 1 FROM participant_links l WHERE l.participant_a = p.id OR l.participant_b = p.id),
			COALESCE(m.sent_at, m.received_at, m.internal_date),
			COALESCE(m.snippet, ''),
			m.has_attachments,
			m.hidden_text_present,
			COALESCE(m.size_estimate, 0),
			m.is_from_me,
			m.deleted_from_source_at,
			COALESCE(LENGTH(mb.body_text), 0) + COALESCE(LENGTH(mb.body_html), 0),
			CASE WHEN m.message_type IN ('chatwoot', 'meeting_transcript', 'calendar_event') THEN m.metadata ELSE NULL END, (SELECT original_start_date FROM calendar_events WHERE message_id = m.id)
		FROM selected
		JOIN messages m ON m.id = selected.id
		LEFT JOIN message_recipients mr ON mr.id = (
			SELECT mr2.id FROM message_recipients mr2
			WHERE mr2.message_id = m.id AND mr2.recipient_type = 'from'
			ORDER BY mr2.id LIMIT 1
		)
		LEFT JOIN participants p ON p.id = COALESCE(m.sender_id, mr.participant_id)
		LEFT JOIN conversations c ON c.id = m.conversation_id
		LEFT JOIN message_bodies mb ON mb.message_id = m.id
		ORDER BY COALESCE(m.sent_at, m.received_at, m.internal_date) ASC, m.id ASC
	`, beforeSQL, afterSQL, participantSummarySenderSQL)

	args := beforeArgs
	args = append(args, anchorID)
	args = append(args, afterArgs...)

	rows, err := s.db.QueryContext(ctx, s.dialect.Rebind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("get conversation window: %w", err)
	}
	defer func() { _ = rows.Close() }()

	ids := make([]int64, 0, before+after+1)
	bodySizes := make([]int64, 0, before+after+1)
	for rows.Next() {
		var message APIMessage
		var sentAt, deletedAt nullableTimestamp
		var isFromMe sql.NullBool
		var metadata, originalDate sql.NullString
		var bodySize int64
		var hasIdentityLink bool
		if err := rows.Scan(
			&message.ID,
			&message.SourceID,
			&message.SourceMessageID,
			&message.ConversationID,
			&message.SourceConversationID, &message.ConversationTitle, &message.ConversationType,
			&message.Subject,
			&message.MessageType,
			&message.From,
			&message.FromEmail,
			&message.FromName,
			&message.FromPhone,
			&message.FromParticipantID,
			&hasIdentityLink,
			&sentAt,
			&message.Snippet,
			&message.HasAttachments,
			&message.HiddenTextPresent,
			&message.SizeEstimate,
			&isFromMe,
			&deletedAt,
			&bodySize,
			&metadata, &originalDate,
		); err != nil {
			return nil, fmt.Errorf("scan conversation message: %w", err)
		}
		if !hasIdentityLink && calevent.IsRoomAttendee(message.FromEmail, false) {
			message.FromParticipantID = 0
		}
		message.RelatedMessageID = RelatedMessageCandidate(message.ID, message.MessageType, metadata.String)
		if message.MessageType == messageTypeCalendarEvent {
			message.Calendar = ParseCalendarProjection(metadata.String, originalDate.String)
		}
		message.IsFromMe = isFromMe.Bool
		if sentAt.Valid {
			message.SentAt = sentAt.Time
		}
		if deletedAt.Valid {
			deleted := deletedAt.Time
			message.DeletedAt = &deleted
		}
		message.Headers = map[string]string{}
		window.Messages = append(window.Messages, message)
		ids = append(ids, message.ID)
		bodySizes = append(bodySizes, bodySize)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate conversation messages: %w", err)
	}
	if len(ids) == 0 {
		return window, nil
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close conversation messages: %w", err)
	}
	if err := s.populateRelatedMessages(ctx, window.Messages); err != nil {
		return nil, err
	}
	inlineIDs := applyConversationBodyBudget(window.Messages, bodySizes, anchorID)
	if err := s.batchPopulateBodies(ctx, window.Messages, inlineIDs, 0); err != nil {
		return nil, err
	}
	if err := s.batchPopulateContext(ctx, window.Messages, ids); err != nil {
		return nil, fmt.Errorf("populate conversation participants: %w", err)
	}
	if err := s.batchPopulateAttachments(ctx, window.Messages, ids); err != nil {
		return nil, err
	}
	return window, nil
}

// applyConversationBodyBudget selects which window messages get inline bodies
// under ConversationInlineBodyBudget. The anchor is always inlined (its cost
// still counts against the budget); the rest are inlined in chronological
// order when they fit the remaining budget. Messages left out are marked
// BodyOmitted so clients know to fetch the body individually. Returns the IDs
// whose bodies should be loaded.
func applyConversationBodyBudget(messages []APIMessage, bodySizes []int64, anchorID int64) []int64 {
	remaining := int64(ConversationInlineBodyBudget)
	inlineIDs := make([]int64, 0, len(messages))
	for i := range messages {
		if messages[i].ID != anchorID {
			continue
		}
		remaining -= bodySizes[i]
		if bodySizes[i] > 0 {
			inlineIDs = append(inlineIDs, messages[i].ID)
		}
	}
	for i := range messages {
		message := &messages[i]
		if message.ID == anchorID || bodySizes[i] == 0 {
			continue
		}
		if bodySizes[i] > remaining {
			message.BodyOmitted = true
			continue
		}
		remaining -= bodySizes[i]
		inlineIDs = append(inlineIDs, message.ID)
	}
	return inlineIDs
}

// batchPopulateBodies loads message bodies for the budget-selected IDs via a
// primary-key IN lookup on message_bodies — the only sanctioned access path
// for that table — and assigns BodyText/BodyHTML/Body on the matching
// messages.
func (s *Store) batchPopulateBodies(ctx context.Context, messages []APIMessage, ids []int64, maxFieldBytes int) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	indexByID := make(map[int64]int, len(messages))
	for i := range messages {
		indexByID[messages[i].ID] = i
	}
	rows, err := s.db.QueryContext(ctx, s.dialect.Rebind(fmt.Sprintf(`
		SELECT message_id, COALESCE(body_text, ''), COALESCE(body_html, '')
		FROM message_bodies
		WHERE message_id IN (%s)
	`, strings.Join(placeholders, ","))), args...)
	if err != nil {
		return fmt.Errorf("get conversation bodies: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var messageID int64
		var bodyText, bodyHTML string
		if err := rows.Scan(&messageID, &bodyText, &bodyHTML); err != nil {
			return fmt.Errorf("scan conversation body: %w", err)
		}
		// Clone oversized prefixes to release full bodies while preserving the
		// field-size verdict. A zero limit keeps authorized reads unrestricted.
		if maxFieldBytes > 0 {
			if len(bodyText) > maxFieldBytes {
				bodyText = strings.Clone(bodyText[:maxFieldBytes])
			}
			if len(bodyHTML) > maxFieldBytes {
				bodyHTML = strings.Clone(bodyHTML[:maxFieldBytes])
			}
		}
		index, ok := indexByID[messageID]
		if !ok {
			continue
		}
		message := &messages[index]
		message.BodyText = bodyText
		message.BodyHTML = bodyHTML
		if message.BodyText != "" {
			message.Body = message.BodyText
		} else {
			message.Body = message.BodyHTML
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate conversation bodies: %w", err)
	}
	return nil
}

func (s *Store) batchPopulateAttachments(ctx context.Context, messages []APIMessage, ids []int64) error {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	indexByID := make(map[int64]int, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
		indexByID[id] = i
	}
	rows, err := s.db.QueryContext(ctx, s.dialect.Rebind(fmt.Sprintf(`
		SELECT message_id, id, COALESCE(filename, ''), COALESCE(mime_type, ''),
			COALESCE(size, 0), COALESCE(content_hash, ''), COALESCE(storage_path, ''), COALESCE(source_attachment_id, '')
		FROM attachments
		WHERE message_id IN (%s)
		ORDER BY message_id, id
	`, strings.Join(placeholders, ","))), args...)
	if err != nil {
		return fmt.Errorf("get conversation attachments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var hashes []string
	var located [][2]int
	for rows.Next() {
		var messageID int64
		var attachment APIAttachment
		var storagePath sql.NullString
		var sourceAttachmentID string
		if err := rows.Scan(&messageID, &attachment.ID, &attachment.Filename, &attachment.MimeType,
			&attachment.Size, &attachment.ContentHash, &storagePath, &sourceAttachmentID); err != nil {
			return fmt.Errorf("scan conversation attachment: %w", err)
		}
		receiptHash := AttachmentReceiptHash(attachment.ContentHash, storagePath.String, sourceAttachmentID)
		if IsURLStoragePath(storagePath.String) {
			attachment.ContentHash = ""
			attachment.URL = storagePath.String
		}
		if index, ok := indexByID[messageID]; ok {
			messages[index].Attachments = append(messages[index].Attachments, attachment)
			located = append(located, [2]int{index, len(messages[index].Attachments) - 1})
			hashes = append(hashes, receiptHash)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	refs, err := LoadDocbankAttachmentRefs(ctx, ReadDBContext(ctx, s.db.DB), s.Rebind, "", hashes)
	if err != nil {
		return err
	}
	for i, at := range located {
		messages[at[0]].Attachments[at[1]].Docbank = refs[strings.ToLower(hashes[i])]
	}
	return nil
}

// SetConversationMetadata writes the conversations.metadata JSON/JSONB column.
// Passing an invalid sql.NullString clears the column.
func (s *Store) SetConversationMetadata(conversationID int64, metadata sql.NullString) error {
	return s.SetConversationMetadataContext(context.Background(), conversationID, metadata)
}

// SetConversationMetadataContext honors cancellation during SetConversationMetadata.
func (s *Store) SetConversationMetadataContext(ctx context.Context, conversationID int64, metadata sql.NullString) error {
	// The write reads the prior metadata first, so a SQLite transaction can
	// lose its snapshot to a concurrent commit; retry it then.
	err := retryBusyWriteErr(ctx, s, "set conversation metadata", func() error {
		return s.withTxContext(ctx, func(tx *loggedTx) error {
			q := boundQuerier{ctx: ctx, q: tx}
			if err := s.requireSyncConversationSourceTx(q, conversationID); err != nil {
				return err
			}
			// Lock the row so the hint below compares against the value this
			// write replaces, not one a concurrent writer already changed.
			var previous sql.NullString
			if err := q.QueryRow(`SELECT metadata FROM conversations WHERE id = ?`+s.dialect.SelectForUpdate(), conversationID).Scan(&previous); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return err
			}
			res, err := q.Exec(fmt.Sprintf(`
			UPDATE conversations
			SET metadata = %s
			WHERE id = ? AND %s
		`, s.dialect.JSONBindExpr(), s.dialect.JSONIsDistinctExpr("metadata")), metadata, conversationID, metadata)
			if err != nil {
				return err
			}
			affected, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if affected == 0 {
				return nil
			}
			// An invalid NullString stores NULL whatever text it still carries.
			return markConversationPolicyMetadataDirtyWith(q, conversationID, previous.String, nullStringValue(metadata))
		})
	})
	if err != nil {
		return fmt.Errorf("set conversation metadata (id=%d): %w", conversationID, err)
	}
	return nil
}

// GetConversationMetadata reads the conversations.metadata JSON/JSONB column.
func (s *Store) GetConversationMetadata(conversationID int64) (sql.NullString, error) {
	return s.GetConversationMetadataContext(context.Background(), conversationID)
}

// GetConversationMetadataContext honors cancellation during GetConversationMetadata.
func (s *Store) GetConversationMetadataContext(ctx context.Context, conversationID int64) (sql.NullString, error) {
	var metadata sql.NullString
	if err := s.db.QueryRowContext(ctx,
		`SELECT metadata FROM conversations WHERE id = ?`, conversationID,
	).Scan(&metadata); err != nil {
		return sql.NullString{}, fmt.Errorf("get conversation metadata (id=%d): %w", conversationID, err)
	}
	return metadata, nil
}

// SetConversationMemberCount records the exact roster size a provider just
// read, as the member_count key of the conversation's metadata. Media policy
// evaluates this record rather than the participant rows, which accumulate
// every member ever seen and so can only ever raise the count.
func (s *Store) SetConversationMemberCount(conversationID int64, count int) error {
	return s.SetConversationMemberCountContext(context.Background(), conversationID, count)
}

// SetConversationMemberCountContext honors cancellation during SetConversationMemberCount.
func (s *Store) SetConversationMemberCountContext(ctx context.Context, conversationID int64, count int) error {
	encoded, err := json.Marshal(count, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("encode conversation member count: %w", err)
	}
	return s.updateConversationMetadataContext(ctx, conversationID, func(metadata map[string]jsontext.Value) (bool, error) {
		_, hasUnknown := metadata["member_count_unknown"]
		if existing, ok := metadata["member_count"]; ok && sameJSONValue(existing, encoded) && !hasUnknown {
			return false, nil
		}
		metadata["member_count"] = encoded
		delete(metadata, "member_count_unknown")
		return true, nil
	})
}

// SetConversationJoinURLContext records the online meeting link of a chat as
// the join_url key of the conversation's metadata. A calendar event carries the
// same link, so a call in the chat can be matched to its event.
func (s *Store) SetConversationJoinURLContext(ctx context.Context, conversationID int64, joinURL string) error {
	encoded, err := json.Marshal(joinURL)
	if err != nil {
		return fmt.Errorf("encode conversation join url: %w", err)
	}
	return s.updateConversationMetadataContext(ctx, conversationID, func(metadata map[string]jsontext.Value) (bool, error) {
		if existing, ok := metadata["join_url"]; ok && sameJSONValue(existing, encoded) {
			return false, nil
		}
		metadata["join_url"] = encoded
		return true, nil
	})
}

// SetConversationParentConversationIDContext records the parent chat's
// source_conversation_id as the parent_conversation_id metadata key so a
// derived conversation (such as a Teams meeting call note) inherits explicit
// conversation policy overrides applied to its parent chat.
func (s *Store) SetConversationParentConversationIDContext(ctx context.Context, conversationID int64, parentProviderID string) error {
	encoded, err := json.Marshal(parentProviderID)
	if err != nil {
		return fmt.Errorf("encode conversation parent id: %w", err)
	}
	return s.updateConversationMetadataContext(ctx, conversationID, func(metadata map[string]jsontext.Value) (bool, error) {
		if existing, ok := metadata["parent_conversation_id"]; ok && sameJSONValue(existing, encoded) {
			return false, nil
		}
		metadata["parent_conversation_id"] = encoded
		return true, nil
	})
}

// SetSourceConversationUsernameContext records a chat's public username as the
// username key of its conversation's metadata, and removes the key when the
// chat has no username. A chat with no archived conversation is skipped.
func (s *Store) SetSourceConversationUsernameContext(ctx context.Context, sourceID int64, sourceConversationID, username string) error {
	var conversationID int64
	err := s.db.QueryRowContext(ctx, s.dialect.Rebind(`
		SELECT id FROM conversations WHERE source_id = ? AND source_conversation_id = ?
	`), sourceID, sourceConversationID).Scan(&conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find conversation %d/%q for username: %w", sourceID, sourceConversationID, err)
	}
	return s.updateConversationMetadataContext(ctx, conversationID, func(metadata map[string]jsontext.Value) (bool, error) {
		existing, ok := metadata["username"]
		if username == "" {
			delete(metadata, "username")
			return ok, nil
		}
		encoded, err := json.Marshal(username)
		if err != nil {
			return false, fmt.Errorf("encode conversation username: %w", err)
		}
		if ok && sameJSONValue(existing, encoded) {
			return false, nil
		}
		metadata["username"] = encoded
		return true, nil
	})
}

func decodeParentConversationID(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var payload struct {
		ParentConversationID string `json:"parent_conversation_id"`
	}
	if json.Unmarshal([]byte(raw), &payload) != nil {
		return ""
	}
	return payload.ParentConversationID
}

// MarkConversationMemberCountUnknown records that a provider could not read a
// conversation's roster, so later policy evaluation can tell an unresolved
// roster from a conversation with no members. A count the provider did read
// before is kept beside the marker for reference, but the roster counts as
// unresolved until a successful read clears the marker: the sync that could
// not read it fails closed on the participant threshold, and a backfill or
// purge that trusted the stale count instead could download or delete media
// against the membership the conversation has now.
func (s *Store) MarkConversationMemberCountUnknown(conversationID int64) error {
	return s.MarkConversationMemberCountUnknownContext(context.Background(), conversationID)
}

// MarkConversationMemberCountUnknownContext honors cancellation during MarkConversationMemberCountUnknown.
func (s *Store) MarkConversationMemberCountUnknownContext(ctx context.Context, conversationID int64) error {
	unknownTrue := jsontext.Value("true")
	return s.updateConversationMetadataContext(ctx, conversationID, func(metadata map[string]jsontext.Value) (bool, error) {
		routeChanged, err := invalidateMessagingRouteMembership(metadata, "")
		if err != nil {
			return false, err
		}
		if existing, ok := metadata["member_count_unknown"]; ok && sameJSONValue(existing, unknownTrue) && !routeChanged {
			return false, nil
		}
		metadata["member_count_unknown"] = unknownTrue
		return true, nil
	})
}

// sameJSONValue reports whether two JSON values are semantically equal,
// ignoring object member order and whitespace differences such as PostgreSQL
// JSONB formatting.
func sameJSONValue(left, right jsontext.Value) bool {
	if bytes.Equal(left, right) {
		return true
	}
	if len(left) == 0 || len(right) == 0 {
		return false
	}
	ca, cb := slices.Clone(left), slices.Clone(right)
	if ca.Canonicalize() != nil || cb.Canonicalize() != nil {
		return false
	}
	return bytes.Equal(ca, cb)
}

// updateConversationMetadataContext reads and updates one conversation's JSON
// metadata atomically inside a single transaction without writing a dead tuple
// when mutate reports no change. The transaction also carries the room's
// policy refresh request, so a change never commits without it.
func (s *Store) updateConversationMetadataContext(
	ctx context.Context,
	conversationID int64,
	mutate func(map[string]jsontext.Value) (bool, error),
) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		return s.updateConversationMetadataWith(boundQuerier{ctx: ctx, q: tx}, conversationID, true, mutate)
	})
}

func (s *Store) updateConversationMetadataWith(
	q querier,
	conversationID int64,
	checkSyncSource bool,
	mutate func(map[string]jsontext.Value) (bool, error),
) error {
	var stored sql.NullString
	if checkSyncSource && s.syncGeneration != nil {
		var sourceID int64
		if err := q.QueryRow(
			`SELECT source_id, metadata FROM conversations WHERE id = ?`+s.dialect.SelectForUpdate(), conversationID,
		).Scan(&sourceID, &stored); err != nil {
			return fmt.Errorf("get conversation metadata (id=%d): %w", conversationID, err)
		}
		if err := s.requireSyncSource(sourceID); err != nil {
			return err
		}
	} else {
		if err := q.QueryRow(
			`SELECT metadata FROM conversations WHERE id = ?`+s.dialect.SelectForUpdate(), conversationID,
		).Scan(&stored); err != nil {
			return fmt.Errorf("get conversation metadata (id=%d): %w", conversationID, err)
		}
	}
	metadata := make(map[string]jsontext.Value)
	if stored.Valid && strings.TrimSpace(stored.String) != "" {
		if err := json.Unmarshal([]byte(stored.String), &metadata); err != nil {
			return fmt.Errorf("decode conversation metadata (id=%d): %w", conversationID, err)
		}
	}
	changed, err := mutate(metadata)
	if err != nil || !changed {
		return err
	}
	encoded, err := json.Marshal(metadata, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("encode conversation metadata (id=%d): %w", conversationID, err)
	}
	next := sql.NullString{String: string(encoded), Valid: len(metadata) != 0}
	_, err = q.Exec(fmt.Sprintf(`
		UPDATE conversations
		SET metadata = %s
		WHERE id = ? AND %s
	`, s.dialect.JSONBindExpr(), s.dialect.JSONIsDistinctExpr("metadata")), next, conversationID, next)
	if err != nil {
		return fmt.Errorf("set conversation metadata (id=%d): %w", conversationID, err)
	}
	// Only roster/tier changes or Beeper self-proof changes need a policy hint.
	return markConversationPolicyMetadataDirtyWith(q, conversationID, stored.String, next.String)
}

// ConversationMetadataRow carries one archived conversation's ID and metadata
// JSON for bulk reconciliation without per-row lookups.
type ConversationMetadataRow struct {
	ID       int64
	Metadata sql.NullString
}

// ListConversationMetadataContext returns the ID and metadata of every
// conversation archived under sourceID, in ID order.
func (s *Store) ListConversationMetadataContext(ctx context.Context, sourceID int64) ([]ConversationMetadataRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, metadata FROM conversations WHERE source_id = ? ORDER BY id`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("list conversation metadata for source %d: %w", sourceID, err)
	}
	defer func() { _ = rows.Close() }()
	var result []ConversationMetadataRow
	for rows.Next() {
		var row ConversationMetadataRow
		if err := rows.Scan(&row.ID, &row.Metadata); err != nil {
			return nil, fmt.Errorf("scan conversation metadata for source %d: %w", sourceID, err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list conversation metadata for source %d: %w", sourceID, err)
	}
	return result, nil
}

// ListConversationIDs returns the IDs of every conversation archived under
// sourceID, in ID order.
func (s *Store) ListConversationIDs(sourceID int64) ([]int64, error) {
	return s.ListConversationIDsContext(context.Background(), sourceID)
}

// ListConversationIDsContext honors cancellation during ListConversationIDs.
func (s *Store) ListConversationIDsContext(ctx context.Context, sourceID int64) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM conversations WHERE source_id = ? ORDER BY id`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("list conversations for source %d: %w", sourceID, err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan conversation id for source %d: %w", sourceID, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list conversations for source %d: %w", sourceID, err)
	}
	return ids, nil
}

// ListSourceConversationIDsContext returns nonempty provider conversation IDs
// archived under sourceID, including conversations without messages.
func (s *Store) ListSourceConversationIDsContext(ctx context.Context, sourceID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, s.dialect.Rebind(`
		SELECT source_conversation_id FROM conversations
		WHERE source_id = ? AND source_conversation_id <> '' ORDER BY id
	`), sourceID)
	if err != nil {
		return nil, fmt.Errorf("list provider conversations for source %d: %w", sourceID, err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan provider conversation id for source %d: %w", sourceID, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list provider conversations for source %d: %w", sourceID, err)
	}
	return ids, nil
}

// ListSharedSourceConversationIDsContext lists all archived provider
// conversation IDs under sourceID that both participants belong to, regardless
// of conversation visibility tier (including Cold/hidden chats), so importers
// do not fork hidden conversations on replay.
func (s *Store) ListSharedSourceConversationIDsContext(ctx context.Context, sourceID, a, b int64) ([]string, error) {
	if sourceID <= 0 || a == b || a <= 0 || b <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, s.dialect.Rebind(`
		SELECT c.source_conversation_id FROM conversations c
		WHERE c.source_id = ? AND c.source_conversation_id <> ''
		  AND EXISTS (
			SELECT 1 FROM conversation_participants cp
			WHERE cp.conversation_id = c.id AND cp.participant_id = ?
		  )
		  AND EXISTS (
			SELECT 1 FROM conversation_participants cp
			WHERE cp.conversation_id = c.id AND cp.participant_id = ?
		  )
		ORDER BY c.id
	`), sourceID, a, b)
	if err != nil {
		return nil, fmt.Errorf("list shared provider conversations for source %d: %w", sourceID, err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan shared provider conversation id for source %d: %w", sourceID, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate shared provider conversations for source %d: %w", sourceID, err)
	}
	return ids, nil
}

// ConversationMetadataBatch returns provider metadata keyed by source
// conversation ID for the requested conversations that exist under sourceID.
// Existing conversations with SQL NULL metadata remain present with an invalid
// sql.NullString; missing or other-source conversations are omitted.
func (s *Store) ConversationMetadataBatch(
	sourceID int64, sourceConversationIDs []string,
) (map[string]sql.NullString, error) {
	return s.ConversationMetadataBatchContext(context.Background(), sourceID, sourceConversationIDs)
}

// ConversationMetadataBatchContext honors cancellation during ConversationMetadataBatch.
func (s *Store) ConversationMetadataBatchContext(ctx context.Context,
	sourceID int64, sourceConversationIDs []string,
) (map[string]sql.NullString, error) {
	if len(sourceConversationIDs) == 0 {
		return make(map[string]sql.NullString), nil
	}

	metadata := make(map[string]sql.NullString)
	err := queryInChunksContext(ctx, s.db, sourceConversationIDs, []any{sourceID},
		`SELECT source_conversation_id, metadata
		 FROM conversations
		 WHERE source_id = ? AND source_conversation_id IN (%s)`,
		func(rows *loggedRows) error {
			var sourceConversationID string
			var value sql.NullString
			if err := rows.Scan(&sourceConversationID, &value); err != nil {
				return err
			}
			metadata[sourceConversationID] = value
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("load conversation metadata batch: %w", err)
	}
	keyByRequestedID(s, metadata, sourceConversationIDs)
	return metadata, nil
}

// ConversationTitlesBatchContext loads archived titles by source conversation ID.
func (s *Store) ConversationTitlesBatchContext(ctx context.Context, sourceID int64, ids []string) (map[string]string, error) {
	titles := make(map[string]string)
	err := queryInChunksContext(ctx, s.db, ids, []any{sourceID},
		`SELECT source_conversation_id, COALESCE(title, '') FROM conversations
		 WHERE source_id = ? AND source_conversation_id IN (%s)`,
		func(rows *loggedRows) error {
			var id, title string
			if err := rows.Scan(&id, &title); err != nil {
				return err
			}
			titles[id] = title
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("load conversation titles batch: %w", err)
	}
	keyByRequestedID(s, titles, ids)
	return titles, nil
}

// PopulateMessageBodiesContext hydrates the complete classification context in
// the caller's read snapshot, including metadata omitted by thread projections.
func (s *Store) PopulateMessageBodiesContext(ctx context.Context, messages []APIMessage) error {
	if len(messages) == 0 {
		return nil
	}
	ids := make([]int64, len(messages))
	for i := range messages {
		ids[i] = messages[i].ID
	}
	metadata := make(map[int64]APIMessage, len(ids))
	// Saved speech is searchable, so it is classified with the body.
	voice := make(map[int64]string)
	err := queryInChunksContext(ctx, s.db, ids, nil, `SELECT m.id, COALESCE(m.subject, ''), COALESCE(m.snippet, ''), COALESCE(c.title, ''), m.metadata, `+voiceSearchSQL(s.IsPostgreSQL(), "m.id")+` FROM messages m LEFT JOIN conversations c ON c.id=m.conversation_id WHERE m.id IN (%s)`, func(rows *loggedRows) error {
		var msg APIMessage
		var rawMetadata sql.NullString
		var speech string
		if err := rows.Scan(&msg.ID, &msg.Subject, &msg.Snippet, &msg.ConversationTitle, &rawMetadata, &speech); err != nil {
			return err
		}
		if rawMetadata.Valid {
			msg.ImportedRecords = mailrecords.ImportedFromMetadata(rawMetadata.String)
		}
		metadata[msg.ID] = msg
		if speech != "" {
			voice[msg.ID] = speech
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("load classification metadata: %w", err)
	}
	for i := range messages {
		msg, ok := metadata[messages[i].ID]
		if !ok {
			return fmt.Errorf("classification message %d not found", messages[i].ID)
		}
		messages[i].Subject, messages[i].Snippet, messages[i].ConversationTitle, messages[i].ImportedRecords = msg.Subject, msg.Snippet, msg.ConversationTitle, msg.ImportedRecords
	}
	if err := s.batchPopulateAttachments(ctx, messages, ids); err != nil {
		return err
	}
	if err := s.batchPopulateBodies(ctx, messages, ids, verification.MaxFieldBytes); err != nil {
		return err
	}
	for i := range messages {
		if speech := voice[messages[i].ID]; speech != "" {
			messages[i].BodyText += "\n" + speech
		}
	}
	return nil
}

// ConversationSummary is the provider key, title, type, and public username of
// a conversation.
type ConversationSummary struct {
	SourceConversationID string
	Title                string
	ConversationType     string
	Username             string
}

// ListConversationSummariesContext lists the conversations of one source that
// have a provider key, ordered by key. The username is the username key of the
// conversation metadata or, when that is empty, the current username this
// source observed for the participant whose identifier of identifierType is
// the conversation key.
func (s *Store) ListConversationSummariesContext(ctx context.Context, sourceID int64, identifierType string) ([]ConversationSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.source_conversation_id, COALESCE(c.title, ''), c.conversation_type, c.metadata,
			COALESCE((
				SELECT o.original_value
				FROM participant_identifiers pi
				JOIN participant_contact_observations o ON o.participant_id = pi.participant_id
				WHERE pi.identifier_type = ? AND pi.identifier_value = c.source_conversation_id
				  AND o.source_id = c.source_id AND o.address_kind = ?
				  AND o.active_until IS NULL AND o.superseded_at IS NULL
				ORDER BY o.id DESC LIMIT 1
			), '')
		FROM conversations c
		WHERE c.source_id = ? AND c.source_conversation_id IS NOT NULL
		ORDER BY c.source_conversation_id`, identifierType, string(ContactAddressUsername), sourceID)
	if err != nil {
		return nil, fmt.Errorf("list conversation summaries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ConversationSummary
	for rows.Next() {
		var summary ConversationSummary
		var metadata sql.NullString
		var observed string
		if err := rows.Scan(&summary.SourceConversationID, &summary.Title, &summary.ConversationType, &metadata, &observed); err != nil {
			return nil, fmt.Errorf("scan conversation summary: %w", err)
		}
		summary.Username = conversationUsername(metadata.String)
		if summary.Username == "" {
			summary.Username = observed
		}
		out = append(out, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate conversation summaries: %w", err)
	}
	return out, nil
}

func conversationUsername(metadata string) string {
	var decoded struct {
		Username string `json:"username"`
	}
	if strings.TrimSpace(metadata) == "" || json.Unmarshal([]byte(metadata), &decoded) != nil {
		return ""
	}
	return decoded.Username
}
