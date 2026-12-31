package cmd

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/twenty"
)

type twentyCommandSource struct {
	probeErr  error
	listCalls int
	page      *twenty.Page
	listErr   error
	nextErr   error
	cancel    func()
}

func (s *twentyCommandSource) Probe(context.Context) error { return s.probeErr }
func (s *twentyCommandSource) ListRecordings(context.Context, string, string, int) (*twenty.Page, error) {
	s.listCalls++
	if s.listCalls > 1 && s.nextErr != nil {
		if s.cancel != nil {
			s.cancel()
		}
		return nil, s.nextErr
	}
	return s.page, s.listErr
}
func twentySourceConfig(identifier string) config.TwentySource {
	return config.TwentySource{Identifier: identifier, AccountEmail: "recorder@example.com", BaseURL: "https://api.twenty.com", APIKey: "example-key"}
}

func TestTwentyCommandResolutionAndFlags(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	for _, name := range []string{"add-twenty", "sync-twenty"} {
		cmd, _, err := rootCmd.Find([]string{name})
		require.NoError(err)
		assert.Equal(name, cmd.Name())
	}
	for _, name := range []string{"full", "after", "limit", "probe", "build-cache", "no-build-cache"} {
		assert.NotNil(newSyncTwentyCmd().Flags().Lookup(name))
	}
	assert.True(manualSyncCLICommand([]string{"sync-twenty"}))
	assert.False(manualSyncCLICommand([]string{"sync-twenty", "--probe=true"}))
	cfg := &config.Config{Twenty: []config.TwentySource{twentySourceConfig("work"), twentySourceConfig("other")}}
	all, err := twentySources(cfg).selected(nil)
	require.NoError(err)
	assert.Len(all, 2)
	one, err := twentySources(cfg).selected([]string{"WORK"})
	require.NoError(err)
	require.Len(one, 1)
	assert.Equal("work", one[0].Identifier)
	_, err = twentySources(cfg).one(nil)
	require.Error(err)
	_, err = twentySources(nil).selected(nil)
	require.Error(err)
	_, err = twentySources(cfg).selected([]string{"missing"})
	require.ErrorContains(err, "configured: work, other")
}
func TestTwentyProbeOnlyReportsCapabilities(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	source := &twentyCommandSource{}
	var out bytes.Buffer
	require.NoError(runTwentyProbe(t.Context(), &out, source))
	assert.Contains(out.String(), "Recording, calendar and participant access: available")
	assert.Zero(source.listCalls)
	source.probeErr = errors.New("read access unavailable")
	require.Error(runTwentyProbe(t.Context(), &out, source))
}
func TestTwentyCommandsUseSavedConfiguration(t *testing.T) {
	cfg := sourceTestConfig(t)
	cfg.Twenty = []config.TwentySource{twentySourceConfig("work")}
	adapter := &storeAPIAdapter{store: testutil.NewTestStore(t), config: cfg}
	for _, command := range []string{"add-twenty", "sync-twenty"} {
		_, stderr, err := runDaemonSource(t.Context(), t, adapter, command, "missing")
		require.EqualError(t, err, cliSubprocessExitSentinel)
		assert.Contains(t, stderr, "configured: work")
	}
}
func TestConfiguredTwentySyncRefusesRemovedSource(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	err := runConfiguredTwentySync(t.Context(), st, twentySourceConfig("removed"))
	require.ErrorContains(err, "add-twenty")
}
func TestConfiguredTwentySyncRefreshesWithUncanceledContext(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource("twenty", "work")
	require.NoError(err)
	oldFactory, oldRefresh := newTwentyClient, rebuildTwentyCacheAfterScheduledSync
	t.Cleanup(func() { newTwentyClient = oldFactory; rebuildTwentyCacheAfterScheduledSync = oldRefresh })
	ctx, cancel := context.WithCancel(testInvocationContext(t.Context(), sourceTestConfig(t), invocationOptions{}))
	defer cancel()
	source := &twentyCommandSource{nextErr: context.Canceled, cancel: cancel}
	// The first page commits before discovery fails on the next page.
	source.page = &twenty.Page{HasMore: true, NextCursor: "next", Records: []twenty.Recording{{ID: "r1", CreatedAt: "2026-09-01T10:00:00Z", Raw: jsontext.Value(`{"id":"r1","createdAt":"2026-09-01T10:00:00Z","summary":{"markdown":"Summary"}}`)}}}
	newTwentyClient = func(string, string) (twenty.Source, error) { return source, nil }
	refreshes := 0
	rebuildTwentyCacheAfterScheduledSync = func(ctx context.Context, job string) error {
		require.NoError(ctx.Err())
		assert.Equal("twenty:work", job)
		refreshes++
		return nil
	}
	require.ErrorIs(runConfiguredTwentySync(ctx, st, twentySourceConfig("work")), context.Canceled)
	assert.Equal(1, refreshes)
}
func TestServeTwentySyncNowCompletes(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Server.APIPort = 0
	cfg.Analytics.Engine = config.AnalyticsEngineSQL
	cfg.Analytics.AutoBuildCache = false
	cfg.Vector.Enabled = false
	sourceConfig := twentySourceConfig("work")
	sourceConfig.Enabled = true
	sourceConfig.Schedule = "0 0 1 1 *"
	cfg.Twenty = []config.TwentySource{sourceConfig}
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	_, err := st.GetOrCreateSource("twenty", "work")
	require.NoError(err)
	oldFactory := newTwentyClient
	t.Cleanup(func() { newTwentyClient = oldFactory })
	newTwentyClient = func(string, string) (twenty.Source, error) {
		return &twentyCommandSource{page: &twenty.Page{Records: []twenty.Recording{{ID: "r1", CreatedAt: "2026-09-01T10:00:00Z", Raw: jsontext.Value(`{"id":"r1","summary":{"markdown":"Planning summary"}}`)}}}}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	cmd := &cobra.Command{Use: serveCmd.Use}
	cmd.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	errCh := make(chan error, 1)
	go func() { errCh <- runServe(cmd, nil) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			require.NoError(err)
		case <-time.After(serveLifecycleTestTimeout):
			require.FailNow("daemon did not stop")
		}
	})
	port := waitForServeHealth(t, cfg.Data.DataDir, errCh)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: serveLifecycleTestTimeout}
	syncRequest, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/api/v1/sync/work?source_type=twenty", nil)
	require.NoError(err)
	syncRequest.Header.Set("Content-Type", "application/json")
	response, err := client.Do(syncRequest)
	require.NoError(err)
	require.NoError(response.Body.Close())
	require.Equal(http.StatusAccepted, response.StatusCode)
	var status api.SourceStatusResponse
	require.Eventually(func() bool {
		statusRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/v1/sources/status?source_type=twenty", nil)
		if err != nil {
			return false
		}
		response, err := client.Do(statusRequest)
		if err != nil {
			return false
		}
		defer func() { _ = response.Body.Close() }()
		return json.UnmarshalRead(response.Body, &status) == nil && len(status.Sources) == 1 && status.Sources[0].LastSuccessfulSync != nil && status.Sources[0].CanSync
	}, serveLifecycleTestTimeout, 20*time.Millisecond, "scheduled import did not finish")
	assert.Equal(int64(1), status.Sources[0].LastSuccessfulSync.MessagesAdded)
	assert.Empty(status.Sources[0].SchedulerLastError)
}

func TestTwentyManualMultipleSourcesRefreshesEarlierWritesOnFailure(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	cfg := sourceTestConfig(t)
	first, second := twentySourceConfig("first"), twentySourceConfig("second")
	second.APIKey = "second-key"
	cfg.Twenty = []config.TwentySource{first, second}
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	oldFactory := newTwentyClient
	t.Cleanup(func() { newTwentyClient = oldFactory })
	newTwentyClient = func(_, key string) (twenty.Source, error) {
		if key == "second-key" {
			return &twentyCommandSource{listErr: errors.New("discovery unavailable")}, nil
		}
		return &twentyCommandSource{page: &twenty.Page{Records: []twenty.Recording{{ID: "r1", CreatedAt: "2026-09-01T10:00:00Z", Raw: jsontext.Value(`{"id":"r1","summary":{"markdown":"Summary"}}`)}}}}, nil
	}
	adapter := &storeAPIAdapter{store: st, config: cfg}
	for _, name := range []string{"first", "second"} {
		out, stderr, err := runDaemonSource(t.Context(), t, adapter, "add-twenty", name)
		require.NoError(err, stderr)
		assert.Contains(out, "Twenty source "+name+" registered.")
	}
	_, stderr, err := runDaemonSource(t.Context(), t, adapter, "sync-twenty")
	require.EqualError(err, cliSubprocessExitSentinel)
	assert.Contains(stderr, "discovery unavailable")
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), "twenty", "first")
	require.NoError(err)
	run, err := st.GetLatestSync(source.ID)
	require.NoError(err)
	assert.Equal(int64(1), run.MessagesAdded)
	require.NoError(testutil.RemoveSource(st, source.ID))
	_, err = st.GetSourceByTypeAndIdentifier(t.Context(), "twenty", "first")
	require.ErrorIs(err, store.ErrSourceNotFound)
}

func TestSyncTwentyContinuesAfterSourceImportFailure(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	cfg := sourceTestConfig(t)
	first, second := twentySourceConfig("first"), twentySourceConfig("second")
	first.APIKey, second.APIKey = "first-key", "second-key"
	cfg.Twenty = []config.TwentySource{first, second}
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	for _, source := range cfg.Twenty {
		_, err := st.GetOrCreateSource(twenty.SourceType, source.Identifier)
		require.NoError(err)
	}

	firstClient := &twentyCommandSource{listErr: errors.New("first discovery unavailable")}
	secondClient := &twentyCommandSource{page: &twenty.Page{Records: []twenty.Recording{{ID: "r2", CreatedAt: "2026-09-01T10:00:00Z", Raw: jsontext.Value(`{"id":"r2","createdAt":"2026-09-01T10:00:00Z","summary":{"markdown":"Second source summary"}}`)}}}}
	oldFactory := newTwentyClient
	t.Cleanup(func() { newTwentyClient = oldFactory })
	newTwentyClient = func(_, key string) (twenty.Source, error) {
		if key == "first-key" {
			return firstClient, nil
		}
		return secondClient, nil
	}
	out, stderr, err := runDaemonSource(t.Context(), t, &storeAPIAdapter{store: st, config: cfg}, "sync-twenty")

	require.EqualError(err, cliSubprocessExitSentinel)
	assert.Contains(stderr, "twenty sync first failed: first discovery unavailable")
	assert.Equal(1, firstClient.listCalls)
	assert.Equal(1, secondClient.listCalls)
	assert.Contains(out, "Syncing Twenty meetings for first")
	assert.Contains(out, "Syncing Twenty meetings for second")
	secondSource, err := st.GetSourceByTypeAndIdentifier(t.Context(), twenty.SourceType, "second")
	require.NoError(err)
	run, err := st.GetLatestSync(secondSource.ID)
	require.NoError(err)
	assert.Equal(store.SyncStatusCompleted, run.Status)
	assert.Equal(int64(1), run.MessagesAdded)
}

func TestSyncTwentyStopsAfterCanceledSource(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	cfg := sourceTestConfig(t)
	first, second := twentySourceConfig("first"), twentySourceConfig("second")
	first.APIKey, second.APIKey = "first-key", "second-key"
	cfg.Twenty = []config.TwentySource{first, second}
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	for _, source := range cfg.Twenty {
		_, err := st.GetOrCreateSource(twenty.SourceType, source.Identifier)
		require.NoError(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	firstClient := &twentyCommandSource{
		page:    &twenty.Page{HasMore: true, NextCursor: "next", Records: []twenty.Recording{{ID: "r1", CreatedAt: "2026-09-01T10:00:00Z", Raw: jsontext.Value(`{"id":"r1","createdAt":"2026-09-01T10:00:00Z","summary":{"markdown":"Committed before cancellation"}}`)}}},
		nextErr: context.Canceled,
		cancel:  cancel,
	}
	secondClient := &twentyCommandSource{page: &twenty.Page{}}
	oldFactory := newTwentyClient
	t.Cleanup(func() { newTwentyClient = oldFactory })
	newTwentyClient = func(_, key string) (twenty.Source, error) {
		if key == "first-key" {
			return firstClient, nil
		}
		return secondClient, nil
	}
	_, stderr, err := runDaemonSource(ctx, t, &storeAPIAdapter{store: st, config: cfg}, "sync-twenty")

	require.ErrorContains(err, cliSubprocessExitSentinel)
	assert.Contains(stderr, "Error: Interrupted")
	assert.Equal(2, firstClient.listCalls)
	assert.Zero(secondClient.listCalls)
	firstSource, err := st.GetSourceByTypeAndIdentifier(t.Context(), twenty.SourceType, "first")
	require.NoError(err)
	run, err := st.GetLatestSync(firstSource.ID)
	require.NoError(err)
	assert.Equal(store.SyncStatusFailed, run.Status)
	assert.Equal(int64(1), run.MessagesAdded)
	secondSource, err := st.GetSourceByTypeAndIdentifier(t.Context(), twenty.SourceType, "second")
	require.NoError(err)
	_, err = st.GetLatestSync(secondSource.ID)
	require.Error(err, "a canceled command must not start the next source")
}

func TestSyncTwentyContinuesWhenOneSourceHasNoAPIKey(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	cfg := sourceTestConfig(t)
	unconfigured := twentySourceConfig("unconfigured")
	unconfigured.APIKey = ""
	ready := twentySourceConfig("ready")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"data":{"callRecordings":{"edges":[],"pageInfo":{"hasNextPage":false}}}}`)
	}))
	defer srv.Close()
	ready.BaseURL = srv.URL
	cfg.Twenty = []config.TwentySource{unconfigured, ready}

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	for _, source := range cfg.Twenty {
		_, err := st.GetOrCreateSource(twenty.SourceType, source.Identifier)
		require.NoError(err)
	}
	out, stderr, err := runDaemonSource(t.Context(), t, &storeAPIAdapter{store: st, config: cfg}, "sync-twenty")

	readySource, lookupErr := st.GetSourceByTypeAndIdentifier(t.Context(), twenty.SourceType, "ready")
	require.NoError(lookupErr)
	run, runErr := st.GetLatestSync(readySource.ID)
	require.NoError(runErr, "the later configured source must still be attempted")
	assert.Equal(store.SyncStatusCompleted, run.Status)
	require.EqualError(err, cliSubprocessExitSentinel)
	assert.Contains(stderr, `source "unconfigured"`)
	assert.Contains(out, "Syncing Twenty meetings for ready")
}
