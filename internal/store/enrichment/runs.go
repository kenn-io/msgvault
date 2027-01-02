package enrichment

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
	"go.kenn.io/msgvault/internal/store/providerconsent"
)

var (
	ErrRunNotTerminal               = errors.New("person enrichment run still owns nonterminal work")
	ErrManualRunIdempotencyConflict = errors.New("manual person enrichment idempotency key belongs to another target")
)

const (
	personEnrichmentStateRunning       = "running"
	personEnrichmentStateFailed        = "failed"
	personEnrichmentRestartedSafeError = "daemon_restarted"
)

// PersonEnrichmentRun is one bounded, idempotent execution scope with counts
// derived from its durable attempts.
type PersonEnrichmentRun struct {
	personenrichment.DurableRun

	StartedAt             *time.Time `json:"started_at,omitempty"`
	CompletedAt           *time.Time `json:"completed_at,omitempty"`
	RequestedCount        int64      `json:"requested_count"`
	StartedCount          int64      `json:"started_count"`
	SucceededCount        int64      `json:"succeeded_count"`
	FailedCount           int64      `json:"failed_count"`
	SuppressedCount       int64      `json:"suppressed_count"`
	IdentityRejectedCount int64      `json:"identity_rejected_count"`
	FailureClass          *string    `json:"failure_class,omitzero" nullable:"false"`
	SafeError             *string    `json:"safe_error,omitzero" nullable:"false"`
}

type personEnrichmentRunOutcome struct {
	requested, started, succeeded, failed, suppressed, rejected int64
}

func (o personEnrichmentRunOutcome) state() string {
	switch {
	case o.failed == 0:
		return "succeeded"
	case o.started > 0 && o.failed == o.started:
		return personEnrichmentStateFailed
	default:
		return "partial"
	}
}

func derivePersonEnrichmentRunOutcomeTx(
	ctx context.Context, tx dbcore.BoundTx, runID int64,
) (personEnrichmentRunOutcome, error) {
	var outcome personEnrichmentRunOutcome
	err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*), COUNT(*),
		       COALESCE(SUM(CASE WHEN state = 'succeeded' THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN state IN ('terminal','uncertain_start')
		                         AND COALESCE(failure_class, '') NOT IN ('policy', 'profile_unavailable', 'missing_identity') THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN state = 'suppressed' THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN state = 'identity_rejected' THEN 1 ELSE 0 END), 0)
		FROM person_enrichment_attempts WHERE run_id = ?`, runID).Scan(
		&outcome.requested, &outcome.started, &outcome.succeeded, &outcome.failed,
		&outcome.suppressed, &outcome.rejected)
	if err != nil {
		return personEnrichmentRunOutcome{}, fmt.Errorf("derive person enrichment run counts: %w", err)
	}
	return outcome, nil
}

func (s *Store) StartRun(
	ctx context.Context, input personenrichment.RunStart,
) (*personenrichment.DurableRun, bool, error) {
	if input.Kind != "scheduled" && input.Kind != "manual" {
		return nil, false, fmt.Errorf("invalid person enrichment run kind %q", input.Kind)
	}
	input.RequestedBy = strings.TrimSpace(input.RequestedBy)
	if input.RequestedBy == "" || input.RequestedAt.IsZero() {
		return nil, false, errors.New("person enrichment run requires requested_by and requested_at")
	}
	input.RequestedAt = input.RequestedAt.UTC()
	var run *personenrichment.DurableRun
	var created bool
	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		var err error
		run, created, err = s.startPersonEnrichmentRunTx(ctx, tx, input)
		return err
	})
	return run, created, err
}

// StartManualPersonEnrichmentRunContext atomically validates exact consent
// and tracked-person eligibility, persists/reuses the manual run, then binds
// the requested work to that RunID before any worker can claim it.
func (s *Store) StartManualPersonEnrichmentRunContext(
	ctx context.Context,
	personID int64,
	profileFingerprint string,
	idempotencyKey string,
	requestedAt time.Time,
) (*personenrichment.DurableRun, bool, error) {
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if personID <= 0 || !dbcore.ValidLowerSHA256(profileFingerprint) || idempotencyKey == "" || requestedAt.IsZero() {
		return nil, false, errors.New("manual person enrichment run input is invalid")
	}
	requestedAt = requestedAt.UTC()
	var run *personenrichment.DurableRun
	var created bool
	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if s.runtime.Hooks.Tx != nil {
			s.runtime.Hooks.Tx("manual_before_person_lock")
		}
		if err := ledger.LockAuthority(ctx, tx); err != nil {
			return err
		}
		existing, err := scanDurableRun(tx.QueryRowContext(ctx, `
			SELECT id, kind, requested_by, state, requested_at
			FROM person_enrichment_runs
			WHERE kind = 'manual' AND requested_by = ?`+tx.SelectForUpdate(),
			idempotencyKey))
		if err == nil {
			if err := s.bindManualPersonEnrichmentRunTargetTx(
				ctx, tx, existing.ID, personID, profileFingerprint, false); err != nil {
				return err
			}
			run = existing
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read existing manual person enrichment run: %w", err)
		}
		if _, err := ledger.LockPerson(ctx, tx, personID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return s.runtime.ErrPersonNotFound
			}
			return err
		}
		if s.runtime.Hooks.Tx != nil {
			s.runtime.Hooks.Tx("manual_person_locked")
		}
		var authorized bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM person_tracking pt
			JOIN `+providerconsent.ActiveSQL(providerconsent.PersonEnrichment)+` c ON c.fingerprint = ?
			WHERE pt.person_id = ?)`, profileFingerprint, personID).Scan(&authorized); err != nil {
			return fmt.Errorf("authorize manual person enrichment run: %w", err)
		}
		if !authorized {
			return errors.New("manual person enrichment run requires a tracked person and active exact consent")
		}
		run, created, err = s.startPersonEnrichmentRunTx(ctx, tx, personenrichment.RunStart{
			Kind: "manual", RequestedBy: idempotencyKey, RequestedAt: requestedAt,
		})
		if err != nil {
			return err
		}
		if err := s.bindManualPersonEnrichmentRunTargetTx(
			ctx, tx, run.ID, personID, profileFingerprint, created); err != nil {
			run = nil
			created = false
			return err
		}
		if run.State != personEnrichmentStateRunning {
			return nil
		}
		var existingRun sql.NullInt64
		var leaseOwner sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT run_id, lease_owner
			FROM person_enrichment_work WHERE person_id = ? AND profile_fingerprint = ?`+
			tx.SelectForUpdate(), personID, profileFingerprint).Scan(&existingRun, &leaseOwner)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			mask, maskErr := ledger.TriggerMask(personenrichment.TriggerManual)
			if maskErr != nil {
				return maskErr
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO person_enrichment_work
				(person_id, profile_fingerprint, trigger_mask, trigger_generation, due_at, run_id)
				VALUES (?, ?, ?, ?, ?, ?)`, personID, profileFingerprint, mask,
				"manual:"+idempotencyKey, requestedAt, run.ID)
			return err
		case err != nil:
			return fmt.Errorf("lock manual person enrichment work: %w", err)
		case leaseOwner.Valid && (!existingRun.Valid || existingRun.Int64 != run.ID):
			return errors.New("person enrichment work is already leased by another run")
		case existingRun.Valid && existingRun.Int64 != run.ID:
			return errors.New("person enrichment work belongs to another run")
		}
		if existingRun.Valid && existingRun.Int64 == run.ID {
			return nil
		}
		if err := ledger.PutWork(ctx, tx, ledger.TriggerInput{
			PersonID: personID, ProfileFingerprint: profileFingerprint,
			Kind: personenrichment.TriggerManual, Generation: "manual:" + idempotencyKey,
			DueAt: requestedAt,
		}); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_work SET run_id = ?
			WHERE person_id = ? AND profile_fingerprint = ?
			  AND run_id IS NULL AND lease_owner IS NULL`, run.ID, personID, profileFingerprint)
		if err != nil {
			return fmt.Errorf("bind manual person enrichment work to run: %w", err)
		}
		rows, err := result.RowsAffected()
		if err != nil || rows != 1 {
			return errors.New("manual person enrichment work could not be bound to its run")
		}
		return nil
	})
	return run, created, err
}

func (s *Store) bindManualPersonEnrichmentRunTargetTx(
	ctx context.Context,
	tx dbcore.BoundTx,
	runID, personID int64,
	profileFingerprint string,
	created bool,
) error {
	if created {
		if _, err := tx.ExecContext(ctx, `INSERT INTO person_enrichment_manual_run_targets
			(run_id, person_id, profile_fingerprint) VALUES (?, ?, ?)`,
			runID, personID, profileFingerprint); err != nil {
			return fmt.Errorf("bind manual person enrichment run target: %w", err)
		}
		return nil
	}
	var boundPersonID int64
	var boundFingerprint string
	err := tx.QueryRowContext(ctx, `SELECT person_id, profile_fingerprint
		FROM person_enrichment_manual_run_targets WHERE run_id = ?`+
		tx.SelectForUpdate(), runID).Scan(&boundPersonID, &boundFingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrManualRunIdempotencyConflict
	}
	if err != nil {
		return fmt.Errorf("load manual person enrichment run target: %w", err)
	}
	if boundPersonID != personID || boundFingerprint != profileFingerprint {
		return ErrManualRunIdempotencyConflict
	}
	return nil
}

func (s *Store) startPersonEnrichmentRunTx(
	ctx context.Context, tx dbcore.BoundTx, input personenrichment.RunStart,
) (*personenrichment.DurableRun, bool, error) {
	result, err := tx.ExecContext(ctx, `
			INSERT INTO person_enrichment_runs
				(kind, requested_by, requested_at, started_at, state)
			VALUES (?, ?, ?, ?, 'running')
			ON CONFLICT (kind, requested_by) DO NOTHING`,
		input.Kind, input.RequestedBy, input.RequestedAt, input.RequestedAt)
	if err != nil {
		return nil, false, fmt.Errorf("start person enrichment run: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return nil, false, fmt.Errorf("read person enrichment run insert result: %w", err)
	}
	created := rows == 1
	if !created {
		if _, err := tx.ExecContext(ctx, `
				UPDATE person_enrichment_runs
				SET state = 'running', started_at = COALESCE(started_at, ?)
				WHERE kind = ? AND requested_by = ? AND state = 'queued'`,
			input.RequestedAt, input.Kind, input.RequestedBy); err != nil {
			return nil, false, fmt.Errorf("transition queued person enrichment run: %w", err)
		}
	}
	run, err := scanDurableRun(tx.QueryRowContext(ctx, `
			SELECT id, kind, requested_by, state, requested_at
			FROM person_enrichment_runs WHERE kind = ? AND requested_by = ?`,
		input.Kind, input.RequestedBy))
	if err != nil {
		return nil, false, fmt.Errorf("read person enrichment run: %w", err)
	}
	_, err = tx.ExecContext(ctx, `
			INSERT INTO person_enrichment_run_counters (run_id) VALUES (?)
			ON CONFLICT (run_id) DO NOTHING`, run.ID)
	if err != nil {
		return nil, false, fmt.Errorf("initialize person enrichment run counter: %w", err)
	}
	return run, created, nil
}

func (s *Store) ListRunningRuns(
	ctx context.Context, filter personenrichment.RunningRunFilter,
) ([]personenrichment.DurableRun, error) {
	hasTimeCursor := !filter.AfterRequestedAt.IsZero()
	hasIDCursor := filter.AfterID != 0
	if filter.AfterID < 0 || hasTimeCursor != hasIDCursor ||
		filter.Limit < 1 || filter.Limit > 200 {
		return nil, errors.New("running run filter requires a complete chronological cursor and limit from 1 to 200")
	}
	after := filter.AfterRequestedAt.UTC()
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, requested_by, state, requested_at
		FROM person_enrichment_runs
		WHERE state = 'running'
		  AND (? = 0 OR requested_at > ? OR (requested_at = ? AND id > ?))
		ORDER BY requested_at ASC, id ASC LIMIT ?`, filter.AfterID, after, after,
		filter.AfterID, filter.Limit)
	if err != nil {
		return nil, fmt.Errorf("list running person enrichment runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	runs := make([]personenrichment.DurableRun, 0)
	for rows.Next() {
		run, err := scanDurableRun(rows)
		if err != nil {
			return nil, fmt.Errorf("scan running person enrichment run: %w", err)
		}
		runs = append(runs, *run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate running person enrichment runs: %w", err)
	}
	return runs, nil
}

func (s *Store) ListQueuedPersonEnrichmentRunsContext(
	ctx context.Context, limit int,
) ([]personenrichment.DurableRun, error) {
	if limit < 1 || limit > 200 {
		return nil, errors.New("queued person enrichment run limit must be 1-200")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, requested_by, state, requested_at
		FROM person_enrichment_runs
		WHERE state = 'queued' AND started_at IS NOT NULL
		ORDER BY started_at ASC, id ASC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list queued person enrichment runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	runs := make([]personenrichment.DurableRun, 0, limit)
	for rows.Next() {
		run, err := scanDurableRun(rows)
		if err != nil {
			return nil, fmt.Errorf("scan queued person enrichment run: %w", err)
		}
		runs = append(runs, *run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate queued person enrichment runs: %w", err)
	}
	return runs, nil
}

func (s *Store) ClaimQueuedPersonEnrichmentRunContext(
	ctx context.Context, runID int64,
) (*personenrichment.DurableRun, bool, error) {
	if runID <= 0 {
		return nil, false, errors.New("queued person enrichment run ID must be positive")
	}
	var run *personenrichment.DurableRun
	claimed := false
	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		var err error
		run, err = scanDurableRun(tx.QueryRowContext(ctx, fmt.Sprintf(`UPDATE person_enrichment_runs
			SET state = 'running', started_at = COALESCE(started_at, %s)
			WHERE id = ? AND state = 'queued'
			RETURNING id, kind, requested_by, state, requested_at`, s.db.Now()), runID))
		if errors.Is(err, sql.ErrNoRows) {
			run = nil
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim queued person enrichment run: %w", err)
		}
		claimed = true
		return nil
	})
	return run, claimed, err
}

// RecoverPersonEnrichmentRunsContext queues only runs whose resumable attempt
// and work pointers agree. Any ambiguous request ownership is terminalized
// conservatively from durable outcomes.
func (s *Store) RecoverPersonEnrichmentRunsContext(ctx context.Context, recoveredAt time.Time) (int64, error) {
	if recoveredAt.IsZero() {
		return 0, errors.New("person enrichment recovery time is required")
	}
	recoveredAt = recoveredAt.UTC()
	var recovered int64
	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM person_enrichment_runs
			WHERE state = 'running' ORDER BY id`)
		if err != nil {
			return fmt.Errorf("list person enrichment runs for recovery: %w", err)
		}
		ids := make([]int64, 0)
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan person enrichment run for recovery: %w", err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate person enrichment runs for recovery: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close person enrichment runs for recovery: %w", err)
		}
		for _, runID := range ids {
			type invalidAttempt struct {
				id                 int64
				personID           int64
				profileFingerprint string
				triggerKind        personenrichment.TriggerKind
				triggerGeneration  string
			}
			attemptRows, err := tx.QueryContext(ctx, `SELECT a.id, a.person_id, a.profile_fingerprint,
				a.trigger_kind, a.trigger_generation
				FROM person_enrichment_attempts a
				WHERE a.run_id = ?
				  AND a.state IN ('queued','starting','pending','retry_wait')
				  AND NOT (a.state IN ('pending','retry_wait')
				    AND EXISTS (SELECT 1 FROM person_enrichment_work w
				        WHERE w.run_id = a.run_id AND w.active_attempt_id = a.id
				          AND w.person_id = a.person_id
				          AND w.profile_fingerprint = a.profile_fingerprint))
				ORDER BY a.id`, runID)
			if err != nil {
				return fmt.Errorf("list invalid person enrichment attempts for recovery: %w", err)
			}
			invalidAttempts := make([]invalidAttempt, 0)
			for attemptRows.Next() {
				var inv invalidAttempt
				if err := attemptRows.Scan(&inv.id, &inv.personID, &inv.profileFingerprint,
					&inv.triggerKind, &inv.triggerGeneration); err != nil {
					_ = attemptRows.Close()
					return fmt.Errorf("scan invalid person enrichment attempt for recovery: %w", err)
				}
				invalidAttempts = append(invalidAttempts, inv)
			}
			if err := attemptRows.Err(); err != nil {
				_ = attemptRows.Close()
				return fmt.Errorf("iterate invalid person enrichment attempts for recovery: %w", err)
			}
			if err := attemptRows.Close(); err != nil {
				return fmt.Errorf("close invalid person enrichment attempts for recovery: %w", err)
			}
			for _, inv := range invalidAttempts {
				if _, err := ledger.ReconcileCost(ctx, tx, inv.id,
					personenrichment.Cost{}, true, recoveredAt); err != nil {
					return fmt.Errorf("reconcile invalid person enrichment attempt cost: %w", err)
				}
				if _, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
					SET state = 'uncertain_start', failure_class = 'uncertain_start',
						completed_at = ?, lease_owner = NULL, lease_until = NULL
					WHERE id = ?`, recoveredAt, inv.id); err != nil {
					return fmt.Errorf("terminalize invalid person enrichment attempt: %w", err)
				}
				mask, err := ledger.TriggerMask(inv.triggerKind)
				if err != nil {
					return err
				}
				deleteResult, err := tx.ExecContext(ctx, `DELETE FROM person_enrichment_work
					WHERE person_id = ? AND profile_fingerprint = ? AND run_id = ?
					  AND (active_attempt_id = ? OR active_attempt_id IS NULL)
					  AND trigger_mask = ? AND trigger_generation = ? AND NOT has_fresh_trigger`,
					inv.personID, inv.profileFingerprint, runID, inv.id, mask, inv.triggerGeneration)
				if err != nil {
					return fmt.Errorf("settle invalid person enrichment work: %w", err)
				}
				deleted, err := deleteResult.RowsAffected()
				if err != nil {
					return fmt.Errorf("count settled person enrichment work: %w", err)
				}
				if deleted == 0 {
					if _, err := tx.ExecContext(ctx, `UPDATE person_enrichment_work
						SET run_id = NULL, active_attempt_id = NULL,
							lease_owner = NULL, lease_until = NULL, has_fresh_trigger = FALSE
						WHERE person_id = ? AND profile_fingerprint = ? AND run_id = ?
						  AND (active_attempt_id = ? OR active_attempt_id IS NULL)`,
						inv.personID, inv.profileFingerprint, runID, inv.id); err != nil {
						return fmt.Errorf("release invalid person enrichment work with fresh trigger: %w", err)
					}
				}
			}
			// ClaimWork binds the run before BeginAttempt creates its attempt.
			// Release any work row owned by this run that does not belong to a
			// remaining resumable attempt so unstarted work stays queued without
			// turning the interrupted run into a successful empty run.
			releaseResult, err := tx.ExecContext(ctx, `UPDATE person_enrichment_work
				SET run_id = NULL, active_attempt_id = NULL,
					lease_owner = NULL, lease_until = NULL, has_fresh_trigger = FALSE
				WHERE run_id = ? AND NOT EXISTS (
					SELECT 1 FROM person_enrichment_attempts a
					WHERE a.id = person_enrichment_work.active_attempt_id
					  AND a.run_id = person_enrichment_work.run_id
					  AND a.person_id = person_enrichment_work.person_id
					  AND a.profile_fingerprint = person_enrichment_work.profile_fingerprint
					  AND a.state IN ('pending','retry_wait'))`, runID)
			if err != nil {
				return fmt.Errorf("release unaccounted person enrichment work: %w", err)
			}
			unaccountedWork, err := releaseResult.RowsAffected()
			if err != nil {
				return fmt.Errorf("count unaccounted person enrichment work: %w", err)
			}
			var resumable int64
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM person_enrichment_attempts a
				WHERE a.run_id = ? AND a.state IN ('pending','retry_wait')
				  AND EXISTS (SELECT 1 FROM person_enrichment_work w
				      WHERE w.run_id = a.run_id AND w.active_attempt_id = a.id
				        AND w.person_id = a.person_id
				        AND w.profile_fingerprint = a.profile_fingerprint)`, runID).Scan(&resumable); err != nil {
				return fmt.Errorf("count resumable person enrichment attempts: %w", err)
			}
			if resumable > 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE person_enrichment_work
					SET lease_owner = NULL, lease_until = NULL WHERE run_id = ?`, runID); err != nil {
					return fmt.Errorf("release resumable person enrichment work: %w", err)
				}
				if _, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
					SET lease_owner = NULL, lease_until = NULL WHERE run_id = ?
					  AND state IN ('pending','retry_wait')`, runID); err != nil {
					return fmt.Errorf("release resumable person enrichment attempts: %w", err)
				}
				if _, err := tx.ExecContext(ctx, `UPDATE person_enrichment_runs
					SET state = 'queued' WHERE id = ? AND state = 'running'`, runID); err != nil {
					return fmt.Errorf("queue resumable person enrichment run: %w", err)
				}
				recovered++
				continue
			}
			outcome, err := derivePersonEnrichmentRunOutcomeTx(ctx, tx, runID)
			if err != nil {
				return err
			}
			state := outcome.state()
			if unaccountedWork > 0 {
				state = personEnrichmentStateFailed
				if outcome.started > outcome.failed {
					state = "partial"
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE person_enrichment_runs SET
				state = ?,
				completed_at = ?,
				requested_count = ?, started_count = ?, succeeded_count = ?, failed_count = ?,
				suppressed_count = ?, identity_rejected_count = ?,
				failure_class = 'uncertain_start', safe_error = ?
				WHERE id = ? AND state = 'running'`, state, recoveredAt,
				outcome.requested, outcome.started, outcome.succeeded, outcome.failed,
				outcome.suppressed, outcome.rejected, personEnrichmentRestartedSafeError, runID); err != nil {
				return fmt.Errorf("finish invalid person enrichment run: %w", err)
			}
			recovered++
		}
		return nil
	})
	return recovered, err
}

func (s *Store) GetPersonEnrichmentRunContext(
	ctx context.Context, runID int64,
) (*PersonEnrichmentRun, error) {
	if runID <= 0 {
		return nil, errors.New("person enrichment run ID must be positive")
	}
	var (
		run                    PersonEnrichmentRun
		requestedAt, startedAt sqliteutil.NullableTimestamp
		completedAt            sqliteutil.NullableTimestamp
		failureClass, safeErr  sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT id, kind, requested_by, state, requested_at, started_at, completed_at,
		       requested_count, started_count, succeeded_count, failed_count,
		       suppressed_count, identity_rejected_count, failure_class, safe_error
		FROM person_enrichment_runs WHERE id = ?`, runID).Scan(
		&run.ID, &run.Kind, &run.RequestedBy, &run.State, &requestedAt, &startedAt, &completedAt,
		&run.RequestedCount, &run.StartedCount, &run.SucceededCount, &run.FailedCount,
		&run.SuppressedCount, &run.IdentityRejectedCount, &failureClass, &safeErr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, fmt.Errorf("get person enrichment run: %w", err)
	}
	if !requestedAt.Valid {
		return nil, errors.New("person enrichment run has invalid requested_at")
	}
	run.RequestedAt = requestedAt.Time
	run.StartedAt = startedAt.Ptr()
	run.CompletedAt = completedAt.Ptr()
	if failureClass.Valid {
		value := failureClass.String
		run.FailureClass = &value
	}
	if safeErr.Valid {
		value := safeErr.String
		run.SafeError = &value
	}
	return &run, nil
}

func (s *Store) CompleteRun(
	ctx context.Context, runID int64, completion personenrichment.RunCompletion,
) error {
	if completion.State != "" && completion.State != ledger.StateSucceeded &&
		completion.State != "partial" && completion.State != "failed" {
		return errors.New("person enrichment run completion is invalid")
	}
	if completion.CompletedAt.IsZero() {
		completion.CompletedAt = s.runtime.Now()
	}
	var failureClass, safeMessage any
	if completion.Failure != nil {
		if err := validateSafeFailure(*completion.Failure); err != nil {
			return err
		}
		failureClass = string(completion.Failure.Class)
		safeMessage = safeFailureMessage(completion.Failure.Message)
	}
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if s.runtime.Hooks.Run != nil {
			s.runtime.Hooks.Run("complete_before_run_lock")
		}
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM person_enrichment_runs WHERE id = ?`+
			tx.SelectForUpdate(), runID).Scan(&state); err != nil {
			return fmt.Errorf("lock person enrichment run: %w", err)
		}
		if state != personEnrichmentStateRunning {
			return fmt.Errorf("person enrichment run is %q, not running", state)
		}
		var nonterminal int64
		if err := tx.QueryRowContext(ctx, `
			SELECT (SELECT COUNT(*) FROM person_enrichment_work WHERE run_id = ?) +
			       (SELECT COUNT(*) FROM person_enrichment_attempts
			        WHERE run_id = ? AND state IN ('queued','starting','pending','retry_wait'))`,
			runID, runID).Scan(&nonterminal); err != nil {
			return fmt.Errorf("check person enrichment run terminal state: %w", err)
		}
		if nonterminal != 0 {
			return ErrRunNotTerminal
		}
		outcome, err := derivePersonEnrichmentRunOutcomeTx(ctx, tx, runID)
		if err != nil {
			return err
		}
		if completion.State == "" {
			// Truthful terminal state: every started attempt failed -> failed;
			// failures mixed with any other terminal outcome -> partial;
			// otherwise (successes and/or policy outcomes only) -> succeeded.
			completion.State = outcome.state()
		}
		result, err := tx.ExecContext(ctx, `
			UPDATE person_enrichment_runs
			SET state = ?, completed_at = ?, requested_count = ?, started_count = ?,
			    succeeded_count = ?, failed_count = ?, suppressed_count = ?,
			    identity_rejected_count = ?, failure_class = ?, safe_error = ?
			WHERE id = ? AND state = 'running'`, completion.State, completion.CompletedAt.UTC(),
			outcome.requested, outcome.started, outcome.succeeded, outcome.failed,
			outcome.suppressed, outcome.rejected,
			failureClass, safeMessage, runID)
		if err != nil {
			return fmt.Errorf("complete person enrichment run: %w", err)
		}
		rows, err := result.RowsAffected()
		if err != nil || rows != 1 {
			return ErrRunNotTerminal
		}
		return nil
	})
}

func scanDurableRun(row dbcore.Scanner) (*personenrichment.DurableRun, error) {
	var run personenrichment.DurableRun
	var requestedAt sqliteutil.NullableTimestamp
	if err := row.Scan(&run.ID, &run.Kind, &run.RequestedBy, &run.State, &requestedAt); err != nil {
		return nil, err
	}
	if !requestedAt.Valid {
		return nil, errors.New("person enrichment run has invalid requested_at")
	}
	run.RequestedAt = requestedAt.Time
	return &run, nil
}
