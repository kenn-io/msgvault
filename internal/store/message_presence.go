package store

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/msgvault/internal/store/rawmessage"
)

// SourceMessagePresence is one archived message of a source with its RFC 822
// Message-ID (empty when the message has none) and deleted-from-source state.
// NoSubject is true when the stored subject is empty or the synthetic
// "(MIME parse error)" fallback added during MIME recovery.
type SourceMessagePresence struct {
	ID              int64
	SourceMessageID string
	RFC822MessageID string
	NoSubject       bool
	DeletedAtSource bool
}

// ListSourceMessagePresence returns a source's archived messages, for comparing
// them with a complete listing of what the source still holds. History kept
// only in the archive after a source merge is left out, because the source
// never held it.
func (s *Store) ListSourceMessagePresence(ctx context.Context, sourceID int64) ([]SourceMessagePresence, error) {
	rows, err := s.db.QueryContext(ctx, s.dialect.Rebind(`
		SELECT id, source_message_id, COALESCE(rfc822_message_id, ''), COALESCE(subject, '') IN ('', '(MIME parse error)'), deleted_from_source_at IS NOT NULL
		FROM messages
		WHERE source_id = ? AND deleted_at IS NULL
		  AND NOT EXISTS (
		    SELECT 1 FROM source_merge_archive_only_messages am
		    WHERE am.message_id = messages.id
		  )
	`), sourceID)
	if err != nil {
		return nil, fmt.Errorf("list source message presence: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []SourceMessagePresence
	for rows.Next() {
		var p SourceMessagePresence
		if err := rows.Scan(&p.ID, &p.SourceMessageID, &p.RFC822MessageID, &p.NoSubject, &p.DeletedAtSource); err != nil {
			return nil, fmt.Errorf("list source message presence: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list source message presence: %w", err)
	}
	return out, nil
}

// StreamDecodedMessageRawContext fetches and decompresses raw message payloads
// for the given message IDs in batches, invoking fn once per decodable row.
// Messages with missing or unreadable raw payloads are omitted.
func (s *Store) StreamDecodedMessageRawContext(ctx context.Context, messageIDs []int64, fn func(messageID int64, raw []byte)) error {
	return s.StreamMessageRawContext(ctx, messageIDs, func(messageID int64, compressed []byte, compression string) {
		raw, err := rawmessage.Decode(compressed, sql.NullString{String: compression, Valid: compression != ""})
		if err != nil {
			return
		}
		fn(messageID, raw)
	})
}
