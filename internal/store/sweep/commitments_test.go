package sweep_test

import (
	"testing"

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
