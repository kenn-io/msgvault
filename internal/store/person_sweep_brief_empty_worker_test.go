package store_test

import (
	"go.kenn.io/msgvault/internal/store/sweep"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/testutil/brieftest"
)

func TestPersonSweepWorkerForcedBriefWithoutArchiveHistory(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := brieftest.New(t, "brief-empty-archive")
	journal := newPersonSweepJournalFixture(t, false, true)
	st := journal.store
	personID := journal.bobPersonID
	profile, err := f.Config.Profile()
	require.NoError(err)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(err)
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "test-owner")
	require.NoError(err)
	_, err = st.SetPersonBriefEnrollmentContext(t.Context(), personID, true, "test-owner", true)
	require.NoError(err)
	f.Worker.Store, f.Worker.Source, f.Worker.Sink = sweep.New(st.Core()), st, st
	f.Worker.Catalog, f.Worker.Brief, f.Worker.Archive = st, st, st
	f.Worker.Context = peoplesweep.NewContextRetriever(st)

	result, err := f.Worker.Run(t.Context(), peoplesweep.RunRequest{
		Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
		PersonID: personID, Limit: 1, Brief: peoplesweep.BriefModeForce,
	})
	require.NoError(err)
	require.Len(result.People, 1)
	assert.Equal(1, result.PeopleSucceeded)
	assert.Zero(result.People[0].BriefVersion)
	assert.Empty(result.People[0].BriefFailureClass)
	assert.Zero(result.Usage.Requests)

	var status, failure string
	var completed bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT status, failure_class, completed_at IS NOT NULL
		FROM person_sweep_attempts WHERE id = ?`), result.People[0].AttemptID).
		Scan(&status, &failure, &completed))
	assert.Equal("succeeded", status)
	assert.Empty(failure)
	assert.True(completed)
	var batches, work int
	require.NoError(st.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM person_sweep_batches`).Scan(&batches))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM person_sweep_work WHERE person_id = ?`), personID).Scan(&work))
	assert.Zero(batches)
	assert.Zero(work)
}
