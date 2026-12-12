package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// LatestMailSourceMessageID is the archive boundary when Parcel enrollment is
// first enabled for a mail source. Existing messages must never be submitted.
func (s *Store) LatestMailSourceMessageID(ctx context.Context, sourceID int64) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages WHERE source_id = ?`, sourceID).Scan(&id)
	return id, err
}

const parcelEnrollmentMail = `m.source_id = ? AND COALESCE(m.message_type, '') IN ('', 'email')
	AND NOT COALESCE(m.is_from_me, FALSE) AND NOT m.draft_authored
	AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages am WHERE am.message_id = m.id)
	AND EXISTS (SELECT 1 FROM sources s WHERE s.id = m.source_id AND s.source_type IN ('gmail', 'imap', 'msmail'))
	AND NOT EXISTS (SELECT 1 FROM source_settings ss WHERE ss.source_id = m.source_id
	    AND (ss.merged_into_source_id IS NOT NULL OR ss.history_only))`

// ListParcelEnrollmentMailIDs pages through live inbound mail after the
// enrollment boundary, within the single configured source.
func (s *Store) ListParcelEnrollmentMailIDs(ctx context.Context, sourceID, afterID int64, limit int) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT m.id FROM messages m WHERE `+parcelEnrollmentMail+`
		AND `+LiveMessagesWhere("m", true)+` AND m.id > ? ORDER BY m.id LIMIT ?`, sourceID, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("list fresh Parcel enrollment mail: %w", err)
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

// ParcelEnrollmentMailSentAt verifies the mail still belongs to the selected
// active source and returns its own date rather than its archive arrival time.
func (s *Store) ParcelEnrollmentMailSentAt(ctx context.Context, sourceID, messageID int64) (sql.NullTime, error) {
	var sentAt sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT m.sent_at FROM messages m WHERE `+parcelEnrollmentMail+`
		AND `+LiveMessagesWhere("m", true)+` AND m.id = ?`, sourceID, messageID).Scan(&sentAt)
	if errors.Is(err, sql.ErrNoRows) {
		return sql.NullTime{}, nil
	}
	return sentAt, err
}

// ParcelMailRFC822ID reads the stable reference to a live inbound message
// still belonging to the selected native mail source.
func (s *Store) ParcelMailRFC822ID(ctx context.Context, sourceID, messageID int64) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(m.rfc822_message_id, '') FROM messages m WHERE `+parcelEnrollmentMail+`
		AND `+LiveMessagesWhere("m", true)+` AND m.id = ?`, sourceID, messageID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}
