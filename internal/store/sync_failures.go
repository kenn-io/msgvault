package store

import (
	"context"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/jobctx"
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
// Webhook runs and Muesli and Hex pushes apply changes sent to msgvault, and media
// runs backfill attachments; none shows whether the source still syncs.
func pollingRun(alias string) string {
	return alias + ".sync_type NOT IN ('" + SyncTypeWebhook + "', 'muesli_push', 'hex_push') AND " +
		alias + ".sync_type NOT LIKE '%_media'"
}

// failedAttempt limits failed runs to real failures. A run cut short by a
// daemon restart, or stopped or yielded with no item errors, was interrupted,
// so it neither counts as a failure nor ends a failure run. A stopped run
// that also hit item errors still counts.
func failedAttempt(alias string) string {
	msg := "COALESCE(" + alias + ".error_message, '')"
	return alias + ".status = 'failed' AND " + pollingRun(alias) +
		" AND " + msg + " NOT IN ('" + syncRunRestartedError + "', '" + syncWorkerExitedMessage + "')" +
		" AND NOT (COALESCE(" + alias + ".errors_count, 0) = 0 AND (" +
		msg + " LIKE '%context canceled%' OR " +
		msg + " LIKE '%" + jobctx.ErrYieldedToWaiter.Error() + "%'))"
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

// LatestSyncRunID returns the newest sync run ID in the archive, or 0 when
// there is none. A run with a higher ID was started after the call.
func (s *Store) LatestSyncRunID(ctx context.Context) (int64, error) {
	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM sync_runs`).Scan(&id); err != nil {
		return 0, fmt.Errorf("latest sync run id: %w", err)
	}
	return id, nil
}
