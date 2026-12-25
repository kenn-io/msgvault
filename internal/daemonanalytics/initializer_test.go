package daemonanalytics

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	queryanalytics "go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestPrepareDaemonAnalyticsEngineAutoStartsWithSQLFallback(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	c, s := cachetest.OpenAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto

	engine, mode, outcome, async, err := startup.Prepare(
		t.Context(), c, s, IntentNone,
	)
	require.NoError(err)
	require.NotNil(engine)
	t.Cleanup(func() { _ = engine.Close() })

	assert.True(async)
	assert.Equal(api.AnalyticsModeSQLFallback, mode)
	assert.Equal(OutcomeNone, outcome)
	assert.IsType(&query.SQLiteEngine{}, engine)
}

func TestCacheActivationSkipsUntilUpgradeReady(t *testing.T) {
	c, st := cachetest.OpenAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	ready := make(chan struct{})
	close(ready)
	upgradeReady := make(chan struct{})
	initializer := newHandle()
	activate := CacheActivator(c, st, nil, ready, upgradeReady, &initializer)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.NoError(t, activate(ctx))
}

func TestPrepareDaemonAnalyticsEngineDuckDBKeepsGeneralSQLiteQueries(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	c, s := cachetest.OpenAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineDuckDB

	engine, mode, outcome, async, err := startup.Prepare(
		t.Context(), c, s, IntentNone,
	)
	requirements.NoError(err)
	requirements.NotNil(engine)
	t.Cleanup(func() { requirements.NoError(engine.Close()) })

	assertions.True(async)
	assertions.Equal(api.AnalyticsModeInitializing, mode)
	assertions.Equal(OutcomeNone, outcome)
	assertions.IsType(&query.SQLiteEngine{}, engine)
}

func TestStartDaemonAnalyticsInitializerAutoInstallsDuckDB(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	c, s := cachetest.OpenAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	startup.Build = func(ctx context.Context, fullRebuild bool) error {
		_, err := cachebuild.Build(ctx, c.DatabaseDSN(), c.AnalyticsDir(), fullRebuild)
		return err
	}

	initial := query.NewEngine(s.DB(), false)
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config:        c,
		Engine:        initial,
		AnalyticsMode: api.AnalyticsModeSQLFallback,
		Logger:        slog.Default(),
	})
	h := startup.Start(
		t.Context(), c, s, IntentNone, srv, nil, nil, false,
	)
	require.True(h.WaitContext(t.Context()))
	require.NoError(h.Err())
	assert.False(srv.AnalyticsInitializationActive())
	assert.True(h.Swapped())
	assert.Equal(api.AnalyticsModeDuckDB, srv.AnalyticsMode())
	assert.IsType(&queryanalytics.Engine{}, srv.QueryEngine())
	require.NoError(CloseEngines(srv, initial, h))
}

func TestPrepareUpgradeSQLReaderInstallsLiveEngine(t *testing.T) {
	c, st := cachetest.OpenAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineSQL
	initial := query.NewEngine(st.DB(), false)
	engine, mode, err := PrepareUpgradeSQLReader(c, st, initial, api.AnalyticsModeSQL, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	assert.IsType(t, &queryanalytics.LiveExploreEngine{}, engine)
	assert.Equal(t, api.AnalyticsModeSQL, mode)
}

func TestStartDaemonAnalyticsInitializerInstallsSwapsAndClosesLiveEngine(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	c, s := cachetest.OpenAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	_, err := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	state, err := cachepub.ReadCacheSyncState(c.AnalyticsDir())
	requirements.NoError(err)
	state.SchemaVersion--
	encoded, err := json.Marshal(state)
	requirements.NoError(err)
	requirements.NoError(os.WriteFile(cachepub.CacheStatePath(c.AnalyticsDir()), encoded, 0o600))
	started := make(chan struct{})
	release := make(chan struct{})
	startup.Build = func(ctx context.Context, full bool) error {
		close(started)
		select {
		case <-release:
			_, err := cachebuild.Build(ctx, c.DatabaseDSN(), c.AnalyticsDir(), full)
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	initial := query.NewEngine(s.DB(), false)
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: c, Engine: initial, AnalyticsMode: api.AnalyticsModeSQLFallback, Logger: slog.Default(),
	})
	h := startup.Start(
		t.Context(), c, s, IntentNone, srv, nil, nil, false,
	)
	<-started
	assertions.True(srv.AnalyticsInitializationActive())
	live, ok := srv.QueryEngine().(*queryanalytics.LiveExploreEngine)
	requirements.True(ok)
	snapshot, releaseSnapshot, _, err := live.BeginExploreSnapshot(t.Context())
	requirements.NoError(err)
	defer releaseSnapshot()

	close(release)
	waitCtx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	requirements.True(h.WaitContext(waitCtx), "cache installation must let in-flight live reads finish")
	requirements.NoError(h.Err())
	assertions.False(srv.AnalyticsInitializationActive())
	assertions.IsType(&queryanalytics.Engine{}, srv.QueryEngine())
	_, err = live.Explore(snapshot, query.ExploreRequest{})
	requirements.NoError(err, "an in-flight live request survives the swap")
	releaseSnapshot()
	requirements.NoError(CloseEngines(srv, initial, h))
	_, err = live.Explore(t.Context(), query.ExploreRequest{})
	assertions.ErrorIs(err, sql.ErrConnDone)
}

func TestStartDaemonAnalyticsInitializerDuckDBFailureDoesNotInstallSQLFallback(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	c, s := cachetest.OpenAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineDuckDB
	c.Analytics.AutoBuildCache = true
	sentinel := errors.New("cache build failed")
	startup.Build = func(context.Context, bool) error { return sentinel }

	srv := api.NewServerWithOptions(api.ServerOptions{
		Config:        c,
		AnalyticsMode: api.AnalyticsModeInitializing,
		Logger:        slog.Default(),
	})
	h := startup.Start(
		t.Context(), c, s, IntentNone, srv, nil, nil, false,
	)
	require.True(h.WaitContext(t.Context()))
	require.ErrorIs(h.Err(), sentinel)
	assert.False(h.Swapped())
	assert.Nil(srv.QueryEngine())
	assert.Equal(api.AnalyticsModeInitializing, srv.AnalyticsMode())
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
	c := cachetest.Config(t.TempDir())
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
	h := newHandle()

	err := CloseEngines(srv, engine, h)
	require.Error(err)
	assert.False(closed)

	close(h.done)
	httpShutdown = true
	workerDone = true
	require.NoError(CloseEngines(srv, engine, h))
	assert.True(closed)
}

func TestStartDaemonAnalyticsInitializerValidCacheWaitsForDuckDB(t *testing.T) {
	require := require.New(t)
	c, st := cachetest.OpenAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	_, err := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	started, release := make(chan struct{}), make(chan struct{})
	oldOpen := openDaemonDuckDBEngineForRun
	openDaemonDuckDBEngineForRun = func(ctx context.Context, c *config.Config, st *store.Store) (*queryanalytics.Engine, error) {
		close(started)
		select {
		case <-release:
			return oldOpen(ctx, c, st)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	t.Cleanup(func() { openDaemonDuckDBEngineForRun = oldOpen })
	initial, mode, _, _, err := startup.Prepare(t.Context(), c, st, IntentNone)
	require.NoError(err)
	srv := api.NewServerWithOptions(api.ServerOptions{Config: c, Engine: initial, AnalyticsMode: mode, Logger: slog.Default()})
	h := startup.Start(t.Context(), c, st, IntentNone, srv, nil, nil, false)
	select {
	case <-started:
	case <-time.After(180 * time.Second):
		require.FailNow("cache open did not start")
	}
	assert.IsType(t, &query.SQLiteEngine{}, srv.QueryEngine())
	close(release)
	require.True(h.WaitContext(t.Context()))
	require.NoError(h.Err())
	assert.IsType(t, &queryanalytics.Engine{}, srv.QueryEngine())
	require.NoError(CloseEngines(srv, initial, h))
}

func TestStartDaemonAnalyticsInitializerFullRebuildFailure(t *testing.T) {
	for _, scenario := range []string{"absent", "partial publication"} {
		t.Run(scenario, func(t *testing.T) {
			require := require.New(t)
			assertions := assert.New(t)
			c, st := cachetest.OpenAnalyticsStore(t)
			startup := testStartup()
			c.Analytics.Engine = config.AnalyticsEngineAuto
			c.Analytics.AutoBuildCache = true
			if scenario != "absent" {
				publishStaleTestCache(t, c, st)
				state, err := cachepub.ReadCacheSyncState(c.AnalyticsDir())
				require.NoError(err)
				state.FullRebuildRequired = true
				encoded, err := json.Marshal(state)
				require.NoError(err)
				require.NoError(os.WriteFile(cachepub.CacheStatePath(c.AnalyticsDir()), encoded, 0o600))
			}
			initial := query.NewEngine(st.DB(), false)
			srv := api.NewServerWithOptions(api.ServerOptions{Config: c, Engine: initial, AnalyticsMode: api.AnalyticsModeSQLFallback, Logger: slog.Default()})
			startup.Build = func(_ context.Context, full bool) error {
				assertions.True(full)
				return errors.New("simulated build failure")
			}
			h := startup.Start(t.Context(), c, st, IntentNone, srv, nil, nil, false)
			require.True(h.WaitContext(t.Context()))
			require.NoError(h.Err())
			assertions.False(srv.AnalyticsInitializationActive())
			if scenario == "partial publication" {
				assertions.IsType(&queryanalytics.Engine{}, srv.QueryEngine())
			} else {
				assertions.IsType(&queryanalytics.LiveExploreEngine{}, srv.QueryEngine())
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/explore", strings.NewReader(`{"limit":1}`))
				req.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				srv.Router().ServeHTTP(response, req)
				assertions.Equal(http.StatusOK, response.Code, response.Body.String())
			}
			require.NoError(CloseEngines(srv, initial, h))
		})
	}
}

func TestOpenDaemonAnalyticsEngineFullRebuildHook(t *testing.T) {
	for _, mode := range []string{config.AnalyticsEngineAuto, config.AnalyticsEngineDuckDB} {
		for _, intent := range []Intent{IntentNone, IntentFull} {
			if mode == config.AnalyticsEngineDuckDB && intent == IntentNone {
				continue
			}
			t.Run(fmt.Sprintf("%s/%s", mode, intent), func(t *testing.T) {
				require := require.New(t)
				c, st := cachetest.OpenAnalyticsStore(t)
				startup := testStartup()
				c.Analytics.Engine = mode
				c.Analytics.AutoBuildCache = true
				publishStaleTestCache(t, c, st)
				fired := false
				calls := 0
				build := func(ctx context.Context, full bool) error {
					calls++
					assert.Equal(t, intent == IntentFull, full)
					assert.Equal(t, mode == config.AnalyticsEngineAuto && full, fired)
					_, err := cachebuild.Build(ctx, c.DatabaseDSN(), c.AnalyticsDir(), full)
					return err
				}
				if intent == IntentNone {
					startup.Build = build
				} else {
					startup.BuildExplicit = func(ctx context.Context, got Intent) error {
						assert.Equal(t, intent, got)
						return build(ctx, true)
					}
				}
				engine, _, _, err := startup.openWithRebuild(t.Context(), c, st, intent, func() { fired = true }, nil)
				require.NoError(err)
				assert.Equal(t, 1, calls)
				require.NoError(engine.Close())
			})
		}
	}
}

// offlineChangeArchive builds a cache over two conversations, then changes the
// archive the way an edit made while MsgVault was stopped would: a renamed
// conversation and a new participant on it.
func offlineChangeArchive(t *testing.T, c *config.Config, st *store.Store) {
	t.Helper()
	_, err := st.DB().ExecContext(t.Context(), `INSERT INTO sources (id,source_type,identifier) VALUES (1,'gmail','fixture@example.test');
INSERT INTO conversations (id,source_id,source_conversation_id,conversation_type,title) VALUES (1,1,'one','email_thread','One'),(2,1,'two','email_thread','Two');
INSERT INTO messages (id,conversation_id,source_id,source_message_id,message_type,sent_at) VALUES (1,1,1,'first','email','2024-01-15 10:00:00'),(2,2,1,'second','email','2024-01-16 10:00:00');
INSERT INTO participants (id,email_address,display_name) VALUES (1,'person@example.test','Person');
INSERT INTO conversation_participants (conversation_id,participant_id) VALUES (1,1);`)
	require.NoError(t, err)
	_, err = cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE conversations SET title='Two renamed' WHERE id=2;
INSERT INTO conversation_participants (conversation_id,participant_id) VALUES (2,1);`)
	require.NoError(t, err)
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
	require := require.New(t)
	assert := assert.New(t)
	c, st := cachetest.OpenAnalyticsStore(t)
	startup := testStartup()
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	offlineChangeArchive(t, c, st)
	// Another builder holds the builder lock; inspecting the cache must not wait for it.
	lock, err := cachebuild.AcquireCacheBuildLock(t.Context(), c.AnalyticsDir())
	require.NoError(err)
	released := make(chan struct{})
	building := make(chan struct{})
	startup.Build = func(ctx context.Context, full bool) error {
		close(building)
		select {
		case <-released:
		case <-ctx.Done():
			return ctx.Err()
		}
		_, err := cachebuild.Build(ctx, c.DatabaseDSN(), c.AnalyticsDir(), full)
		return err
	}
	// Hold the full freshness check so the provisional cache is the only one installed.
	installed := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	old := inspectStartupCacheForRun
	inspectStartupCacheForRun = func(ctx context.Context, dbPath, analyticsDir string, full bool) cachebuild.Staleness {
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
	initial, mode, _, _, err := startup.Prepare(t.Context(), c, st, IntentNone)
	require.NoError(err)
	srv := api.NewServerWithOptions(api.ServerOptions{Config: c, Engine: initial, AnalyticsMode: mode, Logger: slog.Default()})
	h := startup.Start(t.Context(), c, st, IntentNone, srv, nil, nil, true)
	select {
	case <-installed:
	case <-time.After(180 * time.Second):
		require.FailNow("provisional cache was not installed")
	}
	assert.IsType(&queryanalytics.Engine{}, srv.QueryEngine())
	close(proceed)
	select {
	case <-building:
	case <-time.After(180 * time.Second):
		require.FailNow("build did not start")
	}
	// Live results carry the offline change while the other builder runs.
	assert.IsType(&queryanalytics.LiveExploreEngine{}, srv.QueryEngine())
	assert.True(srv.AnalyticsInitializationActive())
	code, page := postExplore(t, srv, `{"limit":10}`)
	assert.Equal(http.StatusOK, code)
	assert.Contains(rowTitles(page), "Two renamed")
	require.NoError(lock.Unlock())
	close(released)
	require.True(h.WaitContext(t.Context()))
	require.NoError(h.Err())
	assert.IsType(&queryanalytics.Engine{}, srv.QueryEngine())
	code, page = postExplore(t, srv, `{"limit":10,"filters":[{"dimension":"participant","values":["1"]}]}`)
	assert.Equal(http.StatusOK, code)
	assert.Len(page.Rows, 2)
	assert.False(cachebuild.NeedsBuildForScheduledRefresh(t.Context(), c.DatabaseDSN(), c.AnalyticsDir()).NeedsBuild)
	require.NoError(CloseEngines(srv, initial, h))
}
