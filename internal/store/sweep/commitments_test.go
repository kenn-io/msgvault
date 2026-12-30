package sweep_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/testutil/brieftest"
)

func TestReserveCommitmentBudgetCountsTheRestOfTheRun(t *testing.T) {
	require := require.New(t)
	f := brieftest.NewSweepBudget(t, "promises")
	budget := generousSweepBudget()
	_, err := f.Work.ReservePersonSweepBudget(t.Context(), sweepReservation(f, 0, 100, "provider-fingerprint", budget))
	require.NoError(err)
	reserve := func(personID int64, budget peoplesweep.BudgetConfig) error {
		return f.Store.ReserveCommitmentBudget(t.Context(), peoplesweep.CommitmentReservation{
			RunID: f.RunID, PersonID: personID, UTCDate: testSweepUTCDate, Budget: budget,
			Estimate: peoplesweep.Usage{Requests: 1, InputTokens: 1, OutputTokens: 1},
		})
	}

	onePerPerson := budget
	onePerPerson.MaxRequestsPerPerson = 1
	require.ErrorIs(reserve(f.PersonID, onePerPerson), peoplesweep.ErrPersonBudgetExceeded)
	require.NoError(reserve(f.PersonID+1, onePerPerson), "another person still has room")

	tooSmall := budget
	tooSmall.MaxInputTokensPerPerson = 0
	require.ErrorIs(reserve(f.PersonID+1, tooSmall), peoplesweep.ErrPersonBudgetExceeded,
		"a call larger than one person's share says nothing about the run")

	onePerRun := budget
	onePerRun.MaxRequestsPerRun = 1
	err = reserve(f.PersonID+1, onePerRun)
	require.ErrorIs(err, peoplesweep.ErrBudgetExceeded)
	require.NotErrorIs(err, peoplesweep.ErrPersonBudgetExceeded)

	twoPerDay := budget
	twoPerDay.MaxRequestsPerDay = 2
	err = reserve(f.PersonID+1, twoPerDay)
	require.ErrorIs(err, peoplesweep.ErrBudgetExceeded)
	require.NotErrorIs(err, peoplesweep.ErrPersonBudgetExceeded)
}

func TestCommitmentUsageAlongsideFactAndBrief(t *testing.T) {
	ctx := t.Context()
	require := require.New(t)
	f := brieftest.NewSweepBudget(t, "mixed")
	budget := generousSweepBudget()
	lease := brieftest.SweepAttemptLease(f)
	var batches []peoplesweep.BudgetReservation
	for i, purpose := range []string{peoplesweep.ProviderCallPurposePrimary, peoplesweep.ProviderCallPurposeBrief} {
		request := sweepReservation(f, i, 100, "provider-fingerprint", budget)
		request.Purpose = purpose
		batch, err := f.Work.ReservePersonSweepBudget(ctx, request)
		require.NoError(err)
		require.NoError(f.Work.MarkPersonSweepBudgetStarted(ctx, batch, lease))
		batches = append(batches, batch)
	}

	call := peoplesweep.CommitmentReservation{
		RunID: f.RunID, PersonID: f.PersonID, UTCDate: testSweepUTCDate, Budget: budget,
		Estimate: peoplesweep.Usage{Requests: 1, InputTokens: 12, OutputTokens: 3, EstimatedCostMicroUSD: 15},
	}
	actual := peoplesweep.Usage{Requests: 1, InputTokens: 21, OutputTokens: 7, EstimatedCostMicroUSD: 28}
	require.NoError(f.Store.ReserveCommitmentBudget(ctx, call))
	missingDay := call
	missingDay.UTCDate = "2026-08-24"
	require.Error(f.Store.SettleCommitmentRunBudget(ctx, missingDay, actual))
	require.NoError(f.Store.SettleCommitmentRunBudget(ctx, call, actual))

	// A late attempt finalization must preserve calls already settled on the run.
	require.NoError(f.Work.FinalizePersonSweepFailure(ctx, peoplesweep.FailureFinalization{
		Lease: lease, AttemptID: f.AttemptID, Class: peoplesweep.FailureTimeout, Reservations: batches,
		RetryAt: brieftest.SweepBudgetNow().Add(time.Hour), FinalizedAt: brieftest.SweepBudgetNow().Add(time.Minute),
	}))
	call.PersonUsage, call.RunUsage = actual, actual
	require.NoError(f.Store.ReserveCommitmentBudget(ctx, call))
	require.NoError(f.Store.SettleCommitmentRunBudget(ctx, call, actual))
	require.NoError(f.Work.FinishPersonSweepRun(ctx, f.RunID, peoplesweep.RunFailed, brieftest.SweepBudgetNow().Add(time.Hour)))

	runs, err := f.Work.ListPersonSweepRuns(ctx, peoplesweep.RunFilter{Limit: 1})
	require.NoError(err)
	require.Len(runs, 1)
	want := peoplesweep.Usage{Requests: 4, InputTokens: 242, OutputTokens: 214, EstimatedCostMicroUSD: 456}
	require.Equal(want, runs[0].Usage)
	var daily peoplesweep.Usage
	require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(`
		SELECT actual_requests, actual_input_tokens, actual_output_tokens, actual_cost_micro_usd
		FROM person_sweep_daily_usage WHERE utc_day = ?`), testSweepUTCDate).Scan(
		&daily.Requests, &daily.InputTokens, &daily.OutputTokens, &daily.EstimatedCostMicroUSD))
	require.Equal(want, daily)
}

func TestMissingCommitmentRunStillSettlesBudget(t *testing.T) {
	ctx := t.Context()
	f := brieftest.NewSweepBudget(t, "missing-run")
	call := peoplesweep.CommitmentReservation{RunID: f.RunID, PersonID: f.PersonID, UTCDate: testSweepUTCDate, Budget: generousSweepBudget(), Estimate: peoplesweep.Usage{Requests: 1, InputTokens: 12, OutputTokens: 3, EstimatedCostMicroUSD: 15}}
	require.NoError(t, f.Store.ReserveCommitmentBudget(ctx, call))
	call.RunID = "missing"
	require.ErrorContains(t, f.Store.SettleCommitmentRunBudget(ctx, call, call.Estimate), "sweep run is missing")
	var reserved, actual int
	require.NoError(t, f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(`SELECT reserved_requests,actual_requests
    FROM person_sweep_daily_usage WHERE utc_day = ?`), call.UTCDate).Scan(&reserved, &actual))
	require.Zero(t, reserved)
	require.Equal(t, 1, actual)
}
