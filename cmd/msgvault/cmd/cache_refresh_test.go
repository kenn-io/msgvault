package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/mattn/go-sqlite3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestDerivedOnlyRefusesStaleSchemaBeforeCreatingStaging(t *testing.T) {
	requirementsForTest := require.New(t)
	parent := t.TempDir()
	dbPath := filepath.Join(parent, "msgvault.db")
	analyticsDir := filepath.Join(parent, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	requirementsForTest.NoError(st.Close())
	requirementsForTest.NoError(os.MkdirAll(analyticsDir, 0o755))
	marker, err := json.Marshal(query.CacheSyncState{
		LastSyncAt:    time.Now().UTC(),
		SchemaVersion: query.CacheSchemaVersion - 1,
	})
	requirementsForTest.NoError(err)
	requirementsForTest.NoError(os.WriteFile(query.CacheStatePath(analyticsDir), marker, 0o600))

	_, err = buildCacheDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirementsForTest.ErrorIs(err, ErrDerivedRefreshRequiresFullBuild)
	staging, globErr := filepath.Glob(filepath.Join(
		parent,
		cacheStagingPrefix(analyticsDir)+"*",
	))
	requirementsForTest.NoError(globErr)
	assert.Empty(t, staging)
}

func TestProductionCacheBuilderOpenSitesUseConfiguredOverrides(t *testing.T) {
	cfg := testConfigValue()

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })

	configure := func(dataDir, dbPath string) {
		cfg = config.NewDefaultConfig()
		cfg.Data.DataDir = dataDir
		cfg.Data.DatabaseURL = dbPath
		cfg.Analytics.BuilderMemoryLimit = "1B"
	}

	t.Run("full build", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		tmp := setupTestSQLite(t)
		configure(tmp, filepath.Join(tmp, "test.db"))
		testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})

		err := runBuildCacheLocalMode(
			t.Context(),
			buildCacheModeFull,
			invocationFromContext(testCtx),
		)

		requirements.Error(err)
		assertions.Contains(err.Error(), "memory_limit")
		assertions.Contains(err.Error(), "analytics.builder_memory_limit=1B")
		assertions.Contains(err.Error(), "analytics.builder_temp_limit=32GB")
		assertions.Contains(err.Error(), "analytics.builder_threads=")
		assertions.Contains(err.Error(), "msgvault build-cache")
	})

	t.Run("derived refresh", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		tmp := setupTestSQLite(t)
		dbPath := filepath.Join(tmp, "test.db")
		analyticsDir := filepath.Join(tmp, "analytics")
		_, err := buildCache(t.Context(), dbPath, analyticsDir, true)
		requirements.NoError(err)
		before, err := os.ReadFile(query.CacheStatePath(analyticsDir))
		requirements.NoError(err)
		configure(tmp, dbPath)
		testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})

		err = runBuildCacheLocalMode(
			t.Context(),
			buildCacheModeDerived,
			invocationFromContext(testCtx),
		)

		requirements.Error(err)
		assertions.Contains(err.Error(), "memory_limit")
		assertions.Contains(err.Error(), "analytics.builder_memory_limit=1B")
		assertions.Contains(err.Error(), "analytics.builder_temp_limit=32GB")
		after, readErr := os.ReadFile(query.CacheStatePath(analyticsDir))
		requirements.NoError(readErr)
		assertions.Equal(before, after, "failed refresh must preserve the committed marker")
		_, err = buildCacheDerivedOnly(t.Context(), dbPath, analyticsDir)
		requirements.NoError(err, "a normal budget must allow retrying the staged build")
	})
}

func TestDerivedOnlyRefreshCarriesStatsAndRefreshesMembershipRollups(t *testing.T) {
	requirementsForTest := require.New(t)
	assertionsForTest := assert.New(t)
	tmp := setupTestSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := buildCache(t.Context(), dbPath, analyticsDir, true)
	requirementsForTest.NoError(err)
	before, err := query.ReadCacheSyncState(analyticsDir)
	requirementsForTest.NoError(err)
	messagesBefore := snapshotMessagesDatasetBytes(t, analyticsDir)

	st, err := store.Open(dbPath)
	requirementsForTest.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `
		INSERT INTO conversation_participants (conversation_id, participant_id)
		VALUES (102, 3)
	`)
	requirementsForTest.NoError(err)
	requirementsForTest.NoError(st.Close())

	result, err := buildCacheDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirementsForTest.NoError(err)
	assertionsForTest.True(result.IdentityOnly)

	after, err := query.ReadCacheSyncState(analyticsDir)
	requirementsForTest.NoError(err)
	assertionsForTest.Equal(before.Stats, after.Stats)
	assertionsForTest.NotEqual(
		before.ConversationParticipantsFingerprint,
		after.ConversationParticipantsFingerprint,
	)
	assertionsForTest.False(after.PublishedAt.Before(before.PublishedAt))
	fingerprint, err := query.CacheDatasetFingerprint(analyticsDir)
	requirementsForTest.NoError(err)
	assertionsForTest.Equal(fingerprint, after.DatasetFingerprint)
	assertionsForTest.Equal(messagesBefore,
		snapshotMessagesDatasetBytes(t, analyticsDir))

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(tmp, "test-duckdb-tmp")),
	)
	requirementsForTest.NoError(err)
	defer func() { require.NoError(t, duckDB.Close()) }()
	var membershipRows int64
	requirementsForTest.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT count(DISTINCT a.message_id)
		FROM read_parquet(?, hive_partitioning = true) a
		JOIN read_parquet(?) cp ON cp.conversation_id = a.conversation_id
		WHERE a.conversation_id = 102 AND cp.participant_id = 3
	`, filepath.Join(
		analyticsDir,
		identityindex.DatasetActivity,
		"**",
		"*.parquet",
	), filepath.Join(analyticsDir, "conversation_participants", "*.parquet")).Scan(&membershipRows))
	assertionsForTest.Positive(membershipRows)
}

func TestDerivedOnlyRefreshWithNoChangesIsANoOp(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := setupTestSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := buildCache(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	before := snapshotCacheBytes(t, analyticsDir)

	result, err := buildCacheDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.True(result.Skipped,
		"unchanged identity state must not republish derived datasets")
	assertions.Equal(before, snapshotCacheBytes(t, analyticsDir),
		"a no-op refresh must leave every cache byte (including the marker) intact")
}

func TestMeetingGroupingFailurePreservesCache(t *testing.T) {
	tmp := setupTestSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := buildCache(t.Context(), dbPath, analyticsDir, true)
	require.NoError(t, err)
	before := snapshotCacheBytes(t, analyticsDir)
	groupingError := errors.New("meeting grouping failed")
	resolveCacheMeetingGroups = func(context.Context, store.SQLReader, int64) (map[int64]int64, error) {
		return nil, groupingError
	}
	t.Cleanup(func() { resolveCacheMeetingGroups = store.MeetingTranscriptGroupsSQLiteSnapshotContext })
	for _, build := range []func() error{
		func() error { _, err := buildCache(t.Context(), dbPath, analyticsDir, true); return err },
		func() error { _, err := buildCacheDerivedOnly(t.Context(), dbPath, analyticsDir); return err },
	} {
		require.ErrorIs(t, build(), groupingError)
		assert.Equal(t, before, snapshotCacheBytes(t, analyticsDir))
		assert.Equal(t, query.CacheReady, mustInspectCacheReadiness(t, analyticsDir))
	}
}

func TestDerivedOnlyFailurePreservesMarkerAndLeavesDetectableDrift(t *testing.T) {
	requirementsForTest := require.New(t)
	tmp := setupTestSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := buildCache(t.Context(), dbPath, analyticsDir, true)
	requirementsForTest.NoError(err)

	st, err := store.Open(dbPath)
	requirementsForTest.NoError(err)
	_, err = st.LinkParticipants(2, 3)
	requirementsForTest.NoError(err)
	requirementsForTest.NoError(st.Close())

	beforeMarker, err := os.ReadFile(query.CacheStatePath(analyticsDir))
	requirementsForTest.NoError(err)
	sentinel := errors.New("derived publication sentinel")
	derivedPublishBeforeMarkerHook = func() error { return sentinel }
	t.Cleanup(func() { derivedPublishBeforeMarkerHook = nil })

	_, err = buildCacheDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirementsForTest.ErrorIs(err, sentinel)
	afterMarker, readErr := os.ReadFile(query.CacheStatePath(analyticsDir))
	requirementsForTest.NoError(readErr)
	assert.Equal(t, beforeMarker, afterMarker)
	assert.Equal(t, query.CacheDrifted, mustInspectCacheReadiness(t, analyticsDir))
}

func TestStoreAPIIdentityRefreshLaunchesChildWithoutParentCacheLock(t *testing.T) {
	requirementsForTest := require.New(t)
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "msgvault.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	requirementsForTest.NoError(os.MkdirAll(analyticsDir, 0o755))

	const revision = int64(42)
	marker, err := json.Marshal(query.CacheSyncState{IdentityRevision: revision})
	requirementsForTest.NoError(err)
	requirementsForTest.NoError(os.WriteFile(query.CacheStatePath(analyticsDir), marker, 0o600))

	old := runDerivedCacheSubprocess
	runDerivedCacheSubprocess = func(context.Context, string) error {
		lock := flock.New(query.CacheBuildLockPath(analyticsDir))
		locked, lockErr := lock.TryLock()
		require.NoError(t, lockErr)
		require.True(t, locked, "parent daemon must not hold the cache lock")
		require.NoError(t, lock.Unlock())
		return nil
	}
	t.Cleanup(func() { runDerivedCacheSubprocess = old })

	adapter := &storeAPIAdapter{store: st, analyticsDir: analyticsDir}
	got, err := adapter.RefreshIdentityDatasets(t.Context())
	requirementsForTest.NoError(err)
	assert.Equal(t, revision, got)
}

func TestStoreAPIIdentityRefreshReportsAbsentCache(t *testing.T) {
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	old := executeBuildCacheSubprocessMode
	executeBuildCacheSubprocessMode = func(context.Context, buildCacheMode) error { return ErrDerivedRefreshRequiresFullBuild }
	t.Cleanup(func() { executeBuildCacheSubprocessMode = old })
	adapter := &storeAPIAdapter{store: st, analyticsDir: t.TempDir()}
	_, err := adapter.RefreshIdentityDatasets(t.Context())
	require.ErrorIs(t, err, api.ErrIdentityCacheBuildRequired)
}

func TestStoreAPIIdentityRefreshReportsPostgreSQLUnsupported(t *testing.T) {
	st := testutil.NewTestStore(t)
	if !st.IsPostgreSQL() {
		t.Skip("requires PostgreSQL")
	}
	old := executeBuildCacheSubprocessMode
	executeBuildCacheSubprocessMode = func(context.Context, buildCacheMode) error {
		assert.Fail(t, "cache subprocess must not run for PostgreSQL")
		return nil
	}
	t.Cleanup(func() { executeBuildCacheSubprocessMode = old })
	adapter := &storeAPIAdapter{store: st, analyticsDir: t.TempDir()}
	_, err := adapter.RefreshIdentityDatasets(t.Context())
	require.ErrorIs(t, err, api.ErrIdentityCacheUnsupported)
}

func TestDerivedChildEscalatesTypedPreconditionFailureToFullBuild(t *testing.T) {
	requirements := require.New(t)
	old := executeBuildCacheSubprocessMode
	var modes []buildCacheMode
	executeBuildCacheSubprocessMode = func(
		_ context.Context,
		mode buildCacheMode,
	) error {
		modes = append(modes, mode)
		if mode == buildCacheModeDerived {
			return ErrDerivedRefreshRequiresFullBuild
		}
		return nil
	}
	t.Cleanup(func() { executeBuildCacheSubprocessMode = old })

	// A bare state marker makes readiness CacheInterrupted (an existing
	// cache needing repair), which permits escalation to a full build.
	analyticsDir := t.TempDir()
	marker, err := json.Marshal(query.CacheSyncState{IdentityRevision: 1})
	requirements.NoError(err)
	requirements.NoError(os.WriteFile(query.CacheStatePath(analyticsDir), marker, 0o600))
	requirements.NoError(runDerivedCacheSubprocess(t.Context(), analyticsDir))
	assert.Equal(t,
		[]buildCacheMode{buildCacheModeDerived, buildCacheModeFull},
		modes,
	)
}

func TestDerivedChildDoesNotEscalateWhenCacheAbsent(t *testing.T) {
	requirements := require.New(t)
	old := executeBuildCacheSubprocessMode
	var modes []buildCacheMode
	executeBuildCacheSubprocessMode = func(
		_ context.Context,
		mode buildCacheMode,
	) error {
		modes = append(modes, mode)
		return ErrDerivedRefreshRequiresFullBuild
	}
	t.Cleanup(func() { executeBuildCacheSubprocessMode = old })

	err := runDerivedCacheSubprocess(t.Context(), t.TempDir())
	requirements.ErrorIs(err, api.ErrIdentityCacheBuildRequired)
	assert.Equal(t, []buildCacheMode{buildCacheModeDerived}, modes,
		"a derived refresh must not create a cache that configuration left absent")
}

func TestBuildCacheInternalModesAreMutuallyExclusive(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	_, err := requestedBuildCacheMode(true, true, false, false)
	requirements.ErrorContains(err, "mutually exclusive")
	_, err = requestedBuildCacheMode(false, true, true, false)
	requirements.ErrorContains(err, "mutually exclusive")
	_, err = requestedBuildCacheMode(false, true, false, true)
	requirements.ErrorContains(err, "mutually exclusive")

	mode, err := requestedBuildCacheMode(false, false, false, true)
	requirements.NoError(err)
	assertions.Equal(buildCacheModeScheduledAuto, mode)
}

func snapshotCacheBytes(t *testing.T, root string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = string(data)
		return nil
	}))
	return out
}

func snapshotMessagesDatasetBytes(t *testing.T, root string) map[string]string {
	t.Helper()
	return snapshotCacheBytes(t, filepath.Join(root, tableMessages))
}

func TestRebuildCacheAfterWriteReturnsError(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	require.NoError(st.Close())

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	sentinel := errors.New("cache export sentinel")
	buildCacheBeforeMessagesExportHook = func() error { return sentinel }
	t.Cleanup(func() { buildCacheBeforeMessagesExportHook = nil })

	err := rebuildCacheAfterWrite(t.Context(), dbPath, invocationFromContext(testCtx))
	require.ErrorIs(err, sentinel)
	require.ErrorContains(err, "refresh analytics cache")
}

// Import commands refresh the cache with their own context after Ctrl-C.
// Rows the import already committed must still reach the cache.
func TestRebuildCacheAfterWriteRefreshesWithCancelledContext(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	analyticsDir := cfg.AnalyticsDir()

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	source, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(
		source.ID, "!interrupted-import:example.org", "direct_chat", "Interrupted import",
	)
	require.NoError(err)
	sentAt := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	_, err = st.UpsertMessage(&store.Message{
		ConversationID:  conversationID,
		SourceID:        source.ID,
		SourceMessageID: "interrupted-import-1",
		MessageType:     "beeper",
		SentAt:          sql.NullTime{Time: sentAt, Valid: true},
		ReceivedAt:      sql.NullTime{Time: sentAt, Valid: true},
		Snippet:         sql.NullString{String: "committed before cancel", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.Close())
	require.True(cacheNeedsBuildContext(t.Context(), dbPath, analyticsDir).NeedsBuild,
		"committed rows without a cache must need a build")

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(rebuildCacheAfterWrite(cancelled, dbPath, invocationFromContext(testCtx)))

	assert.False(cacheNeedsBuildContext(t.Context(), dbPath, analyticsDir).NeedsBuild,
		"the refresh must publish committed rows despite the cancelled context")
}

func TestRebuildCacheAfterDerivedRepairRefreshesCurrentCache(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	analyticsDir := cfg.AnalyticsDir()
	var logs strings.Builder
	invocationFromContext(testCtx).logger = slog.New(slog.NewTextHandler(&logs, nil))

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	source, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(
		source.ID, "!cache-repair:example.org", "direct_chat", "Cache repair",
	)
	require.NoError(err)
	require.NoError(st.SetConversationPolicyOverride(
		t.Context(), source.ID, "!cache-repair:example.org", conversationpolicy.Full))
	sentAt := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	messageID, err := st.UpsertMessage(&store.Message{
		ConversationID:  conversationID,
		SourceID:        source.ID,
		SourceMessageID: "repair-cache-1",
		MessageType:     "beeper",
		SentAt:          sql.NullTime{Time: sentAt, Valid: true},
		ReceivedAt:      sql.NullTime{Time: sentAt, Valid: true},
		Snippet:         sql.NullString{String: "stale snippet", Valid: true},
		HasAttachments:  true,
		AttachmentCount: 1,
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageBody(
		messageID,
		sql.NullString{String: "stale body", Valid: true},
		sql.NullString{},
	))
	raw, err := json.Marshal(map[string]any{
		"id":         "repair-cache-1",
		"chatID":     "!cache-repair:example.org",
		"accountID":  "signal",
		"senderID":   "@user-a:example.org",
		"senderName": "User A",
		"timestamp":  sentAt,
		"type":       "IMAGE",
		"text":       "https://example.com/post",
		"attachments": []map[string]any{{
			"id": "mxc://example.org/share", "type": "img", "mimeType": "image/jpeg",
		}},
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageRawWithFormat(messageID, raw, "beeper_json"))
	require.NoError(st.ReplaceMessageBeeperAttachments(messageID, []store.AttachmentRef{{
		MimeType:           "image/jpeg",
		StoragePath:        "mxc://example.org/share",
		SourceAttachmentID: "beeper:mxc://example.org/share",
		MediaType:          "image",
	}}))
	initialArchiveRevision, err := st.DerivedDataRevisionContext(testCtx)
	require.NoError(err)
	require.NoError(st.Close())

	_, err = buildCache(t.Context(), dbPath, analyticsDir, true)
	require.NoError(err, "build current-schema cache before repair")
	initialState, err := query.ReadCacheSyncState(analyticsDir)
	require.NoError(err)
	assert.Equal(query.CacheSchemaVersion, initialState.SchemaVersion)
	assert.Equal(initialArchiveRevision, initialState.DerivedDataRevision)

	readCached := func() (string, any) {
		t.Helper()
		engine, openErr := query.NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
		require.NoError(openErr)
		result, queryErr := engine.QuerySQL(t.Context(), `
			SELECT m.snippet, a.attachment_metadata
			FROM messages m
			JOIN attachments a ON a.message_id = m.id
			WHERE m.source_message_id = 'repair-cache-1'`)
		closeErr := engine.Close()
		require.NoError(queryErr)
		require.NoError(closeErr)
		require.Len(result.Rows, 1)
		return fmt.Sprint(result.Rows[0][0]), result.Rows[0][1]
	}

	beforeSnippet, beforeMetadata := readCached()
	assert.Equal("stale snippet", beforeSnippet)
	assert.Nil(beforeMetadata)

	st, err = store.Open(dbPath)
	require.NoError(err)
	sum, err := rederive.Run(
		testCtx, st, "beeper", source.Identifier, source.ID, nil,
	)
	require.NoError(err)
	require.Zero(sum.Errors)
	require.NoError(st.Close())

	staleness := cacheNeedsBuild(dbPath, analyticsDir)
	require.True(staleness.NeedsBuild)
	assert.True(staleness.HasDerivedDataDrift)
	assert.True(staleness.FullRebuild,
		"an incremental append cannot replace already-cached repaired rows")

	st, err = store.Open(dbPath)
	require.NoError(err)
	repairedArchiveRevision, err := st.DerivedDataRevisionContext(testCtx)
	require.NoError(err)
	require.NoError(st.Close())
	require.NoError(rebuildCacheAfterWrite(t.Context(), dbPath, invocationFromContext(testCtx)))
	assert.Contains(logs.String(), "cache rebuilt")
	assert.Contains(logs.String(), "exported=")
	repairedState, err := query.ReadCacheSyncState(analyticsDir)
	require.NoError(err)
	assert.Greater(repairedState.DerivedDataRevision, initialState.DerivedDataRevision,
		"completed rederive advances the existing revision")
	assert.Equal(repairedArchiveRevision, repairedState.DerivedDataRevision)
	afterSnippet, afterMetadata := readCached()
	assert.Equal("https://example.com/post", afterSnippet)
	require.NotNil(afterMetadata)
	assert.JSONEq(`{"shared_url":"https://example.com/post"}`, fmt.Sprint(afterMetadata))
}

func TestRebuildCacheAfterMixedBeeperMetadataRefreshRebuildsExistingRows(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	analyticsDir := cfg.AnalyticsDir()
	invocationFromContext(testCtx).logger = testDiscardLogger()

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	source, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!mixed:example.org", "direct_chat", "Mixed")
	require.NoError(err)
	require.NoError(st.SetConversationPolicyOverride(
		t.Context(), source.ID, "!mixed:example.org", conversationpolicy.Full))
	insertMessage := func(id string, sentAt time.Time) int64 {
		messageID, insertErr := st.UpsertMessage(&store.Message{
			ConversationID: conversationID, SourceID: source.ID, SourceMessageID: id,
			MessageType: "beeper", SentAt: sql.NullTime{Time: sentAt, Valid: true},
			ReceivedAt: sql.NullTime{Time: sentAt, Valid: true}, HasAttachments: true, AttachmentCount: 1,
		})
		require.NoError(insertErr)
		return messageID
	}
	oldMessageID := insertMessage("mixed-old", time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC))
	require.NoError(st.ReplaceMessageBeeperAttachments(oldMessageID, []store.AttachmentRef{{
		StoragePath: "aa/" + strings.Repeat("a", 64), SourceAttachmentID: "beeper:old",
		Metadata:  `{"source_transcript":{"provider":"beeper","text":"old"}}`,
		MediaType: "voice_note", Role: store.AttachmentRoleStandalone,
		RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}}))
	require.NoError(st.Close())
	require.NoError(func() error { _, buildErr := buildCache(t.Context(), dbPath, analyticsDir, true); return buildErr }())

	st, err = store.Open(dbPath)
	require.NoError(err)
	newMessageID := insertMessage("mixed-new", time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC))
	require.NoError(st.ReplaceMessageBeeperAttachments(newMessageID, []store.AttachmentRef{{
		StoragePath: "bb/" + strings.Repeat("b", 64), SourceAttachmentID: "beeper:new",
		Metadata:  `{"source_transcript":{"provider":"beeper","text":"new"}}`,
		MediaType: "voice_note", Role: store.AttachmentRoleStandalone,
		RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}}))
	require.NoError(st.ReplaceMessageBeeperAttachments(oldMessageID, []store.AttachmentRef{{
		StoragePath: "aa/" + strings.Repeat("a", 64), SourceAttachmentID: "beeper:old",
		Metadata:  `{"source_transcript":{"provider":"beeper","text":"refreshed"}}`,
		MediaType: "voice_note", Role: store.AttachmentRoleStandalone,
		RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}}))
	require.NoError(st.Close())

	staleness := cacheNeedsBuild(dbPath, analyticsDir)
	require.True(staleness.NeedsBuild)
	assert.True(staleness.HasDerivedDataDrift)
	assert.True(staleness.FullRebuild)
	require.NoError(rebuildCacheAfterWrite(t.Context(), dbPath, invocationFromContext(testCtx)))
	engine, err := query.NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	require.NoError(err)
	result, err := engine.QuerySQL(testCtx, `
		SELECT m.source_message_id, a.attachment_metadata
		FROM messages m JOIN attachments a ON a.message_id = m.id
		WHERE m.source_message_id IN ('mixed-old', 'mixed-new')
		ORDER BY m.source_message_id`)
	require.NoError(err)
	require.NoError(engine.Close())
	require.Len(result.Rows, 2)
	assert.Equal("mixed-new", fmt.Sprint(result.Rows[0][0]))
	assert.JSONEq(`{"source_transcript":{"provider":"beeper","text":"new"}}`, fmt.Sprint(result.Rows[0][1]))
	assert.Equal("mixed-old", fmt.Sprint(result.Rows[1][0]))
	assert.JSONEq(`{"source_transcript":{"provider":"beeper","text":"refreshed"}}`, fmt.Sprint(result.Rows[1][1]))
}

func TestScheduledCacheRefreshSkipsWhenAutoBuildCacheDisabled(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
		Analytics: config.AnalyticsConfig{
			AutoBuildCache: false,
		},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	builds := 0
	oldRunBuild := runScheduledBuildCacheSubprocess
	runScheduledBuildCacheSubprocess = func(context.Context) error {
		builds++
		return errors.New("unexpected scheduled cache build")
	}
	t.Cleanup(func() { runScheduledBuildCacheSubprocess = oldRunBuild })

	err := rebuildCacheAfterScheduledSync(testCtx, "disabled")
	require.NoError(err)
	assert.Zero(builds, "disabled auto_build_cache must not start a cache build")
}

func TestFailedAutomaticCacheBuildSchedulesRetry(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{
		HomeDir:   tmpDir,
		Data:      config.DataConfig{DataDir: tmpDir},
		Analytics: config.AnalyticsConfig{AutoBuildCache: true},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})

	sentinel := errors.New("synthetic cache build failure")
	oldRunBuild := runScheduledBuildCacheSubprocess
	runScheduledBuildCacheSubprocess = func(context.Context) error { return sentinel }
	t.Cleanup(func() { runScheduledBuildCacheSubprocess = oldRunBuild })
	type retry struct {
		delay      time.Duration
		identifier string
	}
	var retries []retry
	schedule := func(delay time.Duration, identifier string) {
		retries = append(retries, retry{delay, identifier})
	}

	err := rebuildCacheNow(testCtx, "muesli", schedule)
	require.ErrorIs(err, sentinel)
	assert.Equal([]retry{{15 * time.Minute, "muesli"}}, retries,
		"unchanged scans request no build, so a failure must schedule its own retry")

	shutdownCtx, cancel := context.WithCancel(testCtx)
	runScheduledBuildCacheSubprocess = func(ctx context.Context) error {
		cancel()
		return ctx.Err()
	}
	err = rebuildCacheNow(shutdownCtx, "muesli", schedule)
	require.ErrorIs(err, context.Canceled)
	assert.Len(retries, 1, "a build canceled by shutdown schedules no retry")
}

func TestScheduledCacheBuildDelay(t *testing.T) {
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name         string
		staleness    cacheStaleness
		interval     time.Duration
		wantDelay    time.Duration
		wantThrottle bool
	}{
		{
			name: "disabled interval",
			staleness: cacheStaleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(-time.Minute),
			},
		},
		{
			name: "unusable publication",
			staleness: cacheStaleness{
				PublishedAt: now.Add(-time.Minute),
			},
			interval: 6 * time.Hour,
		},
		{
			name: "recent publication",
			staleness: cacheStaleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(-time.Hour),
			},
			interval:     6 * time.Hour,
			wantDelay:    5 * time.Hour,
			wantThrottle: true,
		},
		{
			name: "elapsed interval",
			staleness: cacheStaleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(-6 * time.Hour),
			},
			interval: 6 * time.Hour,
		},
		{
			name: "small future skew",
			staleness: cacheStaleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(time.Hour),
			},
			interval:     6 * time.Hour,
			wantDelay:    7 * time.Hour,
			wantThrottle: true,
		},
		{
			name: "maximum future skew",
			staleness: cacheStaleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(6 * time.Hour),
			},
			interval:     6 * time.Hour,
			wantDelay:    12 * time.Hour,
			wantThrottle: true,
		},
		{
			name: "large future skew",
			staleness: cacheStaleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(6*time.Hour + time.Nanosecond),
			},
			interval: 6 * time.Hour,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			delay, throttle := scheduledCacheBuildDelay(tt.staleness, tt.interval, now)
			assert.Equal(t, tt.wantThrottle, throttle)
			assert.Equal(t, tt.wantDelay, delay)
		})
	}
}

func TestScheduledCacheRefreshHandlesUnsentDrift(t *testing.T) {
	t.Run("clean indexed state", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := newUnsentCacheFixture(t)
		require.NoError(f.store.ReplaceMessageLabels(f.draftID, nil))
		_, err := buildCacheAuto(t.Context(), f.dbPath, f.analytics)
		require.NoError(err)

		_, err = f.store.DB().ExecContext(t.Context(), `INSERT INTO imap_message_memberships (source_id, mailbox, uidvalidity, uid, message_id, flags) VALUES (?, 'Drafts', 1, 1, ?, '["\\draft"]')`, f.sourceID, f.draftID)
		require.NoError(err)
		indexed, err := cacheNeedsBuildForServing(t.Context(), f.dbPath, f.analytics)
		require.NoError(err)
		require.True(indexed.NeedsBuild, "%+v", indexed)
		require.True(indexed.HasRelatedRowDrift, "%+v", indexed)
		var indexedReads atomic.Int64
		observeCacheSQLiteReads(t, f.store, f.dbPath, func(table, column string) {
			if table == "sync_runs" && column == "messages_added" {
				indexedReads.Add(1)
			}
		})
		drift := cacheNeedsBuildForScheduledRefresh(t.Context(), f.dbPath, f.analytics)
		assert.Positive(indexedReads.Load(), "indexed state is checked before full hashes")
		assert.True(drift.NeedsBuild)
		assert.True(drift.HasUnsentDrift)
	})
	t.Run("new mail already requires build", func(t *testing.T) {
		t.Setenv("MSGVAULT_FORCE_CSV_SNAPSHOT", "1")
		require := require.New(t)
		assert := assert.New(t)
		f := newUnsentCacheFixture(t)
		_, err := f.store.UpsertMessage(&store.Message{
			SourceID: f.sourceID, ConversationID: f.conversationID, SourceMessageID: "new-mail", MessageType: "email",
			SenderID: sql.NullInt64{Int64: f.aliceID, Valid: true}, SentAt: sql.NullTime{Time: f.sentAt.Add(time.Hour), Valid: true},
		})
		require.NoError(err)
		_, err = f.store.ReconcileMessageLabels(t.Context(), f.draftID, []int64{f.sentLabelID}, true)
		require.NoError(err)

		var unsentReads atomic.Int64
		observeCacheSQLiteReads(t, f.store, f.dbPath, func(table, column string) {
			if table == "messages" && column == "is_sent" {
				unsentReads.Add(1)
			}
		})

		var preflightReads int64
		builds := 0
		originalBuild := runScheduledBuildCacheSubprocess
		runScheduledBuildCacheSubprocess = func(context.Context) error {
			builds++
			preflightReads = unsentReads.Load()
			_, err := buildCacheScheduled(t.Context(), f.dbPath, f.analytics, 0, time.Now)
			return err
		}
		t.Cleanup(func() { runScheduledBuildCacheSubprocess = originalBuild })
		cfg := &config.Config{
			Data:      config.DataConfig{DataDir: filepath.Dir(f.analytics), DatabaseURL: f.dbPath},
			Analytics: config.AnalyticsConfig{AutoBuildCache: true},
		}
		ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
		require.NoError(rebuildCacheNow(ctx, "synthetic-source", nil))
		assert.Equal(1, builds)
		assert.Zero(preflightReads, "new-mail drift already requires the authoritative builder; preflight must defer the unsent scan")
		assert.Positive(unsentReads.Load(), "the lock-held builder still checks unsent state")
	})
}

// The store opens a fixed driver name, so observation attaches to that driver
// and filters connections by file identity, including resolved temp paths.
func observeCacheSQLiteReads(t *testing.T, st *store.Store, path string, observe func(table, column string)) {
	t.Helper()
	require := require.New(t)
	info, err := os.Stat(path)
	require.NoError(err)
	driver, ok := st.DB().Driver().(*sqlite3.SQLiteDriver)
	require.True(ok)
	original := driver.ConnectHook
	driver.ConnectHook = func(conn *sqlite3.SQLiteConn) error {
		if err := original(conn); err != nil {
			return err
		}
		if actual, err := os.Stat(conn.GetFilename("main")); err == nil && os.SameFile(actual, info) {
			conn.RegisterAuthorizer(func(action int, table, column, _ string) int {
				if action == sqlite3.SQLITE_READ {
					observe(table, column)
				}
				return sqlite3.SQLITE_OK
			})
		}
		return nil
	}
	t.Cleanup(func() { driver.ConnectHook = original })
}

func TestScheduledCacheRefreshMinimumInterval(t *testing.T) {
	cfg := testConfigValue()

	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	sentinel := errors.New("cache build sentinel")
	tests := []struct {
		name                string
		publishedAt         time.Time
		fullRebuildRequired bool
		buildErr            error
		wantBuilds          int
	}{
		{
			name:        "recent publication suppresses build",
			publishedAt: now.Add(-time.Hour),
		},
		{
			name:                "recent partial publication suppresses build",
			publishedAt:         now.Add(-time.Hour),
			fullRebuildRequired: true,
		},
		{
			name:                "elapsed partial publication permits repair",
			publishedAt:         now.Add(-7 * time.Hour),
			fullRebuildRequired: true,
			wantBuilds:          1,
		},
		{
			name:        "elapsed interval permits build",
			publishedAt: now.Add(-7 * time.Hour),
			wantBuilds:  1,
		},
		{
			name:        "large future skew permits repair build",
			publishedAt: now.Add(7 * time.Hour),
			wantBuilds:  1,
		},
		{
			name:        "failed build does not advance publication",
			publishedAt: now.Add(-7 * time.Hour),
			buildErr:    sentinel,
			wantBuilds:  1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			tmpDir := setupTestSQLiteEmpty(t)
			dbPath := filepath.Join(tmpDir, "test.db")
			analyticsDir := filepath.Join(tmpDir, "analytics")
			writeSyncStateAt(t, analyticsDir, 0, now.Add(-24*time.Hour))
			createFakeParquet(t, analyticsDir)

			state, err := query.ReadCacheSyncState(analyticsDir)
			requirements.NoError(err)
			state.PublishedAt = tt.publishedAt
			state.FullRebuildRequired = tt.fullRebuildRequired
			stateData, err := json.Marshal(state)
			requirements.NoError(err)
			requirements.NoError(os.WriteFile(query.CacheStatePath(analyticsDir), stateData, 0o600))

			db, err := sql.Open("sqlite3", dbPath)
			requirements.NoError(err)
			_, err = db.ExecContext(t.Context(), `
				INSERT INTO messages (id, source_id, source_message_id, sent_at)
				VALUES (1, 1, 'new-message', ?)
			`, now)
			requirements.NoError(err)
			requirements.NoError(db.Close())

			savedCfg := cfg
			cfg = &config.Config{
				HomeDir: tmpDir,
				Data: config.DataConfig{
					DataDir:     tmpDir,
					DatabaseURL: dbPath,
				},
				Analytics: config.AnalyticsConfig{
					AutoBuildCache:     true,
					MinRebuildInterval: 6 * time.Hour,
				},
			}
			t.Cleanup(func() { cfg = savedCfg })
			testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})

			oldNow := scheduledCacheBuildNow
			scheduledCacheBuildNow = func() time.Time { return now }
			t.Cleanup(func() { scheduledCacheBuildNow = oldNow })

			builds := 0
			oldRunBuild := runScheduledBuildCacheSubprocess
			runScheduledBuildCacheSubprocess = func(context.Context) error {
				builds++
				return tt.buildErr
			}
			t.Cleanup(func() { runScheduledBuildCacheSubprocess = oldRunBuild })

			err = rebuildCacheAfterScheduledSync(testCtx, "test-source")
			if tt.buildErr != nil {
				requirements.ErrorIs(err, tt.buildErr)
			} else {
				requirements.NoError(err)
			}
			assertions.Equal(tt.wantBuilds, builds)

			after, err := query.ReadCacheSyncState(analyticsDir)
			requirements.NoError(err)
			assertions.Equal(tt.publishedAt, after.PublishedAt)
		})
	}
}

func TestRepairEncodingReturnsCacheRefreshError(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	stateFile := filepath.Join(cfg.AnalyticsDir(), "_last_sync.json")
	require.NoError(os.MkdirAll(cfg.AnalyticsDir(), 0o755))
	require.NoError(os.WriteFile(stateFile, []byte(`{"schema_version":18}`), 0o600))

	sentinel := errors.New("repair cache sentinel")
	buildCacheBeforeMessagesExportHook = func() error { return sentinel }
	t.Cleanup(func() { buildCacheBeforeMessagesExportHook = nil })

	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)
	err := runRepairEncodingLocal(cmd)
	require.ErrorIs(err, sentinel)
	require.ErrorContains(err, "encoding repair completed")
	require.ErrorContains(err, "analytics cache refresh failed")
	require.NoFileExists(stateFile,
		"a failed post-repair rebuild must leave the old cache marked stale")
}

func TestScheduledCacheRefreshFailurePreservesCompletedSyncRun(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	const identifier = "imaps://user@example.com@imap.example.com:993"
	source, err := st.GetOrCreateSource(sourceTypeIMAP, identifier)
	require.NoError(err)
	syncID, err := st.StartSync(source.ID, "full")
	require.NoError(err)
	require.NoError(st.UpdateSyncCheckpoint(syncID, &store.Checkpoint{
		MessagesProcessed: 7,
		MessagesAdded:     5,
		MessagesUpdated:   2,
	}))
	require.NoError(st.CompleteSync(syncID, "cursor-2"))

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
		Analytics: config.AnalyticsConfig{
			AutoBuildCache: true,
		},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	sentinel := errors.New("scheduled cache sentinel")
	oldRunBuild := runScheduledBuildCacheSubprocess
	runScheduledBuildCacheSubprocess = func(context.Context) error { return sentinel }
	t.Cleanup(func() { runScheduledBuildCacheSubprocess = oldRunBuild })

	getOAuthMgr := func(ctx context.Context, _ string) (*oauth.Manager, error) {
		return nil, errors.New("unexpected Gmail OAuth path")
	}
	err = runScheduledSync(testCtx, identifier, st, getOAuthMgr, invocationFromContext(testCtx))
	require.ErrorIs(err, sentinel, "cache failure must reach the scheduled job result")
	require.ErrorContains(err, "refresh analytics cache")

	latest, err := st.GetLatestSync(source.ID)
	require.NoError(err)
	assert.Equal(syncID, latest.ID)
	assert.Equal(store.SyncStatusCompleted, latest.Status)
	assert.Equal(int64(7), latest.MessagesProcessed)
	assert.Equal(int64(5), latest.MessagesAdded)
	assert.Equal(int64(2), latest.MessagesUpdated)
}

func TestConversationTypeDriftDetectedAndRepairedByDerivedRefresh(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := setupTestSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := buildCache(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	before, err := query.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	requirements.NotEmpty(before.ConversationTypesFingerprint)
	messagesBefore := snapshotMessagesDatasetBytes(t, analyticsDir)

	clean := cacheNeedsBuild(dbPath, analyticsDir)
	requirements.False(clean.NeedsBuild,
		"fresh build must not report staleness (reason: %q)", clean.Reason)

	st, err := store.Open(dbPath)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(
		t.Context(),
		`UPDATE conversations SET conversation_type = 'group_chat' WHERE id = 102`)
	requirements.NoError(err)
	requirements.NoError(st.Close())

	staleness := cacheNeedsBuild(dbPath, analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasConversationTypeDrift)
	assertions.False(staleness.FullRebuild,
		"type drift without new messages must stay repairable by the derived refresh")
	assertions.True(derivedDriftOnly(staleness))
	assertions.Contains(staleness.Reason, "conversation metadata changed")

	result, err := buildCacheDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.False(result.Skipped)

	after, err := query.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	assertions.NotEqual(before.ConversationTypesFingerprint, after.ConversationTypesFingerprint)
	assertions.Equal(messagesBefore,
		snapshotMessagesDatasetBytes(t, analyticsDir),
		"derived refresh must not rewrite message facts")

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(tmp, "types-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { require.NoError(t, duckDB.Close()) }()
	var conversationsType string
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT conversation_type FROM read_parquet(?) WHERE id = 102
	`, filepath.Join(analyticsDir, tableConversations, "*.parquet")).Scan(&conversationsType))
	assertions.Equal("group_chat", conversationsType,
		"republished conversations dataset must carry the new type")
	var staleActivityRows int64
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT count(*)
		FROM read_parquet(?, hive_partitioning = true)
		WHERE conversation_id = 102 AND conversation_type <> 'group_chat'
	`, filepath.Join(
		analyticsDir, identityindex.DatasetActivity, "**", "*.parquet",
	)).Scan(&staleActivityRows))
	assertions.Zero(staleActivityRows,
		"rebuilt activity rows must embed the new conversation type")

	repaired := cacheNeedsBuild(dbPath, analyticsDir)
	assertions.False(repaired.NeedsBuild,
		"repaired cache must be clean (reason: %q)", repaired.Reason)
}

func TestConversationTitleDriftDetectedAndRepairedByDerivedRefresh(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := setupTestSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := buildCache(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	messagesBefore := snapshotMessagesDatasetBytes(t, analyticsDir)

	st, err := store.Open(dbPath)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(
		t.Context(),
		`UPDATE conversations SET title = 'Updated cache title' WHERE id = 102`)
	requirements.NoError(err)
	requirements.NoError(st.Close())

	staleness := cacheNeedsBuild(dbPath, analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasConversationTypeDrift)
	assertions.False(staleness.FullRebuild,
		"title drift without new messages must stay repairable by the derived refresh")
	assertions.Contains(staleness.Reason, "conversation metadata changed")

	result, err := buildCacheDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.Equal(messagesBefore, snapshotMessagesDatasetBytes(t, analyticsDir),
		"derived refresh must not rewrite message facts")

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(tmp, "title-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { require.NoError(t, duckDB.Close()) }()
	var title string
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT title FROM read_parquet(?) WHERE id = 102
	`, filepath.Join(analyticsDir, tableConversations, "*.parquet")).Scan(&title))
	assertions.Equal("Updated cache title", title)
}

func TestCSVInvalidConversationTitleKeepsIncrementalCacheFresh(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	t.Setenv("MSGVAULT_FORCE_CSV_SNAPSHOT", "1")
	tmp := setupTestSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(err)
	_, err = db.ExecContext(t.Context(), `UPDATE conversations SET title = CAST(X'4261642080' AS TEXT) WHERE id = 102`)
	require.NoError(err)
	require.NoError(db.Close())

	_, err = buildCache(t.Context(), dbPath, analyticsDir, true)
	require.NoError(err)
	fresh := cacheNeedsBuild(dbPath, analyticsDir)
	assert.False(fresh.NeedsBuild, "unchanged invalid title must match the published snapshot: %s", fresh.Reason)

	db, err = sql.Open("sqlite3", dbPath)
	require.NoError(err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO messages (id, conversation_id, source_id, source_message_id, sent_at)
		VALUES (99, 102, 1, 'msg99', '2026-09-23 10:00:00')`)
	require.NoError(err)
	require.NoError(db.Close())
	appendState := cacheNeedsBuild(dbPath, analyticsDir)
	assert.True(appendState.HasNew)
	assert.False(appendState.HasConversationTypeDrift, "unchanged title must not look like metadata drift")
	assert.False(appendState.FullRebuild, "new messages alone remain eligible for incremental export")

	db, err = sql.Open("sqlite3", dbPath)
	require.NoError(err)
	_, err = db.ExecContext(t.Context(), `UPDATE conversations SET title = 'Changed title' WHERE id = 102`)
	require.NoError(err)
	require.NoError(db.Close())
	changed := cacheNeedsBuild(dbPath, analyticsDir)
	assert.True(changed.NeedsBuild)
	assert.True(changed.HasConversationTypeDrift, "a real title change must still be detected")
	assert.True(changed.FullRebuild, "metadata drift with a new message requires rewriting committed rows")
}

func TestFullBuildForcedWhenTypeDriftCoincidesWithNewMessages(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := setupTestSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := buildCache(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)

	st, err := store.Open(dbPath)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `
		UPDATE conversations SET conversation_type = 'group_chat' WHERE id = 102;
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, sent_at, subject, snippet)
			VALUES (99, 102, 1, 'msg99', '2026-07-21 10:00:00', 'Late', 'Preview');
	`)
	requirements.NoError(err)
	requirements.NoError(st.Close())

	staleness := cacheNeedsBuild(dbPath, analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasNew)
	assertions.True(staleness.HasConversationTypeDrift)
	assertions.True(staleness.FullRebuild,
		"incremental append cannot rewrite committed activity rows under a changed type")
	assertions.False(derivedDriftOnly(staleness))
}

// TestParticipantDisplayNameDriftDetectedAndRepairedByDerivedRefresh pins
// display-name changes to the derived-only cache path: participants.parquet
// and relationship_people must be republished, while message facts remain
// byte-identical and no full rebuild is required.
func TestParticipantDisplayNameDriftDetectedAndRepairedByDerivedRefresh(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := setupTestSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := buildCache(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	before, err := query.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	messagesBefore := snapshotMessagesDatasetBytes(t, analyticsDir)

	clean := cacheNeedsBuild(dbPath, analyticsDir)
	requirements.False(clean.NeedsBuild,
		"fresh build must not report staleness (reason: %q)", clean.Reason)

	st, err := store.Open(dbPath)
	requirements.NoError(err)
	// The identifier backfill API only fills an empty name. Clear the fixture
	// value first so the mutation exercises the production write path that must
	// advance ParticipantDisplayNameRevision without changing the identifier.
	_, err = st.DB().ExecContext(t.Context(), `UPDATE participants SET display_name = NULL WHERE id = 1`)
	requirements.NoError(err)
	updatedID, err := st.EnsureParticipantByIdentifier(
		"email", "alice@example.com", "Alice Updated",
	)
	requirements.NoError(err)
	requirements.Equal(int64(1), updatedID)
	requirements.NoError(st.Close())

	staleness := cacheNeedsBuild(dbPath, analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasParticipantDisplayNameDrift)
	assertions.False(staleness.FullRebuild,
		"display-name drift must stay repairable by the derived refresh")
	assertions.True(derivedDriftOnly(staleness))
	assertions.Contains(staleness.Reason, "participant display names changed")

	result, err := buildCacheDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.False(result.Skipped)

	after, err := query.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	assertions.NotEqual(
		before.ParticipantDisplayNameRevision,
		after.ParticipantDisplayNameRevision,
	)
	assertions.Equal(messagesBefore, snapshotMessagesDatasetBytes(t, analyticsDir),
		"derived refresh must not rewrite message facts")

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(tmp, "display-names-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { require.NoError(t, duckDB.Close()) }()
	var participantName string
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT display_name FROM read_parquet(?) WHERE id = 1
	`, filepath.Join(analyticsDir, tableParticipants, "*.parquet")).Scan(&participantName))
	assertions.Equal("Alice Updated", participantName,
		"republished participants dataset must carry the new display name")

	var displayLabel string
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT display_label FROM read_parquet(?) WHERE canonical_id = 1
	`, filepath.Join(analyticsDir, identityindex.DatasetPeople, "*.parquet")).Scan(&displayLabel))
	assertions.Equal("Alice Updated", displayLabel,
		"relationship_people label must use the republished participant name")
	var searchable bool
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT list_contains(search_values, 'alice updated')
		FROM read_parquet(?) WHERE canonical_id = 1
	`, filepath.Join(analyticsDir, identityindex.DatasetPeople, "*.parquet")).Scan(&searchable))
	assertions.True(searchable,
		"relationship_people search values must include the new display name")

	repaired := cacheNeedsBuild(dbPath, analyticsDir)
	assertions.False(repaired.NeedsBuild,
		"repaired cache must be clean (reason: %q)", repaired.Reason)
}

func TestRecipientSupportRefreshRestagesParticipantProjection(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	c, st := policyCacheFixture(t)
	_, err := st.DB().ExecContext(t.Context(), `
		INSERT INTO participants (id, email_address, display_name)
		VALUES (3, 'recipient@example.test', 'Synthetic Recipient');
		INSERT INTO conversation_participants (conversation_id, participant_id)
		VALUES (2, 3)
	`)
	requirements.NoError(err)
	requirements.NoError(st.ReplaceMessageRecipients(1, "to", []int64{3}, []string{"Synthetic Recipient"}))
	analyticsDir := c.AnalyticsDir()
	_, err = buildCache(t.Context(), c.DatabaseDSN(), analyticsDir, true)
	requirements.NoError(err)
	messagesBefore := snapshotMessagesDatasetBytes(t, analyticsDir)

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(c.Data.DataDir, "recipient-refresh-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { requirements.NoError(duckDB.Close()) }()
	var beforeName string
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT display_name FROM read_parquet(?) WHERE id = 3
	`, filepath.Join(analyticsDir, tableParticipants, "*.parquet")).Scan(&beforeName))
	assertions.Equal("Synthetic Recipient", beforeName,
		"the Full recipient envelope initially supports this participant name")

	requirements.NoError(st.ReplaceMessageRecipients(1, "to", nil, nil))
	staleness := cacheNeedsBuild(c.DatabaseDSN(), analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasRelatedRowDrift)
	assertions.False(staleness.HasParticipantDisplayNameDrift,
		"recipient evidence changes without bumping the participant display-name revision")

	result, err := buildCacheAuto(t.Context(), c.DatabaseDSN(), analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.Zero(result.ExportedCount,
		"a recipient-only repair must refresh derived projections without re-exporting messages")
	assertions.Equal(messagesBefore, snapshotMessagesDatasetBytes(t, analyticsDir),
		"a related-row refresh must not rewrite message facts")

	var afterName string
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT display_name FROM read_parquet(?) WHERE id = 3
	`, filepath.Join(analyticsDir, tableParticipants, "*.parquet")).Scan(&afterName))
	assertions.Empty(afterName,
		"removing the last Full recipient name support must withdraw it from participants.parquet")
	assertions.False(cacheNeedsBuild(c.DatabaseDSN(), analyticsDir).NeedsBuild)
}

func TestPersonLinkRefreshRestagesParticipantProjection(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	c, st := policyCacheFixture(t)
	person, _, err := st.CreatePersonFromParticipant(1)
	requirements.NoError(err)
	_, err = st.AddPersonContactPointContext(t.Context(), person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "cold@example.com",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	requirements.NoError(err)
	analyticsDir := c.AnalyticsDir()
	_, err = buildCache(t.Context(), c.DatabaseDSN(), analyticsDir, true)
	requirements.NoError(err)

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(c.Data.DataDir, "person-link-refresh-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { requirements.NoError(duckDB.Close()) }()
	cachedEmail := func() string {
		var email string
		requirements.NoError(duckDB.QueryRowContext(t.Context(), `
			SELECT email_address FROM read_parquet(?) WHERE id = 2
		`, filepath.Join(analyticsDir, tableParticipants, "*.parquet")).Scan(&email))
		return email
	}
	assertions.Empty(cachedEmail(), "a cold-room email stays hidden until a saved contact backs it")

	// Linking the cold-room participant to the person whose saved contact
	// point matches makes its email eligible without a display-name change.
	_, err = st.LinkParticipants(1, 2)
	requirements.NoError(err)
	staleness := cacheNeedsBuild(c.DatabaseDSN(), analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.False(staleness.HasParticipantDisplayNameDrift)
	result, err := buildCacheAuto(t.Context(), c.DatabaseDSN(), analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.Equal("cold@example.com", cachedEmail(),
		"a person link that backs the email must restage participants.parquet")
}

func TestContactAndPersonLinkRefreshRestagesParticipantIdentifiers(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	ctx := t.Context()
	c, st := policyCacheFixture(t)

	// Participant 1 already has Full-room history in policyCacheFixture.
	// Attach two merged email aliases on participant 1:
	// - cold-alias@example.com: backed only by a Cold room until a saved contact supports it.
	// - gmail-alias@example.com: merged from a participant backed by a live Gmail recipient.
	requirements.NoError(st.SetParticipantIdentifierContext(ctx, 1, "email", "cold-alias@example.com"))
	gmailSource, err := st.GetOrCreateSource("gmail", "alias-owner@example.com")
	requirements.NoError(err)
	gmailConv, err := st.EnsureConversation(ctx, gmailSource.ID, "alias-thread", "Alias thread")
	requirements.NoError(err)
	gmailMsg, err := st.UpsertMessageContext(ctx, &store.Message{
		SourceID: gmailSource.ID, SourceMessageID: "gmail-alias-msg",
		ConversationID: gmailConv, MessageType: "email",
		SentAt: sql.NullTime{Time: time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	requirements.NoError(err)
	aliasHolder, err := st.EnsureParticipantContext(ctx, "gmail-alias@example.com", "Gmail Alias", "example.com")
	requirements.NoError(err)
	requirements.NoError(st.ReplaceMessageRecipientSetContext(ctx, gmailMsg, store.RecipientSet{
		Type:           "to",
		ParticipantIDs: []int64{aliasHolder},
		DisplayNames:   []string{"Gmail Alias"},
		EmailAddresses: []string{"gmail-alias@example.com"},
	}))
	requirements.NoError(st.MergeParticipantsContext(ctx, aliasHolder, 1))

	person, _, err := st.CreatePersonFromParticipant(1)
	requirements.NoError(err)
	analyticsDir := c.AnalyticsDir()
	_, err = buildCache(ctx, c.DatabaseDSN(), analyticsDir, true)
	requirements.NoError(err)
	messagesBefore := snapshotMessagesDatasetBytes(t, analyticsDir)

	duckDB, err := duckdbutil.Open(
		ctx,
		duckdbutil.BuilderPolicy(filepath.Join(c.Data.DataDir, "contact-identifier-refresh-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { requirements.NoError(duckDB.Close()) }()

	hasIdentifier := func(value string) bool {
		t.Helper()
		var count int
		requirements.NoError(duckDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM read_parquet(?)
			WHERE participant_id = 1 AND identifier_type = 'email' AND identifier_value = ?`,
			filepath.Join(analyticsDir, tableParticipantIdentifiers, "*.parquet"), value).Scan(&count))
		return count > 0
	}
	isSearchable := func(value string) bool {
		t.Helper()
		var count int
		requirements.NoError(duckDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM read_parquet(?)
			WHERE list_contains(search_values, ?)`,
			filepath.Join(analyticsDir, identityindex.DatasetPeople, "*.parquet"), value).Scan(&count))
		return count > 0
	}

	assertions.False(hasIdentifier("cold-alias@example.com"), "cold-only alias stays hidden before curated support")
	assertions.False(isSearchable("cold-alias@example.com"))
	assertions.True(hasIdentifier("gmail-alias@example.com"), "independently supported Gmail alias is published")
	assertions.True(isSearchable("gmail-alias@example.com"))

	// Adding a saved contact point bumps participant_display_name_revision, not
	// participant_identifier_revision. Derived refresh must still re-stage
	// participant_identifiers and expose the newly supported alias.
	beforeIdentRev, err := st.ParticipantIdentifierRevisionContext(ctx)
	requirements.NoError(err)
	cp, err := st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "cold-alias@example.com",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	requirements.NoError(err)
	afterAddIdentRev, err := st.ParticipantIdentifierRevisionContext(ctx)
	requirements.NoError(err)
	assertions.Equal(beforeIdentRev, afterAddIdentRev)

	res, err := buildCacheAuto(ctx, c.DatabaseDSN(), analyticsDir)
	requirements.NoError(err)
	assertions.True(res.IdentityOnly)
	assertions.Equal(messagesBefore, snapshotMessagesDatasetBytes(t, analyticsDir))
	assertions.True(hasIdentifier("cold-alias@example.com"), "adding a saved contact exposes the alias")
	assertions.True(isSearchable("cold-alias@example.com"))
	assertions.True(hasIdentifier("gmail-alias@example.com"), "independent Gmail alias stays published")
	assertions.False(cacheNeedsBuild(c.DatabaseDSN(), analyticsDir).NeedsBuild)

	// Withdrawing the saved contact point must remove the Cold alias while
	// preserving the independently supported Gmail alias.
	requirements.NoError(st.SupersedePersonContactPointContext(ctx, person.ID, cp.Envelope.ID, nil))
	res, err = buildCacheAuto(ctx, c.DatabaseDSN(), analyticsDir)
	requirements.NoError(err)
	assertions.True(res.IdentityOnly)
	assertions.False(hasIdentifier("cold-alias@example.com"), "withdrawing saved contact removes Cold alias")
	assertions.False(isSearchable("cold-alias@example.com"))
	assertions.True(hasIdentifier("gmail-alias@example.com"), "independent Gmail alias survives withdrawal")
	assertions.True(isSearchable("gmail-alias@example.com"))
	assertions.False(cacheNeedsBuild(c.DatabaseDSN(), analyticsDir).NeedsBuild)

	// Linking an unbound Full-room participant to a person holding a saved
	// contact point bumps identity_revision without advancing
	// participant_identifier_revision or participant_display_name_revision.
	// Derived refresh must expose the alias after link and withdraw it after unlink.
	peerParticipant, err := st.EnsureParticipantContext(ctx, "curated-peer@example.com", "Curated Peer", "example.com")
	requirements.NoError(err)
	requirements.NoError(st.EnsureConversationParticipantContext(ctx, 2, peerParticipant, "member"))
	requirements.NoError(st.SetParticipantIdentifierContext(ctx, peerParticipant, "email", "linked-alias@example.com"))
	peerMsg, err := st.UpsertMessageContext(ctx, &store.Message{
		SourceID: gmailSource.ID, SourceMessageID: "peer-full-msg",
		ConversationID: gmailConv, MessageType: "email",
		SenderID: sql.NullInt64{Int64: peerParticipant, Valid: true},
		SentAt:   sql.NullTime{Time: time.Date(2026, 8, 9, 13, 0, 0, 0, time.UTC), Valid: true},
	})
	requirements.NoError(err)
	requirements.Positive(peerMsg)
	linkedCP, err := st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "linked-alias@example.com",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	requirements.NoError(err)
	_, err = buildCacheAuto(ctx, c.DatabaseDSN(), analyticsDir)
	requirements.NoError(err)
	hasPeerIdentifier := func(value string) bool {
		t.Helper()
		var count int
		requirements.NoError(duckDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM read_parquet(?)
			WHERE participant_id = ? AND identifier_type = 'email' AND identifier_value = ?`,
			filepath.Join(analyticsDir, tableParticipantIdentifiers, "*.parquet"), peerParticipant, value).Scan(&count))
		return count > 0
	}
	assertions.False(hasPeerIdentifier("linked-alias@example.com"), "unlinked peer alias stays hidden before link")
	assertions.False(isSearchable("linked-alias@example.com"))

	_, err = st.LinkParticipants(1, peerParticipant)
	requirements.NoError(err)
	staleness := cacheNeedsBuild(c.DatabaseDSN(), analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.False(staleness.HasParticipantIdentifierDrift)
	assertions.False(staleness.HasParticipantDisplayNameDrift)
	res, err = buildCacheAuto(ctx, c.DatabaseDSN(), analyticsDir)
	requirements.NoError(err)
	assertions.True(res.IdentityOnly)
	assertions.True(hasPeerIdentifier("linked-alias@example.com"), "linking to a person with saved contact exposes the alias")
	assertions.True(isSearchable("linked-alias@example.com"))
	assertions.True(hasIdentifier("gmail-alias@example.com"))
	assertions.False(cacheNeedsBuild(c.DatabaseDSN(), analyticsDir).NeedsBuild)

	requirements.NoError(st.SupersedePersonContactPointContext(ctx, person.ID, linkedCP.Envelope.ID, nil))
	res, err = buildCacheAuto(ctx, c.DatabaseDSN(), analyticsDir)
	requirements.NoError(err)
	assertions.True(res.IdentityOnly)
	assertions.False(hasPeerIdentifier("linked-alias@example.com"), "withdrawing saved contact removes linked peer alias")
	assertions.False(isSearchable("linked-alias@example.com"))
	assertions.True(hasIdentifier("gmail-alias@example.com"))
	assertions.False(cacheNeedsBuild(c.DatabaseDSN(), analyticsDir).NeedsBuild)
}

func TestRecipientOnlyRefreshRestagesParticipantIdentifiers(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	ctx := t.Context()
	c, st := policyCacheFixture(t)
	participantID, err := st.EnsureParticipantByPhone(
		ctx, "+15550100991", "Synthetic Native Recipient", "whatsapp",
	)
	requirements.NoError(err)
	requirements.NoError(st.EnsureConversationParticipantContext(ctx, 2, participantID, "member"))
	nativeSource, err := st.GetOrCreateSource("whatsapp", "native-archive@example.test")
	requirements.NoError(err)
	nativeConversationID, err := st.EnsureConversation(
		t.Context(), nativeSource.ID, "native-room", "Synthetic native room",
	)
	requirements.NoError(err)
	nativeMessageID, err := st.UpsertMessageContext(ctx, &store.Message{
		SourceID: nativeSource.ID, SourceMessageID: "native-message-1",
		ConversationID: nativeConversationID, MessageType: "whatsapp",
		SentAt: sql.NullTime{Time: time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(st.ReplaceMessageRecipientsContext(
		ctx, nativeMessageID, "to", []int64{participantID}, []string{"Synthetic Native Recipient"},
	))
	identifierRevision, err := st.ParticipantIdentifierRevisionContext(ctx)
	requirements.NoError(err)
	identifierWhere := store.FullParticipantIdentifierWhereSQLite("pi")
	var eligible int
	requirements.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*)
		FROM participant_identifiers pi
		WHERE pi.participant_id=? AND pi.identifier_type='whatsapp'
		  AND pi.identifier_value='+15550100991' AND `+identifierWhere),
		participantID).Scan(&eligible))
	assertions.Equal(1, eligible,
		"the native recipient message supports the identifier while the chat room is Cold")

	analyticsDir := c.AnalyticsDir()
	_, err = buildCache(t.Context(), c.DatabaseDSN(), analyticsDir, true)
	requirements.NoError(err)
	messagesBefore := snapshotMessagesDatasetBytes(t, analyticsDir)
	duckDB, err := duckdbutil.Open(
		ctx,
		duckdbutil.BuilderPolicy(filepath.Join(c.Data.DataDir, "recipient-identifier-refresh-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { requirements.NoError(duckDB.Close()) }()
	identifierCount := func() int {
		var count int
		requirements.NoError(duckDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM read_parquet(?)
			WHERE participant_id=? AND identifier_type='whatsapp'
			  AND identifier_value='+15550100991'`,
			filepath.Join(analyticsDir, tableParticipantIdentifiers, "*.parquet"), participantID).Scan(&count))
		return count
	}
	assertions.Equal(1, identifierCount(),
		"the full cache initially publishes the natively supported identifier")
	var searchableCount int
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM read_parquet(?)
		WHERE list_contains(search_values, '+15550100991')`,
		filepath.Join(analyticsDir, identityindex.DatasetPeople, "*.parquet")).Scan(&searchableCount))
	assertions.Equal(1, searchableCount, "the identity directory initially searches the native identifier")

	requirements.NoError(st.ReplaceMessageRecipientsContext(ctx, nativeMessageID, "to", nil, nil))
	afterRevision, err := st.ParticipantIdentifierRevisionContext(ctx)
	requirements.NoError(err)
	assertions.Equal(identifierRevision, afterRevision,
		"removing the last native recipient reference does not change the identifier mapping revision")
	staleness := cacheNeedsBuild(c.DatabaseDSN(), analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasRelatedRowDrift)
	assertions.False(staleness.HasParticipantIdentifierDrift)

	result, err := buildCacheAuto(t.Context(), c.DatabaseDSN(), analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.Zero(result.ExportedCount,
		"recipient-only repair must not re-export message facts")
	assertions.Equal(messagesBefore, snapshotMessagesDatasetBytes(t, analyticsDir),
		"recipient-only repair leaves message facts untouched")
	assertions.Zero(identifierCount(),
		"derived refresh must withdraw identifiers that no longer pass native history eligibility")
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM read_parquet(?)
		WHERE list_contains(search_values, '+15550100991')`,
		filepath.Join(analyticsDir, identityindex.DatasetPeople, "*.parquet")).Scan(&searchableCount))
	assertions.Zero(searchableCount,
		"relationship_people search values must drop the identifier after its last Full support is removed")
	assertions.False(cacheNeedsBuild(c.DatabaseDSN(), analyticsDir).NeedsBuild)
}

// TestParticipantIdentifierDriftDetectedAndRepairedByDerivedRefresh pins the
// staleness contract for identifier-mapping changes without message
// activity: SetParticipantIdentifier alone must surface as derived-only
// drift (never a full rebuild), and the derived refresh must republish the
// participant_identifiers dataset and rebuild relationship_people search
// values from the new mapping.
func TestParticipantIdentifierDriftDetectedAndRepairedByDerivedRefresh(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := setupTestSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := buildCache(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	before, err := query.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	messagesBefore := snapshotMessagesDatasetBytes(t, analyticsDir)

	clean := cacheNeedsBuild(dbPath, analyticsDir)
	requirements.False(clean.NeedsBuild,
		"fresh build must not report staleness (reason: %q)", clean.Reason)

	st, err := store.Open(dbPath)
	requirements.NoError(err)
	requirements.NoError(st.SetParticipantIdentifier(3, "email", "carol.alias@example.net"))
	requirements.NoError(st.Close())

	staleness := cacheNeedsBuild(dbPath, analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasParticipantIdentifierDrift)
	assertions.False(staleness.FullRebuild,
		"identifier drift without new messages must stay repairable by the derived refresh")
	assertions.True(derivedDriftOnly(staleness))
	assertions.Contains(staleness.Reason, "participant identifiers changed")

	result, err := buildCacheDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.False(result.Skipped)

	after, err := query.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	assertions.NotEqual(before.ParticipantIdentifierRevision, after.ParticipantIdentifierRevision)
	assertions.Equal(messagesBefore,
		snapshotMessagesDatasetBytes(t, analyticsDir),
		"derived refresh must not rewrite message facts")

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(tmp, "identifiers-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { require.NoError(t, duckDB.Close()) }()
	var mappedParticipant int64
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT participant_id FROM read_parquet(?)
		WHERE identifier_value = 'carol.alias@example.net'
	`, filepath.Join(analyticsDir, tableParticipantIdentifiers, "*.parquet")).Scan(&mappedParticipant))
	assertions.Equal(int64(3), mappedParticipant,
		"republished participant_identifiers dataset must carry the new mapping")
	var searchable bool
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT list_contains(search_values, 'carol.alias@example.net')
		FROM read_parquet(?) WHERE canonical_id = 3
	`, filepath.Join(
		analyticsDir, identityindex.DatasetPeople, "*.parquet",
	)).Scan(&searchable))
	assertions.True(searchable,
		"rebuilt relationship_people search values must include the new identifier")

	repaired := cacheNeedsBuild(dbPath, analyticsDir)
	assertions.False(repaired.NeedsBuild,
		"repaired cache must be clean (reason: %q)", repaired.Reason)
}

// TestParticipantIdentifierDriftCreatingParticipantRestagesParticipants pins
// the new-participant variant of identifier drift. Creating an identifier
// without message activity still adds a participants row that the derived
// refresh must publish; the message dataset must remain untouched.
func TestParticipantIdentifierDriftCreatingParticipantRestagesParticipants(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := setupTestSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := buildCache(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	before, err := query.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	messagesBefore := snapshotMessagesDatasetBytes(t, analyticsDir)

	st, err := store.Open(dbPath)
	requirements.NoError(err)
	const newParticipantID int64 = 5
	// This cache fixture intentionally uses the legacy participant schema, so
	// seed the new row directly and let the production identifier write create
	// the drift watermark. The refresh must publish the row even though it has
	// no message activity yet.
	_, err = st.DB().ExecContext(t.Context(), `
		INSERT INTO participants (id, email_address, domain, display_name)
		VALUES (?, ?, ?, ?)
	`, newParticipantID, "new-cache-participant@example.test", "example.test", "New Cache Participant")
	requirements.NoError(err)
	err = st.SetParticipantIdentifier(
		newParticipantID, "slack", "new-cache-participant",
	)
	requirements.NoError(err)
	requirements.NoError(st.Close())

	staleness := cacheNeedsBuild(dbPath, analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasParticipantIdentifierDrift)
	assertions.False(staleness.FullRebuild,
		"identifier drift that creates a participant must stay derived-only")
	assertions.True(derivedDriftOnly(staleness))
	assertions.Contains(staleness.Reason, "participant identifiers changed")

	result, err := buildCacheDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.False(result.Skipped)

	after, err := query.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	assertions.NotEqual(before.ParticipantIdentifierRevision, after.ParticipantIdentifierRevision)
	assertions.Equal(messagesBefore, snapshotMessagesDatasetBytes(t, analyticsDir),
		"derived refresh must not rewrite message facts")

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(tmp, "new-participant-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { require.NoError(t, duckDB.Close()) }()
	var exportedParticipantName string
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT display_name FROM read_parquet(?) WHERE id = ?
	`, filepath.Join(analyticsDir, tableParticipants, "*.parquet"), newParticipantID).Scan(&exportedParticipantName))
	assertions.Empty(exportedParticipantName,
		"the participant name remains hidden while its only evidence is in a cold chat room")

	repaired := cacheNeedsBuild(dbPath, analyticsDir)
	assertions.False(repaired.NeedsBuild,
		"repaired cache must be clean (reason: %q)", repaired.Reason)
}

// TestIncrementalBuildRepairsParticipantIdentifierDriftWithNewMessages pins
// that identifier drift coinciding with new messages does NOT escalate to a
// full rebuild the way link/membership/type drift does: identifiers are not
// baked into per-row activity facts, and incremental builds re-stage the
// participant_identifiers dataset in full anyway.
func TestIncrementalBuildRepairsParticipantIdentifierDriftWithNewMessages(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := setupTestSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := buildCache(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	messagesBefore := snapshotMessagesDatasetBytes(t, analyticsDir)

	st, err := store.Open(dbPath)
	requirements.NoError(err)
	requirements.NoError(st.SetParticipantIdentifier(3, "email", "carol.alias@example.net"))
	_, err = st.DB().ExecContext(t.Context(), `
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, sent_at, subject, snippet)
			VALUES (99, 102, 1, 'msg99', '2026-07-21 10:00:00', 'Late', 'Preview');
	`)
	requirements.NoError(err)
	requirements.NoError(st.Close())

	staleness := cacheNeedsBuild(dbPath, analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasNew)
	assertions.True(staleness.HasParticipantIdentifierDrift)
	assertions.False(staleness.FullRebuild,
		"identifier drift with new messages must stay incremental")
	assertions.False(derivedDriftOnly(staleness))

	result, err := buildCache(t.Context(), dbPath, analyticsDir, false)
	requirements.NoError(err)
	assertions.False(result.Skipped)
	messagesAfter := snapshotMessagesDatasetBytes(t, analyticsDir)
	for path, contents := range messagesBefore {
		assertions.Equal(contents, messagesAfter[path],
			"incremental build must leave committed shard %s untouched", path)
	}
	assertions.Greater(len(messagesAfter), len(messagesBefore),
		"incremental build must append a shard for the new message")

	repaired := cacheNeedsBuild(dbPath, analyticsDir)
	assertions.False(repaired.NeedsBuild,
		"incremental build must clear identifier drift (reason: %q)", repaired.Reason)
}

func TestRepairEncodingRebuildsCacheWithRegeneratedCalendarSnippet(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	dbPath := cfg.DatabaseDSN()
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	_, err := st.DB().ExecContext(t.Context(), `INSERT INTO sources
		(id, source_type, identifier, created_at, updated_at)
		VALUES (1, ?, 'alice@example.com/primary', datetime('now'), datetime('now'))`, gcal.SourceType)
	require.NoError(err, "insert calendar source")
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO conversations
		(id, source_id, source_conversation_id, conversation_type, title, created_at, updated_at)
		VALUES (1, 1, 'repair-calendar-conversation', ?, 'Calendar', datetime('now'), datetime('now'))`,
		gcal.ConversationType)
	require.NoError(err, "insert calendar conversation")

	canonicalBody := strings.Repeat("a", 198) + "\u2014after-boundary"
	brokenSnippet := strings.Repeat("a", 198) + "\xe2\x80"
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO messages
		(id, conversation_id, source_id, source_message_id, message_type, snippet, sent_at, size_estimate)
		VALUES (1, 1, 1, ?, ?, ?, datetime('now'), 1000)`,
		cacheCalendarBoundaryEventID, gcal.MessageTypeCalendarEvent, brokenSnippet)
	require.NoError(err, "insert damaged calendar message")
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO message_bodies (message_id, body_text) VALUES (1, ?)`, canonicalBody)
	require.NoError(err, "insert canonical calendar body")
	require.NoError(st.Close(), "close fixture store")

	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)
	cmd.SetContext(testCtx)
	require.NoError(runRepairEncodingLocal(cmd), "run local encoding repair")

	st, err = store.Open(dbPath)
	require.NoError(err, "reopen repaired store")
	defer func() { assert.NoError(st.Close()) }()
	var stored string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT snippet FROM messages WHERE id = 1`).Scan(&stored),
		"read repaired SQLite snippet")
	want := strings.Repeat("a", 198)
	assert.Equal(want, stored, "normal repair stores the canonical preview")
	assert.Equal(want, readCalendarBoundarySnippet(t, cfg.AnalyticsDir()),
		"normal repair full rebuild republishes the canonical preview")
}

func TestPersonDisplayNameDriftDetectedAndRepairedByDerivedRefresh(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	t.Cleanup(func() {
		if st != nil {
			_ = st.Close()
		}
	})
	alice, err := st.EnsureParticipant("alice@example.com", "Alice Observed", "example.com")
	requirements.NoError(err)
	source, err := st.GetOrCreateSource("gmail", "user@example.com")
	requirements.NoError(err)
	conv := insertExportMessagesConversation(t, st, source.ID, "conversation", "Test")
	insertExportMessagesMessage(t, st, source.ID, conv, "message", time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC), "body")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sender_id = ? WHERE source_id = ?`), alice, source.ID)
	requirements.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(alice)
	requirements.NoError(err)
	requirements.NoError(st.Close())
	st = nil
	_, err = buildCache(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	readiness, err := query.InspectCacheReadiness(analyticsDir)
	requirements.NoError(err)
	requirements.Equal(query.CacheReady, readiness)
	before, err := query.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	messagesBefore := snapshotMessagesDatasetBytes(t, analyticsDir)
	st, err = store.Open(dbPath)
	requirements.NoError(err)
	name := "Alice Curated"
	person, err = st.UpdatePersonDisplayName(person.ID, person.Revision, &name)
	requirements.NoError(err)
	requirements.NoError(st.Close())
	st = nil
	stale := cacheNeedsBuild(dbPath, analyticsDir)
	requirements.True(stale.NeedsBuild)
	assertions.True(stale.HasPersonDisplayNameDrift)
	assertions.False(stale.FullRebuild)
	assertions.True(derivedDriftOnly(stale))
	result, err := buildCacheDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.False(result.Skipped)
	after, err := query.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	assertions.NotEqual(before.Revision(), after.Revision())
	assertions.Equal(before.PersonDisplayNameRevision+1, after.PersonDisplayNameRevision)
	assertions.Equal(messagesBefore, snapshotMessagesDatasetBytes(t, analyticsDir))
	t.Logf("revision before=%s after=%s", before.Revision(), after.Revision())
	e, err := query.NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	requirements.NoError(err)
	people, err := e.SearchPeople(t.Context(), query.PersonSearchRequest{Query: name})
	requirements.NoError(err)
	requirements.Len(people.Rows, 1)
	assertions.Equal(name, people.Rows[0].DisplayLabel)
	assertions.False(people.Rows[0].PartialLabel)
	requirements.NoError(e.Close())
	assertions.False(cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)
	// Repeating the normalized name must leave the analytics cache fresh.
	st, err = store.Open(dbPath)
	requirements.NoError(err)
	sameName := "  " + name + "  "
	person, err = st.UpdatePersonDisplayName(person.ID, person.Revision, &sameName)
	requirements.NoError(err)
	requirements.NoError(st.Close())
	st = nil
	assertions.False(cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)
	// Deletion changes only identity_revision and must replace the binding projection.
	st, err = store.Open(dbPath)
	requirements.NoError(err)
	requirements.NoError(st.DeletePerson(person.ID, person.Revision))
	requirements.NoError(st.Close())
	st = nil
	_, err = buildCacheDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	e, err = query.NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	requirements.NoError(err)
	people, err = e.SearchPeople(t.Context(), query.PersonSearchRequest{Query: name})
	requirements.NoError(err)
	assertions.Empty(people.Rows)
	requirements.NoError(e.Close())
}

func TestDerivedOnlyStaleSchemaRequiresAndCompletesFullRebuild(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	tmp := setupTestSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := buildCache(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	state, err := query.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	state.SchemaVersion = 26
	data, err := json.Marshal(state)
	requirements.NoError(err)
	requirements.NoError(os.WriteFile(query.CacheStatePath(analyticsDir), data, 0o600))
	stale := cacheNeedsBuild(dbPath, analyticsDir)
	assertions.True(stale.NeedsBuild)
	assertions.True(stale.FullRebuild)
	_, err = buildCacheDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.ErrorIs(err, ErrDerivedRefreshRequiresFullBuild)
	_, err = buildCache(t.Context(), dbPath, analyticsDir, stale.FullRebuild)
	requirements.NoError(err)
	readiness, err := query.InspectCacheReadiness(analyticsDir)
	requirements.NoError(err)
	assertions.Equal(query.CacheReady, readiness)
}

// setupScheduledRefreshFixture publishes a usable cache marker at publishedAt
// and adds one message after it, so the cache is stale.
func setupScheduledRefreshFixture(t *testing.T, now, publishedAt time.Time) (string, context.Context) {
	t.Helper()
	tmpDir := setupTestSQLiteEmpty(t)
	dbPath := filepath.Join(tmpDir, "test.db")
	analyticsDir := filepath.Join(tmpDir, "analytics")
	writeSyncStateAt(t, analyticsDir, 0, now.Add(-24*time.Hour))
	createFakeParquet(t, analyticsDir)
	state, err := query.ReadCacheSyncState(analyticsDir)
	require.NoError(t, err)
	state.PublishedAt = publishedAt
	stateData, err := json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(query.CacheStatePath(analyticsDir), stateData, 0o600))

	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO messages (id, source_id, source_message_id, sent_at) VALUES (1, 1, 'new-message', ?)`, now)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	cfg := &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir, DatabaseURL: dbPath},
		Analytics: config.AnalyticsConfig{
			AutoBuildCache:     true,
			MinRebuildInterval: 6 * time.Hour,
		},
	}
	oldNow := scheduledCacheBuildNow
	scheduledCacheBuildNow = func() time.Time { return now }
	t.Cleanup(func() { scheduledCacheBuildNow = oldNow })
	return analyticsDir, testInvocationContext(t.Context(), cfg, invocationOptions{})
}

func TestRebuildAfterSyncRunsThrottleCheckOffOperationGate(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	analyticsDir, testCtx := setupScheduledRefreshFixture(t, now, now.Add(-time.Hour))
	buildLock, err := cacheBuilderFileLock(analyticsDir)
	require.NoError(err)
	require.NoError(buildLock.Lock(), "simulate a cache build in progress")
	t.Cleanup(func() { _ = buildLock.Unlock() })

	oldRunBuild := runScheduledBuildCacheSubprocess
	runScheduledBuildCacheSubprocess = func(context.Context) error {
		return errors.New("unexpected scheduled cache build")
	}
	t.Cleanup(func() { runScheduledBuildCacheSubprocess = oldRunBuild })

	checked := make(chan struct{}, 1)
	var delays []time.Duration
	refresher := newBackgroundCacheRefresher(testCtx, nil, nil)
	run := refresher.run
	refresher.run = func(ctx context.Context, id string) error {
		err := run(ctx, id)
		checked <- struct{}{}
		return err
	}
	refresher.afterFunc = func(d time.Duration, fn func()) *time.Timer {
		delays = append(delays, d)
		return time.AfterFunc(24*time.Hour, fn)
	}
	oldRefresher := daemonCacheRefresher
	daemonCacheRefresher = refresher
	t.Cleanup(func() {
		require.NoError(shutdownBackgroundCacheRefresher(refresher))
		daemonCacheRefresher = oldRefresher
	})

	done := make(chan error, 1)
	go func() { done <- rebuildCacheAfterScheduledSync(testCtx, "test-source") }()
	select {
	case err := <-done:
		require.NoError(err)
	case <-time.After(10 * time.Second):
		require.FailNow("post-sync check waited on the builder lock")
	}
	require.NoError(buildLock.Unlock())
	select {
	case <-checked:
	case <-time.After(10 * time.Second):
		require.FailNow("background readiness check did not run")
	}
	refresher.mu.Lock()
	hasDelayedRequest := refresher.delayed != nil
	refresher.mu.Unlock()
	require.True(hasDelayedRequest, "a throttled authoritative check should retain one delayed retry")
	assert.Equal([]time.Duration{5 * time.Hour}, delays,
		"a throttled check schedules one refresh for when the interval ends")
}

func TestRebuildAfterSyncDoesNotThrottleDriftedPublication(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	analyticsDir, testCtx := setupScheduledRefreshFixture(t, now, now.Add(-time.Hour))
	// Keep a shard in every dataset while changing the committed file set.
	// The old fast check saw only the marker and shard presence, so it could
	// incorrectly throttle this damaged publication as recent.
	for _, dataset := range query.RequiredParquetDirs {
		require.NoError(os.WriteFile(filepath.Join(analyticsDir, dataset, "new-shard.parquet"), []byte("new shard"), 0o600))
	}

	builds := 0
	oldRunBuild := runScheduledBuildCacheSubprocess
	runScheduledBuildCacheSubprocess = func(context.Context) error {
		builds++
		return nil
	}
	t.Cleanup(func() { runScheduledBuildCacheSubprocess = oldRunBuild })
	oldRefresher := daemonCacheRefresher
	daemonCacheRefresher = nil
	t.Cleanup(func() { daemonCacheRefresher = oldRefresher })

	require.NoError(rebuildCacheAfterScheduledSync(testCtx, "test-source"))
	assert.Equal(1, builds, "a changed shard set must bypass the interval throttle")
}

func TestRebuildAfterSyncSchedulesRetryWhenBuildIsSuperseded(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	analyticsDir, testCtx := setupScheduledRefreshFixture(t, now, now.Add(-7*time.Hour))

	oldRunBuild := runScheduledBuildCacheSubprocess
	runScheduledBuildCacheSubprocess = func(context.Context) error {
		// The child rechecks staleness under the builder lock and can defer
		// inside the interval after a concurrent publisher advances the marker.
		state, err := query.ReadCacheSyncState(analyticsDir)
		require.NoError(err)
		state.PublishedAt = now.Add(-time.Hour)
		stateData, err := json.Marshal(state)
		require.NoError(err)
		require.NoError(os.WriteFile(query.CacheStatePath(analyticsDir), stateData, 0o600))
		return nil // the child deferred its rebuild because the publication is recent
	}
	t.Cleanup(func() { runScheduledBuildCacheSubprocess = oldRunBuild })

	var retryDelay time.Duration
	var retryID string
	require.NoError(rebuildCacheNow(testCtx, "test-source", func(delay time.Duration, id string) {
		retryDelay, retryID = delay, id
	}))
	assert.Equal(5*time.Hour, retryDelay,
		"staleness left after the child skips must retry when the newer publication leaves its throttle window")
	assert.Equal("test-source", retryID)
}

func TestRebuildAfterSyncHandsOffToRefresher(t *testing.T) {
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	_, testCtx := setupScheduledRefreshFixture(t, now, now.Add(-7*time.Hour))

	oldRunBuild := runScheduledBuildCacheSubprocess
	runScheduledBuildCacheSubprocess = func(context.Context) error {
		return errors.New("post-sync path must not build inline")
	}
	t.Cleanup(func() { runScheduledBuildCacheSubprocess = oldRunBuild })

	requested := make(chan string, 1)
	refresher := newBackgroundCacheRefresher(testCtx, func(_ context.Context, id string) error {
		requested <- id
		return nil
	}, nil)
	oldRefresher := daemonCacheRefresher
	daemonCacheRefresher = refresher
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() {
		daemonCacheRefresher = oldRefresher
		require.NoError(t, refresher.Shutdown(context.WithoutCancel(t.Context())))
	})

	require.NoError(t, rebuildCacheAfterScheduledSync(testCtx, "test-source"))
	select {
	case id := <-requested:
		assert.Equal(t, "test-source", id)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "due rebuild was not handed to the refresher")
	}
}

func TestCacheRefresherShutdownWhileWaitingForBuilderLock(t *testing.T) {
	require := require.New(t)
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	analyticsDir, testCtx := setupScheduledRefreshFixture(t, now, now.Add(-time.Hour))
	buildLock, err := cacheBuilderFileLock(analyticsDir)
	require.NoError(err)
	require.NoError(buildLock.Lock())
	refresher := newBackgroundCacheRefresher(testCtx, nil, nil)
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() {
		require.NoError(buildLock.Unlock())
		require.NoError(refresher.Shutdown(context.WithoutCancel(t.Context())))
	})

	require.True(refresher.Request("sync"))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	assert.NoError(t, refresher.Shutdown(ctx), "shutdown cancels a readiness check blocked behind another builder")
}
