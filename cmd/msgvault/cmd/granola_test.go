package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/granola"
	"go.kenn.io/msgvault/internal/telemetry"
	"go.kenn.io/msgvault/internal/testutil"
)

func newGranolaSyncTestServer(t *testing.T, includeSuccessfulNote, includeMissingNote bool) *httptest.Server {
	t.Helper()
	note, err := json.Marshal(map[string]any{
		"id":           "note-success",
		"title":        "Partial import success",
		"owner":        map[string]any{"name": "Test User", "email": "user-a@example.com"},
		"created_at":   "2026-07-12T10:00:00Z",
		"updated_at":   "2026-07-12T10:30:00Z",
		"summary_text": "This note must be persisted before the partial error is returned.",
	})
	require.NoError(t, err)
	var notes []json.RawMessage
	if includeSuccessfulNote {
		notes = append(notes, note)
	}
	if includeMissingNote {
		notes = append(notes, json.RawMessage(`{"id":"note-missing","updated_at":"2026-07-12T11:00:00Z"}`))
	}
	listResponse, err := json.Marshal(map[string]any{
		"notes": notes, "hasMore": false, "cursor": "",
	})
	require.NoError(t, err)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/notes":
			_, _ = w.Write(listResponse)
		case "/v1/notes/note-success":
			_, _ = w.Write(note)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func installGranolaClientFactory(t *testing.T, baseURL string) {
	t.Helper()
	savedFactory := newGranolaClient
	newGranolaClient = func(_ string, apiKey string) *granola.Client {
		return granola.NewClient(baseURL, apiKey)
	}
	t.Cleanup(func() { newGranolaClient = savedFactory })
}

func TestAddGranolaIdentityConfirmsPrimaryWhenAliasExists(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeGranola, "work")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(source.ID, "user-b@example.com", "manual"))
	var out bytes.Buffer

	registered, err := registerMeetingSource(t.Context(), &out, st, sourceTypeGranola, "work", " User-Z@Example.COM ")

	require.NoError(err)
	assert.Equal(source.ID, registered.ID)
	identities, err := st.ListAccountIdentities(source.ID)
	require.NoError(err)
	require.Len(identities, 2)
	assert.Equal("user-b@example.com", identities[0].Address)
	assert.Equal("user-z@example.com", identities[1].Address)
	assert.Contains(out.String(), "Confirmed identity user-z@example.com")
	assert.Contains(out.String(), "sync-granola work --full")
}

func TestConfiguredGranolaMissingRegisteredSourceStopsBeforeClient(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	constructed := 0
	savedFactory := newGranolaClient
	newGranolaClient = func(baseURL, apiKey string) *granola.Client {
		constructed++
		return granola.NewClient(baseURL, apiKey)
	}
	t.Cleanup(func() { newGranolaClient = savedFactory })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := runConfiguredGranolaSync(ctx, st, config.GranolaSource{
		Identifier:   "work",
		AccountEmail: "user-a@example.com",
		APIKey:       "grn_test",
	})

	require.Error(err)
	assert.Contains(err.Error(), "run msgvault add-granola work")
	assert.Zero(constructed, "missing registration must be rejected before client construction")
	sources, listErr := st.ListSources(granola.SourceType)
	require.NoError(listErr)
	assert.Empty(sources, "scheduled sync must not create an unregistered source")
}

func TestManualGranolaPartialImportRefreshesCacheBeforeReturningError(t *testing.T) {
	dataDir := t.TempDir()
	server := newGranolaSyncTestServer(t, true, true)
	installGranolaClientFactory(t, server.URL)
	testCfg := lifecycleTestConfig(dataDir)
	testCfg.Granola = []config.GranolaSource{{
		Identifier:   "work",
		AccountEmail: "user-a@example.com",
		APIKey:       "grn_test",
	}}
	checkGranolaFailedRefresh(t, testCfg, "work")
}

func checkGranolaFailedRefresh(t *testing.T, cfg *config.Config, ids ...string) {
	t.Helper()
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	var refreshes, count int
	jobs := daemonanalytics.NewJobs(t.Context(), nil, nil, func(ctx context.Context, _ daemonanalytics.RefreshMode) error {
		refreshes++
		err := st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM messages").Scan(&count)
		assert.NoError(t, err)
		return err
	})
	a := &storeAPIAdapter{config: cfg, store: st, cacheJobs: jobs}
	_, stderr, err := runMeetingCLI(t, a, append([]string{"sync-granola"}, ids...)...)
	require.True(t, jobs.WaitContext(t.Context()))
	require.EqualError(t, err, cliSubprocessExitSentinel)
	assert.Contains(t, stderr, "partial Granola sync")
	assert.Equal(t, 1, refreshes)
	assert.Equal(t, 1, count, "cache refresh must see earlier successful writes")
}

func TestManualGranolaCancellationReturnsError(t *testing.T) {
	require := require.New(t)
	dataDir := t.TempDir()
	server := newGranolaSyncTestServer(t, true, false)
	installGranolaClientFactory(t, server.URL)
	testCfg := lifecycleTestConfig(dataDir)
	testCfg.Granola = []config.GranolaSource{{
		Identifier: "work", AccountEmail: "user-a@example.com", APIKey: "grn_test",
	}}
	require.NoError(testCfg.Save())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	adapter := &storeAPIAdapter{config: testCfg, store: testutil.NewTestStore(t)}
	err := adapter.RunCLICommand(ctx, api.CLIRunRequest{Args: []string{"sync-granola", "work"}}, nil)
	require.ErrorIs(err, context.Canceled)
}

func TestConfiguredGranolaPartialImportRefreshesCacheBeforeReturningError(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	server := newGranolaSyncTestServer(t, true, true)
	installGranolaClientFactory(t, server.URL)
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource(granola.SourceType, "work")
	require.NoError(err)

	savedRefresh := rebuildGranolaCacheAfterScheduledSync
	refreshes := 0
	refreshSawWrite := false
	ctx, cancel := context.WithCancel(t.Context())
	var refreshContextErr error
	rebuildGranolaCacheAfterScheduledSync = func(refreshCtx context.Context, _ string) error {
		refreshes++
		cancel()
		refreshContextErr = refreshCtx.Err()
		var count int
		require.NoError(st.DB().QueryRowContext(refreshCtx, `SELECT COUNT(*) FROM messages`).Scan(&count))
		refreshSawWrite = count == 1
		return nil
	}
	t.Cleanup(func() { rebuildGranolaCacheAfterScheduledSync = savedRefresh })

	err = runConfiguredGranolaSync(ctx, st, config.GranolaSource{
		Identifier:   "work",
		AccountEmail: "user-a@example.com",
		APIKey:       "grn_test",
	})

	require.Error(err)
	assert.Contains(err.Error(), "partial Granola sync")
	assert.Equal(1, refreshes)
	assert.True(refreshSawWrite, "cache refresh must run after the successful partial write")
	require.ErrorIs(ctx.Err(), context.Canceled)
	assert.NoError(refreshContextErr, "cache refresh must be detached from the canceled scheduled-sync context")
}

func TestConfiguredGranolaPartialImportWithoutWritesSkipsCacheRefresh(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	server := newGranolaSyncTestServer(t, false, true)
	installGranolaClientFactory(t, server.URL)
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource(granola.SourceType, "work")
	require.NoError(err)

	savedRefresh := rebuildGranolaCacheAfterScheduledSync
	refreshes := 0
	rebuildGranolaCacheAfterScheduledSync = func(context.Context, string) error {
		refreshes++
		return nil
	}
	t.Cleanup(func() { rebuildGranolaCacheAfterScheduledSync = savedRefresh })

	err = runConfiguredGranolaSync(t.Context(), st, config.GranolaSource{
		Identifier:   "work",
		AccountEmail: "user-a@example.com",
		APIKey:       "grn_test",
	})

	require.Error(err)
	assert.Contains(err.Error(), "partial Granola sync")
	assert.Zero(refreshes, "a partial import with no successful writes must not refresh the cache")
}

func TestManualGranolaLaterFailureRefreshesEarlierSourceWrites(t *testing.T) {
	dataDir := t.TempDir()
	cleanServer := newGranolaSyncTestServer(t, true, false)
	failingServer := newGranolaSyncTestServer(t, false, true)
	savedFactory := newGranolaClient
	newGranolaClient = func(_ string, apiKey string) *granola.Client {
		if apiKey == "grn_clean" {
			return granola.NewClient(cleanServer.URL, apiKey)
		}
		return granola.NewClient(failingServer.URL, apiKey)
	}
	t.Cleanup(func() { newGranolaClient = savedFactory })
	testCfg := lifecycleTestConfig(dataDir)
	testCfg.Granola = []config.GranolaSource{
		{Identifier: "first", AccountEmail: "user-a@example.com", APIKey: "grn_clean"},
		{Identifier: "second", AccountEmail: "user-b@example.com", APIKey: "grn_partial"},
	}
	checkGranolaFailedRefresh(t, testCfg)
}

func TestManualGranolaPrevalidatesAllSourcesBeforeImport(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server := newGranolaSyncTestServer(t, true, false)
	constructed := 0
	savedFactory := newGranolaClient
	newGranolaClient = func(_ string, apiKey string) *granola.Client {
		constructed++
		return granola.NewClient(server.URL, apiKey)
	}
	t.Cleanup(func() { newGranolaClient = savedFactory })
	testCfg := lifecycleTestConfig(dataDir)
	testCfg.Granola = []config.GranolaSource{
		{Identifier: "first", AccountEmail: "user-a@example.com", APIKey: "grn_clean"},
		{Identifier: "second", AccountEmail: "user-b@example.com"},
	}
	st := testutil.NewTestStore(t)
	_, stderr, err := runMeetingCLI(t, &storeAPIAdapter{config: testCfg, store: st}, "sync-granola")
	require.Error(err)
	assert.Contains(stderr, `[[granola]] entry "second" has no api_key`)
	assert.Zero(constructed, "all selected sources must validate before any client or import starts")
	sources, err := st.ListSources(granola.SourceType)
	require.NoError(err)
	assert.Empty(sources)
}

func TestGranolaPartialSyncRecordsOutage(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	server := newGranolaSyncTestServer(t, true, true)
	installGranolaClientFactory(t, server.URL)
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource(granola.SourceType, "work")
	require.NoError(err)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Analytics.AutoBuildCache = false
	state := testInvocationWithConfig(cfg)
	events := 0
	state.syncFailures = &telemetry.SyncFailures{Capture: func(event string, props map[string]any) error {
		assert.Equal("sync_failed", event)
		assert.Equal("granola", props["sync_source"])
		events++
		return nil
	}}
	ctx := withInvocation(t.Context(), state)
	src := config.GranolaSource{Identifier: "work", AccountEmail: "owner@example.com", APIKey: "synthetic"}
	require.ErrorContains(runConfiguredGranolaSync(ctx, st, src), "partial Granola sync")
	assert.Equal(1, events)
	clean := newGranolaSyncTestServer(t, true, false)
	installGranolaClientFactory(t, clean.URL)
	require.NoError(runConfiguredGranolaSync(ctx, st, src))
	assert.Equal(1, events)
	installGranolaClientFactory(t, server.URL)
	require.ErrorContains(runConfiguredGranolaSync(ctx, st, src), "partial Granola sync")
	assert.Equal(2, events)
}
