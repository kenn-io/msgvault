package store

import (
	"context"
	"fmt"
	"time"
)

// SourceFailureRun is a source's failed sync attempts since its last
// successful one.
type SourceFailureRun struct {
	SourceType          string
	Identifier          string
	ConsecutiveFailures int
	FailingSince        time.Time
	LastSuccessAt       time.Time
	LastError           string
}

// pollingRun limits a sync_runs alias to attempts to sync the source itself.
// Webhook runs apply pushed changes between syncs and media runs backfill
// attachments; neither shows whether the source still syncs.
func pollingRun(alias string) string {
	return alias + ".sync_type <> '" + SyncTypeWebhook + "' AND " + alias + ".sync_type NOT LIKE '%_media'"
}

// failedAttempt limits failed runs to real failures. A run that the daemon
// marked failed because it restarted or lost the worker was interrupted, so
// it neither counts as a failure nor ends a failure run.
func failedAttempt(alias string) string {
	return alias + ".status = 'failed' AND " + pollingRun(alias) +
		" AND COALESCE(" + alias + ".error_message, '') NOT IN ('" + syncRunRestartedError + "', '" + syncWorkerExitedMessage + "')"
}

// ListSourceFailureRuns returns sources with at least minFailures failed
// sync attempts since their last successful one, with the newest error.
// Retired, merged, and history-only sources are left out because nothing
// syncs them.
func (s *Store) ListSourceFailureRuns(ctx context.Context, minFailures int) ([]SourceFailureRun, error) {
	lastOK := func(column string) string {
		return `(SELECT ok.` + column + ` FROM sync_runs ok
			WHERE ok.source_id = src.id AND ok.status = 'completed' AND ` + pollingRun("ok") + `
			ORDER BY ok.completed_at DESC, ok.id DESC LIMIT 1)`
	}
	rows, err := s.db.QueryContext(ctx, `
		WITH active AS (
			SELECT src.id, src.source_type, src.identifier,
			       `+lastOK("id")+` AS last_ok_id,
			       `+lastOK("completed_at")+` AS last_ok_at
			FROM sources src
			WHERE NOT EXISTS (
				SELECT 1 FROM source_settings ss
				WHERE ss.source_id = src.id
				  AND (ss.retired_at IS NOT NULL OR ss.merged_into_source_id IS NOT NULL OR ss.history_only))
		)
		SELECT a.source_type, a.identifier, COUNT(*), MIN(r.started_at), MAX(a.last_ok_at),
		       (SELECT f.error_message FROM sync_runs f
		         WHERE f.source_id = a.id AND `+failedAttempt("f")+`
		         ORDER BY f.id DESC LIMIT 1)
		FROM active a
		JOIN sync_runs r ON r.source_id = a.id
		WHERE `+failedAttempt("r")+` AND r.id > COALESCE(a.last_ok_id, 0)
		GROUP BY a.id, a.source_type, a.identifier
		HAVING COUNT(*) >= ?
		ORDER BY a.source_type, a.identifier
	`, minFailures)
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
