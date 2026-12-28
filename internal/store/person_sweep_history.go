package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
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
	conditions := make([]string, 0, 3)
	args := make([]any, 0, 4)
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
	rows, err := s.db.QueryContext(ctx, s.Rebind(query), args...)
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
		attempt.CompletedAt = nullableTimePointer(completed)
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

type sweepAttemptNotFoundError struct{}

func (sweepAttemptNotFoundError) Error() string {
	return "no person sweep attempt has that ID; run person sweep history to find one"
}

func (sweepAttemptNotFoundError) Unwrap() error { return sql.ErrNoRows }

// GetPersonSweepAttemptChangesContext includes status work committed before extraction.
func (s *Store) GetPersonSweepAttemptChangesContext(ctx context.Context, attemptID string) (*peoplesweep.AttemptChanges, error) {
	var out peoplesweep.AttemptChanges
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var started requiredTimestamp
		var completed nullableTimestamp

		err := tx.QueryRowContext(ctx, `SELECT a.id, a.run_id, a.person_id, a.status,
			a.failure_class, a.brief_failure_class, a.started_at, a.completed_at,
			a.projected_write_count, a.generation_id
			FROM person_sweep_attempts a
			WHERE a.id = ?`, attemptID).Scan(&out.ID, &out.RunID, &out.PersonID, &out.Status,
			&out.FailureClass, &out.BriefFailureClass, &started, &completed,
			&out.ProjectedWriteCount, &out.Generation.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return sweepAttemptNotFoundError{}
		}
		if err != nil {
			return fmt.Errorf("read person sweep attempt: %w", err)
		}
		out.StartedAt = started.Time.UTC()
		out.CompletedAt = nullableTimePointer(completed)
		if err := s.appendSweepStatusWorkTx(ctx, tx, &out); err != nil {
			return err
		}
		if out.Generation.ID == nil {
			out.Generation.State = "unavailable"
			out.Generation.Reason = "no_generation_bound"
			return nil
		}
		out.Generation.State = "bound"
		if err := s.appendSweepGenerationTx(ctx, tx, &out, *out.Generation.ID, nil); err != nil {
			return err
		}
		out.Briefs, err = listPersonSweepBriefsTx(ctx, tx, out.PersonID, *out.Generation.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// The worker resolves status changes at attempt start, before it can bind
// the final generation. Keep all possible attempts when timestamps collide.
func (s *Store) appendSweepStatusWorkTx(ctx context.Context, tx *loggedTx, out *peoplesweep.AttemptChanges) error {
	match := "g.resolved_at = a.started_at"
	args := []any{peoplesweep.StatusOnlyProvider}
	if !s.IsPostgreSQL() {
		// SQLite stores attempt times to milliseconds. Bind both bounds
		// as time.Time, just like the generation writer.
		match = "g.resolved_at >= ? AND g.resolved_at < ?"
		args = append(args, out.StartedAt, out.StartedAt.Add(time.Millisecond))
	}
	rows, err := tx.QueryContext(ctx, `SELECT g.id, other.id FROM person_sweep_attempts a
		JOIN person_fact_generations g ON g.person_id = a.person_id AND g.provider = ? AND `+match+`
		LEFT JOIN person_sweep_attempts other ON other.person_id = a.person_id AND other.id <> a.id AND other.started_at = a.started_at
		WHERE a.id = ? AND NOT EXISTS (SELECT 1 FROM person_sweep_attempts bound WHERE bound.generation_id = g.id)
		ORDER BY g.id, other.id`, append(args, out.ID)...)
	if err != nil {
		return fmt.Errorf("read sweep status generations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	var others []string
	for rows.Next() {
		var id int64
		var other sql.NullString
		if err := rows.Scan(&id, &other); err != nil {
			return err
		}
		if len(ids) == 0 || ids[len(ids)-1] != id {
			ids = append(ids, id)
		}
		if len(ids) == 1 && other.Valid {
			others = append(others, other.String)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.appendSweepGenerationTx(ctx, tx, out, id, others); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) appendSweepGenerationTx(ctx context.Context, tx *loggedTx, out *peoplesweep.AttemptChanges, generationID int64, others []string) error {
	firstTarget := len(out.Targets)
	decisions, err := readPersonFactDecisionsTx(ctx, tx, personSweepDecisionsSQL, out.PersonID, generationID)
	if err != nil {
		return err
	}
	for _, d := range decisions {
		decision, err := s.personSweepDecisionTx(ctx, tx, out.PersonID, generationID, d)
		if err != nil {
			return err
		}
		if len(out.Targets) == firstTarget || out.Targets[len(out.Targets)-1].TargetRef != d.Target {
			name, err := s.personSweepTargetNameTx(ctx, tx, d.Target)
			if err != nil {
				return err
			}
			out.Targets = append(out.Targets, peoplesweep.AttemptTarget{TargetRef: d.Target, Name: name, OtherAttemptIDs: others})
		}
		target := &out.Targets[len(out.Targets)-1]
		target.Decisions = append(target.Decisions, decision)
	}
	events, err := s.listPersonFactStatusEventsTx(ctx, tx, out.PersonID,
		personfacts.EvidenceStatusFilter{}, "e.generation_id = ?", generationID, 0, 0)
	if err != nil {
		return err
	}
	for _, event := range events {
		out.EvidenceStatusEvents = append(out.EvidenceStatusEvents, peoplesweep.AttemptEvidenceStatus{
			OtherAttemptIDs: others, EvidenceKey: event.EvidenceKey, SourceVersion: event.SourceVersion,
			Supported: event.Supported, Reason: event.Reason,
		})
	}
	return nil
}

func (s *Store) personSweepTargetNameTx(ctx context.Context, tx *loggedTx, target personfacts.TargetRef) (string, error) {
	if target.Kind == personfacts.TargetEmployment {
		return "Employment", nil
	}
	definition, err := s.getAttributeDefinitionByUniversalID(ctx, tx, target.Key, false)
	if errors.Is(err, ErrAttributeDefinitionNotFound) {
		return "Removed field", nil
	}
	if err != nil {
		return "", fmt.Errorf("read sweep field name: %w", err)
	}
	return definition.Label, nil
}

const personSweepDecisionsSQL = personFactDecisionSelect + `
		WHERE d.person_id = ? AND r.generation_id = ?
		ORDER BY r.target_kind, r.target_key, r.target_revision, COALESCE(c.claim_key, ''), d.id`

func (s *Store) personSweepDecisionTx(ctx context.Context, tx *loggedTx, personID, generationID int64, d personfacts.Decision) (peoplesweep.AttemptDecision, error) {
	out := peoplesweep.AttemptDecision{
		NormalizedValue: d.NormalizedClaimValue, ClaimKey: d.ClaimKey, Value: d.ClaimValue, Action: d.Action, Reason: d.Reason,
		Outcome: d.Outcome, CompetingClaimKey: d.CompetingClaimKey,
	}
	if d.Projection != nil {
		out.Projection = &peoplesweep.AttemptProjection{
			ProjectionRef: *d.Projection, State: "unavailable",
		}
		if err := s.readPersonSweepProjectionTx(ctx, tx, personID, generationID, d.DecisionKey, &out); err != nil {
			return out, err
		}
	}
	if d.ClaimID == 0 || d.Action != personfacts.DecisionApplied {
		return out, nil
	}
	evidence, err := listPersonFactClaimEvidenceTx(ctx, tx, personID, d.ClaimID)
	if err != nil {
		return out, err
	}
	for chunk := range slices.Chunk(evidence, personFactEvidenceEraseChunk) {
		if err := s.appendSweepEvidenceTx(ctx, tx, &out, chunk); err != nil {
			return out, err
		}
	}
	return out, nil
}

// A deletion or policy change may precede its status event. Check the current
// message even when the ledger already erased its excerpt.
func (s *Store) appendSweepEvidenceTx(ctx context.Context, tx *loggedTx, out *peoplesweep.AttemptDecision, evidence []personfacts.Evidence) error {
	refs := make([]peoplesweep.EvidenceRef, len(evidence))
	var ids []int64
	for i, item := range evidence {
		if item.Input.SourceClass != personfacts.EvidenceArchive {
			continue
		}
		ref, err := peoplesweep.DecodePersonSweepEvidenceRef(item.Input.SourceRef)
		if err == nil {
			refs[i] = ref
			ids = append(ids, ref.MessageID)
		}
	}
	visible, err := s.visibleCitedMessages(ctx, tx.callerTransaction(), ids)
	if err != nil {
		return err
	}
	for i, item := range evidence {
		e := peoplesweep.AttemptEvidence{Key: item.Key, EventTime: item.Input.EventTime}
		if item.Input.SourceClass == personfacts.EvidenceArchive {
			ref := refs[i]
			cited := citedMessage{sourceID: ref.SourceID, sourceMessageID: ref.SourceMessageID}
			matches, err := s.matchesCitation(ctx, tx.callerTransaction(), ref.MessageID, visible[ref.MessageID], cited)
			if err != nil {
				return err
			}
			e.ExcerptRemoved = ref.MessageID == 0 || !matches
		}
		if !e.ExcerptRemoved {
			if err := hydrateLatestPersonFactStatusTx(ctx, tx, &item); err != nil {
				return err
			}
			e.Excerpt, e.Supported = item.Input.Excerpt, item.Supported
		}
		out.Evidence = append(out.Evidence, e)
	}
	return nil
}

func (s *Store) readPersonSweepProjectionTx(ctx context.Context, tx *loggedTx, personID, generationID int64, decisionKey string, out *peoplesweep.AttemptDecision) error {
	p := out.Projection
	retired := out.Outcome != nil && *out.Outcome == personfacts.OutcomeValueRetired
	sourceRef := personFactDecisionSourceRefPrefix + decisionKey
	switch p.Kind {
	case "person_attribute":
		// Retiring always takes a value away, even when its row can no longer be read.
		if retired {
			out.ReplacedReason = "no_predecessor_link"
		}
		row, err := s.attributeValueByIDTx(ctx, tx, personAttributeOwner, p.RowID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read sweep attribute: %w", err)
		}
		if row.OwnerID != personID {
			return nil
		}
		p.State = "current"
		if row.SupersededAt != nil && !retired {
			p.State = "superseded"
			next, ambiguous, err := s.sweepNeighborTx(ctx, tx, row, true)
			if err != nil {
				return err
			}
			if next == nil && !ambiguous {
				if err := s.sweepDecisionAttemptTx(ctx, tx, personID, p, `d.projection_kind = 'person_attribute' AND d.projection_row_id = ? AND d.outcome = ?
					AND r.generation_id <> ?`, p.RowID, personfacts.OutcomeValueRetired, generationID); err != nil {
					return err
				}
			}
			if next != nil {
				value, err := personFactAttributeValueJSON(next.Value)
				if err != nil {
					return err
				}
				p.SuccessorValue = string(value)
				if err := s.sweepSuccessorTx(ctx, tx, personID, next.SourceRef, next.Source, p); err != nil {
					return err
				}
			}
		}
		previous := row
		if !retired {
			if row.SourceRef == nil || *row.SourceRef != sourceRef {
				return nil
			}
			var ambiguous bool
			previous, ambiguous, err = s.sweepNeighborTx(ctx, tx, row, false)
			if ambiguous {
				out.ReplacedReason = "no_predecessor_link"
			}
			if err != nil || previous == nil {
				return err
			}
		}
		value, err := personFactAttributeValueJSON(previous.Value)
		if err != nil {
			return err
		}
		out.Replaced, out.ReplacedReason = string(value), ""
	case personFactProjectionKindEmployment:
		row, err := getEmploymentTx(ctx, tx, p.RowID)
		if errors.Is(err, ErrEmploymentNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.PersonID != personID {
			return nil
		}
		if row.SourceRef == nil || *row.SourceRef != sourceRef {
			out.ReplacedReason = "no_predecessor_link"
			return s.sweepJobSuccessorTx(ctx, tx, personID, row, decisionKey, p)
		}
		// An owner can edit the job without changing its source reference.
		if row.Revision > 1 {
			// At revision two, a prior saved decision accounts for the only earlier write.
			if row.Revision == 2 {
				err := tx.QueryRowContext(ctx, `SELECT CAST(c.normalized_value_json AS TEXT)
					FROM person_fact_decisions d JOIN person_fact_claims c ON c.id=d.claim_id
					WHERE d.person_id=? AND d.projection_kind='employment' AND d.projection_row_id=?
					AND d.action='applied' AND d.outcome=? AND d.decision_key<>?
					ORDER BY d.id DESC LIMIT 1`, personID, row.ID, personfacts.OutcomeSaved, decisionKey).Scan(&out.Replaced)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			if out.Replaced == "" {
				out.ReplacedReason = "no_predecessor_link"
			}
			var claim personfacts.EmploymentValue
			if err := json.Unmarshal([]byte(out.NormalizedValue), &claim); err != nil {
				return err
			}
			orgID, activeFrom, err := personSweepEmploymentDecisionTx(ctx, tx, personID, decisionKey)
			if err != nil {
				return err
			}
			if orgID != 0 && orgID != row.OrganizationID {
				chain, err := s.discoverPersonFactOrganizationChainTx(ctx, tx, orgID)
				if err != nil && !errors.Is(err, ErrOrganizationNotFound) {
					return err
				}
				if err == nil {
					orgID = chain[len(chain)-1]
				}
			}
			if retired {
				claim = personFactEmploymentValue(*row, claim.Organization)
				written := personFactRetirementEndDate(activeFrom, row.StartDate)
				claim.EndDate = personFactEmploymentPartialDate(&written)
			}
			if (orgID != 0 && orgID != row.OrganizationID) || row.IsCurrent != (!retired && claim.EndDate == nil) || !reflect.DeepEqual(claim, personFactEmploymentValue(*row, claim.Organization)) {
				p.State = "superseded"
				return nil
			}
		}
		p.State = "current"
	}
	return nil
}

// The job's source reference names only its latest write, so look for the first
// later decision on the job before falling back to it.
func (s *Store) sweepJobSuccessorTx(ctx context.Context, tx *loggedTx, personID int64, row *Employment, decisionKey string, p *peoplesweep.AttemptProjection) error {
	p.State = "superseded"
	var next string
	err := tx.QueryRowContext(ctx, `SELECT decision_key FROM person_fact_decisions
		WHERE person_id = ? AND projection_kind = 'employment' AND projection_row_id = ?
		AND id > (SELECT id FROM person_fact_decisions WHERE person_id = ? AND decision_key = ?)
		ORDER BY id LIMIT 1`, personID, row.ID, personID, decisionKey).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return s.sweepSuccessorTx(ctx, tx, personID, row.SourceRef, row.Source, p)
	}
	if err != nil {
		return fmt.Errorf("find next sweep employment decision: %w", err)
	}
	return s.sweepDecisionAttemptTx(ctx, tx, personID, p, "d.decision_key = ?", next)
}

func personSweepEmploymentDecisionTx(ctx context.Context, tx *loggedTx, personID int64, decisionKey string) (int64, time.Time, error) {
	var orgID sql.NullInt64
	var validFrom nullableTimestamp
	var resolvedAt requiredTimestamp
	if err := tx.QueryRowContext(ctx, `SELECT d.resolved_organization_id, CASE WHEN d.reason = 'outside-validity' THEN c.valid_until ELSE c.valid_from END, r.resolved_at FROM person_fact_decisions d
		JOIN person_fact_resolutions r ON r.id = d.resolution_id
		JOIN person_fact_claims c ON c.id = d.claim_id
		WHERE d.person_id = ? AND d.decision_key = ?`, personID, decisionKey).Scan(&orgID, &validFrom, &resolvedAt); err != nil {
		return 0, time.Time{}, fmt.Errorf("read sweep employment decision: %w", err)
	}
	if validFrom.Valid {
		return orgID.Int64, validFrom.Time.UTC(), nil
	}
	return orgID.Int64, resolvedAt.Time.UTC(), nil
}

// Match both ends of the same write in the database, without converting
// timestamps. Multiple matches cannot establish a unique replacement and are
// reported as ambiguous.
func (s *Store) sweepNeighborTx(ctx context.Context, tx *loggedTx, row *attributeValueRow, successor bool) (*attributeValueRow, bool, error) {
	link := "v.superseded_at = base.created_at AND v.id < base.id"
	if successor {
		link = "v.created_at = base.superseded_at AND v.id > base.id"
	}
	var count int
	var id sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*), MIN(v.id) FROM person_attribute_values base
		JOIN person_attribute_values v ON v.person_id = base.person_id AND v.definition_id = base.definition_id
		AND v.ordinal = base.ordinal AND `+link+`
		WHERE base.id = ?`, row.ID).Scan(&count, &id)
	if err != nil {
		return nil, false, fmt.Errorf("find adjacent sweep attribute: %w", err)
	}
	if count != 1 {
		return nil, count > 1, nil
	}
	neighbor, err := s.attributeValueByIDTx(ctx, tx, personAttributeOwner, id.Int64)
	return neighbor, false, err
}

func (s *Store) sweepSuccessorTx(ctx context.Context, tx *loggedTx, personID int64, ref *string, source Provenance, p *peoplesweep.AttemptProjection) error {
	if source == ProvenanceUser {
		return nil
	}
	if ref == nil || !strings.HasPrefix(*ref, personFactDecisionSourceRefPrefix) {
		return nil
	}
	return s.sweepDecisionAttemptTx(ctx, tx, personID, p, "d.decision_key = ?", strings.TrimPrefix(*ref, personFactDecisionSourceRefPrefix))
}

func (s *Store) sweepDecisionAttemptTx(ctx context.Context, tx *loggedTx, personID int64, p *peoplesweep.AttemptProjection, condition string, args ...any) error {
	err := tx.QueryRowContext(ctx, `SELECT a.id FROM person_fact_decisions d
		JOIN person_fact_resolutions r ON r.id=d.resolution_id
		JOIN person_sweep_attempts a ON a.generation_id=r.generation_id AND a.person_id=d.person_id
		WHERE d.person_id=? AND `+condition+` AND a.projected_write_count > 0
		ORDER BY a.started_at, a.id LIMIT 1`, append([]any{personID}, args...)...).Scan(&p.SupersededByAttemptID)
	if errors.Is(err, sql.ErrNoRows) {
		return s.sweepStatusAttemptTx(ctx, tx, personID, p, condition, args...)
	}
	return err
}

// A status-only generation is bound to no attempt. Match its time to the
// attempt that started it, and name none when several started then.
func (s *Store) sweepStatusAttemptTx(ctx context.Context, tx *loggedTx, personID int64, p *peoplesweep.AttemptProjection, condition string, args ...any) error {
	var resolved requiredTimestamp
	err := tx.QueryRowContext(ctx, `SELECT g.resolved_at FROM person_fact_decisions d
		JOIN person_fact_resolutions r ON r.id=d.resolution_id
		JOIN person_fact_generations g ON g.id=r.generation_id AND g.provider=?
		WHERE d.person_id=? AND `+condition,
		append([]any{peoplesweep.StatusOnlyProvider, personID}, args...)...).Scan(&resolved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read sweep status decision: %w", err)
	}
	var count int
	var id sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), MIN(id) FROM person_sweep_attempts
		WHERE person_id=? AND started_at=?`, personID, s.dialect.TimestampParam(resolved.Time)).Scan(&count, &id); err != nil {
		return fmt.Errorf("find sweep status attempt: %w", err)
	}
	if count == 1 {
		p.SupersededByAttemptID = id.String
	}
	return nil
}
