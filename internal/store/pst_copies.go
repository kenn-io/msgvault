package store

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/msgvault/internal/mime"
)

// pstCopyFrom is a message's From address as saved. Merging participants
// changes sender_id but leaves this.
const pstCopyFrom = `COALESCE((SELECT COALESCE(NULLIF(r.email_address, ''), p.email_address)
	FROM message_recipients r JOIN participants p ON p.id = r.participant_id
	WHERE r.message_id = messages.id AND r.recipient_type = 'from' ORDER BY r.id LIMIT 1), '')`

// PstCopy is a message a PST import saved.
type PstCopy struct {
	ID     int64
	SentAt sql.NullTime
	From   string
	// SourceMessageID names the message in the archive that saved this copy.
	SourceMessageID string
}

// PstCopiesByMessageIDContext returns the emails with this Message-ID that PST
// imports saved in the source, live ones first. Those whose source message ID
// starts with excludePrefix are left out.
func (s *Store) PstCopiesByMessageIDContext(
	ctx context.Context, sourceID int64, rfcID, excludePrefix string,
) ([]PstCopy, error) {
	rfcID = mime.NormalizeMessageID(rfcID)
	if rfcID == "" {
		return nil, nil
	}
	// The SQLite canonical index compares BLOB bytes; PostgreSQL compares TEXT.
	var canonical any = rfcID
	if !s.IsPostgreSQL() {
		canonical = []byte(rfcID)
	}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`SELECT id, sent_at, source_message_id, %s FROM messages
		WHERE %s = ? AND source_id = ? AND message_type = 'email'
		  AND source_message_id LIKE 'pst-%%' AND source_message_id NOT LIKE ?
		ORDER BY CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END, id`,
		pstCopyFrom, s.dialect.RFC822CanonicalIDExpr("rfc822_message_id")), canonical, sourceID, excludePrefix+"%")
	if err != nil {
		return nil, fmt.Errorf("find PST copies: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var copies []PstCopy
	for rows.Next() {
		var c PstCopy
		if err := rows.Scan(&c.ID, &c.SentAt, &c.SourceMessageID, &c.From); err != nil {
			return nil, fmt.Errorf("scan PST copy: %w", err)
		}
		copies = append(copies, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("find PST copies: %w", err)
	}
	return copies, nil
}
