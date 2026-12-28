package cachepub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/msgvault/internal/identityindex"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCacheSyncStateEncodesStatsAsNestedObject(t *testing.T) {
	t.Parallel()
	requirementsForTest := require.New(t)
	minYear := int64(2004)
	maxYear := int64(2026)
	state := CacheSyncState{
		Stats: identityindex.CacheStatsSummary{
			TotalMessages:       23,
			Sources:             4,
			UniqueSenders:       11,
			UniqueDomains:       7,
			MinYear:             &minYear,
			MaxYear:             &maxYear,
			TotalSizeBytes:      1024,
			AttachmentSizeBytes: 256,
		},
	}

	data, err := json.Marshal(state)
	requirementsForTest.NoError(err)
	requirementsForTest.Contains(string(data), `"stats":`)

	var decoded CacheSyncState
	requirementsForTest.NoError(json.Unmarshal(data, &decoded))
	assert.Equal(t, state.Stats, decoded.Stats)
}

func TestAcquireReadyCacheReadLockRejectsAbsentCache(t *testing.T) {
	t.Parallel()
	_, err := AcquireReadyCacheReadLock(t.Context(), t.TempDir())
	require.ErrorIs(t, err, ErrCacheUnavailable)
	var unavailable *CacheUnavailableError
	require.ErrorAs(t, err, &unavailable)
	assert.Equal(t, CacheAbsent, unavailable.Readiness)
}

func TestCacheRevisionUsesOnlyCommittedStateWatermarks(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	state := CacheSyncState{
		SchemaVersion:                  CacheSchemaVersion,
		LastMessageID:                  41,
		LastCompletedSyncRunID:         5,
		LastCacheAdditionCount:         37,
		LastCacheUpdateCount:           3,
		IdentityRevision:               7,
		ParticipantIdentifierRevision:  11,
		ParticipantDisplayNameRevision: 13,
		PublishedAt:                    time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC),
	}
	revision := state.Revision()
	require.NotEmpty(t, revision)

	changed := state
	changed.LastCacheUpdateCount++
	assert.NotEqual(revision, changed.Revision())
	changed = state
	changed.LastRelatedChangeSeq++
	assert.NotEqual(revision, changed.Revision())
	changed = state
	changed.IdentityRevision++
	assert.NotEqual(revision, changed.Revision())
	changed = state
	changed.DerivedDataRevision++
	assert.NotEqual(revision, changed.Revision())
	changed = state
	changed.ParticipantIdentifierRevision++
	assert.NotEqual(revision, changed.Revision())
	changed = state
	changed.ParticipantDisplayNameRevision++
	assert.NotEqual(revision, changed.Revision())
	changed = state
	changed.PersonDisplayNameRevision++
	assert.NotEqual(revision, changed.Revision())
	changed = state
	changed.PublishedAt = changed.PublishedAt.Add(time.Second)
	assert.NotEqual(revision, changed.Revision())
	changed = state
	changed.DatasetFingerprint = "filesystem-only"
	assert.Equal(revision, changed.Revision(), "revision inputs are committed state watermarks, not ambient filesystem state")
}

func TestInspectCacheReadinessReturnsFilesystemErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	analyticsPath := filepath.Join(dir, "analytics")
	require.NoError(t, os.WriteFile(analyticsPath, []byte("not-a-directory"), 0o600))

	_, err := InspectCacheReadiness(analyticsPath)
	require.Error(t, err)
	assert.NotErrorIs(t, err, os.ErrNotExist)
}
