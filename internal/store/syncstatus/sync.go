package syncstatus

import (
	"context"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/sqliteutil"
)

// PollingRun limits a sync_runs alias to attempts to sync the source itself.
// Webhook runs and Muesli and Hex pushes apply changes sent to msgvault, and media
// runs backfill attachments; none shows whether the source still syncs.
func PollingRun(alias string) string {
	return alias + ".sync_type NOT IN ('" + SyncTypeWebhook + "', 'muesli_push', 'hex_push') AND " +
		alias + ".sync_type NOT LIKE '%_media'"
}

// RefreshLabelsMarker identifies label-only runs in full sync fingerprints.
const RefreshLabelsMarker = ":refresh-labels:"

// SourceSync distinguishes live polls from file imports.
type SourceSync struct {
	LastSuccessAt time.Time
	HasRun        bool
	HasImport     bool
}

// ReanchorBaselineMarker identifies cursor repairs that fetched no messages.
const ReanchorBaselineMarker = "beeper-reanchor:v1"

// SyncTypeWebhook identifies pushed changes between polls.
const SyncTypeWebhook = "webhook"

// Rows is the subset of logged store rows used by the sync query.
type Rows interface {
	Next() bool
	Scan(dest ...any) error
	Close() error
	Err() error
}

// LastSourceSyncsContext follows the same run order as source failure alerts.
// WhatsApp file imports share a source type with live accounts. Label refreshes
// update existing Gmail messages without fetching missing mail.
// An Apple import can refresh a live account but cannot establish one.
func LastSourceSyncsContext[R Rows](ctx context.Context, query func(context.Context, string, ...any) (R, error)) (map[int64]SourceSync, error) {
	poll := PollingRun("r") + ` AND r.sync_type NOT LIKE 'import-%'
		AND (src.source_type <> 'whatsapp' OR r.sync_type NOT IN ('', 'whatsapp_import', 'full'))`
	rows, err := query(ctx, `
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
		var last sqliteutil.NullableTimestamp
		var sync SourceSync
		if err := rows.Scan(&id, &sync.HasRun, &sync.HasImport, &last); err != nil {
			return nil, fmt.Errorf("scan last source sync: %w", err)
		}
		sync.LastSuccessAt = last.Time
		out[id] = sync
	}
	return out, rows.Err()
}
