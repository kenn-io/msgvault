package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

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
		tmp := cachetest.SetupSQLite(t)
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
		tmp := cachetest.SetupSQLite(t)
		dbPath := filepath.Join(tmp, "test.db")
		analyticsDir := filepath.Join(tmp, "analytics")
		_, err := cachebuild.Build(t.Context(), dbPath, analyticsDir, true)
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
		_, err = cachebuild.BuildDerivedOnly(t.Context(), dbPath, analyticsDir)
		requirements.NoError(err, "a normal budget must allow retrying the staged build")
	})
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
	executeBuildCacheSubprocessMode = func(context.Context, buildCacheMode) error { return cachebuild.ErrDerivedRefreshRequiresFullBuild }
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
			return cachebuild.ErrDerivedRefreshRequiresFullBuild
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
		return cachebuild.ErrDerivedRefreshRequiresFullBuild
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
	cachebuild.BuildCacheBeforeMessagesExportHook = func() error { return sentinel }
	t.Cleanup(func() { cachebuild.BuildCacheBeforeMessagesExportHook = nil })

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
	require.True(cachebuild.NeedsBuildContext(t.Context(), dbPath, analyticsDir).NeedsBuild,
		"committed rows without a cache must need a build")

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(rebuildCacheAfterWrite(cancelled, dbPath, invocationFromContext(testCtx)))

	assert.False(cachebuild.NeedsBuildContext(t.Context(), dbPath, analyticsDir).NeedsBuild,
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

	_, err = cachebuild.Build(t.Context(), dbPath, analyticsDir, true)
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

	staleness := cachebuild.NeedsBuild(dbPath, analyticsDir)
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
	require.NoError(func() error {
		_, buildErr := cachebuild.Build(t.Context(), dbPath, analyticsDir, true)
		return buildErr
	}())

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

	staleness := cachebuild.NeedsBuild(dbPath, analyticsDir)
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
		staleness    cachebuild.Staleness
		interval     time.Duration
		wantDelay    time.Duration
		wantThrottle bool
	}{
		{
			name: "disabled interval",
			staleness: cachebuild.Staleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(-time.Minute),
			},
		},
		{
			name: "unusable publication",
			staleness: cachebuild.Staleness{
				PublishedAt: now.Add(-time.Minute),
			},
			interval: 6 * time.Hour,
		},
		{
			name: "recent publication",
			staleness: cachebuild.Staleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(-time.Hour),
			},
			interval:     6 * time.Hour,
			wantDelay:    5 * time.Hour,
			wantThrottle: true,
		},
		{
			name: "elapsed interval",
			staleness: cachebuild.Staleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(-6 * time.Hour),
			},
			interval: 6 * time.Hour,
		},
		{
			name: "small future skew",
			staleness: cachebuild.Staleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(time.Hour),
			},
			interval:     6 * time.Hour,
			wantDelay:    7 * time.Hour,
			wantThrottle: true,
		},
		{
			name: "maximum future skew",
			staleness: cachebuild.Staleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(6 * time.Hour),
			},
			interval:     6 * time.Hour,
			wantDelay:    12 * time.Hour,
			wantThrottle: true,
		},
		{
			name: "large future skew",
			staleness: cachebuild.Staleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(6*time.Hour + time.Nanosecond),
			},
			interval: 6 * time.Hour,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			delay, throttle := cachebuild.ScheduledCacheBuildDelay(tt.staleness, tt.interval, now)
			assert.Equal(t, tt.wantThrottle, throttle)
			assert.Equal(t, tt.wantDelay, delay)
		})
	}
}

func TestScheduledCacheRefreshHandlesUnsentDrift(t *testing.T) {
	t.Run("clean indexed state", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := newUnsentSourceFixture(t)
		require.NoError(f.store.ReplaceMessageLabels(f.draftID, nil))
		_, err := cachebuild.BuildAuto(t.Context(), f.dbPath, f.analytics)
		require.NoError(err)

		_, err = f.store.DB().ExecContext(t.Context(), `INSERT INTO imap_message_memberships (source_id, mailbox, uidvalidity, uid, message_id, flags) VALUES (?, 'Drafts', 1, 1, ?, '["\\draft"]')`, f.sourceID, f.draftID)
		require.NoError(err)
		indexed, err := cachebuild.NeedsBuildForServing(t.Context(), f.dbPath, f.analytics)
		require.NoError(err)
		require.True(indexed.NeedsBuild, "%+v", indexed)
		require.True(indexed.HasRelatedRowDrift, "%+v", indexed)
		var indexedReads atomic.Int64
		observeCacheSQLiteReads(t, f.store, f.dbPath, func(table, column string) {
			if table == "sync_runs" && column == "messages_added" {
				indexedReads.Add(1)
			}
		})
		drift := cachebuild.NeedsBuildForScheduledRefresh(t.Context(), f.dbPath, f.analytics)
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
			_, err := cachebuild.BuildScheduled(t.Context(), f.dbPath, f.analytics, 0, time.Now)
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
			tmpDir := cachetest.SetupSQLiteEmpty(t)
			dbPath := filepath.Join(tmpDir, "test.db")
			analyticsDir := filepath.Join(tmpDir, "analytics")
			cachetest.WriteSyncStateAt(t, analyticsDir, 0, now.Add(-24*time.Hour))
			cachetest.CreateFakeParquet(t, analyticsDir)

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
	cachebuild.BuildCacheBeforeMessagesExportHook = func() error { return sentinel }
	t.Cleanup(func() { cachebuild.BuildCacheBeforeMessagesExportHook = nil })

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
	_, err = cachebuild.Build(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	readiness, err := query.InspectCacheReadiness(analyticsDir)
	requirements.NoError(err)
	requirements.Equal(query.CacheReady, readiness)
	before, err := query.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	messagesBefore := cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir)
	st, err = store.Open(dbPath)
	requirements.NoError(err)
	name := "Alice Curated"
	person, err = st.UpdatePersonDisplayName(person.ID, person.Revision, &name)
	requirements.NoError(err)
	requirements.NoError(st.Close())
	st = nil
	stale := cachebuild.NeedsBuild(dbPath, analyticsDir)
	requirements.True(stale.NeedsBuild)
	assertions.True(stale.HasPersonDisplayNameDrift)
	assertions.False(stale.FullRebuild)
	assertions.True(cachebuild.DerivedDriftOnly(stale))
	result, err := cachebuild.BuildDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.False(result.Skipped)
	after, err := query.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	assertions.NotEqual(before.Revision(), after.Revision())
	assertions.Equal(before.PersonDisplayNameRevision+1, after.PersonDisplayNameRevision)
	assertions.Equal(messagesBefore, cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir))
	t.Logf("revision before=%s after=%s", before.Revision(), after.Revision())
	e, err := query.NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	requirements.NoError(err)
	people, err := e.SearchPeople(t.Context(), query.PersonSearchRequest{Query: name})
	requirements.NoError(err)
	requirements.Len(people.Rows, 1)
	assertions.Equal(name, people.Rows[0].DisplayLabel)
	assertions.False(people.Rows[0].PartialLabel)
	requirements.NoError(e.Close())
	assertions.False(cachebuild.NeedsBuild(dbPath, analyticsDir).NeedsBuild)
	// Repeating the normalized name must leave the analytics cache fresh.
	st, err = store.Open(dbPath)
	requirements.NoError(err)
	sameName := "  " + name + "  "
	person, err = st.UpdatePersonDisplayName(person.ID, person.Revision, &sameName)
	requirements.NoError(err)
	requirements.NoError(st.Close())
	st = nil
	assertions.False(cachebuild.NeedsBuild(dbPath, analyticsDir).NeedsBuild)
	// Deletion changes only identity_revision and must replace the binding projection.
	st, err = store.Open(dbPath)
	requirements.NoError(err)
	requirements.NoError(st.DeletePerson(person.ID, person.Revision))
	requirements.NoError(st.Close())
	st = nil
	_, err = cachebuild.BuildDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	e, err = query.NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	requirements.NoError(err)
	people, err = e.SearchPeople(t.Context(), query.PersonSearchRequest{Query: name})
	requirements.NoError(err)
	assertions.Empty(people.Rows)
	requirements.NoError(e.Close())
}

// setupScheduledRefreshFixture publishes a usable cache marker at publishedAt
// and adds one message after it, so the cache is stale.
func setupScheduledRefreshFixture(t *testing.T, now, publishedAt time.Time) (string, context.Context) {
	t.Helper()
	tmpDir := cachetest.SetupSQLiteEmpty(t)
	dbPath := filepath.Join(tmpDir, "test.db")
	analyticsDir := filepath.Join(tmpDir, "analytics")
	cachetest.WriteSyncStateAt(t, analyticsDir, 0, now.Add(-24*time.Hour))
	cachetest.CreateFakeParquet(t, analyticsDir)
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
	buildLock, err := cachebuild.CacheBuilderFileLock(analyticsDir)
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
	buildLock, err := cachebuild.CacheBuilderFileLock(analyticsDir)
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
