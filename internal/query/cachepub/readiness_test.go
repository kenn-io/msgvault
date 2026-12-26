package cachepub_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/query/parquetviews"
)

func TestInspectCacheReadiness(t *testing.T) {
	t.Parallel()
	validState := cachepub.CacheSyncState{
		LastMessageID: 1,
		LastSyncAt:    time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC),
		PublishedAt:   time.Date(2026, 7, 15, 12, 1, 0, 0, time.UTC),
		SchemaVersion: cachepub.CacheSchemaVersion,
	}

	tests := []struct {
		name  string
		setup func(*testing.T) string
		want  cachepub.CacheReadiness
	}{
		{
			name: "absent",
			setup: func(t *testing.T) string {
				t.Helper()
				return t.TempDir()
			},
			want: cachepub.CacheAbsent,
		},
		{
			name: "complete files and valid state",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := completeReadinessCache(t)
				writeReadinessState(t, dir, validState)
				return dir
			},
			want: cachepub.CacheReady,
		},
		{
			name: "files without state",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := completeReadinessCache(t)
				require.NoError(t, os.Remove(cachepub.CacheStatePath(dir)))
				return dir
			},
			want: cachepub.CacheInterrupted,
		},
		{
			name: "state without files",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := t.TempDir()
				writeReadinessState(t, dir, validState)
				return dir
			},
			want: cachepub.CacheInterrupted,
		},
		{
			name: "malformed state",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := completeReadinessCache(t)
				require.NoError(t, os.WriteFile(cachepub.CacheStatePath(dir), []byte("not-json"), 0o600))
				return dir
			},
			want: cachepub.CacheInterrupted,
		},
		{
			name: "incomplete files",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := completeReadinessCache(t)
				require.NoError(t, os.RemoveAll(filepath.Join(dir, parquetviews.DatasetConversations)))
				writeReadinessState(t, dir, validState)
				return dir
			},
			want: cachepub.CacheInterrupted,
		},
		{
			name: "zero completion time",
			setup: func(t *testing.T) string {
				t.Helper()
				dir := completeReadinessCache(t)
				writeReadinessState(t, dir, cachepub.CacheSyncState{LastMessageID: 1})
				return dir
			},
			want: cachepub.CacheInterrupted,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := tc.setup(t)
			got, err := cachepub.InspectCacheReadiness(dir)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestInspectCacheMarkerReadinessSkipsDatasetFingerprint(t *testing.T) {
	// serial: swaps the package global cachepub.InspectDatasetFingerprint.
	requirements := require.New(t)
	assertions := assert.New(t)
	dir := completeReadinessCache(t)
	original := cachepub.InspectDatasetFingerprint
	cachepub.InspectDatasetFingerprint = func(string) (string, error) {
		requirements.FailNow("serving marker inspection walked the dataset")
		return "", nil
	}
	t.Cleanup(func() { cachepub.InspectDatasetFingerprint = original })

	readiness, err := cachepub.InspectCacheMarkerReadiness(dir)
	requirements.NoError(err)
	assertions.Equal(cachepub.CacheReady, readiness)

	requirements.NoError(os.Remove(cachepub.CacheStatePath(dir)))
	readiness, err = cachepub.InspectCacheMarkerReadiness(dir)
	requirements.NoError(err)
	assertions.Equal(cachepub.CacheInterrupted, readiness)
}

func TestInspectCacheReadinessNamesStaleSchemaAndDrift(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	dir := completeReadinessCache(t)
	state, err := cachepub.ReadCacheSyncState(dir)
	require.NoError(err)

	state.SchemaVersion = cachepub.CacheSchemaVersion - 1
	writeReadinessState(t, dir, state)
	readiness, err := cachepub.InspectCacheReadiness(dir)
	require.NoError(err)
	assert.Equal(cachepub.CacheStaleSchema, readiness)

	state.SchemaVersion = cachepub.CacheSchemaVersion
	writeReadinessState(t, dir, state)
	require.NoError(os.WriteFile(filepath.Join(dir, parquetviews.DatasetSources, "drift.parquet"), []byte("drift"), 0o600))
	readiness, err = cachepub.InspectCacheReadiness(dir)
	require.NoError(err)
	assert.Equal(cachepub.CacheDrifted, readiness)
}

func TestInspectCacheReadinessPrefersStaleSchemaWhenNewDatasetIsMissing(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	dir := completeReadinessCache(t)
	state, err := cachepub.ReadCacheSyncState(dir)
	require.NoError(err)
	state.SchemaVersion = cachepub.CacheSchemaVersion - 1
	require.NoError(os.RemoveAll(filepath.Join(dir, parquetviews.DatasetParticipantIdentifiers)))
	writeReadinessState(t, dir, state)

	readiness, err := cachepub.InspectCacheReadiness(dir)
	require.NoError(err)
	assert.Equal(t, cachepub.CacheStaleSchema, readiness)
}

func completeReadinessCache(t *testing.T) string {
	t.Helper()
	dir, cleanup := parquettest.Standard(t).Build()
	t.Cleanup(cleanup)
	return dir
}

func writeReadinessState(t *testing.T, dir string, state cachepub.CacheSyncState) {
	t.Helper()
	if state.DatasetFingerprint == "" {
		fingerprint, err := cachepub.CacheDatasetFingerprint(dir)
		if err == nil {
			state.DatasetFingerprint = fingerprint
		}
	}
	data, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cachepub.CacheStatePath(dir), data, 0o600))
}
