package store

import (
	"context"
	"fmt"
	"time"
)

// SourceFailureRun is a source's failed sync runs since its last completed one.
type SourceFailureRun struct {
	SourceType          string
	Identifier          string
	ConsecutiveFailures int
	FailingSince        time.Time
	LastSuccessAt       time.Time
	LastError           string
}

// ListSourceFailureRuns returns sources with at least minFailures failed
// polling runs since their last completed one, with the newest run's error.
// Webhook runs are left out because they record pushed changes between
// polling syncs, and retired, merged, and history-only sources are left out
// because nothing syncs them.
func (s *Store) ListSourceFailureRuns(ctx context.Context, minFailures int) ([]SourceFailureRun, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT src.source_type, src.identifier, COUNT(*), MIN(r.started_at),
		       (SELECT MAX(ok.completed_at) FROM sync_runs ok
		         WHERE ok.source_id = src.id AND ok.status = 'completed' AND ok.sync_type <> ?),
		       (SELECT f.error_message FROM sync_runs f
		         WHERE f.source_id = src.id AND f.status = 'failed' AND f.sync_type <> ?
		         ORDER BY f.id DESC LIMIT 1)
		FROM sources src
		JOIN sync_runs r ON r.source_id = src.id
		WHERE r.status = 'failed' AND r.sync_type <> ?
		  AND r.id > COALESCE((SELECT MAX(ok.id) FROM sync_runs ok
		                        WHERE ok.source_id = src.id AND ok.status = 'completed' AND ok.sync_type <> ?), 0)
		  AND NOT EXISTS (SELECT 1 FROM source_settings ss
		                   WHERE ss.source_id = src.id
		                     AND (ss.retired_at IS NOT NULL OR ss.merged_into_source_id IS NOT NULL OR ss.history_only))
		GROUP BY src.id, src.source_type, src.identifier
		HAVING COUNT(*) >= ?
		ORDER BY src.source_type, src.identifier
	`, SyncTypeWebhook, SyncTypeWebhook, SyncTypeWebhook, SyncTypeWebhook, minFailures)
	if err != nil {
		return nil, fmt.Errorf("list source failure runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []SourceFailureRun
	for rows.Next() {
		var run SourceFailureRun
		var since, lastSuccess nullableTimestamp
		var lastErr *string
		if err := rows.Scan(&run.SourceType, &run.Identifier, &run.ConsecutiveFailures, &since, &lastSuccess, &lastErr); err != nil {
			return nil, fmt.Errorf("scan source failure run: %w", err)
		}
		run.FailingSince = since.Time
		run.LastSuccessAt = lastSuccess.Time
		if lastErr != nil {
			run.LastError = *lastErr
		}
		out = append(out, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list source failure runs: %w", err)
	}
	return out, nil
}
