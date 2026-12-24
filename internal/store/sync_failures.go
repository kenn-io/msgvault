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
	SourceID            int64
	SourceType          string
	Identifier          string
	ConsecutiveFailures int
	FailingSince        time.Time
	LastSuccessAt       time.Time
	LastError           string
}

// ReanchorBlockedSource is an active source paused until an operator
// re-anchors it or marks it history-only.
type ReanchorBlockedSource struct {
	SourceID            int64
	SourceType          string
	Identifier          string
	MarkerReason        string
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
// Retired, merged, history-only, and re-anchor-blocked sources are left out
// because nothing schedules them.
func (s *Store) ListSourceFailureRuns(ctx context.Context, minFailures int) ([]SourceFailureRun, error) {
	rows, err := s.db.QueryContext(ctx, sourceFailureRunsQuery(), minFailures)
	if err != nil {
		return nil, fmt.Errorf("list source failure runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []SourceFailureRun
	for rows.Next() {
		var run SourceFailureRun
		var since, lastSuccess nullableTimestamp
		var lastErr *string
		if err := rows.Scan(&run.SourceID, &run.SourceType, &run.Identifier, &run.ConsecutiveFailures, &since, &lastSuccess, &lastErr); err != nil {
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

// sourceFailureRunsQuery reads each active source's failed sync attempts
// since its last success. The last success is the newest completed polling
// run by run ID, the order idx_sync_runs_completed_order serves without a
// sort. The active CTE is materialized so that lookup runs once per source,
// and failures seeks only that source's failed runs after last_ok_id via
// idx_sync_runs_failed_order instead of scanning completed history.
func sourceFailureRunsQuery() string {
	return `
		WITH active AS MATERIALIZED (
			SELECT src.id, src.source_type, src.identifier,
			       (SELECT ok.id FROM sync_runs ok
			         WHERE ok.source_id = src.id AND ok.status = 'completed' AND ` + pollingRun("ok") + `
			         ORDER BY ok.id DESC LIMIT 1) AS last_ok_id
			FROM sources src
			WHERE NOT EXISTS (
				SELECT 1 FROM source_settings ss
				WHERE ss.source_id = src.id
				  AND (ss.retired_at IS NOT NULL OR ss.merged_into_source_id IS NOT NULL OR ss.history_only))
			  AND NOT EXISTS (
				SELECT 1 FROM archive_metadata am
				WHERE am.key = '` + beeperReanchorMarkerPrefix + `' || CAST(src.id AS TEXT))
		), failures AS (
			SELECT a.id AS source_id, COUNT(*) AS failed_runs,
			       MIN(r.started_at) AS failing_since, MAX(r.id) AS last_failed_id
			FROM active a
			JOIN sync_runs r ON r.source_id = a.id
			WHERE ` + failedAttempt("r") + ` AND r.id > COALESCE(a.last_ok_id, 0)
			GROUP BY a.id
			HAVING COUNT(*) >= ?
		)
		SELECT a.id, a.source_type, a.identifier, f.failed_runs, f.failing_since, last_ok.completed_at, lf.error_message
		FROM failures f
		JOIN active a ON a.id = f.source_id
		JOIN sync_runs lf ON lf.id = f.last_failed_id
		LEFT JOIN sync_runs last_ok ON last_ok.id = a.last_ok_id
		ORDER BY a.source_type, a.identifier
	`
}

// ListReanchorBlockedSources returns active (non-retired, non-merged,
// non-history-only) sources that carry a Beeper re-anchor marker, along with
// the marker reason and any failed polling runs since their last success.
func (s *Store) ListReanchorBlockedSources(ctx context.Context) ([]ReanchorBlockedSource, error) {
	rows, err := s.db.QueryContext(ctx, reanchorBlockedSourcesQuery())
	if err != nil {
		return nil, fmt.Errorf("list reanchor-blocked sources: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ReanchorBlockedSource
	for rows.Next() {
		var src ReanchorBlockedSource
		var since, lastSuccess nullableTimestamp
		var lastErr *string
		if err := rows.Scan(
			&src.SourceID, &src.SourceType, &src.Identifier, &src.MarkerReason,
			&src.ConsecutiveFailures, &since, &lastSuccess, &lastErr,
		); err != nil {
			return nil, fmt.Errorf("scan reanchor-blocked source: %w", err)
		}
		src.FailingSince = since.Time
		src.LastSuccessAt = lastSuccess.Time
		if lastErr != nil {
			src.LastError = *lastErr
		}
		out = append(out, src)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list reanchor-blocked sources: %w", err)
	}
	return out, nil
}

func reanchorBlockedSourcesQuery() string {
	return `
		WITH blocked AS MATERIALIZED (
			SELECT src.id, src.source_type, src.identifier, am.value AS marker_reason,
			       (SELECT ok.id FROM sync_runs ok
			         WHERE ok.source_id = src.id AND ok.status = 'completed' AND ` + pollingRun("ok") + `
			         ORDER BY ok.id DESC LIMIT 1) AS last_ok_id
			FROM sources src
			JOIN archive_metadata am ON am.key = '` + beeperReanchorMarkerPrefix + `' || CAST(src.id AS TEXT)
			WHERE NOT EXISTS (
				SELECT 1 FROM source_settings ss
				WHERE ss.source_id = src.id
				  AND (ss.retired_at IS NOT NULL OR ss.merged_into_source_id IS NOT NULL OR ss.history_only))
		), failures AS (
			SELECT b.id AS source_id, COUNT(*) AS failed_runs,
			       MIN(r.started_at) AS failing_since, MAX(r.id) AS last_failed_id
			FROM blocked b
			JOIN sync_runs r ON r.source_id = b.id
			WHERE ` + failedAttempt("r") + ` AND r.id > COALESCE(b.last_ok_id, 0)
			GROUP BY b.id
		)
		SELECT b.id, b.source_type, b.identifier, b.marker_reason,
		       COALESCE(f.failed_runs, 0), f.failing_since, last_ok.completed_at, lf.error_message
		FROM blocked b
		LEFT JOIN failures f ON f.source_id = b.id
		LEFT JOIN sync_runs lf ON lf.id = f.last_failed_id
		LEFT JOIN sync_runs last_ok ON last_ok.id = b.last_ok_id
		ORDER BY b.source_type, b.identifier
	`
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

// RefreshLabelsMarker identifies label-only runs in full sync fingerprints.
const RefreshLabelsMarker = ":refresh-labels:"

// SourceSync distinguishes live polls from file imports.
type SourceSync struct {
	LastSuccessAt time.Time
	HasRun        bool
	HasImport     bool
}

// LastSourceSyncsContext follows the same run order as source failure alerts.
// WhatsApp file imports share a source type with live accounts. Label refreshes
// update existing Gmail messages without fetching missing mail.
// An Apple import can refresh a live account but cannot establish one.
func (s *Store) LastSourceSyncsContext(ctx context.Context) (map[int64]SourceSync, error) {
	poll := pollingRun("r") + ` AND r.sync_type NOT LIKE 'import-%'
		AND (src.source_type <> 'whatsapp' OR r.sync_type NOT IN ('', 'whatsapp_import', 'full'))`
	rows, err := s.db.QueryContext(ctx, `
		SELECT src.id,
		       EXISTS (SELECT 1 FROM sync_runs r WHERE r.source_id = src.id AND `+poll+`
		               AND r.sync_type <> 'whatsapp_apple_import'),
		       EXISTS (SELECT 1 FROM sync_runs r WHERE r.source_id = src.id AND r.sync_type LIKE 'import-%'),
		       (SELECT r.completed_at FROM sync_runs r
		         WHERE r.source_id = src.id AND r.status = 'completed' AND `+poll+`
		           AND COALESCE(r.request_fingerprint, '') <> '`+ReanchorBaselineMarker+`'
		           AND COALESCE(r.request_fingerprint, '') NOT LIKE '%`+RefreshLabelsMarker+`%'
		         ORDER BY r.id DESC LIMIT 1)
		FROM sources src`)
	if err != nil {
		return nil, fmt.Errorf("list last source syncs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[int64]SourceSync)
	for rows.Next() {
		var id int64
		var last nullableTimestamp
		var sync SourceSync
		if err := rows.Scan(&id, &sync.HasRun, &sync.HasImport, &last); err != nil {
			return nil, fmt.Errorf("scan last source sync: %w", err)
		}
		sync.LastSuccessAt = last.Time
		out[id] = sync
	}
	return out, rows.Err()
}
