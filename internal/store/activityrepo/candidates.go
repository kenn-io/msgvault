package activityrepo

import (
	"context"
	"fmt"

	"go.kenn.io/msgvault/internal/store/activityrecord"
)

// LoadQueuedActivityCandidatesContext loads the next pending queue batch in
// stable message order. Ineligible rows stay in the result as retractions.
func (r *Repository) LoadQueuedActivityCandidatesContext(
	ctx context.Context,
	limit int,
) ([]activityrecord.Candidate, error) {
	if limit <= 0 {
		return []activityrecord.Candidate{}, nil
	}
	rows, err := r.db.QueryContext(ctx, (activityrecord.CandidateStateCTE + `
		SELECT ` + activityrecord.CandidateColumns(r.rules) + `,
		       1 AS queue_exists, q.revision, q.processed_revision
		FROM activity_projection_queue q
		JOIN messages m ON m.id = q.message_id
		LEFT JOIN sources src ON src.id = m.source_id
		LEFT JOIN conversations c ON c.id = m.conversation_id
		CROSS JOIN activity_current_state r
		WHERE q.revision > q.processed_revision
		ORDER BY m.id
		LIMIT ?
	`), limit)
	if err != nil {
		return nil, fmt.Errorf("load queued activity candidates: %w", err)
	}
	candidates, err := activityrecord.ScanCandidates(rows)
	if err != nil {
		return nil, err
	}
	return activityrecord.AttachCounterparts(ctx, r.db, r.rules, candidates)
}

// ScanForActivityProjectionContext provides a bounded, resumable backstop.
// Starting at zero discovers stale revision stamps even when their message IDs
// are below the ordinary forward watermark; afterID advances that independent
// pass without weakening the mismatch predicate.
func (r *Repository) ScanForActivityProjectionContext(
	ctx context.Context,
	afterID int64,
	limit int,
) ([]activityrecord.Candidate, error) {
	if limit <= 0 {
		return []activityrecord.Candidate{}, nil
	}
	rows, err := r.db.QueryContext(ctx, (activityrecord.CandidateStateCTE + `
		SELECT ` + activityrecord.CandidateColumns(r.rules) + `,
		       CASE WHEN q.message_id IS NULL THEN 0 ELSE 1 END AS queue_exists,
		       COALESCE(q.revision, 0), COALESCE(q.processed_revision, 0)
		FROM messages m
		LEFT JOIN sources src ON src.id = m.source_id
		LEFT JOIN conversations c ON c.id = m.conversation_id
		LEFT JOIN activity_events ae ON ae.message_id = m.id
		LEFT JOIN activity_projection_queue q ON q.message_id = m.id
		CROSS JOIN activity_current_state r
		WHERE m.id > ?
		  AND (
			(
				ae.message_id IS NULL
				AND (
					q.message_id IS NULL
					OR q.revision > q.processed_revision
				)
			)
			OR ae.projected_identity_revision <> r.identity_revision
			OR ae.projected_account_identity_revision <> r.account_identity_revision
		  )
		ORDER BY m.id
		LIMIT ?
	`), afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("scan for activity projection: %w", err)
	}
	candidates, err := activityrecord.ScanCandidates(rows)
	if err != nil {
		return nil, err
	}
	return activityrecord.AttachCounterparts(ctx, r.db, r.rules, candidates)
}

// ScanAllActivityCandidatesContext returns every archived message in stable ID
// order. Unlike the optimized scan it intentionally includes current and
// drained/eventless rows for repair and timezone convergence passes.
func (r *Repository) ScanAllActivityCandidatesContext(
	ctx context.Context,
	afterID int64,
	limit int,
) ([]activityrecord.Candidate, error) {
	if limit <= 0 {
		return []activityrecord.Candidate{}, nil
	}
	rows, err := r.db.QueryContext(ctx, (activityrecord.CandidateStateCTE + `
		SELECT ` + activityrecord.CandidateColumns(r.rules) + `,
		       CASE WHEN q.message_id IS NULL THEN 0 ELSE 1 END AS queue_exists,
		       COALESCE(q.revision, 0), COALESCE(q.processed_revision, 0)
		FROM messages m
		LEFT JOIN sources src ON src.id = m.source_id
		LEFT JOIN conversations c ON c.id = m.conversation_id
		LEFT JOIN activity_projection_queue q ON q.message_id = m.id
		CROSS JOIN activity_current_state r
		WHERE m.id > ?
		ORDER BY m.id
		LIMIT ?
	`), afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("scan all activity candidates: %w", err)
	}
	candidates, err := activityrecord.ScanCandidates(rows)
	if err != nil {
		return nil, err
	}
	return activityrecord.AttachCounterparts(ctx, r.db, r.rules, candidates)
}

// LoadActivityCandidatesByIDContext loads exact current tokens for the
// selected existing messages. IDs are deduplicated and returned in stable
// order; absent message IDs are omitted.
func (r *Repository) LoadActivityCandidatesByIDContext(
	ctx context.Context,
	messageIDs []int64,
) ([]activityrecord.Candidate, error) {
	return activityrecord.LoadCandidates(ctx, r.db, r.rules, messageIDs)
}
