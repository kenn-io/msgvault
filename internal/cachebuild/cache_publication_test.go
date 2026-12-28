package cachebuild

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestCachePublicationCommitsDatasetsBeforeMarker(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	analyticsDir := filepath.Join(t.TempDir(), "analytics")
	writePublicationTree(t, analyticsDir, "old.parquet")
	writeCommittedPublicationFixtureState(t, analyticsDir, 1)

	staging, err := newCacheStaging(analyticsDir)
	requirements.NoError(err)
	t.Cleanup(func() { _ = staging.cleanup() })
	writePublicationTree(t, staging.root, "new.parquet")

	oldState, err := os.ReadFile(cachepub.CacheStatePath(analyticsDir))
	requirements.NoError(err)
	var observedMarker []byte
	cachePublicationAfterMoveHook = func(string) error {
		if observedMarker == nil {
			observedMarker, err = os.ReadFile(cachepub.CacheStatePath(analyticsDir))
		}
		return err
	}
	t.Cleanup(func() { cachePublicationAfterMoveHook = nil })

	state := cachepub.CacheSyncState{
		LastMessageID: 2,
		LastSyncAt:    time.Date(2026, 7, 15, 11, 0, 0, 0, time.UTC),
		SchemaVersion: cachepub.CacheSchemaVersion,
	}
	data, err := json.Marshal(state)
	requirements.NoError(err)
	requirements.NoError(publishCache(
		t.Context(),
		staging,
		analyticsDir,
		cachePublishPlanForMode(true),
		data,
	))

	assertions.Equal(oldState, observedMarker)
	committed, err := cachepub.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	assertions.Equal(int64(2), committed.LastMessageID)
	assertions.False(committed.PublishedAt.IsZero())
	assertions.NotEmpty(committed.DatasetFingerprint)
	fingerprint, err := cachepub.CacheDatasetFingerprint(analyticsDir)
	requirements.NoError(err)
	assertions.Equal(fingerprint, committed.DatasetFingerprint)
	assertions.Equal(cachepub.CacheReady, cachetest.MustInspectCacheReadiness(t, analyticsDir))
}

func TestCachePublicationFailedFlushChangesNothing(t *testing.T) {
	analyticsDir := filepath.Join(t.TempDir(), "analytics")
	writePublicationTree(t, analyticsDir, "old.parquet")
	writeCommittedPublicationFixtureState(t, analyticsDir, 1)
	oldMarker, err := os.ReadFile(cachepub.CacheStatePath(analyticsDir))
	require.NoError(t, err)

	staging, err := newCacheStaging(analyticsDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = staging.cleanup() })
	writePublicationTree(t, staging.root, "new.parquet")
	buildCacheBeforePublicationMovesHook = func() error {
		return os.RemoveAll(filepath.Join(staging.root, identityindex.DatasetMeetingGroups))
	}
	t.Cleanup(func() { buildCacheBeforePublicationMovesHook = nil })

	stateData, err := json.Marshal(cachepub.CacheSyncState{
		LastMessageID: 2,
		LastSyncAt:    time.Date(2026, 7, 15, 11, 0, 0, 0, time.UTC),
		SchemaVersion: cachepub.CacheSchemaVersion,
	})
	require.NoError(t, err)
	err = publishCache(t.Context(), staging, analyticsDir, cachePublishPlanForMode(true), stateData)
	require.ErrorIs(t, err, os.ErrNotExist)
	currentMarker, err := os.ReadFile(cachepub.CacheStatePath(analyticsDir))
	require.NoError(t, err)
	assert.Equal(t, oldMarker, currentMarker)
	assert.Equal(t, cachepub.CacheReady, cachetest.MustInspectCacheReadiness(t, analyticsDir))
}

func TestCachePublicationInterruptionLeavesOldMarkerAndDetectableDrift(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	analyticsDir := filepath.Join(t.TempDir(), "analytics")
	writePublicationTree(t, analyticsDir, "old.parquet")
	writeCommittedPublicationFixtureState(t, analyticsDir, 1)
	oldMarker, err := os.ReadFile(cachepub.CacheStatePath(analyticsDir))
	requirements.NoError(err)

	staging, err := newCacheStaging(analyticsDir)
	requirements.NoError(err)
	t.Cleanup(func() { _ = staging.cleanup() })
	writePublicationTree(t, staging.root, "new.parquet")

	interrupted := errors.New("publication interrupted")
	cachePublicationAfterMoveHook = func(string) error { return interrupted }
	t.Cleanup(func() { cachePublicationAfterMoveHook = nil })
	stateData, err := json.Marshal(cachepub.CacheSyncState{
		LastMessageID: 2,
		LastSyncAt:    time.Date(2026, 7, 15, 11, 0, 0, 0, time.UTC),
		SchemaVersion: cachepub.CacheSchemaVersion,
	})
	requirements.NoError(err)

	err = publishCache(t.Context(), staging, analyticsDir, cachePublishPlanForMode(true), stateData)
	requirements.ErrorIs(err, interrupted)
	currentMarker, readErr := os.ReadFile(cachepub.CacheStatePath(analyticsDir))
	requirements.NoError(readErr)
	assertions.Equal(oldMarker, currentMarker)
	assertions.Equal(cachepub.CacheDrifted, cachetest.MustInspectCacheReadiness(t, analyticsDir))
	assertions.NoDirExists(filepath.Join(analyticsDir, ".publication"))
}

func TestIncrementalPublicationPlanAppendsActivityAndReplacesCompactDatasets(t *testing.T) {
	assertions := assert.New(t)
	plan := cachePublishPlanForMode(false)
	for _, dataset := range []string{
		TableMessages,
		"message_recipients",
		"message_labels",
		TableAttachments,
		identityindex.DatasetActivity,
	} {
		assertions.True(plan.Append[dataset], dataset)
		assertions.False(plan.Replace[dataset], dataset)
	}
	for _, dataset := range []string{
		TableParticipants,
		tableParticipantIdentifiers,
		TableLabels,
		"sources",
		TableConversations,
		tableConversationParticipants,
		tableOwnerParticipants,
		tableParticipantClusters,
		identityindex.DatasetPeople,
		identityindex.DatasetDomains,
		identityindex.DatasetExploreGroupTotals,
		identityindex.DatasetDomainMembers,
		identityindex.DatasetRelationshipDaily,
		identityindex.DatasetMeetingGroups,
	} {
		assertions.True(plan.Replace[dataset], dataset)
		assertions.False(plan.Append[dataset], dataset)
	}
}

func TestDerivedPublicationReplacesMeetingGroups(t *testing.T) {
	assert.True(t, derivedCachePublishPlan(false, false, false, false, false).Replace[identityindex.DatasetMeetingGroups])
}

func TestCleanupStaleCacheStagingUsesBuilderPID(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	parent := t.TempDir()
	analyticsDir := filepath.Join(parent, "analytics")
	live, err := newCacheStaging(analyticsDir)
	requirements.NoError(err)
	t.Cleanup(func() { _ = live.cleanup() })

	dead := filepath.Join(parent, cacheStagingPrefix(analyticsDir)+"dead")
	missing := filepath.Join(parent, cacheStagingPrefix(analyticsDir)+"missing")
	requirements.NoError(os.MkdirAll(dead, 0o755))
	requirements.NoError(os.MkdirAll(missing, 0o755))
	requirements.NoError(os.WriteFile(
		filepath.Join(dead, ".builder-pid"),
		[]byte(strconv.Itoa(1<<30)),
		0o600,
	))

	requirements.NoError(cleanupStaleCacheStaging(analyticsDir))
	assertions.DirExists(live.root)
	assertions.NoDirExists(dead)
	assertions.NoDirExists(missing)
}

func writeCommittedPublicationFixtureState(
	t *testing.T,
	analyticsDir string,
	identityRevision int64,
) {
	t.Helper()
	fingerprint, err := cachepub.CacheDatasetFingerprint(analyticsDir)
	require.NoError(t, err)
	data, err := json.Marshal(cachepub.CacheSyncState{
		LastMessageID:      1,
		LastSyncAt:         time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC),
		SchemaVersion:      cachepub.CacheSchemaVersion,
		IdentityRevision:   identityRevision,
		PublishedAt:        time.Date(2026, 7, 15, 10, 1, 0, 0, time.UTC),
		DatasetFingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cachepub.CacheStatePath(analyticsDir), data, 0o600))
}

func writePublicationTree(t *testing.T, root, filename string) {
	t.Helper()
	for _, dataset := range cachepub.RequiredParquetDirs {
		dir := filepath.Join(root, dataset)
		if dataset == TableMessages || dataset == identityindex.DatasetActivity {
			dir = filepath.Join(dir, "year=2026")
		}
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, filename),
			[]byte(dataset+"-"+filename),
			0o600,
		))
	}
}

// Builders allow readers while staging. Maintenance invalidates the marker and
// releases readers while keeping other builders excluded until maintenance ends.
func TestCacheLocksAllowReadersDuringStagingAndMaintenanceWhileExcludingBuilders(t *testing.T) {
	requirements := require.New(t)
	analyticsDir := filepath.Join(t.TempDir(), "analytics")
	requirements.NoError(os.MkdirAll(analyticsDir, 0o755))

	builderLock, err := AcquireCacheBuildLock(t.Context(), analyticsDir)
	requirements.NoError(err, "acquire builder lock")

	readCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	release, err := cachepub.AcquireCacheReadLock(readCtx, analyticsDir)
	requirements.NoError(err, "readers must not block while a build stages under the builder lock")
	release()
	requirements.NoError(builderLock.Unlock(), "release builder lock")

	state, err := json.Marshal(cachepub.CacheSyncState{
		LastMessageID: 1,
		LastSyncAt:    time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC),
		SchemaVersion: cachepub.CacheSchemaVersion,
		PublishedAt:   time.Date(2026, 7, 15, 10, 1, 0, 0, time.UTC),
	})
	requirements.NoError(err)
	requirements.NoError(os.WriteFile(cachepub.CacheStatePath(analyticsDir), state, 0o600))
	unlockCache, err := LockCacheAndInvalidateSyncState(testutil.NewSQLiteTestStore(t), analyticsDir)
	requirements.NoError(err, "destructive maintenance locks")
	defer func() { requirements.NoError(unlockCache()) }()
	release, err = cachepub.AcquireCacheReadLock(readCtx, analyticsDir)
	requirements.NoError(err, "readers can inspect the invalidated cache")
	release()
	_, err = os.Stat(cachepub.CacheStatePath(analyticsDir))
	requirements.ErrorIs(err, os.ErrNotExist)
	blockedCtx, cancelBlocked := context.WithTimeout(t.Context(), 150*time.Millisecond) //nolint:kennlint // deadlinetest: maintenance keeps the builder lock until release
	defer cancelBlocked()
	_, err = AcquireCacheBuildLock(blockedCtx, analyticsDir)
	requirements.ErrorIs(err, context.DeadlineExceeded, "other builders stay excluded")
}

// A build canceled while a policy change holds the room-policy fence must stop
// waiting and leave the committed cache as it was.
func TestCachePublicationHonorsCancellationWhileWaitingForPolicyFence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	dbPath := filepath.Join(t.TempDir(), "archive.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	release, err := st.AcquireSQLiteConversationPolicyFence(t.Context(), store.ConversationPolicyExclusive)
	requirements.NoError(err)
	t.Cleanup(release)

	analyticsDir := filepath.Join(t.TempDir(), "analytics")
	writePublicationTree(t, analyticsDir, "old.parquet")
	writeCommittedPublicationFixtureState(t, analyticsDir, 1)
	oldMarker, err := os.ReadFile(cachepub.CacheStatePath(analyticsDir))
	requirements.NoError(err)
	staging, err := newCacheStaging(analyticsDir)
	requirements.NoError(err)
	t.Cleanup(func() { _ = staging.cleanup() })
	staging.policyDBPath = dbPath
	writePublicationTree(t, staging.root, "new.parquet")
	stateData, err := json.Marshal(cachepub.CacheSyncState{LastMessageID: 2, SchemaVersion: cachepub.CacheSchemaVersion})
	requirements.NoError(err)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- publishCache(ctx, staging, analyticsDir, cachePublishPlanForMode(true), stateData) }()
	cancel()
	select {
	case err := <-done:
		requirements.ErrorIs(err, context.Canceled)
	case <-time.After(30 * time.Second):
		requirements.FailNow("publication kept waiting for the policy fence after cancellation")
	}
	currentMarker, err := os.ReadFile(cachepub.CacheStatePath(analyticsDir))
	requirements.NoError(err)
	assertions.Equal(oldMarker, currentMarker)
	assertions.Equal(cachepub.CacheReady, cachetest.MustInspectCacheReadiness(t, analyticsDir))
}

func TestDomainMembershipPublishedAfterCacheUpdates(t *testing.T) {
	f := cachetest.NewUnsentSource(t)
	dbPath, analyticsDir := f.DBPath, f.Analytics
	db := f.Store.DB()
	oldID, err := f.Store.EnsureParticipant("old@old.example", "Old", "old.example")
	require.NoError(t, err)
	newID, err := f.Store.EnsureParticipant("new@new.example", "New", "new.example")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO conversation_participants (conversation_id, participant_id) VALUES (?, ?)`, f.ConversationID, oldID)
	require.NoError(t, err)
	_, err = Build(t.Context(), dbPath, analyticsDir, true)
	require.NoError(t, err)
	count := func(domain string) int64 {
		t.Helper()
		engine, err := analytics.Open(t.Context(), analyticsDir, "", nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, engine.Close()) }()
		result, err := engine.Explore(t.Context(), query.ExploreRequest{
			Context: query.Context{Domains: []string{domain}},
			Page:    query.PageSpec{Limit: 10},
		})
		require.NoError(t, err)
		return result.TotalCount
	}
	assert.Equal(t, int64(2), count("old.example"))
	assert.Zero(t, count("new.example"))

	_, err = db.ExecContext(t.Context(), `DELETE FROM conversation_participants WHERE conversation_id = ? AND participant_id = ?`, f.ConversationID, oldID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO conversation_participants (conversation_id, participant_id) VALUES (?, ?)`, f.ConversationID, newID)
	require.NoError(t, err)
	_, err = refreshDerivedDatasetsOnly(t.Context(), dbPath, analyticsDir, true)
	require.NoError(t, err)
	assert.Zero(t, count("old.example"))
	assert.Equal(t, int64(2), count("new.example"))
}
