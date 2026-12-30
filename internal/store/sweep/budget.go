package sweep

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/sweep/ledger"
)

func (s *Store) StartPersonSweepRun(
	ctx context.Context, input peoplesweep.StartRun,
) (peoplesweep.Run, error) {
	if err := validatePersonSweepStartRun(input); err != nil {
		return peoplesweep.Run{}, err
	}
	_, err := s.db.ExecContext(ctx, s.db.Rebind(`
		INSERT INTO person_sweep_runs
			(id, kind, mode, status, program_fingerprint, catalog_fingerprint,
			 provider_fingerprint, started_at)
		VALUES (?, ?, ?, 'running', ?, ?, ?, ?)`), input.ID, input.Kind, input.Mode,
		input.ProgramFingerprint, input.CatalogFingerprint, input.ProviderFingerprint,
		s.owner.TimestampParam(input.StartedAt))
	if err != nil {
		return peoplesweep.Run{}, fmt.Errorf("start person sweep run: %w", err)
	}
	return peoplesweep.Run{StartRun: input, Status: peoplesweep.RunRunning}, nil
}

func validatePersonSweepStartRun(input peoplesweep.StartRun) error {
	if strings.TrimSpace(input.ID) == "" || strings.TrimSpace(input.ProgramFingerprint) == "" ||
		strings.TrimSpace(input.CatalogFingerprint) == "" ||
		strings.TrimSpace(input.ProviderFingerprint) == "" || input.StartedAt.IsZero() {
		return errors.New("start person sweep run: complete identity and start time are required")
	}
	if input.Kind != peoplesweep.RunScheduled && input.Kind != peoplesweep.RunManual {
		return errors.New("start person sweep run: invalid kind")
	}
	if !validPersonSweepRunMode(input.Mode) {
		return errors.New("start person sweep run: invalid mode")
	}
	return nil
}

func (s *Store) FinishPersonSweepRun(
	ctx context.Context, runID string, status peoplesweep.RunStatus, completedAt time.Time,
) error {
	if strings.TrimSpace(runID) == "" || completedAt.IsZero() ||
		(status != peoplesweep.RunSucceeded && status != peoplesweep.RunPartial &&
			status != peoplesweep.RunFailed) {
		return errors.New("finish person sweep run: valid ID, terminal status, and time are required")
	}
	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := ledger.LockRun(ctx, tx, runID); err != nil {
			return err
		}
		var durableStatus peoplesweep.RunStatus
		if err := tx.QueryRowContext(ctx,
			`SELECT status FROM person_sweep_runs WHERE id = ?`, runID).Scan(&durableStatus); err != nil {
			return fmt.Errorf("load person sweep run status: %w", err)
		}
		if durableStatus != peoplesweep.RunRunning {
			if durableStatus != status {
				return errors.New("finish person sweep run: terminal status replay mismatch")
			}
			var reclaimed int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM person_sweep_attempts
				WHERE run_id = ? AND failure_class = ?`, runID,
				peoplesweep.FailureLeaseLost).Scan(&reclaimed); err != nil {
				return fmt.Errorf("check reclaimed person sweep run: %w", err)
			}
			if reclaimed > 0 {
				return nil
			}
			var exact int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM person_sweep_runs
				WHERE id = ? AND completed_at = ?`, runID,
				s.owner.TimestampParam(completedAt)).Scan(&exact); err != nil {
				return fmt.Errorf("verify person sweep run completion replay: %w", err)
			}
			if exact != 1 {
				return errors.New("finish person sweep run: terminal completion time replay mismatch")
			}
			return nil
		}
		var activeAttempts int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM person_sweep_attempts
			WHERE run_id = ? AND status = 'running'`, runID).Scan(&activeAttempts); err != nil {
			return fmt.Errorf("count active person sweep attempts: %w", err)
		}
		if activeAttempts != 0 {
			return errors.New("finish person sweep run: running attempts remain")
		}
		var activeBatches int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*)
			FROM person_sweep_batches b
			JOIN person_sweep_attempts a ON a.id = b.attempt_id
			WHERE a.run_id = ? AND b.status IN ('reserved', 'running')`, runID).Scan(&activeBatches); err != nil {
			return fmt.Errorf("count active person sweep batches: %w", err)
		}
		if activeBatches != 0 {
			return errors.New("finish person sweep run: nonterminal batches remain")
		}
		_, err := tx.ExecContext(ctx, `UPDATE person_sweep_runs
			SET status = ?, completed_at = ? WHERE id = ? AND status = 'running'`, status,
			s.owner.TimestampParam(completedAt), runID)
		return err
	})
	if err != nil {
		return fmt.Errorf("finish person sweep run: %w", err)
	}
	return nil
}

func (s *Store) StartPersonSweepAttempt(
	ctx context.Context, input peoplesweep.StartAttempt,
) error {
	if strings.TrimSpace(input.ID) == "" || strings.TrimSpace(input.RunID) == "" ||
		input.PersonID <= 0 || input.LeaseFence < 0 || input.StartedAt.IsZero() ||
		!validPersonSweepRunMode(input.Mode) || len(input.CursorEnvelope) == 0 {
		return errors.New("start person sweep attempt: complete valid input is required")
	}
	envelope, err := json.Marshal(input.CursorEnvelope, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("start person sweep attempt: encode cursor envelope: %w", err)
	}
	digest := sha256.Sum256(envelope)
	if input.EnvelopeHash != hex.EncodeToString(digest[:]) {
		return errors.New("start person sweep attempt: cursor envelope hash mismatch")
	}
	err = s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		var program, catalog, provider string
		var runMode peoplesweep.RunMode
		var runStatus peoplesweep.RunStatus
		query := `SELECT mode, status, program_fingerprint, catalog_fingerprint,
		                 provider_fingerprint FROM person_sweep_runs WHERE id = ?`
		if s.db.IsPostgreSQL() {
			query += " FOR UPDATE"
		} else if _, lockErr := tx.ExecContext(ctx,
			`UPDATE person_sweep_runs SET id = id WHERE id = ?`, input.RunID); lockErr != nil {
			return fmt.Errorf("lock person sweep run: %w", lockErr)
		}
		if scanErr := tx.QueryRowContext(ctx, query, input.RunID).Scan(
			&runMode, &runStatus, &program, &catalog, &provider); scanErr != nil {
			return fmt.Errorf("load person sweep run: %w", scanErr)
		}
		if runStatus != peoplesweep.RunRunning || runMode != input.Mode {
			return errors.New("start person sweep attempt: run is not compatible and running")
		}
		for _, cursor := range input.CursorEnvelope {
			if keyErr := validatePersonSweepCursorKey(cursor.Key); keyErr != nil {
				return fmt.Errorf("validate person sweep attempt cursor: %w", keyErr)
			}
			if cursor.Key.PersonID != input.PersonID ||
				cursor.Key.ProgramFingerprint != program ||
				cursor.Key.CatalogFingerprint != catalog {
				return errors.New("start person sweep attempt: cursor identity mismatch")
			}
		}
		_, insertErr := tx.ExecContext(ctx, `
			INSERT INTO person_sweep_attempts
				(id, run_id, person_id, lease_fence, mode, status,
				 cursor_envelope_json, envelope_hash, program_fingerprint,
				 catalog_fingerprint, provider_fingerprint, started_at, decision_count, projected_write_count)
			VALUES (?, ?, ?, ?, ?, 'running', ?, ?, ?, ?, ?, ?, ?, ?)`, input.ID,
			input.RunID, input.PersonID, input.LeaseFence, input.Mode, string(envelope),
			input.EnvelopeHash, program, catalog, provider,
			s.owner.TimestampParam(input.StartedAt), input.Recheck.DecisionRowsInserted, input.Recheck.ProjectionRowsWritten)
		if insertErr != nil {
			return fmt.Errorf("insert person sweep attempt: %w", insertErr)
		}
		_, updateErr := tx.ExecContext(ctx, `
			UPDATE person_sweep_runs SET attempt_count = attempt_count + 1 WHERE id = ?`, input.RunID)
		return updateErr
	})
	if err != nil {
		return fmt.Errorf("start person sweep attempt: %w", err)
	}
	return nil
}

// RebindPersonSweepAttempt updates an unstarted extraction attempt after the
// worker narrows its cursor envelope to a source lane that fits the request
// budget. Status-only evidence generations do not advance these cursors.
func (s *Store) RebindPersonSweepAttempt(
	ctx context.Context, lease peoplesweep.Lease, attemptID string,
	cursors []peoplesweep.GenerationCursor,
) error {
	if lease.PersonID <= 0 || strings.TrimSpace(lease.WorkerID) == "" || lease.Fence < 0 ||
		strings.TrimSpace(attemptID) == "" || len(cursors) == 0 {
		return errors.New("rebind person sweep attempt requires a lease, attempt, and cursor envelope")
	}
	envelope, err := json.Marshal(cursors, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("rebind person sweep attempt: encode cursor envelope: %w", err)
	}
	digest := sha256.Sum256(envelope)
	envelopeHash := hex.EncodeToString(digest[:])
	for _, cursor := range cursors {
		if err := validatePersonSweepCursorKey(cursor.Key); err != nil {
			return fmt.Errorf("rebind person sweep attempt cursor: %w", err)
		}
		if cursor.Key.PersonID != lease.PersonID {
			return errors.New("rebind person sweep attempt cursor belongs to another person")
		}
	}

	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		attempt, err := ledger.LockAttempt(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		if attempt.PersonID != lease.PersonID || attempt.LeaseFence != lease.Fence ||
			attempt.Status != peoplesweep.AttemptRunning {
			return peoplesweep.ErrLeaseLost
		}
		if err := ledger.RequireRunningRun(ctx, tx, attempt.RunID); err != nil {
			return err
		}
		var program, catalog string
		if err := tx.QueryRowContext(ctx, `SELECT program_fingerprint, catalog_fingerprint
			FROM person_sweep_runs WHERE id = ?`, attempt.RunID).Scan(&program, &catalog); err != nil {
			return fmt.Errorf("load person sweep attempt fingerprints: %w", err)
		}
		for _, cursor := range cursors {
			if cursor.Key.ProgramFingerprint != program || cursor.Key.CatalogFingerprint != catalog {
				return errors.New("rebind person sweep attempt cursor has a different run fingerprint")
			}
		}
		batches, err := ledger.ListCoordinates(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		if len(batches) != 0 {
			return errors.New("rebind person sweep attempt requires no provider reservations")
		}
		current, err := ledger.LockUsageThenWork(ctx, tx, attemptID, nil, lease)
		if err != nil {
			return err
		}
		if !current {
			return peoplesweep.ErrLeaseLost
		}
		result, err := tx.ExecContext(ctx, `UPDATE person_sweep_attempts
			SET cursor_envelope_json = ?, envelope_hash = ?
			WHERE id = ? AND status = 'running' AND lease_fence = ?`,
			string(envelope), envelopeHash, attemptID, lease.Fence)
		if err != nil {
			return fmt.Errorf("update person sweep attempt cursor envelope: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil || changed != 1 {
			return peoplesweep.ErrLeaseLost
		}
		return nil
	})
}

func validPersonSweepRunMode(mode peoplesweep.RunMode) bool {
	return mode == peoplesweep.RunIncremental || mode == peoplesweep.RunBackstop
}

func (s *Store) ReservePersonSweepBudget(
	ctx context.Context, input peoplesweep.BudgetReservationRequest,
) (peoplesweep.BudgetReservation, error) {
	if err := input.Validate(); err != nil {
		return peoplesweep.BudgetReservation{}, err
	}
	reservation := peoplesweep.BudgetReservation{ID: input.ReservationID(), Request: input}
	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		attempt, err := ledger.LockAttempt(ctx, tx, input.AttemptID)
		if err != nil {
			return err
		}
		if attempt.RunID != input.RunID || attempt.PersonID != input.PersonID ||
			attempt.ProviderFingerprint != input.ProviderFingerprint ||
			attempt.Status != peoplesweep.AttemptRunning {
			return errors.New("reserve person sweep budget: attempt identity is not current")
		}
		if err := ledger.RequireRunningRun(ctx, tx, input.RunID); err != nil {
			return err
		}
		dayToLock := input.UTCDate
		if coordinate, found, err := ledger.LoadCoordinate(ctx, tx,
			input.AttemptID, input.BatchOrdinal, input.CallOrdinal); err != nil {
			return err
		} else if found {
			dayToLock = coordinate.Day
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			INSERT INTO person_sweep_daily_usage (utc_day, updated_at)
			VALUES (?, %s) ON CONFLICT (utc_day) DO NOTHING`, s.db.Now()),
			dayToLock); err != nil {
			return fmt.Errorf("create person sweep daily usage: %w", err)
		}
		day, err := ledger.LockDailyUsage(ctx, tx, dayToLock)
		if err != nil {
			return err
		}
		if existing, found, err := ledger.LoadBatch(ctx, tx, input.AttemptID,
			input.BatchOrdinal, input.CallOrdinal, s.db.IsPostgreSQL()); err != nil {
			return err
		} else if found {
			if existing.Matches(input) && existing.Status == "reserved" {
				return nil
			}
			return errors.New("reserve person sweep budget: call coordinate already has different metadata")
		}
		if err := validatePersonSweepCallPredecessorTx(ctx, tx, input); err != nil {
			return err
		}
		personUsage, err := personSweepBudgetUsageTx(ctx, tx,
			`SELECT b.status, b.reserved_requests, b.reserved_input_tokens, b.reserved_output_tokens,
			        b.reserved_cost_micro_usd, b.actual_requests, b.actual_input_tokens,
			        b.actual_output_tokens, b.actual_cost_micro_usd
			 FROM person_sweep_batches b
			 JOIN person_sweep_attempts a ON a.id = b.attempt_id
			 WHERE a.run_id = ? AND a.person_id = ?`, input.RunID, input.PersonID)
		if err != nil {
			return fmt.Errorf("sum person sweep run-person budget: %w", err)
		}
		runUsage, err := personSweepBudgetUsageTx(ctx, tx,
			`SELECT b.status, b.reserved_requests, b.reserved_input_tokens,
			        b.reserved_output_tokens, b.reserved_cost_micro_usd,
			        b.actual_requests, b.actual_input_tokens, b.actual_output_tokens,
			        b.actual_cost_micro_usd
			 FROM person_sweep_batches b
			 JOIN person_sweep_attempts a ON a.id = b.attempt_id WHERE a.run_id = ?`, input.RunID)
		if err != nil {
			return fmt.Errorf("sum person sweep run budget: %w", err)
		}
		estimate := peoplesweep.Usage{Requests: input.EstimatedRequests,
			InputTokens: input.EstimatedInputTokens, OutputTokens: input.EstimatedOutputTokens,
			EstimatedCostMicroUSD: input.EstimatedCostMicroUSD}
		if err := input.Budget.CheckReservation(personUsage, runUsage, day, estimate); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, fmt.Sprintf(`
			INSERT INTO person_sweep_batches
				(attempt_id, batch_ordinal, call_ordinal, purpose, utc_day,
				 reservation_id, budget_fingerprint,
				 input_hash, item_count, status,
				 reserved_requests, reserved_input_tokens, reserved_output_tokens,
				 reserved_cost_micro_usd, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'reserved', ?, ?, ?, ?, %s)`, s.db.Now()),
			input.AttemptID, input.BatchOrdinal, input.CallOrdinal, input.Purpose,
			input.UTCDate, reservation.ID,
			input.Budget.Fingerprint(), input.InputHash,
			input.ItemCount, input.EstimatedRequests, input.EstimatedInputTokens,
			input.EstimatedOutputTokens, input.EstimatedCostMicroUSD)
		if err != nil {
			return fmt.Errorf("insert person sweep budget reservation: %w", err)
		}
		_, err = tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE person_sweep_daily_usage
			SET reserved_requests = reserved_requests + ?,
			    reserved_input_tokens = reserved_input_tokens + ?,
			    reserved_output_tokens = reserved_output_tokens + ?,
			    reserved_cost_micro_usd = reserved_cost_micro_usd + ?,
			    updated_at = %s WHERE utc_day = ?`, s.db.Now()),
			input.EstimatedRequests, input.EstimatedInputTokens,
			input.EstimatedOutputTokens, input.EstimatedCostMicroUSD, input.UTCDate)
		return err
	})
	if err != nil {
		return peoplesweep.BudgetReservation{}, fmt.Errorf("reserve person sweep budget: %w", err)
	}
	return reservation, nil
}

func personSweepBudgetUsageTx(
	ctx context.Context, tx dbcore.BoundTx, query string, args ...any,
) (peoplesweep.Usage, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return peoplesweep.Usage{}, err
	}
	defer func() { _ = rows.Close() }()
	var total peoplesweep.Usage
	for rows.Next() {
		var status string
		var reserved, actual peoplesweep.Usage
		if err := rows.Scan(&status, &reserved.Requests, &reserved.InputTokens,
			&reserved.OutputTokens, &reserved.EstimatedCostMicroUSD, &actual.Requests,
			&actual.InputTokens, &actual.OutputTokens, &actual.EstimatedCostMicroUSD); err != nil {
			return peoplesweep.Usage{}, err
		}
		if status == "reserved" || status == ledger.BatchRunning {
			actual = reserved
		}
		var addErr error
		total, addErr = total.Add(actual)
		if addErr != nil {
			return peoplesweep.Usage{}, addErr
		}
	}
	return total, rows.Err()
}

func validatePersonSweepCallPredecessorTx(
	ctx context.Context,
	tx dbcore.BoundTx,
	input peoplesweep.BudgetReservationRequest,
) error {
	if input.CallOrdinal == 1 {
		lead, found, err := ledger.LoadBatch(
			ctx, tx, input.AttemptID, input.BatchOrdinal, 0, false)
		if err != nil {
			return err
		}
		if !found {
			return errors.New("reserve person sweep budget: repair call requires a started lead call")
		}
		repairPurpose, _ := ledger.RepairPurpose(lead.Purpose)
		if repairPurpose != input.Purpose ||
			(lead.Status != ledger.BatchRunning && lead.Status != "succeeded") {
			return errors.New("reserve person sweep budget: repair call requires a started lead call of the same kind")
		}
		return nil
	}
	if input.BatchOrdinal == 0 {
		return nil
	}
	// A brief batch closes the attempt, so every lead call — extraction or
	// brief — must follow an extraction batch. That admits at most one brief
	// and keeps its ordinal above every extraction ordinal in the attempt.
	previous, found, err := ledger.LoadBatch(
		ctx, tx, input.AttemptID, input.BatchOrdinal-1, 0, false)
	if err != nil {
		return err
	}
	if !found || previous.Purpose != peoplesweep.ProviderCallPurposePrimary {
		return errors.New("reserve person sweep budget: primary batch ordinal has a gap")
	}
	return nil
}

func (s *Store) ReleasePersonSweepBudget(
	ctx context.Context, reservation peoplesweep.BudgetReservation,
) error {
	if reservation.ID != reservation.Request.ReservationID() {
		return errors.New("release person sweep budget: reservation identity mismatch")
	}
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		attempt, err := ledger.LockAttempt(ctx, tx, reservation.Request.AttemptID)
		if err != nil {
			return err
		}
		if attempt.RunID != reservation.Request.RunID ||
			attempt.PersonID != reservation.Request.PersonID ||
			attempt.ProviderFingerprint != reservation.Request.ProviderFingerprint {
			return errors.New("release person sweep budget: attempt identity mismatch")
		}
		if err := ledger.LockRun(ctx, tx, attempt.RunID); err != nil {
			return err
		}
		coordinate, found, err := ledger.LoadCoordinate(ctx, tx,
			reservation.Request.AttemptID, reservation.Request.BatchOrdinal,
			reservation.Request.CallOrdinal)
		if err != nil {
			return err
		}
		if !found {
			return errors.New("release person sweep budget: reservation is missing")
		}
		if _, err := ledger.LockDailyUsage(ctx, tx, coordinate.Day); err != nil {
			return err
		}
		batch, found, err := ledger.LoadBatch(ctx, tx, reservation.Request.AttemptID,
			reservation.Request.BatchOrdinal, reservation.Request.CallOrdinal, s.db.IsPostgreSQL())
		if err != nil {
			return err
		}
		if !found || !batch.Matches(reservation.Request) {
			return errors.New("release person sweep budget: reservation is not authentic")
		}
		if batch.Status == ledger.BatchCancelled {
			return nil
		}
		if batch.Status != "reserved" {
			return errors.New("release person sweep budget: provider work already started")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_sweep_batches
			SET status = 'cancelled', completed_at = ?
			WHERE attempt_id = ? AND batch_ordinal = ? AND call_ordinal = ?`,
			s.owner.TimestampParam(time.Now().UTC()), reservation.Request.AttemptID,
			reservation.Request.BatchOrdinal, reservation.Request.CallOrdinal); err != nil {
			return err
		}
		return ledger.AdjustDailyUsage(ctx, tx, batch.Day, batch.Reserved.Negate(),
			peoplesweep.Usage{})
	})
}

// MarkPersonSweepBudgetStarted closes the only release-before-network window.
// The worker calls it immediately before sending the immutable reserved bytes. The
// reserved-to-running transition is fenced: the caller must still own a live
// lease on the person_sweep_work row, and the work row is locked in the same
// transaction (usage -> batch -> work lock order) so a concurrent reclaim can
// never slip between lease validation and the batch transition.
//
// That lock order is the reverse of ClaimPersonSweep's reclaim (work first,
// then attempt, batch, and daily usage), so PostgreSQL's deadlock detector can
// abort the mark with 40P01 while a successor claims the same person. The
// whole transaction therefore runs under the bounded busy-write retry policy:
// a deadlock victim restarts from a fresh transaction and converges to either
// success or the typed ErrLeaseLost once the winning side has committed. The
// lock order itself is preserved — it is what keeps the lease fence atomic
// against Apply and Finalize.
func (s *Store) MarkPersonSweepBudgetStarted(
	ctx context.Context, reservation peoplesweep.BudgetReservation, lease peoplesweep.Lease,
) error {
	if reservation.ID != reservation.Request.ReservationID() {
		return errors.New("mark person sweep budget started: reservation identity mismatch")
	}
	if lease.PersonID != reservation.Request.PersonID {
		return fmt.Errorf("mark person sweep budget started: %w", peoplesweep.ErrLeaseLost)
	}
	return s.db.RetryBusy(ctx, "mark person sweep budget started",
		func() error { return s.markPersonSweepBudgetStartedOnce(ctx, reservation, lease) })
}

func (s *Store) markPersonSweepBudgetStartedOnce(
	ctx context.Context, reservation peoplesweep.BudgetReservation, lease peoplesweep.Lease,
) error {
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		attempt, err := ledger.LockAttempt(ctx, tx, reservation.Request.AttemptID)
		if err != nil {
			return err
		}
		if attempt.RunID != reservation.Request.RunID ||
			attempt.PersonID != reservation.Request.PersonID ||
			attempt.ProviderFingerprint != reservation.Request.ProviderFingerprint {
			return errors.New("mark person sweep budget started: attempt identity is not current")
		}
		if attempt.Status != peoplesweep.AttemptRunning {
			// A terminal attempt means the reclaim (or this worker's own
			// finalize/apply) already ended the lease's work — most often what a
			// deadlock-aborted mark observes on its retry once the reclaim commits.
			return fmt.Errorf("mark person sweep budget started: %w", peoplesweep.ErrLeaseLost)
		}
		if err := ledger.RequireRunningRun(ctx, tx, attempt.RunID); err != nil {
			return err
		}
		coordinate, found, err := ledger.LoadCoordinate(ctx, tx,
			reservation.Request.AttemptID, reservation.Request.BatchOrdinal,
			reservation.Request.CallOrdinal)
		if err != nil {
			return err
		}
		if !found {
			return errors.New("mark person sweep budget started: reservation is missing")
		}
		if _, err := ledger.LockDailyUsage(ctx, tx, coordinate.Day); err != nil {
			return err
		}
		batch, found, err := ledger.LoadBatch(ctx, tx,
			reservation.Request.AttemptID, reservation.Request.BatchOrdinal,
			reservation.Request.CallOrdinal, s.db.IsPostgreSQL())
		if err != nil {
			return err
		}
		if !found || !batch.Matches(reservation.Request) {
			return errors.New("mark person sweep budget started: reservation is not authentic")
		}
		current, err := ledger.LockWork(ctx, tx, lease)
		if err != nil {
			return err
		}
		if !current {
			return fmt.Errorf("mark person sweep budget started: %w", peoplesweep.ErrLeaseLost)
		}
		if batch.Status == ledger.BatchRunning {
			return nil
		}
		if batch.Status != "reserved" {
			return errors.New("mark person sweep budget started: reservation is terminal")
		}
		_, err = tx.ExecContext(ctx, `UPDATE person_sweep_batches SET status = 'running'
			WHERE attempt_id = ? AND batch_ordinal = ? AND call_ordinal = ?`,
			reservation.Request.AttemptID, reservation.Request.BatchOrdinal,
			reservation.Request.CallOrdinal)
		return err
	})
}

func (s *Store) FinalizePersonSweepFailure(
	ctx context.Context, input peoplesweep.FailureFinalization,
) error {
	if strings.TrimSpace(input.AttemptID) == "" || input.RetryAt.IsZero() ||
		input.FinalizedAt.IsZero() || !ledger.ValidFailureClass(input.Class) {
		return errors.New("finalize person sweep failure: complete valid input is required")
	}
	reservations := append([]peoplesweep.BudgetReservation(nil), input.Reservations...)
	slices.SortFunc(reservations, func(a, b peoplesweep.BudgetReservation) int {
		if a.Request.BatchOrdinal != b.Request.BatchOrdinal {
			return a.Request.BatchOrdinal - b.Request.BatchOrdinal
		}
		return a.Request.CallOrdinal - b.Request.CallOrdinal
	})
	completed := make(map[peoplesweep.ProviderCallCoordinate]peoplesweep.CompletedUsage, len(input.Completed))
	for _, usage := range input.Completed {
		coordinate := completedUsageCoordinate(usage)
		if usage.BatchOrdinal < 0 || !peoplesweep.ValidCallCoordinate(usage.CallOrdinal, usage.Purpose) ||
			usage.Usage.InputTokens < 0 || usage.Usage.OutputTokens < 0 ||
			usage.Latency < 0 {
			return errors.New("finalize person sweep failure: invalid completed usage")
		}
		if !peoplesweep.IsSafeProviderMetadata(usage.ProviderRequestID) {
			return errors.New("finalize person sweep failure: unsafe provider request ID")
		}
		if _, duplicate := completed[coordinate]; duplicate {
			return errors.New("finalize person sweep failure: duplicate completed call")
		}
		completed[coordinate] = usage
	}
	seen := make(map[peoplesweep.ProviderCallCoordinate]struct{}, len(reservations))
	for _, reservation := range reservations {
		if reservation.Request.AttemptID != input.AttemptID ||
			reservation.ID != reservation.Request.ReservationID() {
			return errors.New("finalize person sweep failure: reservation identity mismatch")
		}
		coordinate := reservationCoordinate(reservation.Request)
		if _, duplicate := seen[coordinate]; duplicate {
			return errors.New("finalize person sweep failure: duplicate reservation")
		}
		seen[coordinate] = struct{}{}
	}
	for coordinate := range completed {
		if _, ok := seen[coordinate]; !ok {
			return errors.New("finalize person sweep failure: completed call has no reservation")
		}
	}

	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		attempt, err := ledger.LockAttempt(ctx, tx, input.AttemptID)
		if err != nil {
			return err
		}
		if attempt.Status != peoplesweep.AttemptRunning && attempt.Status != peoplesweep.AttemptFailed {
			return errors.New("finalize person sweep failure: attempt is not failure-finalizable")
		}
		alreadyFinalized := attempt.Status == peoplesweep.AttemptFailed
		if input.Lease.PersonID != attempt.PersonID || input.Lease.Fence != attempt.LeaseFence {
			return errors.New("finalize person sweep failure: lease does not match durable attempt")
		}
		if alreadyFinalized && attempt.FailureClass != input.Class {
			// The successor's claim finalized this attempt when it took the
			// lease over, so the worker lost the lease, whatever stopped it.
			if attempt.FailureClass == peoplesweep.FailureLeaseLost {
				return peoplesweep.ErrLeaseLost
			}
			return errors.New("finalize person sweep failure: terminal failure class mismatch")
		}
		if err := ledger.LockRun(ctx, tx, attempt.RunID); err != nil {
			return err
		}
		for _, reservation := range reservations {
			if reservation.Request.RunID != attempt.RunID ||
				reservation.Request.PersonID != attempt.PersonID ||
				reservation.Request.ProviderFingerprint != attempt.ProviderFingerprint {
				return errors.New("finalize person sweep failure: reservation attempt identity mismatch")
			}
		}
		durableBatches, err := ledger.ListCoordinates(ctx, tx, input.AttemptID)
		if err != nil {
			return err
		}
		if len(durableBatches) != len(seen) {
			return errors.New("finalize person sweep failure: reservations do not cover every durable call")
		}
		if err := ledger.ValidateCoordinates(durableBatches); err != nil {
			return fmt.Errorf("finalize person sweep failure: %w", err)
		}
		for _, call := range durableBatches {
			if _, covered := seen[call.ProviderCoordinate()]; !covered {
				return errors.New("finalize person sweep failure: reservations do not cover every durable call")
			}
		}
		current, err := ledger.LockUsageThenWork(
			ctx, tx, input.AttemptID, durableBatches, input.Lease)
		if err != nil {
			return err
		}
		// A still-running attempt requires a current lease: a worker whose
		// lease expired or was taken over must not terminalize batches or
		// account usage, because the successor's reclaim owns that transition.
		// A terminal attempt is a replay whose lease the original finalize
		// (or the reclaim) already released, so replay must not require lease
		// currency.
		if !current && !alreadyFinalized {
			return peoplesweep.ErrLeaseLost
		}
		for _, reservation := range reservations {
			batch, found, err := ledger.LoadBatch(ctx, tx, input.AttemptID,
				reservation.Request.BatchOrdinal, reservation.Request.CallOrdinal, s.db.IsPostgreSQL())
			if err != nil {
				return err
			}
			if !found || !batch.Matches(reservation.Request) {
				return errors.New("finalize person sweep failure: reservation is not authentic")
			}
			usage, didComplete := completed[reservationCoordinate(reservation.Request)]
			if batch.Status == "succeeded" {
				if alreadyFinalized && !didComplete {
					return errors.New("finalize person sweep failure: completed call replay is missing")
				}
				if didComplete {
					actual, actualErr := usage.AccountedUsage(batch.Reserved, reservation.Request.Budget)
					if actualErr != nil {
						return actualErr
					}
					if batch.Actual != actual || batch.RequestID != usage.ProviderRequestID ||
						batch.LatencyMS != usage.Latency.Milliseconds() {
						return errors.New("finalize person sweep failure: completed batch replay mismatch")
					}
				}
				continue
			}
			if batch.Status == ledger.BatchFailed {
				if didComplete {
					return errors.New("finalize person sweep failure: failed batch cannot become completed")
				}
				continue
			}
			if batch.Status == ledger.BatchCancelled {
				if didComplete {
					return errors.New("finalize person sweep failure: cancelled batch cannot become completed")
				}
				continue
			}
			if didComplete || batch.Status == ledger.BatchRunning {
				actual, err := usage.AccountedUsage(batch.Reserved, reservation.Request.Budget)
				if err != nil {
					return err
				}
				status := ledger.BatchFailed
				if didComplete {
					status = "succeeded"
				}
				_, err = tx.ExecContext(ctx, `UPDATE person_sweep_batches
					SET status = ?, provider_request_id = ?, actual_requests = ?,
					    actual_input_tokens = ?, actual_output_tokens = ?,
					    actual_cost_micro_usd = ?, latency_milliseconds = ?,
					    failure_class = ?, completed_at = ?
					WHERE attempt_id = ? AND batch_ordinal = ? AND call_ordinal = ?`, status,
					usage.ProviderRequestID, actual.Requests, actual.InputTokens,
					actual.OutputTokens, actual.EstimatedCostMicroUSD,
					usage.Latency.Milliseconds(), input.Class,
					s.owner.TimestampParam(input.FinalizedAt), input.AttemptID,
					reservation.Request.BatchOrdinal, reservation.Request.CallOrdinal)
				if err != nil {
					return err
				}
				if err := ledger.AdjustDailyUsage(ctx, tx, batch.Day,
					batch.Reserved.Negate(), actual); err != nil {
					return err
				}
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE person_sweep_batches
					SET status = 'cancelled', failure_class = ?, completed_at = ?
					WHERE attempt_id = ? AND batch_ordinal = ? AND call_ordinal = ?`, input.Class,
					s.owner.TimestampParam(input.FinalizedAt), input.AttemptID,
					reservation.Request.BatchOrdinal, reservation.Request.CallOrdinal)
				if err != nil {
					return err
				}
				if err := ledger.AdjustDailyUsage(ctx, tx, batch.Day,
					batch.Reserved.Negate(), peoplesweep.Usage{}); err != nil {
					return err
				}
			}
		}
		if alreadyFinalized {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_sweep_attempts
			SET status = 'failed', failure_class = ?, retry_at = ?, completed_at = ?
			WHERE id = ? AND status = 'running'`, input.Class,
			s.owner.TimestampParam(input.RetryAt), s.owner.TimestampParam(input.FinalizedAt),
			input.AttemptID); err != nil {
			return err
		}
		if err := ledger.RefreshUsage(ctx, tx, input.AttemptID, attempt.RunID); err != nil {
			return err
		}
		if input.Lease.PersonID > 0 {
			_, err = tx.ExecContext(ctx, fmt.Sprintf(`UPDATE person_sweep_work
				SET available_at = ?, attempt_count = attempt_count + 1,
				    last_failure_class = ?, lease_owner = '', lease_until = NULL,
				    updated_at = %s
				WHERE person_id = ? AND lease_owner = ? AND lease_fence = ?
				  AND lease_until > %s`, s.db.Now(), s.db.Now()),
				s.owner.TimestampParam(input.RetryAt), input.Class, input.Lease.PersonID,
				input.Lease.WorkerID, input.Lease.Fence)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("finalize person sweep failure: %w", err)
	}
	return nil
}

func reservationCoordinate(input peoplesweep.BudgetReservationRequest) peoplesweep.ProviderCallCoordinate {
	return peoplesweep.ProviderCallCoordinate{BatchOrdinal: input.BatchOrdinal,
		CallOrdinal: input.CallOrdinal, Purpose: input.Purpose}
}

func completedUsageCoordinate(input peoplesweep.CompletedUsage) peoplesweep.ProviderCallCoordinate {
	return peoplesweep.ProviderCallCoordinate{BatchOrdinal: input.BatchOrdinal,
		CallOrdinal: input.CallOrdinal, Purpose: input.Purpose}
}

// DeferPersonSweepAttempt cancels pre-provider work and releases its fenced
// lease immediately. Committed status counts survive; retry counters do not grow.
func (s *Store) DeferPersonSweepAttempt(ctx context.Context, lease peoplesweep.Lease,
	attemptID string, completedAt time.Time,
) error {
	if strings.TrimSpace(attemptID) == "" || completedAt.IsZero() {
		return errors.New("defer person sweep attempt requires an attempt and completion time")
	}
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		attempt, err := ledger.LockAttempt(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		if attempt.PersonID != lease.PersonID || attempt.LeaseFence != lease.Fence ||
			attempt.Status != peoplesweep.AttemptRunning {
			return peoplesweep.ErrLeaseLost
		}
		if err := ledger.RequireRunningRun(ctx, tx, attempt.RunID); err != nil {
			return err
		}
		batches, err := ledger.ListCoordinates(ctx, tx, attemptID)
		if err != nil {
			return err
		}
		if len(batches) != 0 {
			return errors.New("defer person sweep attempt requires no provider reservations")
		}
		current, err := ledger.LockUsageThenWork(ctx, tx, attemptID, nil, lease)
		if err != nil {
			return err
		}
		if !current {
			return peoplesweep.ErrLeaseLost
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_sweep_attempts
			SET status = 'cancelled', completed_at = ? WHERE id = ?`,
			s.owner.TimestampParam(completedAt), attemptID); err != nil {
			return fmt.Errorf("cancel deferred person sweep attempt: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE person_sweep_work
			SET available_at = %s, lease_owner = '', lease_until = NULL, updated_at = %s
			WHERE person_id = ?`, s.db.Now(), s.db.Now()), lease.PersonID); err != nil {
			return fmt.Errorf("requeue deferred person sweep attempt: %w", err)
		}
		return ledger.RefreshUsage(ctx, tx, attemptID, attempt.RunID)
	})
}
