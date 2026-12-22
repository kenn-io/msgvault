package store_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
)

func TestReserveCommitmentBudgetCountsTheRestOfTheRun(t *testing.T) {
	require := require.New(t)
	f := newPersonSweepBudgetFixture(t, "promises")
	budget := generousSweepBudget()
	_, err := f.store.ReservePersonSweepBudget(t.Context(), sweepReservation(f, 0, 100, "provider-fingerprint", budget))
	require.NoError(err)
	reserve := func(personID int64, budget peoplesweep.BudgetConfig) error {
		return f.store.ReserveCommitmentBudget(t.Context(), peoplesweep.CommitmentReservation{
			RunID: f.runID, PersonID: personID, UTCDate: testSweepUTCDate, Budget: budget,
			Estimate: peoplesweep.Usage{Requests: 1, InputTokens: 1, OutputTokens: 1},
		})
	}

	onePerPerson := budget
	onePerPerson.MaxRequestsPerPerson = 1
	require.ErrorIs(reserve(f.personID, onePerPerson), peoplesweep.ErrPersonBudgetExceeded)
	require.NoError(reserve(f.personID+1, onePerPerson), "another person still has room")

	tooSmall := budget
	tooSmall.MaxInputTokensPerPerson = 0
	require.ErrorIs(reserve(f.personID+1, tooSmall), peoplesweep.ErrPersonBudgetExceeded,
		"a call larger than one person's share says nothing about the run")

	onePerRun := budget
	onePerRun.MaxRequestsPerRun = 1
	err = reserve(f.personID+1, onePerRun)
	require.ErrorIs(err, peoplesweep.ErrBudgetExceeded)
	require.NotErrorIs(err, peoplesweep.ErrPersonBudgetExceeded)

	twoPerDay := budget
	twoPerDay.MaxRequestsPerDay = 2
	err = reserve(f.personID+1, twoPerDay)
	require.ErrorIs(err, peoplesweep.ErrBudgetExceeded)
	require.NotErrorIs(err, peoplesweep.ErrPersonBudgetExceeded)
}
