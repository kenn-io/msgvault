package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
)

// RecoverPersonSweepRunsContext reclaims daemon-owned sweep leases through
// the same fence and abandoned-attempt finalizer used by ordinary lease
// takeover. It leaves dirty work available for a fresh claim.
func (s *Store) RecoverPersonSweepRunsContext(ctx context.Context) (int64, error) {
	var recovered int64
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		var runningBefore int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM person_sweep_runs
			WHERE status = 'running'`).Scan(&runningBefore); err != nil {
			return fmt.Errorf("count running person sweep runs before recovery: %w", err)
		}
		rows, err := tx.QueryContext(ctx, `SELECT person_id, lease_fence
			FROM person_sweep_work WHERE COALESCE(lease_owner, '') <> '' ORDER BY person_id`)
		if err != nil {
			return fmt.Errorf("list person sweep leases for recovery: %w", err)
		}
		type staleLease struct{ personID, fence int64 }
		leases := make([]staleLease, 0)
		for rows.Next() {
			var lease staleLease
			if err := rows.Scan(&lease.personID, &lease.fence); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan person sweep lease for recovery: %w", err)
			}
			leases = append(leases, lease)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate person sweep leases for recovery: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close person sweep leases for recovery: %w", err)
		}
		for _, lease := range leases {
			currentFence := lease.fence + 1
			result, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE person_sweep_work SET
				lease_fence = ?, updated_at = %s
				WHERE person_id = ? AND lease_fence = ? AND COALESCE(lease_owner, '') <> ''`,
				s.dialect.Now()), currentFence, lease.personID, lease.fence)
			if err != nil {
				return fmt.Errorf("fence person sweep lease for recovery: %w", err)
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return fmt.Errorf("count fenced person sweep lease: %w", err)
			}
			if changed == 0 {
				continue
			}
			if err := s.finalizeReclaimedPersonSweepAttempts(ctx, tx, lease.personID, currentFence); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE person_sweep_work SET
				lease_owner = '', lease_until = NULL, updated_at = %s WHERE person_id = ?`,
				s.dialect.Now()), lease.personID); err != nil {
				return fmt.Errorf("release recovered person sweep lease: %w", err)
			}
		}
		_, err = tx.ExecContext(ctx, fmt.Sprintf(`UPDATE person_sweep_runs SET
			status = CASE WHEN success_count > 0 THEN 'partial' ELSE 'failed' END,
			completed_at = %s
			WHERE status = 'running' AND NOT EXISTS (
				SELECT 1 FROM person_sweep_attempts a
				WHERE a.run_id = person_sweep_runs.id AND a.status = 'running')`, s.dialect.Now()))
		if err != nil {
			return fmt.Errorf("finish orphaned person sweep runs: %w", err)
		}
		var runningAfter int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM person_sweep_runs
			WHERE status = 'running'`).Scan(&runningAfter); err != nil {
			return fmt.Errorf("count running person sweep runs after recovery: %w", err)
		}
		recovered = runningBefore - runningAfter
		return nil
	})
	return recovered, err
}

func (s *Store) ListPersonSweepRuns(
	ctx context.Context, filter peoplesweep.RunFilter,
) ([]peoplesweep.RunSummary, error) {
	if filter.Limit < 1 || filter.Limit > 200 || filter.PersonID < 0 ||
		(filter.ProviderFingerprint != "" && !validLowerSHA256(filter.ProviderFingerprint)) {
		return nil, errors.New("list person sweep runs: limit must be 1-200 and person ID nonnegative")
	}
	query := `SELECT r.id, r.kind, r.mode, r.status, r.program_fingerprint,
	                 r.catalog_fingerprint, r.provider_fingerprint, r.attempt_count,
	                 r.success_count, r.failure_count, r.projected_write_count,
	                 r.actual_requests, r.actual_input_tokens, r.actual_output_tokens,
	                 r.actual_cost_micro_usd, r.started_at, r.completed_at
	          FROM person_sweep_runs r`
	conditions := make([]string, 0, 2)
	args := make([]any, 0, 3)
	if filter.PersonID > 0 {
		conditions = append(conditions, `EXISTS (SELECT 1 FROM person_sweep_attempts a
		                          WHERE a.run_id = r.id AND a.person_id = ?)`)
		args = append(args, filter.PersonID)
	}
	if filter.ProviderFingerprint != "" {
		conditions = append(conditions, "r.provider_fingerprint = ?")
		args = append(args, filter.ProviderFingerprint)
	}
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += ` ORDER BY r.started_at DESC, r.id DESC LIMIT ?`
	args = append(args, filter.Limit)
	rows, err := s.db.QueryContext(ctx, s.Rebind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("list person sweep runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	runs := make([]peoplesweep.RunSummary, 0)
	for rows.Next() {
		var run peoplesweep.RunSummary
		var started requiredTimestamp
		var completed nullableTimestamp
		if err := rows.Scan(&run.ID, &run.Kind, &run.Mode, &run.Status,
			&run.ProgramFingerprint, &run.CatalogFingerprint, &run.ProviderFingerprint,
			&run.Attempts, &run.Successes, &run.Failures, &run.ProjectedWrites,
			&run.Usage.Requests, &run.Usage.InputTokens, &run.Usage.OutputTokens,
			&run.Usage.EstimatedCostMicroUSD, &started, &completed); err != nil {
			return nil, fmt.Errorf("scan person sweep run: %w", err)
		}
		run.StartedAt = started.Time.UTC()
		if completed.Valid {
			value := completed.Time.UTC()
			run.CompletedAt = &value
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person sweep runs: %w", err)
	}
	return runs, nil
}

func (s *Store) ListPersonSweepAttempts(
	ctx context.Context, filter peoplesweep.AttemptFilter,
) ([]peoplesweep.AttemptSummary, error) {
	if filter.Limit < 1 || filter.Limit > 200 || filter.PersonID < 0 ||
		(filter.ProviderFingerprint != "" && !validLowerSHA256(filter.ProviderFingerprint)) {
		return nil, errors.New("list person sweep attempts: limit must be 1-200 and person ID nonnegative")
	}
	query := `SELECT id, run_id, person_id, status, failure_class, brief_failure_class,
	                 cursor_envelope_json, envelope_hash, program_fingerprint,
	                 catalog_fingerprint, provider_fingerprint, generation_id,
	                 generation_key, seed_count, context_count, claim_count,
	                 decision_count, projected_write_count, provider_request_id,
	                 request_count, input_tokens,
	                 output_tokens, estimated_cost_micro_usd, latency_milliseconds,
	                 started_at, completed_at
	          FROM person_sweep_attempts`
	conditions := make([]string, 0, 4)
	args := make([]any, 0, 5)
	if filter.ID != "" {
		conditions = append(conditions, "id = ?")
		args = append(args, filter.ID)
	}
	if strings.TrimSpace(filter.RunID) != "" {
		conditions = append(conditions, "run_id = ?")
		args = append(args, filter.RunID)
	}
	if filter.PersonID > 0 {
		conditions = append(conditions, "person_id = ?")
		args = append(args, filter.PersonID)
	}
	if filter.ProviderFingerprint != "" {
		conditions = append(conditions, "provider_fingerprint = ?")
		args = append(args, filter.ProviderFingerprint)
	}
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += ` ORDER BY started_at DESC, id DESC LIMIT ?`
	args = append(args, filter.Limit)
	rows, err := ReadDBContext(ctx, s.db.DB).QueryContext(ctx, s.Rebind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("list person sweep attempts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	attempts := make([]peoplesweep.AttemptSummary, 0)
	for rows.Next() {
		var attempt peoplesweep.AttemptSummary
		var envelope string
		var generationID sql.NullInt64
		var latencyMS int64
		var started requiredTimestamp
		var completed nullableTimestamp
		if err := rows.Scan(&attempt.ID, &attempt.RunID, &attempt.PersonID,
			&attempt.Status, &attempt.FailureClass, &attempt.BriefFailureClass,
			&envelope, &attempt.EnvelopeHash,
			&attempt.ProgramFingerprint, &attempt.CatalogFingerprint,
			&attempt.ProviderFingerprint, &generationID, &attempt.GenerationKey,
			&attempt.SeedCount, &attempt.ContextCount, &attempt.ClaimCount,
			&attempt.DecisionCount, &attempt.ProjectedWrites, &attempt.ProviderRequestID,
			&attempt.Usage.Requests,
			&attempt.Usage.InputTokens, &attempt.Usage.OutputTokens,
			&attempt.Usage.EstimatedCostMicroUSD, &latencyMS, &started, &completed); err != nil {
			return nil, fmt.Errorf("scan person sweep attempt: %w", err)
		}
		if err := json.Unmarshal([]byte(envelope), &attempt.CursorEnvelope); err != nil {
			return nil, fmt.Errorf("decode person sweep cursor envelope: %w", err)
		}
		attempt.StartedAt = started.Time.UTC()
		if completed.Valid {
			value := completed.Time.UTC()
			attempt.CompletedAt = &value
		}
		if generationID.Valid {
			value := generationID.Int64
			attempt.GenerationID = &value
		}
		if latencyMS < 0 || latencyMS > math.MaxInt64/int64(time.Millisecond) {
			return nil, errors.New("list person sweep attempts: invalid latency")
		}
		attempt.Latency = time.Duration(latencyMS) * time.Millisecond
		attempts = append(attempts, attempt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person sweep attempts: %w", err)
	}
	return attempts, nil
}

// PersonSweepOperationalStatus returns aggregate, redacted work state for the
// CLI. Raw evidence and provider payloads are not selected by these queries.
func (s *Store) PersonSweepOperationalStatus(
	ctx context.Context,
) (peoplesweep.OperationalStatus, error) {
	var status peoplesweep.OperationalStatus
	now := s.dialect.Now()
	query := fmt.Sprintf(`
		SELECT COUNT(*),
		       COALESCE(SUM(CASE WHEN lease_until > %s THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN available_at > %s
		                            AND (lease_until IS NULL OR lease_until <= %s)
		                         THEN 1 ELSE 0 END), 0),
		       MIN(created_at)
		FROM person_sweep_work`, now, now, now)
	var oldest nullableTimestamp
	if err := s.db.QueryRowContext(ctx, query).Scan(
		&status.DirtyCount, &status.LeasedCount, &status.RetryCount, &oldest,
	); err != nil {
		return peoplesweep.OperationalStatus{}, fmt.Errorf("read person sweep work status: %w", err)
	}
	if oldest.Valid {
		value := oldest.Time.UTC()
		status.OldestDirtyAt = &value
	}
	if err := s.db.QueryRowContext(ctx, `
		SELECT sequence FROM person_sweep_change_clock WHERE singleton = TRUE`,
	).Scan(&status.JournalHighWater); err != nil {
		return peoplesweep.OperationalStatus{}, fmt.Errorf("read person sweep journal high water: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(optimistic_sequence), 0) FROM person_sweep_cursors`,
	).Scan(&status.CursorHighWater); err != nil {
		return peoplesweep.OperationalStatus{}, fmt.Errorf("read person sweep cursor high water: %w", err)
	}
	var attemptFailure, workFailure string
	var attemptFailedAt, workFailedAt requiredTimestamp
	attemptErr := s.db.QueryRowContext(ctx, `
		SELECT failure_class, COALESCE(completed_at, started_at)
		FROM person_sweep_attempts
		WHERE failure_class <> ''
		ORDER BY COALESCE(completed_at, started_at) DESC, id DESC LIMIT 1`,
	).Scan(&attemptFailure, &attemptFailedAt)
	if attemptErr != nil && !errors.Is(attemptErr, sql.ErrNoRows) {
		return peoplesweep.OperationalStatus{}, fmt.Errorf(
			"read person sweep last attempt failure: %w", attemptErr)
	}
	workErr := s.db.QueryRowContext(ctx, `
		SELECT last_failure_class, updated_at FROM person_sweep_work
		WHERE last_failure_class <> ''
		ORDER BY updated_at DESC, person_id DESC LIMIT 1`,
	).Scan(&workFailure, &workFailedAt)
	if workErr != nil && !errors.Is(workErr, sql.ErrNoRows) {
		return peoplesweep.OperationalStatus{}, fmt.Errorf(
			"read person sweep last work failure: %w", workErr)
	}
	switch {
	case errors.Is(attemptErr, sql.ErrNoRows):
		status.LastFailure = peoplesweep.FailureClass(workFailure)
	case errors.Is(workErr, sql.ErrNoRows):
		status.LastFailure = peoplesweep.FailureClass(attemptFailure)
	case workFailedAt.Time.Before(attemptFailedAt.Time):
		status.LastFailure = peoplesweep.FailureClass(attemptFailure)
	default:
		status.LastFailure = peoplesweep.FailureClass(workFailure)
	}
	return status, nil
}

// GetPersonSweepAttemptChangesContext reads only the generation explicitly
// bound to this attempt. Status-only work can commit without binding one.
func (s *Store) GetPersonSweepAttemptChangesContext(ctx context.Context, attemptID string) (*peoplesweep.AttemptChanges, error) {
	if strings.TrimSpace(attemptID) == "" {
		return nil, errors.New("person sweep attempt ID is required")
	}
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	attempts, err := s.ListPersonSweepAttempts(ctx, peoplesweep.AttemptFilter{ID: attemptID, Limit: 1})
	if err != nil {
		return nil, err
	}
	if len(attempts) == 0 {
		return nil, fmt.Errorf("person sweep attempt not found: %w", sql.ErrNoRows)
	}
	a := attempts[0]
	out := &peoplesweep.AttemptChanges{
		ID: a.ID, RunID: a.RunID, PersonID: a.PersonID, Status: a.Status,
		StartedAt: a.StartedAt, CompletedAt: a.CompletedAt,
		FailureClass: a.FailureClass, BriefFailureClass: a.BriefFailureClass,
	}
	out.WriteAttribution.ProjectedWriteCount = a.ProjectedWrites
	out.WriteAttribution.PerRow = "unavailable"
	out.WriteAttribution.Reason = "no_write_link"
	out.WriteAttribution.StatusOnly = "unavailable"
	out.WriteAttribution.BriefRetirements = "unavailable"
	out.WriteAttribution.UnlinkedReason = "no_attempt_link"
	if a.GenerationID == nil {
		out.Generation.State = "unavailable"
		out.Generation.Reason = "no_generation_bound"
		return out, nil
	}

	snapshot, _ := ctx.Value(readSnapshotKey{}).(*readSnapshot)
	if snapshot == nil || snapshot.tx == nil {
		return nil, errors.New("person sweep read transaction unavailable")
	}
	tx := snapshot.tx
	generation, err := s.loadPersonFactGenerationByIDTx(ctx, tx, *a.GenerationID)
	if err != nil {
		return nil, err
	}
	if generation.PersonID != a.PersonID {
		out.Generation.State = "unavailable"
		out.Generation.Reason = "generation_person_mismatch"
		return out, nil
	}
	out.Generation.ID = a.GenerationID
	out.Generation.State = "bound"
	resolutions, err := s.listPersonFactGenerationResolutionsTx(ctx, tx, generation.ID)
	if err != nil {
		return nil, err
	}
	for _, resolution := range resolutions {
		target := peoplesweep.AttemptTarget{TargetRef: resolution.Target}
		for _, d := range resolution.Decisions {
			decision, err := s.personSweepDecisionTx(ctx, tx, a.PersonID, d)
			if err != nil {
				return nil, err
			}
			target.Decisions = append(target.Decisions, decision)
		}
		out.Targets = append(out.Targets, target)
	}
	events, err := s.listPersonFactStatusEventsTx(ctx, tx, a.PersonID,
		personfacts.EvidenceStatusFilter{}, "e.generation_id = ?", generation.ID, 0, 0)
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		out.EvidenceStatusEvents = append(out.EvidenceStatusEvents, peoplesweep.AttemptEvidenceStatus{
			EvidenceKey: event.EvidenceKey, SourceVersion: event.SourceVersion,
			Supported: event.Supported, Reason: event.Reason,
		})
	}
	out.Briefs, err = listPersonSweepBriefsTx(ctx, tx, a.PersonID, generation.ID)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) personSweepDecisionTx(ctx context.Context, tx *loggedTx, personID int64, d personfacts.Decision) (peoplesweep.AttemptDecision, error) {
	out := peoplesweep.AttemptDecision{
		ClaimKey: d.ClaimKey, Value: d.ClaimValue, Action: d.Action, Reason: d.Reason,
		Outcome: d.Outcome, CompetingClaimKey: d.CompetingClaimKey,
		Replaced: "unavailable", ReplacedReason: "no_predecessor_link",
	}
	if d.Projection != nil {
		out.Projection = &peoplesweep.AttemptProjection{
			ProjectionRef: *d.Projection, State: "unavailable",
			SupersededBy: "unavailable", SupersededByReason: "no_successor_link",
		}
		if err := readPersonSweepProjectionTx(ctx, tx, personID, d.DecisionKey, &out); err != nil {
			return out, err
		}
	}
	if d.ClaimKey == "" {
		return out, nil
	}
	// A resolution may reconsider a claim from an earlier generation.
	var claimID int64
	err := tx.QueryRowContext(ctx, `SELECT id, COALESCE(CAST(normalized_value_json AS TEXT), '')
		FROM person_fact_claims WHERE person_id = ? AND claim_key = ?`, personID, d.ClaimKey).
		Scan(&claimID, &out.NormalizedValue)
	if err != nil {
		return out, fmt.Errorf("read person sweep claim: %w", err)
	}
	if d.Action != personfacts.DecisionApplied {
		return out, nil
	}
	evidence, err := listPersonSweepClaimEvidenceTx(ctx, tx, personID, claimID)
	if err != nil {
		return out, err
	}
	if err := s.hydratePersonFactEvidenceStatusTx(ctx, tx, evidence); err != nil {
		return out, err
	}
	// An empty excerpt alone doesn't prove deletion. Check the cited
	// message even when the ledger has already erased the quoted text.
	deleted, err := s.findDeletedEvidenceIndices(ctx, tx.callerTransaction(), true, len(evidence), func(i int) (string, bool) {
		in := evidence[i].Input
		return in.SourceRef, in.SourceClass == personfacts.EvidenceArchive
	})
	if err != nil {
		return out, err
	}
	for _, item := range evidence {
		e := peoplesweep.AttemptEvidence{
			Key: item.Key, EventTime: item.Input.EventTime, Supported: item.Supported,
			ExcerptRemoved: item.PolicyExcluded,
		}
		if !item.PolicyExcluded {
			e.Excerpt = item.Input.Excerpt
		}
		out.Evidence = append(out.Evidence, e)
	}
	// The source-deleted event may not be recorded until the next sweep.
	for _, i := range deleted {
		out.Evidence[i].Supported = false
		out.Evidence[i].Excerpt = ""
		out.Evidence[i].ExcerptRemoved = true
	}
	return out, nil
}

func listPersonSweepClaimEvidenceTx(ctx context.Context, tx *loggedTx, personID, claimID int64) ([]personfacts.Evidence, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+personFactEvidenceColumns+`
		FROM person_fact_claim_evidence ce
		JOIN person_fact_evidence e ON e.id = ce.evidence_id
		WHERE ce.claim_id = ? AND e.person_id = ?
		ORDER BY e.evidence_key, e.id`, claimID, personID)
	if err != nil {
		return nil, fmt.Errorf("list person sweep claim evidence: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var evidence []personfacts.Evidence
	for rows.Next() {
		item, err := scanPersonFactEvidence(rows)
		if err != nil {
			return nil, fmt.Errorf("scan person sweep claim evidence: %w", err)
		}
		evidence = append(evidence, item)
	}
	return evidence, rows.Err()
}

func readPersonSweepProjectionTx(ctx context.Context, tx *loggedTx, personID int64, decisionKey string, out *peoplesweep.AttemptDecision) error {
	p := out.Projection
	switch p.Kind {
	case "person_attribute":
		row, err := scanPersonAttributeValue(tx.QueryRowContext(ctx, `SELECT `+personAttributeValueColumns+`
			FROM person_attribute_values v JOIN attribute_definitions d ON d.id = v.definition_id
			WHERE v.person_id = ? AND v.id = ?`, personID, p.RowID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read person sweep attribute: %w", err)
		}
		switch {
		case row.SupersededAt != nil:
			p.State = "superseded"
		case row.ActiveUntil != nil:
			p.State = "changed"
		default:
			p.State = "current"
		}
		// Only a retirement points directly at the value that was closed.
		if out.Outcome != nil && *out.Outcome == personfacts.OutcomeValueRetired && row.ActiveUntil != nil {
			value, err := personFactAttributeValueJSON(row.Value)
			if err != nil {
				return err
			}
			out.Replaced, out.ReplacedReason = string(value), ""
		}
	case personFactProjectionKindEmployment:
		var matches bool
		var revision int64
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(source_ref, '') = ?, revision
			FROM employments WHERE person_id = ? AND id = ?`,
			personFactDecisionSourceRefPrefix+decisionKey, personID, p.RowID).Scan(&matches, &revision)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read person sweep employment: %w", err)
		}
		// Owner edits can preserve the reference. The decision does not
		// record which revision it wrote when revising an existing row.
		switch {
		case !matches:
			p.State = "changed"
		case revision == 1:
			p.State = "current"
		}
	}
	return nil
}
