package store

import (
	"context"
	"fmt"
)

// SourceMessagePresence is one live message of a source with its RFC 822
// Message-ID (empty when the message has none) and deleted-from-source state.
type SourceMessagePresence struct {
	SourceMessageID string
	RFC822MessageID string
	DeletedAtSource bool
}

// ListSourceMessagePresence returns every live message of a source, for
// reconciling it against a complete listing of what the source still holds.
// History kept only in the archive after a source merge is left out, as
// ReconcileSourceMessageSnapshot never marks it.
func (s *Store) ListSourceMessagePresence(ctx context.Context, sourceID int64) ([]SourceMessagePresence, error) {
	rows, err := s.db.QueryContext(ctx, s.dialect.Rebind(`
		SELECT source_message_id, COALESCE(rfc822_message_id, ''), deleted_from_source_at IS NOT NULL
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
		if err := rows.Scan(&p.SourceMessageID, &p.RFC822MessageID, &p.DeletedAtSource); err != nil {
			return nil, fmt.Errorf("list source message presence: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list source message presence: %w", err)
	}
	return out, nil
}
