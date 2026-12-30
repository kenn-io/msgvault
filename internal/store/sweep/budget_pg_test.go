package sweep_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/testutil/brieftest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestCommitmentSettlementDuringLeaseTakeover(t *testing.T) {
	t.Run("day before run", func(t *testing.T) { testCommitmentTakeover(t, false) })
	t.Run("first run before second attempt's day", func(t *testing.T) { testCommitmentTakeover(t, true) })
}

func testCommitmentTakeover(t *testing.T, multiple bool) {
	t.Helper()
	f := brieftest.NewSweepBudget(t, "commitment-takeover")
	if !f.Store.IsPostgreSQL() {
		t.Skip("PostgreSQL row locks")
	}
	require := require.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	budget := generousSweepBudget()
	// For two attempts the first has no pending batch. Takeover updates
	// its run before settling the second attempt against the same day.
	batch := f
	if multiple {
		batch.RunID = "run-later"
		batch.AttemptID = "attempt-later"
		_, err := f.Work.StartPersonSweepRun(ctx, peoplesweep.StartRun{
			ID: batch.RunID, Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
			ProgramFingerprint: "program-fingerprint", CatalogFingerprint: "catalog-fingerprint",
			ProviderFingerprint: "provider-fingerprint", StartedAt: brieftest.SweepBudgetNow(),
		})
		require.NoError(err)
		require.NoError(f.Work.StartPersonSweepAttempt(ctx, brieftest.SweepStartAttempt(t, batch.AttemptID, batch.RunID, f.PersonID, 1)))
	}
	_, err := f.Work.ReservePersonSweepBudget(ctx, sweepReservation(batch, 0, 100, "provider-fingerprint", budget))
	require.NoError(err)
	call := peoplesweep.CommitmentReservation{
		RunID: f.RunID, PersonID: f.PersonID, UTCDate: testSweepUTCDate, Budget: budget,
		Estimate: peoplesweep.Usage{Requests: 1, InputTokens: 12, OutputTokens: 3, EstimatedCostMicroUSD: 15},
	}
	require.NoError(f.Store.ReserveCommitmentBudget(ctx, call))
	db := f.Store.DB()
	_, err = db.ExecContext(ctx, `UPDATE person_sweep_work SET lease_until = '2000-01-01' WHERE person_id = $1`, f.PersonID)
	require.NoError(err)

	// Pause takeover between the two writes, then let settlement
	// reach the row that takeover already holds.
	block := `SELECT pg_backend_pid() FROM person_sweep_attempts WHERE id = $1 FOR UPDATE`
	table, waitTable := "person_sweep_attempts", "person_sweep_daily_usage"
	probe, key := `SELECT id FROM person_sweep_runs WHERE id = $1 FOR UPDATE NOWAIT`, f.RunID
	if multiple {
		block = `SELECT pg_backend_pid() FROM person_sweep_batches WHERE attempt_id = $1 FOR UPDATE`
		table, waitTable = "person_sweep_batches", "person_sweep_runs"
		probe, key = `SELECT utc_day FROM person_sweep_daily_usage WHERE utc_day = $1 AND actual_requests = 1 FOR UPDATE NOWAIT`, call.UTCDate
	}
	gate, err := db.BeginTx(ctx, nil)
	require.NoError(err)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer func() { _ = gate.Rollback() }()
	var pid int
	require.NoError(gate.QueryRowContext(ctx, block, batch.AttemptID).Scan(&pid))
	var lease *peoplesweep.Lease
	var claimErr, settleErr error
	workers.Go(func() {
		lease, claimErr = f.Work.ClaimPersonSweep(ctx, peoplesweep.ClaimRequest{
			WorkerID: "successor", PersonID: f.PersonID, LeaseDuration: time.Minute,
		})
	})
	claimPID := storetest.WaitForPostgreSQLBlockedPID(ctx, t, f.Store, pid, table, "takeover did not reach the blocked row")
	workers.Go(func() { settleErr = f.Store.SettleCommitmentRunBudget(ctx, call, call.Estimate) })
	storetest.WaitForPostgreSQLBlockedPID(ctx, t, f.Store, claimPID, waitTable, "settlement did not wait for takeover")

	// The other row must be free. In the second case the daily charge
	// must already be visible while the run update is still waiting.
	var locked string
	lockErr := db.QueryRowContext(ctx, probe, key).Scan(&locked)
	require.NoError(gate.Rollback())
	workers.Wait()
	require.NoError(claimErr)
	require.NotNil(lease)
	require.NoError(settleErr)
	require.NoError(lockErr)
	var reserved, daily, run int
	require.NoError(db.QueryRowContext(ctx, `SELECT d.reserved_requests, d.actual_requests, r.actual_requests
		FROM person_sweep_daily_usage d CROSS JOIN person_sweep_runs r
		WHERE d.utc_day = $1 AND r.id = $2`, call.UTCDate, f.RunID).Scan(&reserved, &daily, &run))
	require.Zero(reserved)
	require.Equal(1, daily)
	require.Equal(1, run)
}

// TestPersonSweepPostgreSQLMarkStartedSurvivesReclaimLockCycle regresses the
// lock-cycle deadlock between MarkPersonSweepBudgetStarted and
// ClaimPersonSweep's reclaim. The mark locks attempt -> run -> daily usage ->
// batch -> work, while the reclaim locks work -> batch -> daily usage ->
// attempt, so on PostgreSQL the two transactions can abort each other with
// 40P01. The mark must retry from a fresh transaction and converge either to
// success or to the typed peoplesweep.ErrLeaseLost.
func TestPersonSweepPostgreSQLMarkStartedSurvivesReclaimLockCycle(t *testing.T) {
	t.Run("deadlock victim marks the batch running from a fresh transaction", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := brieftest.NewSweepBudget(t, "pg-deadlock-retry")
		if !f.Store.IsPostgreSQL() {
			t.Skip("PostgreSQL-only mark/reclaim deadlock regression")
		}
		reservation, err := f.Work.ReservePersonSweepBudget(t.Context(),
			sweepReservation(f, 0, 100, "provider-fingerprint", generousSweepBudget()))
		requirements.NoError(err)

		writeErr := forcePersonSweepReclaimLockCycle(t.Context(), t, f, func() error {
			return f.Work.MarkPersonSweepBudgetStarted(t.Context(), reservation,
				brieftest.SweepAttemptLease(f))
		})
		requirements.NoError(writeErr,
			"the mark must retry the 40P01 deadlock instead of surfacing it")

		var status string
		requirements.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
			SELECT status FROM person_sweep_batches
			WHERE attempt_id = ? AND batch_ordinal = 0 AND call_ordinal = 0`),
			f.AttemptID).Scan(&status))
		checks.Equal("running", status)
	})

	t.Run("reclaim that wins the cycle converges to the typed lease-lost error", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := brieftest.NewSweepBudget(t, "pg-deadlock-reclaim")
		if !f.Store.IsPostgreSQL() {
			t.Skip("PostgreSQL-only mark/reclaim deadlock regression")
		}
		reservation, err := f.Work.ReservePersonSweepBudget(t.Context(),
			sweepReservation(f, 0, 100, "provider-fingerprint", generousSweepBudget()))
		requirements.NoError(err)
		staleLease := brieftest.SweepAttemptLease(f)
		// Expire the lease so a concurrent claim reclaims this attempt while
		// the stale worker is still marking its reserved batch started.
		_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
			UPDATE person_sweep_work SET lease_until = ? WHERE person_id = ?`),
			time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), staleLease.PersonID)
		requirements.NoError(err)

		// Park the real reclaim inside ClaimPersonSweep between its work-row
		// lock and its attempt/batch/daily finalization: a BEFORE UPDATE
		// trigger on the first abandoned-batch update waits on an advisory
		// lock this test holds.
		const advisoryKey int64 = 725043
		holder, err := f.Store.DB().Conn(t.Context())
		requirements.NoError(err)
		claimStarted := false
		markStarted := false
		claimFinished := make(chan struct{})
		markFinished := make(chan struct{})
		// Cleanup runs after t.Context() is canceled.
		t.Cleanup(func() {
			_, _ = holder.ExecContext(
				context.WithoutCancel(t.Context()),
				`SELECT pg_advisory_unlock($1)`, advisoryKey)
			if claimStarted {
				storetest.WaitForPostgreSQLTestGoroutine(t, claimFinished)
			}
			if markStarted {
				storetest.WaitForPostgreSQLTestGoroutine(t, markFinished)
			}
			_, _ = f.Store.DB().ExecContext(
				context.WithoutCancel(t.Context()),
				`DROP TRIGGER IF EXISTS park_reclaimed_batch_update ON person_sweep_batches`)
			_, _ = f.Store.DB().ExecContext(
				context.WithoutCancel(t.Context()),
				`DROP FUNCTION IF EXISTS park_reclaimed_batch_update()`)
			_ = holder.Close()
		})
		_, err = holder.ExecContext(t.Context(), `SELECT pg_advisory_lock($1)`, advisoryKey)
		requirements.NoError(err)
		_, err = f.Store.DB().ExecContext(t.Context(), fmt.Sprintf(`
			CREATE FUNCTION park_reclaimed_batch_update() RETURNS trigger AS $$
			BEGIN
				-- Keep the reclaim from choosing itself as the victim, including
				-- if the mark retries and forms another cycle. This transaction's
				-- detector is deferred beyond the test's bounded wait; the mark's
				-- detector still breaks each cycle normally.
				PERFORM set_config('deadlock_timeout', '1h', true);
				PERFORM pg_advisory_xact_lock(%d);
				RETURN NEW;
			END;
			$$ LANGUAGE plpgsql`, advisoryKey))
		requirements.NoError(err)
		_, err = f.Store.DB().ExecContext(t.Context(), `
			CREATE TRIGGER park_reclaimed_batch_update
			BEFORE UPDATE ON person_sweep_batches
			FOR EACH ROW EXECUTE FUNCTION park_reclaimed_batch_update()`)
		requirements.NoError(err)

		waitingBefore := storetest.PostgreSQLWaitingLockCount(t, f.Store)
		claimDone := make(chan *peoplesweep.Lease, 1)
		claimErrs := make(chan error, 1)
		claimStarted = true
		go func() {
			defer close(claimFinished)
			lease, claimErr := f.Work.ClaimPersonSweep(t.Context(), peoplesweep.ClaimRequest{
				WorkerID: "reclaim-worker", LeaseDuration: time.Minute,
			})
			claimDone <- lease
			claimErrs <- claimErr
		}()
		requirements.Eventually(func() bool {
			return storetest.PostgreSQLWaitingLockCount(t, f.Store) >= waitingBefore+1
		}, 5*time.Second, 10*time.Millisecond,
			"the reclaim did not park on the batch update trigger")

		markDone := make(chan error, 1)
		markStarted = true
		go func() {
			defer close(markFinished)
			markDone <- f.Work.MarkPersonSweepBudgetStarted(t.Context(),
				reservation, staleLease)
		}()
		requirements.Eventually(func() bool {
			return storetest.PostgreSQLWaitingLockCount(t, f.Store) >= waitingBefore+2
		}, 5*time.Second, 10*time.Millisecond,
			"the mark did not park behind the reclaim's batch row lock")
		_, err = holder.ExecContext(t.Context(), `SELECT pg_advisory_unlock($1)`, advisoryKey)
		requirements.NoError(err)

		var markErr error
		select {
		case markErr = <-markDone:
		case <-time.After(15 * time.Second):
			requirements.FailNow("the mark did not finish after the deadlock detector")
		}
		claimErr := <-claimErrs
		reclaimed := <-claimDone
		requirements.NoError(claimErr, "the reclaim must win the lock cycle")
		requirements.NotNil(reclaimed)
		checks.Equal(f.PersonID, reclaimed.PersonID)
		requirements.ErrorIs(markErr, peoplesweep.ErrLeaseLost,
			"the retried mark must converge to the typed error after the reclaim commits")

		var attemptStatus, attemptClass, batchStatus, workOwner string
		var workFence int64
		requirements.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
			SELECT status, failure_class FROM person_sweep_attempts WHERE id = ?`),
			f.AttemptID).Scan(&attemptStatus, &attemptClass))
		requirements.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
			SELECT status FROM person_sweep_batches
			WHERE attempt_id = ? AND batch_ordinal = 0 AND call_ordinal = 0`),
			f.AttemptID).Scan(&batchStatus))
		requirements.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
			SELECT lease_owner, lease_fence FROM person_sweep_work WHERE person_id = ?`),
			f.PersonID).Scan(&workOwner, &workFence))
		checks.Equal("failed", attemptStatus)
		checks.Equal(string(peoplesweep.FailureLeaseLost), attemptClass)
		checks.Equal("cancelled", batchStatus,
			"the stale worker must not start a batch the reclaim cancelled")
		checks.Equal("reclaim-worker", workOwner)
		checks.Equal(int64(2), workFence)
	})
}

// forcePersonSweepReclaimLockCycle closes the lock cycle a ClaimPersonSweep
// reclaim forms against a concurrent mark. A blocker transaction takes the
// person_sweep_work row first, exactly like the claim's fenced lease transfer;
// once the mark parks behind that row while holding the attempt row, the
// blocker asks for the attempt row, so PostgreSQL's deadlock detector has to
// abort one side. The blocker defers its detector, so the mark is the victim.
// The blocker releases cleanly; the mark's own outcome is returned for the
// caller to judge.
func forcePersonSweepReclaimLockCycle(
	ctx context.Context, t *testing.T, f brieftest.SweepBudget, mark func() error,
) error {
	t.Helper()
	requirements := require.New(t)
	blocker, err := f.Store.DB().BeginTx(ctx, nil)
	requirements.NoError(err)
	t.Cleanup(func() { _ = blocker.Rollback() })
	_, err = blocker.ExecContext(ctx, `SET LOCAL deadlock_timeout = '1h'`)
	requirements.NoError(err)
	var lockedPerson int64
	requirements.NoError(blocker.QueryRowContext(ctx,
		`SELECT person_id FROM person_sweep_work WHERE person_id = $1 FOR UPDATE`,
		f.PersonID).Scan(&lockedPerson))
	requirements.Equal(f.PersonID, lockedPerson)

	markDone := make(chan error, 1)
	go func() { markDone <- mark() }()
	requirements.Eventually(func() bool {
		return storetest.PostgreSQLWaitingLockCount(t, f.Store) >= 1
	}, 5*time.Second, 10*time.Millisecond, "the mark did not park behind the work row lock")

	blockerDone := make(chan error, 1)
	go func() {
		var lockedAttempt string
		lockErr := blocker.QueryRowContext(ctx,
			`SELECT id FROM person_sweep_attempts WHERE id = $1 FOR UPDATE`,
			f.AttemptID).Scan(&lockedAttempt)
		if lockErr == nil {
			lockErr = blocker.Commit()
		} else {
			_ = blocker.Rollback()
		}
		blockerDone <- lockErr
	}()

	var markErr error
	select {
	case markErr = <-markDone:
	case <-ctx.Done():
		requirements.FailNow("the mark did not finish after the deadlock detector", ctx.Err())
	}
	select {
	case err := <-blockerDone:
		requirements.NoError(err, "the blocker must release its row locks")
	case <-ctx.Done():
		requirements.FailNow("the blocker did not finish after the deadlock detector", ctx.Err())
	}
	return markErr
}
