package carddavrepo_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
)

func TestCardDAVRetryGateRequiresPositiveAccountID(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	_, _, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), carddavfixture.ConcurrentInput("personal@example.com", "shared"))
	require.NoError(err)
	for _, accountID := range []int64{0, -1} {
		require.ErrorContains(carddavrepo.New(st.Core()).SetRetryAfter(t.Context(), time.Now().Add(time.Minute), accountID), "account ID must be positive")
		_, err := carddavrepo.New(st.Core()).GetRetryAfter(t.Context(), accountID)
		require.ErrorContains(err, "account ID must be positive")
		require.ErrorContains(carddavrepo.New(st.Core()).CheckRetryAfter(t.Context(), accountID), "account ID must be positive")
	}
	gate, err := carddavrepo.New(st.Core()).GetRetryAfter(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(err)
	assert.Nil(t, gate, "an invalid scope must not set the default account's gate")
}

func TestCardDAVSyncRunRequiresPositiveAccountID(t *testing.T) {
	st := testutil.NewTestStore(t)
	_, err := carddavrepo.New(st.Core()).StartSyncRun(t.Context(), carddavrepo.SyncRunStart{AccountID: 0, Trigger: carddavrepo.SyncTriggerManual})
	require.ErrorIs(t, err, carddavrepo.ErrSyncRunInvalid)
	runs, err := carddavrepo.New(st.Core()).ListSyncRuns(t.Context(), 25, nil, carddavrecord.AllAccounts)
	require.NoError(t, err)
	assert.Empty(t, runs, "an omitted scope must not create a default-account run")
}

func TestCardDAVMultipleAccountRunsAndRetry(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			assertions := assert.New(t)
			require := require.New(t)

			st := carddavfixture.MultiBackendStore(t, backend)
			input := carddavfixture.ConcurrentInput("personal@example.com", "shared")
			_, _, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), input)
			require.NoError(err)
			input.ConnectionName, input.Username = "work", "work@example.com"
			work, _, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), input)
			require.NoError(err)
			personalRun, err := carddavrepo.New(st.Core()).StartSyncRun(t.Context(), carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
			require.NoError(err)
			workRun, err := carddavrepo.New(st.Core()).StartSyncRun(t.Context(), carddavrepo.SyncRunStart{AccountID: work.ID, Trigger: carddavrepo.SyncTriggerScheduled})
			require.NoError(err)
			assertions.Equal(int64(1), personalRun.AccountID)
			assertions.Equal(work.ID, workRun.AccountID)
			_, err = carddavrepo.New(st.Core()).StartSyncRun(t.Context(), carddavrepo.SyncRunStart{AccountID: work.ID, Trigger: carddavrepo.SyncTriggerManual})
			require.ErrorIs(err, carddavrepo.ErrSyncActive)
			runs, err := carddavrepo.New(st.Core()).ListSyncRuns(t.Context(), 25, nil, work.ID)
			require.NoError(err)
			require.Len(runs, 1)
			assertions.Equal(workRun.ID, runs[0].ID)
			status, err := carddavrepo.New(st.Core()).SyncStatus(t.Context(), carddavrecord.DefaultAccountID)
			require.NoError(err)
			require.NotNil(status.Active)
			assertions.Equal(personalRun.ID, status.Active.ID)
			require.NoError(carddavrepo.New(st.Core()).SetRetryAfter(t.Context(), time.Now().Add(time.Hour), work.ID))
			assertions.NoError(carddavrepo.New(st.Core()).CheckRetryAfter(t.Context(), carddavrecord.DefaultAccountID))
			assertions.ErrorIs(carddavrepo.New(st.Core()).CheckRetryAfter(t.Context(), work.ID), carddavrecord.ErrRetryAfter)
		})
	}
}
