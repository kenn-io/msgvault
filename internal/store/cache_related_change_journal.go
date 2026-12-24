package store

import (
	"context"
	"fmt"
)

// Dedup can restore rows above the published message ID boundary. Use the
// existing dataset-wide marker in addition to the per-message repair entries.
func (s *Store) journalDedupChange(ctx context.Context, tx *loggedTx, changed int64) error {
	if s.IsPostgreSQL() || changed == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO cache_related_change_journal (dataset, message_id)
		VALUES ('message_facts', 0)`); err != nil {
		return fmt.Errorf("journal dedup visibility change: %w", err)
	}
	return nil
}

// CachedMessageFactsInvalidated checks for dataset-wide invalidation since
// publication. Ordinary per-message edits can wait for the next refresh.
func (s *Store) CachedMessageFactsInvalidated(ctx context.Context, after int64) (bool, error) {
	var changed bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM cache_related_change_journal INDEXED BY idx_cache_related_change_message
		WHERE message_id = 0 AND seq > ? AND dataset = 'message_facts'
	)`, after).Scan(&changed)
	if err != nil {
		return false, fmt.Errorf("check cached message facts: %w", err)
	}
	return changed, nil
}
