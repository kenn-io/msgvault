package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/scheduler/daemonjobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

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
			initializer := daemonanalytics.Completed()
			ready := make(chan struct{})
			close(ready)
			adapter.activateAnalyticsCache = daemonanalytics.CacheActivator(c, s, server, ready, ready, &initializer)
			t.Cleanup(func() { require.NoError(daemonanalytics.CloseEngines(server, initial, initializer)) })

			old := executeBuildCacheSubprocessMode
			executeBuildCacheSubprocessMode = func(ctx context.Context, mode buildCacheMode) error {
				_, err := cachebuild.BuildDerivedOnly(ctx, c.DatabaseDSN(), c.AnalyticsDir())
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
			_, err := cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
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

func TestRunServeAllowsDeletionIDsWhileAnalyticsBuildBlocked(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)
	oldCfg := cfg
	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	c.Server.APIPort = 0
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
	port := waitForServeHealth(t, c.Data.DataDir, errCh)

	client := &http.Client{Timeout: serveLifecycleTestTimeout}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		fmt.Sprintf("http://127.0.0.1:%d/api/v1/deletions", port),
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
				stubStartupCacheBuild(t, func(ctx context.Context, _ daemonanalytics.Intent) error {
					close(started)
					<-ctx.Done()
					return ctx.Err()
				})
				ctx, cancel := context.WithCancel(t.Context())
				ready := make(chan struct{})
				h := analyticsStartup(ctx).Start(ctx, c, st, daemonanalytics.IntentFull, srv, nil, afterArchiveUpgrade{ready: ready, work: daemonjobs.Combine()}, true)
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
				requirements.NoError(daemonanalytics.CloseEngines(srv, initial, h))
			})
		})
	}
}

func TestStartDaemonAnalyticsInitializerPublishesFatalDuckDBOutcome(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineDuckDB
	sentinel := errors.New("explicit cache build failed")
	stubStartupCacheBuild(t, func(context.Context, daemonanalytics.Intent) error {
		return sentinel
	})
	owner, err := claimServeOwnership(t.Context(), c, 8123, "v-test")
	requirements.NoError(err, "claim serve ownership")
	t.Cleanup(func() { requirements.NoError(owner.Close(), "close serve ownership") })

	srv := api.NewServerWithOptions(api.ServerOptions{
		Config:        c,
		AnalyticsMode: api.AnalyticsModeInitializing,
		Logger:        slog.Default(),
	})
	h := analyticsStartup(t.Context()).Start(
		t.Context(), c, s, daemonanalytics.IntentDefault, srv, owner.SetStartupCacheBuildOutcome, nil, false,
	)
	requirements.True(h.WaitContext(t.Context()))
	requirements.ErrorIs(h.Err(), sentinel)

	records, err := daemonRuntimeStore(c.Data.DataDir).List()
	requirements.NoError(err, "list daemon runtime records")
	requirements.Len(records, 1, "daemon runtime records")
	assertions.Equal(
		string(daemonanalytics.OutcomeFatal),
		records[0].Metadata[runtimeStartupCacheBuildOutcome],
	)
	assertions.Equal(api.AnalyticsModeInitializing, srv.AnalyticsMode())
}

func TestCloseDaemonStoreAfterAnalyticsInitSkipsRunningWorker(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	s, err := store.OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(err)
	done := make(chan struct{})

	err = closeDaemonStoreAfterInitializers(s, done, nil)
	require.Error(err)
	require.ErrorContains(err, "analytics initialization is still running")
	require.NoError(s.DB().PingContext(t.Context()), "store must remain open while worker runs")

	close(done)
	require.NoError(closeDaemonStoreAfterInitializers(s, done, nil))
	assert.Error(s.DB().PingContext(t.Context()), "store must close after worker joins")
}

func TestCloseDaemonStoreAfterAnalyticsInitSkipsRunningVectorWorker(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	s, err := store.OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(err)
	analytics := daemonanalytics.Completed()
	vector := &vectorInitHandle{done: make(chan struct{})}

	err = closeDaemonStoreAfterInitializers(s, analytics.Done(), vector)
	require.Error(err)
	require.ErrorContains(err, "vector initialization is still running")
	require.NoError(s.DB().PingContext(t.Context()), "store must remain open while vector worker runs")

	close(vector.done)
	require.NoError(closeDaemonStoreAfterInitializers(s, analytics.Done(), vector))
	assert.Error(s.DB().PingContext(t.Context()), "store must close after both workers join")
}

func TestRunServeClearsUpgradeWarningBeforeCacheBuildCompletes(t *testing.T) {
	cfg := testConfigValue()
	oldCfg := cfg
	c := lifecycleTestConfig(t.TempDir())
	c.Server.APIPort = 0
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
	port := waitForServeHealth(t, c.Data.DataDir, done)
	url := fmt.Sprintf("http://127.0.0.1:%d/api/v1/explore", port)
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
