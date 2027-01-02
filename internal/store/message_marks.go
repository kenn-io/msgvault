package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"slices"

	"go.kenn.io/msgvault/internal/store/rawmessage"
)

type MessageReaction struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

type MessageMarks struct {
	AttachmentCount  int
	AttachmentNames  []string
	IsDraft          bool
	IsEdited         bool
	Reactions        []MessageReaction
	ReplyToMessageID *int64
}

// LoadMessageMarks enriches a page of already authorized messages within the caller's snapshot.
func (s *Store) LoadMessageMarks(ctx context.Context, ids []int64) (map[int64]MessageMarks, error) {
	result := make(map[int64]MessageMarks, len(ids))
	db := ReadDBContext(ctx, s.DB())
	for chunk := range slices.Chunk(ids, 500) {
		if err := s.loadMessageMarks(ctx, db, chunk, result); err != nil {
			return nil, err
		}
	}
	metadata, err := s.GetSearchMetadata(ctx, ids, nil, false)
	if err != nil {
		return nil, err
	}
	for id, item := range metadata {
		mark := result[id]
		mark.AttachmentNames, mark.AttachmentCount = item.AttachmentNames, item.AttachmentCount
		result[id] = mark
	}
	return result, nil
}

func (s *Store) loadMessageMarks(ctx context.Context, db SQLReader, ids []int64, result map[int64]MessageMarks) error {
	placeholders, args := sortedIDPlaceholders(ids)
	if len(args) == 0 {
		return nil
	}
	dialect := s.dialect
	rows, err := db.QueryContext(ctx, dialect.Rebind(`
		SELECT m.id, `+draftColumnsSQL(dialect)+`, COALESCE(m.is_edited, FALSE), m.reply_to_message_id, r.reaction_type, r.reaction_value
		FROM messages m JOIN sources src ON src.id = m.source_id
		LEFT JOIN reactions r ON r.message_id = m.id AND r.removed_at IS NULL
		WHERE m.id IN (`+placeholders+`) ORDER BY m.id, r.id`), args...)
	if err != nil {
		return fmt.Errorf("load message marks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var marks MessageMarks
		var kind, value sql.NullString
		var draft draftEvidence
		if err := rows.Scan(&id, &draft.Unsent, &draft.Raw, &draft.Compression, &marks.IsEdited, &marks.ReplyToMessageID, &kind, &value); err != nil {
			return err
		}
		marks.IsDraft = draft.IsDraft()
		if kind.Valid {
			marks.Reactions = result[id].Reactions
			marks.Reactions = append(marks.Reactions, MessageReaction{Type: kind.String, Value: value.String})
		}
		result[id] = marks
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var replies []APIMessage
	for _, id := range ids {
		if target := result[id].ReplyToMessageID; target != nil {
			replies = append(replies, APIMessage{ID: id, ReplyToMessageID: target})
		}
	}
	if err := populateMessageTargets(ctx, db, s.Rebind, dialect.UnicodeLowerExpression, "", replies); err != nil {
		return err
	}
	for _, reply := range replies {
		mark := result[reply.ID]
		mark.ReplyToMessageID = reply.ReplyToMessageID
		result[reply.ID] = mark
	}
	return nil
}

func deletedDraftSQL(dialect Dialect) string {
	return deletedDraftSQLFor(dialect, "m", "src")
}

func deletedDraftSQLFor(dialect Dialect, m, src string) string {
	return `(` + m + `.draft_authored AND ` + m + `.deleted_from_source_at IS NOT NULL
 AND ` + src + `.source_type <> 'msmail' AND ` + imapContentOriginSQL(dialect, m) + ` <> 'outgoing')`
}

// maildirDraftSQL matches a message whose Maildir file has the draft flag.
const maildirDraftSQL = `(src.source_type='maildir' AND EXISTS (SELECT 1 FROM message_labels ml JOIN labels l ON l.id=ml.label_id
 WHERE ml.message_id=m.id AND l.source_id=m.source_id AND l.label_type='system' AND l.source_label_id='DRAFT'))`

func maildirDraftSQLFor(m, src string) string {
	return `(` + src + `.source_type='maildir' AND EXISTS (SELECT 1 FROM message_labels ml JOIN labels l ON l.id=ml.label_id
 WHERE ml.message_id=` + m + `.id AND l.source_id=` + m + `.source_id AND l.label_type='system' AND l.source_label_id='DRAFT'))`
}

// MessageUnsentSQL returns a boolean SQL expression that is true when the
// archive has evidence that message alias m from source alias src has not left
// the sender (explicit is_sent = FALSE, such as outgoing draft, outbox, failed,
// or queued messages, or email draft evidence without Sent confirmation).
func (s *Store) MessageUnsentSQL(m, src string) string {
	return `(NOT COALESCE(` + m + `.is_sent, TRUE) OR (` + src + `.source_type NOT IN ('signal', 'synctech_sms') AND (` +
		deletedDraftSQLFor(s.dialect, m, src) + ` OR ` +
		draftEvidenceInSchemaSQL("", m, src) + ` OR ` +
		maildirDraftSQLFor(m, src) + `) AND NOT ` +
		SentConfirmedSQL(s.dialect, "", m, src) + `))`
}

func draftColumnsSQL(dialect Dialect) string {
	const text = "src.source_type = 'synctech_sms' AND m.is_sent = FALSE"
	return `(src.source_type NOT IN ('signal', 'synctech_sms') AND (` + deletedDraftSQL(dialect) + ` OR NOT COALESCE(m.is_sent, TRUE) OR ` + draftEvidenceInSchemaSQL("", "m", "src") + ` OR ` + maildirDraftSQL + `)
 AND NOT ` + SentConfirmedSQL(dialect, "", "m", "src") + `),
		CASE WHEN ` + text + ` THEN (SELECT raw_data FROM message_raw WHERE message_id = m.id) END,
		CASE WHEN ` + text + ` THEN (SELECT compression FROM message_raw WHERE message_id = m.id) END`
}

type draftEvidence struct {
	Unsent      bool
	Raw         []byte
	Compression sql.NullString
}

func (d draftEvidence) IsDraft() bool {
	if d.Raw == nil {
		return d.Unsent
	}
	raw, err := rawmessage.Decode(d.Raw, d.Compression)
	if err != nil {
		return false
	}
	var record struct {
		Type       int
		MessageBox int
	}
	// Android uses 3 for both SMS drafts and the MMS drafts box.
	return json.Unmarshal(raw, &record) == nil && (record.Type == 3 || record.MessageBox == 3)
}
