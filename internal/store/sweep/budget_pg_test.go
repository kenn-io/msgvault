package sweep_test

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/testutil/brieftest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestPersonSweepPostgreSQLMarkStartedSurvivesReclaimLockCycle(t *testing.T) {
	t.Run("mark waits for work without holding the attempt", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := brieftest.NewSweepBudget(t, "pg-deadlock-retry")
		if !f.Store.IsPostgreSQL() {
			t.Skip("PostgreSQL-only mark/reclaim deadlock regression")
		}
		reservation, err := f.Work.ReservePersonSweepBudget(t.Context(),
			sweepReservation(f, 0, 100, "provider-fingerprint", generousSweepBudget()))
		requirements.NoError(err)

		writeErr := markBehindSweepWorkLock(t.Context(), t, f, func() error {
			return f.Work.MarkPersonSweepBudgetStarted(t.Context(), reservation,
				brieftest.SweepAttemptLease(f))
		})
		requirements.NoError(writeErr)

		var status string
		requirements.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
			SELECT status FROM person_sweep_batches
			WHERE attempt_id = ? AND batch_ordinal = 0 AND call_ordinal = 0`),
			f.AttemptID).Scan(&status))
		checks.Equal("running", status)
	})

	t.Run("mark reports lease lost after takeover", func(t *testing.T) {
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

		// Pause takeover at the daily row. It must already hold the attempt,
		// and a stale mark must wait on work before asking for the attempt.
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		gate, err := f.Store.DB().BeginTx(ctx, nil)
		requirements.NoError(err)
		var workers sync.WaitGroup
		defer workers.Wait()
		defer func() { _ = gate.Rollback() }()
		var pid int
		requirements.NoError(gate.QueryRowContext(ctx,
			`SELECT pg_backend_pid() FROM person_sweep_daily_usage WHERE utc_day = $1 FOR UPDATE`,
			testSweepUTCDate).Scan(&pid))
		var reclaimed *peoplesweep.Lease
		var claimErr, markErr error
		workers.Go(func() {
			reclaimed, claimErr = f.Work.ClaimPersonSweep(ctx, peoplesweep.ClaimRequest{
				WorkerID: "reclaim-worker", LeaseDuration: time.Minute,
			})
		})
		claimPID := storetest.WaitForPostgreSQLBlockedPID(ctx, t, f.Store, pid,
			"person_sweep_daily_usage", "takeover did not reach daily usage")
		var locked string
		err = f.Store.DB().QueryRowContext(ctx,
			`SELECT id FROM person_sweep_attempts WHERE id = $1 FOR UPDATE SKIP LOCKED`,
			f.AttemptID).Scan(&locked)
		requirements.ErrorIs(err, sql.ErrNoRows)
		workers.Go(func() {
			markErr = f.Work.MarkPersonSweepBudgetStarted(ctx, reservation, staleLease)
		})
		storetest.WaitForPostgreSQLBlockedPID(ctx, t, f.Store, claimPID,
			"person_sweep_work", "mark did not wait for takeover")
		requirements.NoError(gate.Rollback())
		workers.Wait()
		requirements.NoError(claimErr, "the reclaim must finish")
		requirements.NotNil(reclaimed)
		checks.Equal(f.PersonID, reclaimed.PersonID)
		requirements.ErrorIs(markErr, peoplesweep.ErrLeaseLost,
			"the mark must converge to the typed error after the reclaim commits")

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

func markBehindSweepWorkLock(
	ctx context.Context, t *testing.T, f brieftest.SweepBudget, mark func() error,
) error {
	t.Helper()
	requirements := require.New(t)
	blocker, err := f.Store.DB().BeginTx(ctx, nil)
	requirements.NoError(err)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer func() { _ = blocker.Rollback() }()
	var pid int
	requirements.NoError(blocker.QueryRowContext(ctx,
		`SELECT pg_backend_pid() FROM person_sweep_work WHERE person_id = $1 FOR UPDATE`,
		f.PersonID).Scan(&pid))

	var markErr error
	workers.Go(func() { markErr = mark() })
	storetest.WaitForPostgreSQLBlockedPID(ctx, t, f.Store, pid, "person_sweep_work", "mark did not wait for work")
	// A claim holding work must still be able to lock the attempt immediately.
	_, lockErr := blocker.ExecContext(ctx,
		`SELECT id FROM person_sweep_attempts WHERE id = $1 FOR UPDATE NOWAIT`, f.AttemptID)
	requirements.NoError(blocker.Rollback())
	workers.Wait()
	requirements.NoError(lockErr)
	return markErr
}
