package synccmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestResolveSyncSourcesSourceIDIsExact(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	f := storetest.New(t)
	gmail, err := f.Store.GetOrCreateSource("gmail", "shared@example.test")
	require.NoError(err)
	_, err = f.Store.GetOrCreateSource("imap", "shared@example.test")
	require.NoError(err)

	sources, legacy, err := resolveSyncSources(t.Context(), f.Store, sourceops.Selector{
		SourceID: gmail.ID, SourceIDSet: true,
	})
	require.NoError(err)
	assert.False(legacy)
	require.Len(sources, 1)
	assert.Equal(gmail.ID, sources[0].ID)
}

func TestResolveSyncSourcesNumericTokenDoesNotBecomeSourceID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	f := storetest.New(t)
	numeric, err := f.Store.GetOrCreateSource("imap", "15551234567")
	require.NoError(err)

	sources, legacy, err := resolveSyncSources(t.Context(), f.Store, sourceops.Selector{Account: "15551234567"})
	require.NoError(err)
	assert.False(legacy)
	require.Len(sources, 1)
	assert.Equal(numeric.ID, sources[0].ID)
}

func TestSyncSelectionSkipsRetiredImplicitSourcesAndRejectsExplicitSelection(t *testing.T) {
	require := require.New(t)
	retired := &store.Source{ID: 3, SourceType: "imap", Identifier: "history@example.test", MergedIntoSourceID: 8}
	active := &store.Source{ID: 8, SourceType: "imap", Identifier: "current@example.test"}

	assert.Equal(t, []*store.Source{active}, activeSources([]*store.Source{retired, active}))
	err := rejectExplicitlyRetiredSyncSources([]*store.Source{retired}, sourceops.Selector{SourceID: retired.ID, SourceIDSet: true}, isIncrementalSyncableSource)
	require.ErrorIs(err, store.ErrSourceRetired)
	assert.Contains(t, err.Error(), "source ID 3")

	activeImport := &store.Source{ID: 9, SourceType: "meeting_import", Identifier: "history@example.test"}
	err = rejectExplicitlyRetiredSyncSources([]*store.Source{retired, activeImport}, sourceops.Selector{Account: retired.Identifier}, isIncrementalSyncableSource)
	require.ErrorIs(err, store.ErrSourceRetired,
		"an active non-syncable source must not mask a retired syncable match")

	retiredGraph := &store.Source{ID: 10, SourceType: "msmail", Identifier: "history@example.test", MergedIntoSourceID: 11}
	err = rejectExplicitlyRetiredSyncSources([]*store.Source{retiredGraph}, sourceops.Selector{Account: retiredGraph.Identifier}, isFullSyncableSource)
	require.ErrorIs(err, store.ErrSourceRetired,
		"sync-full must continue to reject a retired source that only sync can service")
	err = rejectExplicitlyRetiredSyncSources([]*store.Source{retiredGraph, active}, sourceops.Selector{Account: retiredGraph.Identifier}, isFullSyncableSource)
	require.NoError(err,
		"an active full-syncable match must permit sync-full to skip a retired provider match")
}
