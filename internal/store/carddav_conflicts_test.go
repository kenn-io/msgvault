package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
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

	current, err := carddavrepo.New(st.Core()).GetResource(t.Context(), mapping.AddressBookID, mapping.Href)
	require.NoError(err)
	latestCapture := carddavfixture.ConflictCapture(current)
	latestCapture.RemoteETag = `"latest"`
	latestCapture.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:remote-alice\r\nFN:Latest Remote\r\nEND:VCARD\r\n")
	latest, err := st.RecordCardDAVConflictContext(t.Context(), latestCapture)
	require.NoError(err)
	close(resume)

	select {
	case resolveErr := <-resolved:
		require.ErrorIs(resolveErr, carddavrecord.ErrConflictStale)
	case <-time.After(5 * time.Second):
		require.FailNow("keep-remote did not finish after conflict refresh")
	}
	after, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictUnresolved, after.Status)
	assert.Equal(latest.MappingRevision, after.MappingRevision)
	assert.Equal(latestCapture.RemoteBody, after.RemoteBody)
}
