package analytics

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquetviews"
)

// ListPersonInboxes returns one row per chat-capable source used by a
// canonical participant cluster. relationship_activity is physically one
// row per message, canonical identity, and participant domain, so the
// contact_chat CTE first reduces it to one row per message-level logical
// activity before computing directional message totals.
func (e *Engine) ListPersonInboxes(ctx context.Context, request query.PersonInboxRequest) (*query.PersonInboxResponse, error) {
	if e.AnalyticsDir() == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	if request.CanonicalID < 1 {
		return nil, fmt.Errorf("%w: canonical participant ID must be positive", query.ErrInvalidExploreRequest)
	}
	release, err := e.AcquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	state, err := cachepub.ReadCacheSyncState(e.AnalyticsDir())
	if err != nil {
		return nil, fmt.Errorf("read committed cache state: %w", err)
	}

	queryText := fmt.Sprintf(`
WITH contact_chat AS (
	SELECT DISTINCT message_id AS entry_key, source_id, source_type,
	                conversation_id, occurred_at, is_from_me
	FROM relationship_activity_expanded
	WHERE canonical_id = ? AND is_chat AND NOT unsent
)
SELECT c.source_id, c.source_type, s.account_email,
	   COUNT(DISTINCT c.conversation_id),
	   COUNT(*) FILTER (WHERE NOT c.is_from_me),
	   COUNT(*) FILTER (WHERE c.is_from_me),
	   MAX(c.occurred_at) FILTER (WHERE NOT c.is_from_me),
	   MAX(c.occurred_at) FILTER (WHERE c.is_from_me),
	   MAX(c.occurred_at)
FROM contact_chat c
JOIN read_parquet('%s', hive_partitioning=false) s ON s.id = c.source_id
GROUP BY c.source_id, c.source_type, s.account_email
ORDER BY MAX(c.occurred_at) DESC, c.source_id`,
		parquetviews.QuotePath(e.ParquetPath(parquetviews.DatasetSources)))
	rows, err := e.DB().QueryContext(ctx, queryText, request.CanonicalID)
	if err != nil {
		return nil, fmt.Errorf("query person inboxes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	response := &query.PersonInboxResponse{
		Rows:             make([]query.PersonInboxRow, 0),
		CacheRevision:    state.Revision(),
		IdentityRevision: state.IdentityRevision,
	}
	for rows.Next() {
		var row query.PersonInboxRow
		var latestReceivedAt, latestSentAt sql.NullTime
		if err := rows.Scan(
			&row.SourceID, &row.SourceType, &row.SourceIdentifier,
			&row.ConversationCount, &row.ReceivedCount, &row.SentCount,
			&latestReceivedAt, &latestSentAt, &row.LatestAt,
		); err != nil {
			return nil, fmt.Errorf("scan person inbox row: %w", err)
		}
		if latestReceivedAt.Valid {
			row.LatestReceivedAt = &latestReceivedAt.Time
		}
		if latestSentAt.Valid {
			row.LatestSentAt = &latestSentAt.Time
		}
		response.Rows = append(response.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person inboxes: %w", err)
	}
	return response, nil
}
