package sweep_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/testutil/brieftest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestCommitmentSettlementDuringLeaseTakeover(t *testing.T) {
	t.Run("settlement waits for day without holding run", func(t *testing.T) { testCommitmentTakeover(t, false) })
	t.Run("daily charge commits while takeover and history wait on run", func(t *testing.T) { testCommitmentTakeover(t, true) })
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
	// Leave the first attempt without a pending batch, so takeover can
	// reach its run without first charging the second attempt's day.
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

	// Hold the contested row independently of either writer. Both
	// writers must reach the same row before the gate opens.
	block, key := `SELECT pg_backend_pid() FROM person_sweep_daily_usage WHERE utc_day = $1 FOR UPDATE`, call.UTCDate
	table := "person_sweep_daily_usage"
	if multiple {
		// Let takeover check the attempt's foreign key before updating its run.
		block, key = `SELECT pg_backend_pid() FROM person_sweep_runs WHERE id = $1 FOR NO KEY UPDATE`, f.RunID
		table = "person_sweep_runs"
	}
	gate, err := db.BeginTx(ctx, nil)
	require.NoError(err)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer func() { _ = gate.Rollback() }()
	var pid int
	require.NoError(gate.QueryRowContext(ctx, block, key).Scan(&pid))
	var lease *peoplesweep.Lease
	var claimErr, settleErr error
	claim := func() {
		lease, claimErr = f.Work.ClaimPersonSweep(ctx, peoplesweep.ClaimRequest{
			WorkerID: "successor", PersonID: f.PersonID, LeaseDuration: time.Minute,
		})
	}
	settle := func() { settleErr = f.Store.SettleCommitmentRunBudget(ctx, call, call.Estimate) }

	var locked string
	if multiple {
		workers.Go(claim)
		claimPID := storetest.WaitForPostgreSQLBlockedPID(ctx, t, f.Store, pid, table, "takeover did not reach run")
		workers.Go(settle)
		// Both updates can wait directly on the gate. A takeover that
		// prelocks the run can instead block the settlement itself.
		require.Eventually(func() bool {
			var waiting bool
			err := db.QueryRowContext(ctx, `SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE pid <> $1 AND POSITION('person_sweep_runs' IN query) > 0
				  AND ($1 = ANY(pg_blocking_pids(pid)) OR $2 = ANY(pg_blocking_pids(pid)))
			)`, claimPID, pid).Scan(&waiting)
			return err == nil && waiting
		}, 5*time.Second, 10*time.Millisecond, "settlement did not reach the run")
		// The daily charge is already committed while the run update waits.
		require.NoError(db.QueryRowContext(ctx, `SELECT utc_day FROM person_sweep_daily_usage
			WHERE utc_day = $1 AND actual_requests = 1 FOR UPDATE NOWAIT`, call.UTCDate).Scan(&locked))
	} else {
		workers.Go(settle)
		settlePID := storetest.WaitForPostgreSQLBlockedPID(ctx, t, f.Store, pid, table, "settlement did not reach day")
		require.NoError(db.QueryRowContext(ctx, `SELECT id FROM person_sweep_runs
			WHERE id = $1 FOR UPDATE NOWAIT`, f.RunID).Scan(&locked))
		workers.Go(claim)
		storetest.WaitForPostgreSQLBlockedPID(ctx, t, f.Store, settlePID, table, "takeover did not queue behind settlement")
	}
	require.NoError(gate.Rollback())
	workers.Wait()
	require.NoError(claimErr)
	require.NotNil(lease)
	require.NoError(settleErr)
	var reserved, daily, run int
	require.NoError(db.QueryRowContext(ctx, `SELECT d.reserved_requests, d.actual_requests, r.actual_requests
		FROM person_sweep_daily_usage d CROSS JOIN person_sweep_runs r
		WHERE d.utc_day = $1 AND r.id = $2`, call.UTCDate, f.RunID).Scan(&reserved, &daily, &run))
	require.Zero(reserved)
	require.Equal(1, daily)
	require.Equal(1, run)
}
