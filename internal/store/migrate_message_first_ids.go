package store

import (
	"context"
	"fmt"
)

const migrationMessageFirstIDs = "message_first_ids_v1"

// migrateMessageFirstIDs keeps the real ID of each row a Beeper re-anchor
// retired before message_first_ids existed. The retirement saved that ID in
// the row's metadata, so the row keeps the identity it was archived with.
func (s *Store) migrateMessageFirstIDs(ctx context.Context) error {
	query := `INSERT OR IGNORE INTO message_first_ids (message_id, source_id, source_message_id)
		SELECT id, source_id, first_id FROM (
			SELECT id, source_id, CASE WHEN json_valid(metadata) AND json_type(metadata) = 'object'
				THEN json_extract(metadata, '$.beeper_original_source_message_id') END AS first_id
			FROM messages WHERE source_message_id LIKE 'msgvault-invalidated:%'
		) WHERE COALESCE(first_id, '') <> ''`
	if s.IsPostgreSQL() {
		query = `INSERT INTO message_first_ids (message_id, source_id, source_message_id)
			SELECT id, source_id, metadata->>'beeper_original_source_message_id' FROM messages
			WHERE source_message_id LIKE 'msgvault-invalidated:%' AND jsonb_typeof(metadata) = 'object'
			  AND COALESCE(metadata->>'beeper_original_source_message_id', '') <> ''
			ON CONFLICT (message_id) DO NOTHING`
	}
	return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("keep retired Beeper message IDs: %w", err)
		}
		return nil
	})
}
