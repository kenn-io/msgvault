package cmd

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPrepareDaemonAnalyticsEngineAutoStartsWithSQLFallback(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto

	engine, mode, outcome, async, err := prepareDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentNone,
	)
	require.NoError(err)
	require.NotNil(engine)
	t.Cleanup(func() { _ = engine.Close() })

	assert.True(async)
	assert.Equal(api.AnalyticsModeSQLFallback, mode)
	assert.Equal(startupCacheBuildOutcomeNone, outcome)
	assert.IsType(&query.SQLiteEngine{}, engine)
}

func TestIdentityRefreshActivatesManuallyBuiltCache(t *testing.T) {
	for _, mode := range []string{config.AnalyticsEngineAuto, config.AnalyticsEngineSQL} {
		t.Run(mode, func(t *testing.T) {
			require := require.New(t)
			c, s := openTestDaemonAnalyticsStore(t)
			c.Analytics.Engine = mode
			c.Analytics.AutoBuildCache = false
			initial := query.NewEngine(s.DB(), false)
			initialMode := api.AnalyticsModeSQLFallback
			if mode == config.AnalyticsEngineSQL {
				initialMode = api.AnalyticsModeSQL
			}
			adapter := &storeAPIAdapter{store: s, config: c, analyticsDir: c.AnalyticsDir()}
			server := api.NewServerWithOptions(api.ServerOptions{Config: c, Store: adapter, Engine: initial, AnalyticsMode: initialMode, Logger: slog.New(slog.DiscardHandler)})
			initializer := completedDaemonAnalyticsInitHandle()
			ready := make(chan struct{})
			close(ready)
			adapter.activateAnalyticsCache = newDaemonAnalyticsCacheActivator(c, s, server, ready, ready, &initializer)
			t.Cleanup(func() { require.NoError(closeDaemonAnalyticsEngines(server, initial, initializer)) })

			old := executeBuildCacheSubprocessMode
			executeBuildCacheSubprocessMode = func(ctx context.Context, mode buildCacheMode) error {
				_, err := buildCacheDerivedOnly(ctx, c.DatabaseDSN(), c.AnalyticsDir())
				return err
			}
			t.Cleanup(func() { executeBuildCacheSubprocessMode = old })
			request := func(method, path, body string) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				server.Router().ServeHTTP(rec, req)
				return rec
			}
			response := request(http.MethodPost, "/api/v1/identity/cache-refresh", "")
			require.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
			require.Contains(response.Body.String(), "identity_cache_build_required")
			_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
			require.NoError(err)
			response = request(http.MethodPost, "/api/v1/identity/cache-refresh", "")
			require.Equal(http.StatusOK, response.Code, response.Body.String())
			require.Contains(response.Body.String(), `"cache_state":"ready"`)
			if mode == config.AnalyticsEngineSQL {
				require.Equal(api.AnalyticsModeSQL, server.AnalyticsMode())
				return
			}
			for _, tc := range []struct{ path, body string }{
				{"/api/v1/participants/search", `{"identity_query":"example"}`},
				{"/api/v1/files/search", `{"predicate":{}}`},
				{"/api/v1/explore/groups", `{"grouping":["source"]}`},
			} {
				response = request(http.MethodPost, tc.path, tc.body)
				require.Equal(http.StatusOK, response.Code, "%s: %s", tc.path, response.Body.String())
			}
		})
	}
}

func TestCacheActivationSkipsUntilUpgradeReady(t *testing.T) {
	c, st := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	ready := make(chan struct{})
	close(ready)
	upgradeReady := make(chan struct{})
	initializer := newDaemonAnalyticsInitHandle()
	activate := newDaemonAnalyticsCacheActivator(c, st, nil, ready, upgradeReady, &initializer)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.NoError(t, activate(ctx))
}

func TestRunServeAllowsDeletionIDsWhileAnalyticsBuildBlocked(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)
	oldCfg := cfg
	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	c.Server.APIPort = freeTCPPort(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	c.Vector.Enabled = false
	cfg = c
	t.Cleanup(func() { cfg = oldCfg })

	buildStarted := make(chan struct{})
	stubBuildCacheSubprocess(t, func(ctx context.Context, _ bool) error {
		close(buildStarted)
		<-ctx.Done()
		return ctx.Err()
	})

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	cmd := &cobra.Command{Use: serveCmd.Use}
	cmd.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	errCh := make(chan error, 1)
	go func() { errCh <- runServe(cmd, nil) }()

	select {
	case <-buildStarted:
	case err := <-errCh:
		require.NoError(err, "runServe exited before analytics build was blocked")
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("analytics cache build did not start")
	}
	waitForServeHealthBounded(t, c.Server.APIPort, errCh)

	client := &http.Client{Timeout: serveLifecycleTestTimeout}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		fmt.Sprintf("http://127.0.0.1:%d/api/v1/deletions", c.Server.APIPort),
		strings.NewReader(`{"message_ids":[999999],"dry_run":true}`),
	)
	require.NoError(err, "build ID deletion request")
	request.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(request)
	require.NoError(err, "ID deletion request while cache build is blocked")
	body, readErr := io.ReadAll(resp.Body)
	require.NoError(resp.Body.Close())
	require.NoError(readErr)
	assert.Equal(http.StatusBadRequest, resp.StatusCode)
	assert.Contains(string(body), "no_messages_matched")

	cancel()
	select {
	case err := <-errCh:
		require.NoError(err, "runServe")
	case <-time.After(10 * time.Second):
		require.FailNow("runServe did not stop after context cancellation")
	}
}

func TestPrepareDaemonAnalyticsEngineDuckDBKeepsGeneralSQLiteQueries(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineDuckDB

	engine, mode, outcome, async, err := prepareDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentNone,
	)
	requirements.NoError(err)
	requirements.NotNil(engine)
	t.Cleanup(func() { requirements.NoError(engine.Close()) })

	assertions.True(async)
	assertions.Equal(api.AnalyticsModeInitializing, mode)
	assertions.Equal(startupCacheBuildOutcomeNone, outcome)
	assertions.IsType(&query.SQLiteEngine{}, engine)
}

func TestStartDaemonAnalyticsInitializerAutoInstallsDuckDB(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	stubBuildCacheSubprocess(t, func(ctx context.Context, fullRebuild bool) error {
		_, err := buildCache(ctx, c.DatabaseDSN(), c.AnalyticsDir(), fullRebuild)
		return err
	})

	initial := query.NewEngine(s.DB(), false)
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config:        c,
		Engine:        initial,
		AnalyticsMode: api.AnalyticsModeSQLFallback,
		Logger:        slog.Default(),
	})
	h := startDaemonAnalyticsInitializer(
		t.Context(), c, s, startupCacheBuildIntentNone, srv, nil, nil, false,
	)
	require.True(h.WaitContext(t.Context()))
	require.NoError(h.Err())
	assert.False(srv.AnalyticsInitializationActive())
	assert.True(h.Swapped())
	assert.Equal(api.AnalyticsModeDuckDB, srv.AnalyticsMode())
	assert.IsType(&query.DuckDBEngine{}, srv.QueryEngine())
	require.NoError(closeDaemonAnalyticsEngines(srv, initial, h))
}

func TestPrepareUpgradeSQLReaderInstallsLiveEngine(t *testing.T) {
	c, st := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineSQL
	initial := query.NewEngine(st.DB(), false)
	engine, mode, err := prepareUpgradeSQLReader(c, st, initial, api.AnalyticsModeSQL, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	assert.IsType(t, &query.LiveExploreEngine{}, engine)
	assert.Equal(t, api.AnalyticsModeSQL, mode)
}

func TestStartDaemonAnalyticsInitializerServesExploreWhileUpgradePending(t *testing.T) {
	for _, engine := range []string{config.AnalyticsEngineAuto, config.AnalyticsEngineDuckDB} {
		t.Run(engine, func(t *testing.T) {
			c, st := openTestDaemonAnalyticsStore(t)
			c.Analytics.Engine = engine
			_, err := st.DB().ExecContext(t.Context(), `INSERT INTO sources(id,source_type,identifier) VALUES(1,'gmail','archive@example.test');
 INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(1,1,'thread','email_thread');
 INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,subject,sent_at) VALUES(1,1,'saved',1,'email','Saved message','2026-07-01T00:00:00Z')`)
			require.NoError(t, err)
			initial := query.NewEngine(st.DB(), false)
			mode := api.AnalyticsModeSQLFallback
			if engine == config.AnalyticsEngineDuckDB {
				mode = api.AnalyticsModeInitializing
			}
			adapter := &storeAPIAdapter{store: st, config: c, analyticsDir: c.AnalyticsDir()}
			srv := api.NewServerWithOptions(api.ServerOptions{Config: c, Store: adapter, Engine: initial, AnalyticsMode: mode, Logger: slog.Default()})
			synctest.Test(t, func(t *testing.T) {
				requirements := require.New(t)
				started := make(chan struct{})
				stubStartupCacheBuild(t, func(ctx context.Context, _ startupCacheBuildIntent) error {
					close(started)
					<-ctx.Done()
					return ctx.Err()
				})
				ctx, cancel := context.WithCancel(t.Context())
				ready := make(chan struct{})
				h := startDaemonAnalyticsInitializer(ctx, c, st, startupCacheBuildIntentFull, srv, nil, afterArchiveUpgrade{ready: ready, work: noopWorkTracker{}}, true)
				requirements.True(h.WaitStarted(t.Context()))
				synctest.Wait()
				select {
				case <-started:
					require.FailNow(t, "cache build started before archive upgrade completed")
				default:
				}
				assert.Equal(t, mode, srv.AnalyticsMode())
				if engine == config.AnalyticsEngineDuckDB {
					req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/aggregates?view_type=senders", nil)
					response := httptest.NewRecorder()
					srv.Router().ServeHTTP(response, req)
					assert.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
				}
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/explore", strings.NewReader(`{"limit":1}`))
				req.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				srv.Router().ServeHTTP(response, req)
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				var page api.ExploreHTTPResponse
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
				require.Len(t, page.Rows, 1)
				assert.Equal(t, "Saved message", page.Rows[0].Title)
				close(ready)
				<-started
				cancel()
				requirements.True(h.WaitContext(t.Context()))
				requirements.NoError(closeDaemonAnalyticsEngines(srv, initial, h))
			})
		})
	}
}

func TestStartDaemonAnalyticsInitializerInstallsSwapsAndClosesLiveEngine(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	state, err := query.ReadCacheSyncState(c.AnalyticsDir())
	requirements.NoError(err)
	state.SchemaVersion--
	encoded, err := json.Marshal(state)
	requirements.NoError(err)
	requirements.NoError(os.WriteFile(query.CacheStatePath(c.AnalyticsDir()), encoded, 0o600))
	started := make(chan struct{})
	release := make(chan struct{})
	stubBuildCacheSubprocess(t, func(ctx context.Context, full bool) error {
		close(started)
		select {
		case <-release:
			_, err := buildCache(ctx, c.DatabaseDSN(), c.AnalyticsDir(), full)
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	initial := query.NewEngine(s.DB(), false)
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: c, Engine: initial, AnalyticsMode: api.AnalyticsModeSQLFallback, Logger: slog.Default(),
	})
	h := startDaemonAnalyticsInitializer(
		t.Context(), c, s, startupCacheBuildIntentNone, srv, nil, nil, false,
	)
	<-started
	assertions.True(srv.AnalyticsInitializationActive())
	live, ok := srv.QueryEngine().(*query.LiveExploreEngine)
	requirements.True(ok)
	snapshot, releaseSnapshot, _, err := live.BeginExploreSnapshot(t.Context())
	requirements.NoError(err)
	defer releaseSnapshot()

	close(release)
	waitCtx, cancel := context.WithTimeout(t.Context(), serveLifecycleTestTimeout)
	defer cancel()
	requirements.True(h.WaitContext(waitCtx), "cache installation must let in-flight live reads finish")
	requirements.NoError(h.Err())
	assertions.False(srv.AnalyticsInitializationActive())
	assertions.IsType(&query.DuckDBEngine{}, srv.QueryEngine())
	_, err = live.Explore(snapshot, query.ExploreRequest{})
	requirements.NoError(err, "an in-flight live request survives the swap")
	releaseSnapshot()
	requirements.NoError(closeDaemonAnalyticsEngines(srv, initial, h))
	_, err = live.Explore(t.Context(), query.ExploreRequest{})
	assertions.ErrorIs(err, sql.ErrConnDone)
}

func TestStartDaemonAnalyticsInitializerDuckDBFailureDoesNotInstallSQLFallback(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineDuckDB
	c.Analytics.AutoBuildCache = true
	sentinel := errors.New("cache build failed")
	stubBuildCacheSubprocess(t, func(context.Context, bool) error { return sentinel })

	srv := api.NewServerWithOptions(api.ServerOptions{
		Config:        c,
		AnalyticsMode: api.AnalyticsModeInitializing,
		Logger:        slog.Default(),
	})
	h := startDaemonAnalyticsInitializer(
		t.Context(), c, s, startupCacheBuildIntentNone, srv, nil, nil, false,
	)
	require.True(h.WaitContext(t.Context()))
	require.ErrorIs(h.Err(), sentinel)
	assert.False(h.Swapped())
	assert.Nil(srv.QueryEngine())
	assert.Equal(api.AnalyticsModeInitializing, srv.AnalyticsMode())
}

func TestStartDaemonAnalyticsInitializerPublishesFatalDuckDBOutcome(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineDuckDB
	sentinel := errors.New("explicit cache build failed")
	stubStartupCacheBuild(t, func(context.Context, startupCacheBuildIntent) error {
		return sentinel
	})
	owner, err := claimServeOwnership(t.Context(), c, "127.0.0.1", 8123, "v-test")
	requirements.NoError(err, "claim serve ownership")
	t.Cleanup(func() { requirements.NoError(owner.Close(), "close serve ownership") })

	srv := api.NewServerWithOptions(api.ServerOptions{
		Config:        c,
		AnalyticsMode: api.AnalyticsModeInitializing,
		Logger:        slog.Default(),
	})
	h := startDaemonAnalyticsInitializer(
		t.Context(), c, s, startupCacheBuildIntentDefault, srv, owner, nil, false,
	)
	requirements.True(h.WaitContext(t.Context()))
	requirements.ErrorIs(h.Err(), sentinel)

	records, err := daemonRuntimeStore(c.Data.DataDir).List()
	requirements.NoError(err, "list daemon runtime records")
	requirements.Len(records, 1, "daemon runtime records")
	assertions.Equal(
		string(startupCacheBuildOutcomeFatal),
		records[0].Metadata[runtimeStartupCacheBuildOutcome],
	)
	assertions.Equal(api.AnalyticsModeInitializing, srv.AnalyticsMode())
}

type closeOrderAnalyticsEngine struct {
	*querytest.MockEngine

	close func() error
}

func (e *closeOrderAnalyticsEngine) Close() error {
	return e.close()
}

func TestCloseDaemonAnalyticsEnginesRequiresInitializerCompletion(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	c := lifecycleTestConfig(t.TempDir())
	var httpShutdown bool
	var workerDone bool
	var closed bool
	engine := &closeOrderAnalyticsEngine{
		MockEngine: &querytest.MockEngine{},
		close: func() error {
			if !httpShutdown || !workerDone {
				return errors.New("analytics engine closed before lifecycle barriers")
			}
			closed = true
			return nil
		},
	}
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config:        c,
		Engine:        engine,
		AnalyticsMode: api.AnalyticsModeSQLFallback,
		Logger:        slog.Default(),
	})
	h := newDaemonAnalyticsInitHandle()

	err := closeDaemonAnalyticsEngines(srv, engine, h)
	require.Error(err)
	assert.False(closed)

	close(h.done)
	httpShutdown = true
	workerDone = true
	require.NoError(closeDaemonAnalyticsEngines(srv, engine, h))
	assert.True(closed)
}

func TestCloseDaemonStoreAfterAnalyticsInitSkipsRunningWorker(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	s, err := store.OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(err)
	h := newDaemonAnalyticsInitHandle()

	err = closeDaemonStoreAfterInitializers(s, h, nil)
	require.Error(err)
	require.ErrorContains(err, "analytics initialization is still running")
	require.NoError(s.DB().PingContext(t.Context()), "store must remain open while worker runs")

	close(h.done)
	require.NoError(closeDaemonStoreAfterInitializers(s, h, nil))
	assert.Error(s.DB().PingContext(t.Context()), "store must close after worker joins")
}

func TestCloseDaemonStoreAfterAnalyticsInitSkipsRunningVectorWorker(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	s, err := store.OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(err)
	analytics := completedDaemonAnalyticsInitHandle()
	vector := &vectorInitHandle{done: make(chan struct{})}

	err = closeDaemonStoreAfterInitializers(s, analytics, vector)
	require.Error(err)
	require.ErrorContains(err, "vector initialization is still running")
	require.NoError(s.DB().PingContext(t.Context()), "store must remain open while vector worker runs")

	close(vector.done)
	require.NoError(closeDaemonStoreAfterInitializers(s, analytics, vector))
	assert.Error(s.DB().PingContext(t.Context()), "store must close after both workers join")
}

func TestStartDaemonAnalyticsInitializerValidCacheWaitsForDuckDB(t *testing.T) {
	require := require.New(t)
	c, st := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	started, release := make(chan struct{}), make(chan struct{})
	oldOpen := openDaemonDuckDBEngineForRun
	openDaemonDuckDBEngineForRun = func(ctx context.Context, c *config.Config, st *store.Store) (*query.DuckDBEngine, error) {
		close(started)
		select {
		case <-release:
			return oldOpen(ctx, c, st)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	t.Cleanup(func() { openDaemonDuckDBEngineForRun = oldOpen })
	initial, mode, _, _, err := prepareDaemonAnalyticsEngine(t.Context(), c, st, startupCacheBuildIntentNone)
	require.NoError(err)
	srv := api.NewServerWithOptions(api.ServerOptions{Config: c, Engine: initial, AnalyticsMode: mode, Logger: slog.Default()})
	h := startDaemonAnalyticsInitializer(t.Context(), c, st, startupCacheBuildIntentNone, srv, nil, nil, false)
	select {
	case <-started:
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("cache open did not start")
	}
	assert.IsType(t, &query.SQLiteEngine{}, srv.QueryEngine())
	close(release)
	require.True(h.WaitContext(t.Context()))
	require.NoError(h.Err())
	assert.IsType(t, &query.DuckDBEngine{}, srv.QueryEngine())
	require.NoError(closeDaemonAnalyticsEngines(srv, initial, h))
}

func TestStartDaemonAnalyticsInitializerFullRebuildFailure(t *testing.T) {
	for _, scenario := range []string{"absent", "partial publication"} {
		t.Run(scenario, func(t *testing.T) {
			require := require.New(t)
			assertions := assert.New(t)
			c, st := openTestDaemonAnalyticsStore(t)
			c.Analytics.Engine = config.AnalyticsEngineAuto
			c.Analytics.AutoBuildCache = true
			if scenario != "absent" {
				publishStaleTestCache(t, c, st)
				state, err := query.ReadCacheSyncState(c.AnalyticsDir())
				require.NoError(err)
				state.FullRebuildRequired = true
				encoded, err := json.Marshal(state)
				require.NoError(err)
				require.NoError(os.WriteFile(query.CacheStatePath(c.AnalyticsDir()), encoded, 0o600))
			}
			initial := query.NewEngine(st.DB(), false)
			srv := api.NewServerWithOptions(api.ServerOptions{Config: c, Engine: initial, AnalyticsMode: api.AnalyticsModeSQLFallback, Logger: slog.Default()})
			stubBuildCacheSubprocess(t, func(_ context.Context, full bool) error {
				assertions.True(full)
				return errors.New("simulated build failure")
			})
			h := startDaemonAnalyticsInitializer(t.Context(), c, st, startupCacheBuildIntentNone, srv, nil, nil, false)
			require.True(h.WaitContext(t.Context()))
			require.NoError(h.Err())
			assertions.False(srv.AnalyticsInitializationActive())
			if scenario == "partial publication" {
				assertions.IsType(&query.DuckDBEngine{}, srv.QueryEngine())
			} else {
				assertions.IsType(&query.LiveExploreEngine{}, srv.QueryEngine())
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/explore", strings.NewReader(`{"limit":1}`))
				req.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				srv.Router().ServeHTTP(response, req)
				assertions.Equal(http.StatusOK, response.Code, response.Body.String())
			}
			require.NoError(closeDaemonAnalyticsEngines(srv, initial, h))
		})
	}
}

func TestOpenDaemonAnalyticsEngineFullRebuildHook(t *testing.T) {
	for _, mode := range []string{config.AnalyticsEngineAuto, config.AnalyticsEngineDuckDB} {
		for _, intent := range []startupCacheBuildIntent{startupCacheBuildIntentNone, startupCacheBuildIntentFull} {
			if mode == config.AnalyticsEngineDuckDB && intent == startupCacheBuildIntentNone {
				continue
			}
			t.Run(fmt.Sprintf("%s/%s", mode, intent), func(t *testing.T) {
				require := require.New(t)
				c, st := openTestDaemonAnalyticsStore(t)
				c.Analytics.Engine = mode
				c.Analytics.AutoBuildCache = true
				publishStaleTestCache(t, c, st)
				fired := false
				calls := 0
				build := func(ctx context.Context, full bool) error {
					calls++
					assert.Equal(t, intent == startupCacheBuildIntentFull, full)
					assert.Equal(t, mode == config.AnalyticsEngineAuto && full, fired)
					_, err := buildCache(ctx, c.DatabaseDSN(), c.AnalyticsDir(), full)
					return err
				}
				if intent == startupCacheBuildIntentNone {
					stubBuildCacheSubprocess(t, build)
				} else {
					stubStartupCacheBuild(t, func(ctx context.Context, got startupCacheBuildIntent) error {
						assert.Equal(t, intent, got)
						return build(ctx, true)
					})
				}
				engine, _, _, err := openDaemonAnalyticsEngineWithRebuild(t.Context(), c, st, intent, func() { fired = true }, nil)
				require.NoError(err)
				assert.Equal(t, 1, calls)
				require.NoError(engine.Close())
			})
		}
	}
}

func TestRunServeClearsUpgradeWarningBeforeCacheBuildCompletes(t *testing.T) {
	cfg := testConfigValue()
	oldCfg := cfg
	c := lifecycleTestConfig(t.TempDir())
	c.Server.APIPort = freeTCPPort(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	cfg = c
	t.Cleanup(func() { cfg = oldCfg })
	st := testutil.NewSQLiteTestStoreAt(t, c.DatabaseDSN())
	_, err := st.DB().ExecContext(t.Context(), `INSERT INTO sources(id,source_type,identifier) VALUES(1,'gmail','archive@example.test');
 INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(1,1,'thread','email_thread');
 WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<51)
 INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at) SELECT i,1,'message-'||i,1,'email','2026-07-01T00:00:00Z' FROM n;
 UPDATE archive_metadata SET value='55' WHERE key='schema_version'`)
	require.NoError(t, err)
	started := make(chan struct{})
	stubBuildCacheSubprocess(t, func(ctx context.Context, _ bool) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	cmd := &cobra.Command{Use: "serve"}
	cmd.SetContext(testInvocationContext(ctx, c, invocationOptions{}))
	done := make(chan error, 1)
	go func() { done <- runServe(cmd, nil) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(serveLifecycleTestTimeout):
			require.FailNow(t, "daemon did not stop")
		}
	})
	select {
	case <-started:
	case err := <-done:
		require.NoError(t, err, "daemon exited before cache build")
		require.FailNow(t, "daemon exited before cache build")
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow(t, "cache build did not start")
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/api/v1/explore", c.Server.APIPort)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(`{"limit":100}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { assert.NoError(t, resp.Body.Close()) }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, resp.Header.Get("X-Msgvault-Archive-Upgrade"))
	var page api.ExploreHTTPResponse
	require.NoError(t, json.UnmarshalRead(resp.Body, &page))
	assert.Len(t, page.Rows, 51)
}

// offlineChangeArchive builds a cache over two conversations, then changes the
// archive the way an edit made while MsgVault was stopped would: a new
// participant on the second conversation and, optionally, a new message.
func offlineChangeArchive(t *testing.T, c *config.Config, st *store.Store, withMessage bool) {
	t.Helper()
	_, err := st.DB().ExecContext(t.Context(), `INSERT INTO sources (id,source_type,identifier) VALUES (1,'gmail','fixture@example.test');
INSERT INTO conversations (id,source_id,source_conversation_id,conversation_type,title) VALUES (1,1,'one','email_thread','One'),(2,1,'two','email_thread','Two');
INSERT INTO messages (id,conversation_id,source_id,source_message_id,message_type,sent_at) VALUES (1,1,1,'first','email','2024-01-15 10:00:00'),(2,2,1,'second','email','2024-01-16 10:00:00');
INSERT INTO participants (id,email_address,display_name) VALUES (1,'person@example.test','Person');
INSERT INTO conversation_participants (conversation_id,participant_id) VALUES (1,1);`)
	require.NoError(t, err)
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE conversations SET title='Two renamed' WHERE id=2;
INSERT INTO conversation_participants (conversation_id,participant_id) VALUES (2,1);`)
	require.NoError(t, err)
	if withMessage {
		_, err = st.DB().ExecContext(t.Context(), `INSERT INTO messages (id,conversation_id,source_id,source_message_id,message_type,sent_at) VALUES (3,2,1,'third','email','2024-01-17 10:00:00')`)
		require.NoError(t, err)
	}
}

func postExplore(t *testing.T, srv *api.Server, body string) (int, api.ExploreHTTPResponse) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/explore", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, req)
	var page api.ExploreHTTPResponse
	if response.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
	}
	return response.Code, page
}

func rowTitles(page api.ExploreHTTPResponse) []string {
	titles := make([]string, 0, len(page.Rows))
	for _, row := range page.Rows {
		titles = append(titles, row.Title)
	}
	return titles
}

func TestStartDaemonAnalyticsInitializerServesOfflineChangesWhileAnotherBuilderRuns(t *testing.T) {
	for _, withMessage := range []bool{false, true} {
		t.Run(fmt.Sprintf("message-%t", withMessage), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			c, st := openTestDaemonAnalyticsStore(t)
			c.Analytics.Engine = config.AnalyticsEngineAuto
			c.Analytics.AutoBuildCache = true
			offlineChangeArchive(t, c, st, withMessage)
			// Another builder holds the builder lock; the daemon's own build waits.
			lock, err := acquireCacheBuildLock(t.Context(), c.AnalyticsDir())
			require.NoError(err)
			released := make(chan struct{})
			building := make(chan struct{})
			stubBuildCacheSubprocess(t, func(ctx context.Context, full bool) error {
				close(building)
				select {
				case <-released:
				case <-ctx.Done():
					return ctx.Err()
				}
				_, err := buildCache(ctx, c.DatabaseDSN(), c.AnalyticsDir(), full)
				return err
			})
			initial, mode, _, _, err := prepareDaemonAnalyticsEngine(t.Context(), c, st, startupCacheBuildIntentNone)
			require.NoError(err)
			srv := api.NewServerWithOptions(api.ServerOptions{Config: c, Engine: initial, AnalyticsMode: mode, Logger: slog.Default()})
			h := startDaemonAnalyticsInitializer(t.Context(), c, st, startupCacheBuildIntentNone, srv, nil, nil, true)
			select {
			case <-building:
			case <-time.After(serveLifecycleTestTimeout):
				require.FailNow("build did not start")
			}
			// Live results carry the offline change while the other builder runs,
			// and a list only the cache can answer waits instead of showing old rows.
			assert.IsType(&query.LiveExploreEngine{}, srv.QueryEngine())
			assert.True(srv.AnalyticsInitializationActive())
			code, page := postExplore(t, srv, `{"limit":10}`)
			assert.Equal(http.StatusOK, code)
			assert.Contains(rowTitles(page), "Two renamed")
			code, _ = postExplore(t, srv, `{"limit":10,"filters":[{"dimension":"participant","values":["1"]}]}`)
			assert.Equal(http.StatusServiceUnavailable, code)
			require.NoError(lock.Unlock())
			close(released)
			require.True(h.WaitContext(t.Context()))
			require.NoError(h.Err())
			assert.IsType(&query.DuckDBEngine{}, srv.QueryEngine())
			code, page = postExplore(t, srv, `{"limit":10,"filters":[{"dimension":"participant","values":["1"]}]}`)
			assert.Equal(http.StatusOK, code)
			assert.Len(page.Rows, map[bool]int{false: 2, true: 3}[withMessage])
			assert.False(cacheNeedsBuildForScheduledRefresh(t.Context(), c.DatabaseDSN(), c.AnalyticsDir()).NeedsBuild)
			require.NoError(closeDaemonAnalyticsEngines(srv, initial, h))
		})
	}
}

func TestStartDaemonAnalyticsInitializerRefusesDestructiveSelectionOnProvisionalCache(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, st := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	offlineChangeArchive(t, c, st, false)
	// The participant is removed while MsgVault is stopped, so the published
	// cache still lists the second conversation under it.
	_, err := st.DB().ExecContext(t.Context(), `DELETE FROM conversation_participants WHERE conversation_id=2`)
	require.NoError(err)
	stubBuildCacheSubprocess(t, func(ctx context.Context, full bool) error {
		_, err := buildCache(ctx, c.DatabaseDSN(), c.AnalyticsDir(), full)
		return err
	})
	// Hold the full check so the provisional cache is the only one installed.
	installed := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	old := inspectStartupCacheForRun
	inspectStartupCacheForRun = func(ctx context.Context, dbPath, analyticsDir string, full bool) cacheStaleness {
		if calls.Add(1) == 2 {
			close(installed)
			select {
			case <-proceed:
			case <-ctx.Done():
			}
		}
		return old(ctx, dbPath, analyticsDir, full)
	}
	t.Cleanup(func() { inspectStartupCacheForRun = old })
	initial, mode, _, _, err := prepareDaemonAnalyticsEngine(t.Context(), c, st, startupCacheBuildIntentNone)
	require.NoError(err)
	srv := api.NewServerWithOptions(api.ServerOptions{Config: c, Engine: initial, AnalyticsMode: mode, Logger: slog.Default()})
	h := startDaemonAnalyticsInitializer(t.Context(), c, st, startupCacheBuildIntentNone, srv, nil, nil, true)
	select {
	case <-installed:
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("provisional cache was not installed")
	}
	filter := `{"filters":[{"dimension":"participant","values":["1"]}]}`
	code, page := postExplore(t, srv, `{"limit":10,"filters":[{"dimension":"participant","values":["1"]}]}`)
	require.Equal(http.StatusOK, code)
	require.NotEmpty(page.CacheRevision)
	selection := fmt.Sprintf(`{"selection":{"mode":"all_matching","predicate":%s,"cache_revision":%q}}`, filter, page.CacheRevision)
	response := postJSON(t, srv, "/api/v1/explore/preflight", selection)
	assert.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
	close(proceed)
	require.True(h.WaitContext(t.Context()))
	require.NoError(h.Err())
	require.NoError(closeDaemonAnalyticsEngines(srv, initial, h))
}

func postJSON(t *testing.T, srv *api.Server, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, req)
	return response
}
