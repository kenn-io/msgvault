package store

import (
	"context"
	"fmt"
)

// CoveredCacheChangesSQL selects changes after the published journal sequence
// within the cached message ID boundary. Use the message index so an unpublished
// batch of new messages does not make each freshness check scan the entire batch.
const CoveredCacheChangesSQL = `SELECT dataset, message_id
	FROM cache_related_change_journal INDEXED BY idx_cache_related_change_message
	WHERE seq > ? AND message_id <= ?`

// CachedMessageFactsChanged checks the SQLite cache journal for edits to
// already exported message facts, including both setting and clearing deleted_at.
func (s *Store) CachedMessageFactsChanged(ctx context.Context, after, lastMessageID int64) (bool, error) {
	var changed bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM (`+CoveredCacheChangesSQL+`) WHERE dataset = 'message_facts'
	)`, after, lastMessageID).Scan(&changed)
	if err != nil {
		return false, fmt.Errorf("check cached message facts: %w", err)
	}
	return changed, nil
}
