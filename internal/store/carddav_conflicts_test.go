package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
)

func TestCardDAVKeepRemoteRevalidatesAfterUnlockedConflictIdentityRead(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, _, _, mapping := carddavfixture.SeededConflictMapping(t)
	firstCapture := carddavfixture.ConflictCapture(mapping)
	conflict, err := st.RecordCardDAVConflictContext(t.Context(), firstCapture)
	require.NoError(err)
	retained := carddavfixture.RetainedRemote(mapping.Href, firstCapture.RemoteETag, firstCapture.RemoteBody)

	snapshotRead := make(chan struct{})
	resume := make(chan struct{})
	st.SetCardDAVConflictResolutionSnapshotHookForTest(func() {
		close(snapshotRead)
		<-resume
	})
	t.Cleanup(func() { st.SetCardDAVConflictResolutionSnapshotHookForTest(nil) })
	resolved := make(chan error, 1)
	go func() {
		_, resolveErr := st.ResolveCardDAVConflictRemoteContext(t.Context(), store.CardDAVConflictRemoteResolution{
			ConflictID: conflict.ID, ExpectedMappingRevision: conflict.MappingRevision,
			Remote: retained,
		})
		resolved <- resolveErr
	}()
	select {
	case <-snapshotRead:
	case <-time.After(5 * time.Second):
		require.FailNow("keep-remote did not reach the unlocked identity snapshot")
	}

	current, err := st.GetCardDAVResourceContext(t.Context(), mapping.AddressBookID, mapping.Href)
	require.NoError(err)
	latestCapture := carddavfixture.ConflictCapture(current)
	latestCapture.RemoteETag = `"latest"`
	latestCapture.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:remote-alice\r\nFN:Latest Remote\r\nEND:VCARD\r\n")
	latest, err := st.RecordCardDAVConflictContext(t.Context(), latestCapture)
	require.NoError(err)
	close(resume)

	select {
	case resolveErr := <-resolved:
		require.ErrorIs(resolveErr, store.ErrCardDAVConflictStale)
	case <-time.After(5 * time.Second):
		require.FailNow("keep-remote did not finish after conflict refresh")
	}
	after, err := st.GetCardDAVConflictContext(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(store.CardDAVConflictUnresolved, after.Status)
	assert.Equal(latest.MappingRevision, after.MappingRevision)
	assert.Equal(latestCapture.RemoteBody, after.RemoteBody)
}

func TestCardDAVTombstonePreparationRevalidatesAfterUnlockedConflictIdentityRead(t *testing.T) {
	for _, test := range []struct {
		name         string
		mappedPerson bool
	}{
		{name: "deleted person", mappedPerson: false},
		{name: "mapped unpublish", mappedPerson: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			st, account, book, mapping, conflict, remote := carddavfixture.SeededTombstoneConflict(t, test.mappedPerson)
			snapshotRead := make(chan struct{})
			resume := make(chan struct{})
			st.SetCardDAVConflictTombstonePreparationSnapshotHookForTest(func() {
				close(snapshotRead)
				<-resume
			})
			t.Cleanup(func() { st.SetCardDAVConflictTombstonePreparationSnapshotHookForTest(nil) })
			prepared := make(chan error, 1)
			go func() {
				_, prepareErr := st.PrepareCardDAVConflictLocalTombstoneContext(
					t.Context(), conflict.ID, conflict.MappingRevision, nil, remote)
				prepared <- prepareErr
			}()
			select {
			case <-snapshotRead:
			case <-time.After(5 * time.Second):
				require.FailNow("tombstone preparation did not reach the unlocked identity snapshot")
			}

			plan, latestRemote := carddavfixture.RefreshedTombstonePlan(t, st, account, book, mapping)
			_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), plan)
			require.NoError(err)
			close(resume)

			select {
			case prepareErr := <-prepared:
				require.ErrorIs(prepareErr, store.ErrCardDAVConflictStale)
			case <-time.After(5 * time.Second):
				require.FailNow("tombstone preparation did not finish after conflict refresh")
			}
			after, err := st.GetCardDAVConflictContext(t.Context(), conflict.ID)
			require.NoError(err)
			assert.Equal(store.CardDAVConflictUnresolved, after.Status)
			assert.Empty(after.PendingOperation)
			assert.Equal(latestRemote.RemoteBody, after.RemoteBody)
			afterMapping, err := st.GetCardDAVResourceContext(t.Context(), book.ID, mapping.Href)
			require.NoError(err)
			assert.Equal(after.MappingRevision, afterMapping.MappingRevision)
		})
	}
}
