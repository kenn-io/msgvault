package daemonanalytics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func testStartup() Startup {
	return Startup{Logger: slog.New(slog.DiscardHandler), Now: time.Now}
}

func analyticsConfig(dir string) *config.Config {
	return &config.Config{
		HomeDir:   dir,
		Data:      config.DataConfig{DataDir: dir},
		Server:    config.ServerConfig{BindAddr: "127.0.0.1", APIPort: 8080},
		Analytics: config.AnalyticsConfig{Engine: config.AnalyticsEngineAuto, AutoBuildCache: true},
	}
}

func openTestDaemonAnalyticsStore(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	cfg := analyticsConfig(t.TempDir())
	return cfg, testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
}

func TestOpenDaemonAnalyticsEngineForceSQLSkipsCacheBuild(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineSQL
	c.Analytics.AutoBuildCache = true
	startup.Build = func(context.Context, bool) error {
		require.FailNow("engine=sql must not build analytics cache")
		return nil
	}

	engine, mode, outcome, err := startup.Open(
		t.Context(), c, s, IntentNone,
	)
	require.NoError(err, "openDaemonAnalyticsEngine")
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.SQLiteEngine{}, engine)
	assert.Equal(api.AnalyticsModeSQL, mode, "engine=sql is a deliberate live-SQL choice")
	assert.Equal(OutcomeNone, outcome, "no explicit intent has no outcome")
}

func TestOpenDaemonAnalyticsEngineSkipsCacheBuildWhenDisabled(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = false
	startup.Build = func(context.Context, bool) error {
		require.FailNow("auto_build_cache=false must not build analytics cache")
		return nil
	}

	engine, mode, outcome, err := startup.Open(
		t.Context(), c, s, IntentNone,
	)
	require.NoError(err, "openDaemonAnalyticsEngine")
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.SQLiteEngine{}, engine)
	assert.Equal(api.AnalyticsModeSQLFallback, mode, "auto mode without a cache is a fallback")
	assert.Equal(OutcomeNone, outcome, "no explicit intent has no outcome")
}

func TestOpenDaemonAnalyticsEngineReturnsCancellationWhenCacheBuilderIsLocked(t *testing.T) {
	require := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = false

	buildLock, err := cachebuild.CacheBuilderFileLock(c.AnalyticsDir())
	require.NoError(err)
	require.NoError(buildLock.Lock())
	t.Cleanup(func() { _ = buildLock.Unlock() })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	engine, _, _, err := startup.Open(
		ctx, c, s, IntentNone,
	)
	if engine != nil {
		_ = engine.Close()
	}

	require.ErrorIs(err, context.Canceled)
	require.Nil(engine, "canceled startup must not open an analytics engine")
}

func TestOpenDaemonAnalyticsEngineWarnsWhenDuckDBRefreshDisabled(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = false
	_, err := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err, "build ready analytics cache")
	staleness := cachebuild.NeedsBuild(c.DatabaseDSN(), c.AnalyticsDir())
	require.False(staleness.NeedsBuild, "test cache must be ready: %+v", staleness)
	var logs bytes.Buffer
	startup.Logger = slog.New(slog.NewTextHandler(&logs, nil))

	engine, mode, outcome, err := startup.Open(
		t.Context(), c, s, IntentNone,
	)
	require.NoError(err, "openDaemonAnalyticsEngine")
	defer func() { _ = engine.Close() }()

	assert.IsType(&analytics.Engine{}, engine,
		"auto mode must keep using a usable cache")
	assert.Equal(api.AnalyticsModeDuckDB, mode,
		"usable cache selects DuckDB even when automatic refresh is disabled")
	assert.Equal(OutcomeNone, outcome, "no explicit intent has no outcome")
	assert.Contains(logs.String(),
		"automatic analytics cache refresh disabled",
		"startup warning explains the live-SQL opt-out")
	assert.Contains(logs.String(),
		"auto_build_cache=false",
		"startup warning records the disabled setting")
}

func TestDaemonCacheRefreshErrorReportsDaemonCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	subprocessErr := errors.New("signal: killed")

	require.ErrorIs(t, RefreshError(ctx, subprocessErr), context.Canceled)
	assert.Same(t, subprocessErr, RefreshError(t.Context(), subprocessErr))
	assert.NoError(t, RefreshError(ctx, nil))
}

func TestOpenDaemonAnalyticsEngineAutoBuildsCacheAtStartup(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	_, err := s.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title)
			VALUES (1, 1, 'thread1', 'email_thread', 'Hello');
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, subject, snippet)
			VALUES (1, 1, 1, 'msg1', 'email', '2024-01-15 10:00:00', 'Hello', 'Preview');
	`)
	require.NoError(err, "insert test data")

	builds := 0
	startup.Build = func(_ context.Context, fullRebuild bool) error {
		builds++
		_, err := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), fullRebuild)
		return err
	}

	engine, mode, outcome, err := startup.Open(
		t.Context(), c, s, IntentNone,
	)
	require.NoError(err, "openDaemonAnalyticsEngine")
	defer func() { _ = engine.Close() }()

	assert.Equal(1, builds, "a stale cache must be built synchronously at startup")
	assert.Equal(api.AnalyticsModeDuckDB, mode,
		"the daemon must serve DuckDB over the fresh cache, not live-SQL fallback")
	assert.Equal(OutcomeNone, outcome, "automatic builds have no explicit outcome")
}

func TestOpenDaemonAnalyticsEngineAutoFallsBackWhenStartupBuildFails(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	var logs bytes.Buffer
	startup.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	startup.Build = func(context.Context, bool) error {
		return errors.New("simulated build failure")
	}

	engine, mode, outcome, err := startup.Open(
		t.Context(), c, s, IntentNone,
	)
	require.NoError(err, "a failed auto-mode build must not fail daemon startup")
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.SQLiteEngine{}, engine)
	assert.Equal(api.AnalyticsModeSQLFallback, mode,
		"a failed build falls back to live SQL for engine=auto")
	assert.Equal(OutcomeNone, outcome, "automatic failures have no explicit outcome")
	assert.Contains(logs.String(), `msg="daemon startup step failed"`)
	assert.Contains(logs.String(), "step=build_analytics_cache")
}

// publishStaleTestCache builds a cache for the fixture archive, then adds a
// message so the publication is usable but stale.
func publishStaleTestCache(t *testing.T, c *config.Config, s *store.Store) {
	t.Helper()
	_, err := s.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title)
			VALUES (1, 1, 'thread1', 'email_thread', 'Hello');
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, subject, snippet)
			VALUES (1, 1, 1, 'msg1', 'email', '2024-01-15 10:00:00', 'Hello', 'Preview');
	`)
	require.NoError(t, err, "insert published data")
	_, err = cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(t, err, "publish cache")
	_, err = s.DB().ExecContext(t.Context(), `
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, subject, snippet)
			VALUES (2, 1, 1, 'msg2', 'email', '2024-01-16 10:00:00', 'Later', 'Arrived after publication');
	`)
	require.NoError(t, err, "insert unpublished message")
}

func TestOpenDaemonAnalyticsEngineServesThrottledCacheWhileBuilderLocked(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	c.Analytics.MinRebuildInterval = 6 * time.Hour
	publishStaleTestCache(t, c, s)
	lock, err := cachebuild.AcquireCacheBuildLock(t.Context(), c.AnalyticsDir())
	require.NoError(err)
	t.Cleanup(func() { require.NoError(lock.Unlock()) })
	var logs bytes.Buffer
	startup.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	testCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	builds := 0
	startup.Build = func(context.Context, bool) error {
		builds++
		return errors.New("startup must not build within the rebuild interval")
	}

	engine, mode, _, err := startup.Open(
		testCtx, c, s, IntentNone,
	)
	require.NoError(err)
	defer func() { _ = engine.Close() }()

	assert.Zero(builds, "a recent usable publication defers the startup build")
	assert.Equal(api.AnalyticsModeDuckDB, mode, "the existing publication is served")
	assert.Contains(logs.String(), "rebuild deferred by min_rebuild_interval")
}

func TestOpenDaemonAnalyticsEngineServesPartialPublication(t *testing.T) {
	for _, mode := range []string{config.AnalyticsEngineAuto, config.AnalyticsEngineDuckDB} {
		for _, interval := range []time.Duration{0, 6 * time.Hour} {
			t.Run(fmt.Sprintf("%s/%s", mode, interval), func(t *testing.T) {
				require := require.New(t)
				assert := assert.New(t)
				c, s := openTestDaemonAnalyticsStore(t)
				startup := testStartup()
				c.Analytics.Engine = mode
				c.Analytics.AutoBuildCache = true
				c.Analytics.MinRebuildInterval = interval
				publishStaleTestCache(t, c, s)
				state, err := cachepub.ReadCacheSyncState(c.AnalyticsDir())
				require.NoError(err)
				state.FullRebuildRequired = true
				stateData, err := json.Marshal(state)
				require.NoError(err)
				require.NoError(os.WriteFile(cachepub.CacheStatePath(c.AnalyticsDir()), stateData, 0o600))

				builds := 0
				startup.Build = func(_ context.Context, full bool) error {
					builds++
					assert.True(full, "the next build repairs the partial snapshot in full")
					return errors.New("simulated repair failure")
				}
				engine, gotMode, _, err := startup.Open(
					t.Context(), c, s, IntentNone,
				)
				require.NoError(err, "a usable partial publication keeps startup available")
				defer func() { _ = engine.Close() }()
				assert.Equal(api.AnalyticsModeDuckDB, gotMode)
				stats, err := engine.GetTotalStats(t.Context(), query.StatsOptions{})
				require.NoError(err)
				assert.Equal(int64(1), stats.MessageCount, "analytics still query the published snapshot")
				if interval > 0 {
					assert.Zero(builds, "a recent partial publication honors the rebuild interval")
				} else {
					assert.Equal(1, builds, "a due publication still attempts its full repair")
				}
			})
		}
	}
}

func TestOpenDaemonAnalyticsEngineServesUsablePublicationWhenStartupBuildFails(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	publishStaleTestCache(t, c, s)
	builds := 0
	startup.Build = func(context.Context, bool) error {
		builds++
		return errors.New("simulated build failure")
	}

	engine, mode, _, err := startup.Open(
		t.Context(), c, s, IntentNone,
	)
	require.NoError(err)
	defer func() { _ = engine.Close() }()

	assert.Equal(1, builds, "without a rebuild interval the startup build runs")
	assert.Equal(api.AnalyticsModeDuckDB, mode,
		"a failed build keeps serving the last usable publication, not live SQL")
}

func TestOpenDaemonAnalyticsEngineDuckDBServesUsablePublicationWhenStartupBuildFails(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineDuckDB
	c.Analytics.AutoBuildCache = true
	publishStaleTestCache(t, c, s)
	startup.Build = func(context.Context, bool) error {
		return errors.New("simulated build failure")
	}

	engine, mode, _, err := startup.Open(
		t.Context(), c, s, IntentNone,
	)
	require.NoError(err, "a usable publication keeps engine=duckdb startable after a failed build")
	defer func() { _ = engine.Close() }()
	assert.Equal(api.AnalyticsModeDuckDB, mode)
}

func TestOpenDaemonAnalyticsEngineDuckDBServesStalePublicationWithoutAutoBuild(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineDuckDB
	c.Analytics.AutoBuildCache = false
	publishStaleTestCache(t, c, s)

	engine, mode, _, err := startup.Open(
		t.Context(), c, s, IntentNone,
	)
	require.NoError(err, "engine=duckdb serves a usable publication even when stale")
	defer func() { _ = engine.Close() }()
	assert.Equal(api.AnalyticsModeDuckDB, mode)
}

func TestOpenDaemonAnalyticsEngineDuckDBRequiresCacheBuild(t *testing.T) {
	require := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineDuckDB
	c.Analytics.AutoBuildCache = true
	sentinel := errors.New("build failed")
	startup.Build = func(context.Context, bool) error {
		return sentinel
	}

	engine, _, outcome, err := startup.Open(
		t.Context(), c, s, IntentNone,
	)
	if engine != nil {
		_ = engine.Close()
	}

	require.Error(err, "duckdb mode should fail when the required cache build fails")
	require.ErrorIs(err, sentinel, "error")
	require.Equal(OutcomeNone, outcome, "automatic failure has no explicit outcome")
}

func TestOpenDaemonAnalyticsEngineExplicitIntentOverridesDisabledAutoBuild(t *testing.T) {
	assert := assert.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = false
	builds := 0
	startup.BuildExplicit = func(_ context.Context, intent Intent) error {
		builds++
		assert.Equal(IntentDefault, intent)
		_, err := cachebuild.BuildAuto(t.Context(), c.DatabaseDSN(), c.AnalyticsDir())
		return err
	}

	engine, mode, outcome, err := startup.Open(
		t.Context(), c, s, IntentDefault,
	)
	require.NoError(t, err)
	defer func() { _ = engine.Close() }()

	assert.Equal(1, builds)
	assert.Equal(api.AnalyticsModeDuckDB, mode)
	assert.Equal(OutcomeFulfilled, outcome)
}

func TestOpenDaemonAnalyticsEngineExplicitFullBuildRunsWhenCacheIsFresh(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	_, err := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	builds := 0
	startup.BuildExplicit = func(_ context.Context, intent Intent) error {
		builds++
		assert.Equal(IntentFull, intent)
		_, buildErr := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
		return buildErr
	}

	engine, mode, outcome, err := startup.Open(
		t.Context(), c, s, IntentFull,
	)
	require.NoError(err)
	defer func() { _ = engine.Close() }()

	assert.Equal(1, builds)
	assert.Equal(api.AnalyticsModeDuckDB, mode)
	assert.Equal(OutcomeFulfilled, outcome)
}

func TestOpenDaemonAnalyticsEngineExplicitFailureKeepsAutoFallback(t *testing.T) {
	assert := assert.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	startup.BuildExplicit = func(context.Context, Intent) error {
		return errors.New("simulated explicit build failure")
	}

	engine, mode, outcome, err := startup.Open(
		t.Context(), c, s, IntentDefault,
	)
	require.NoError(t, err)
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.SQLiteEngine{}, engine)
	assert.Equal(api.AnalyticsModeSQLFallback, mode)
	assert.Equal(OutcomeFailed, outcome)
}

func TestOpenDaemonAnalyticsEngineExplicitSuccessWithoutUsableCacheIsFailed(t *testing.T) {
	assert := assert.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	startup.BuildExplicit = func(context.Context, Intent) error {
		return nil
	}

	engine, mode, outcome, err := startup.Open(
		t.Context(), c, s, IntentDefault,
	)
	require.NoError(t, err)
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.SQLiteEngine{}, engine)
	assert.Equal(api.AnalyticsModeSQLFallback, mode)
	assert.Equal(OutcomeFailed, outcome,
		"a successful child exit does not fulfill intent without a usable cache")
}

func TestOpenDaemonAnalyticsEngineExplicitFullFailureDoesNotReuseOldCache(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	_, err := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	startup.BuildExplicit = func(context.Context, Intent) error {
		return errors.New("simulated full rebuild failure")
	}

	engine, mode, outcome, err := startup.Open(
		t.Context(), c, s, IntentFull,
	)
	require.NoError(err)
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.SQLiteEngine{}, engine)
	assert.Equal(api.AnalyticsModeSQLFallback, mode,
		"explicit auto-mode failure must preserve the documented live-SQL fallback")
	assert.Equal(OutcomeFailed, outcome)
}

func TestOpenDaemonAnalyticsEngineExplicitDuckDBOpenFailureMarksIntentFailed(t *testing.T) {
	assert := assert.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	startup.BuildExplicit = func(context.Context, Intent) error {
		_, err := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
		return err
	}
	sentinel := errors.New("simulated DuckDB open failure")
	oldOpen := openDaemonDuckDBEngineForRun
	openDaemonDuckDBEngineForRun = func(context.Context, *config.Config, *store.Store) (*analytics.Engine, error) {
		return nil, sentinel
	}
	t.Cleanup(func() { openDaemonDuckDBEngineForRun = oldOpen })

	engine, mode, outcome, err := startup.Open(
		t.Context(), c, s, IntentDefault,
	)
	require.NoError(t, err, "auto mode must preserve live-SQL fallback")
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.SQLiteEngine{}, engine)
	assert.Equal(api.AnalyticsModeSQLFallback, mode)
	assert.Equal(OutcomeFailed, outcome,
		"the CLI must not claim the daemon is using a cache it could not open")
}

func TestOpenDaemonAnalyticsEngineSQLLeavesExplicitIntentUnconsumed(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineSQL
	startup.BuildExplicit = func(context.Context, Intent) error {
		require.FailNow("SQL engine must leave cache intent for the HTTP path")
		return nil
	}

	engine, mode, outcome, err := startup.Open(
		t.Context(), c, s, IntentDefault,
	)
	require.NoError(err)
	defer func() { _ = engine.Close() }()

	assert.Equal(api.AnalyticsModeSQL, mode)
	assert.Equal(OutcomeUnconsumed, outcome)
}

func TestOpenDaemonAnalyticsEngineExplicitDuckDBFailureIsFatal(t *testing.T) {
	c, s := openTestDaemonAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineDuckDB
	sentinel := errors.New("explicit build failed")
	startup.BuildExplicit = func(context.Context, Intent) error {
		return sentinel
	}

	engine, _, outcome, err := startup.Open(
		t.Context(), c, s, IntentDefault,
	)
	if engine != nil {
		_ = engine.Close()
	}

	require.ErrorIs(t, err, sentinel)
	assert.Equal(t, OutcomeFatal, outcome)
}
