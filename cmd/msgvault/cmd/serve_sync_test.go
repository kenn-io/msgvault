package cmd

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/idletrack"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/packfixture"
	"go.uber.org/fx"
)

func TestSyncHTTPUsesOpenArchive(t *testing.T) {
	addr, _ := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 1, "Trash": 1, "Folder,With,Comma": 1, `Path\To\File`: 1})
	st, src, cfg, _ := scheduledIMAPSyncFixture(t, addr)
	// The config's empty data directory has credentials but no archive.
	cfg.Sync.IMAPSkipFolders = map[string][]string{src.Identifier: {"Folder,With,Comma"}}
	require.NoError(t, st.UpdateSourceDisplayName(src.ID, "-reader@example.org"))
	_, err := st.GetOrCreateSource("gmail", src.Identifier)
	require.NoError(t, err)
	adapter := &storeAPIAdapter{store: st, config: cfg}
	srv := api.NewServer(cfg, adapter, nil, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	server := httptest.NewServer(srv.Router())
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true, RequestMode: daemonclient.RequestModeCLI})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	var stdout, stderr strings.Builder
	emit := func(stream, data string) error {
		if stream == "stdout" {
			stdout.WriteString(data)
		} else {
			stderr.WriteString(data)
		}
		return nil
	}
	err = client.RunCLISync(t.Context(), daemonclient.CLISyncRequest{Full: true, SourceID: src.ID, SourceIDSet: true, Query: "ignored", Folders: []string{"Folder,With,Comma"}, NoBuildCache: true}, emit)
	require.NoError(t, err, stderr.String())
	assert.Contains(t, stdout.String(), "Warning: --query is not supported for IMAP")
	assert.Contains(t, stdout.String(), "Starting full sync for -reader@example.org")
	assert.Contains(t, stdout.String(), "Checked 1 folders")
	assert.Contains(t, stdout.String(), "Sync complete!")
	ids := []string{"INBOX|1", "Trash|1", "Folder,With,Comma|1", `Path\To\File|1`}
	got, err := st.MessageExistsWithRawBatchContext(t.Context(), src.ID, ids)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Contains(t, got, "Folder,With,Comma|1")
	// A saved daemon-only error must not prevent the next manual sync.
	// That attempt should still pick up the new SQL logging preference.
	require.NoError(t, os.WriteFile(cfg.ConfigFilePath(), []byte("[integrations.kata]\nendpoint = '://invalid'\n[log]\nsql_trace = true\n"), 0o600))
	stdout.Reset()
	stderr.Reset()
	err = client.RunCLISync(t.Context(), daemonclient.CLISyncRequest{Email: "-reader@example.org", SkipFolders: []string{"Trash", "Folder,With,Comma", `Path\To\File`}}, emit)
	require.NoError(t, err, stderr.String())
	assert.Contains(t, stdout.String(), "uses folder-based sync")
	assert.Contains(t, stderr.String(), "FROM imap_folder_state WHERE source_id")
	got, err = st.MessageExistsWithRawBatchContext(t.Context(), src.ID, ids)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Contains(t, got, "INBOX|1")
	require.NoError(t, os.WriteFile(cfg.ConfigFilePath(), nil, 0o600))
	stderr.Reset()
	err = client.RunCLISync(t.Context(), daemonclient.CLISyncRequest{Full: true, SourceID: src.ID, SourceIDSet: true, RefreshLabels: true}, emit)
	require.ErrorContains(t, err, cliSubprocessExitSentinel)
	assert.Contains(t, stderr.String(), "Error: --refresh-labels requires exactly one configured Gmail source")
	assert.NotContains(t, stderr.String(), "msg=sql ")
	require.NoFileExists(t, cfg.DatabaseDSN())
}

func TestScheduledSyncRefreshPending(t *testing.T) {
	cfg := sourceTestConfig(t)
	state := invocationFromContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	analytics := &serveAnalytics{
		refresher: &backgroundCacheRefresher{},
		jobs:      daemonanalytics.NewJobs(t.Context(), nil, nil, nil),
	}
	dir := cfg.AnalyticsDir()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	path := cachepub.CacheStatePath(dir)
	observed := make(chan bool, 1)
	getOAuth := func(context.Context, string) (*oauth.Manager, error) {
		assert.False(t, analytics.refreshPending(dir))
		assert.NoError(t, os.WriteFile(path, []byte(`{"last_message_id":1}`), 0o600))
		assert.False(t, analytics.refreshPending(dir))
		assert.NoError(t, os.WriteFile(path, []byte(`{"last_message_id":0}`), 0o600))
		observed <- analytics.refreshPending(dir)
		return nil, errors.New("no credentials")
	}
	schedule := newServeSchedule(t.Context(), state, &serveArchive{store: lendTestArchive(t)}, analytics, nil,
		idletrack.New(0, nil), api.NewSerialOperationGate(), nil, getOAuth)
	require.NoError(t, state.syncAttempts.Monitor.Refresh(t.Context()))
	const account = "reader@example.org"
	require.NoError(t, schedule.primary.AddAccount(account, "0 0 1 1 *"))
	require.NoError(t, schedule.primary.TriggerSync(account, true))
	select {
	case pending := <-observed:
		assert.True(t, pending)
	case <-time.After(5 * time.Second):
		assert.Fail(t, "scheduled sync did not request credentials")
	}
	<-schedule.primary.Stop().Done()
	assert.False(t, analytics.refreshPending(dir))
}

func TestRunCLISyncRefreshPending(t *testing.T) {
	for _, mode := range []string{"success", "failure", "failure without build"} {
		t.Run(mode, func(t *testing.T) {
			addr, _ := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 1})
			st, src, cfg, _ := scheduledIMAPSyncFixture(t, addr)
			cfg.Analytics.AutoBuildCache = true
			built := false
			jobs := daemonanalytics.NewJobs(t.Context(), nil, nil, func(context.Context, daemonanalytics.RefreshMode) error {
				built = true
				return nil
			})
			resume, err := jobs.Pause(t.Context())
			require.NoError(t, err)
			adapter := &storeAPIAdapter{store: st, config: cfg, cacheJobs: jobs}
			req := api.CLISyncRequest{Full: true, SourceIDSet: true, SourceID: src.ID, NoBuildCache: mode == "failure without build"}
			outputErr := errors.New("stream closed")
			observed := false
			err = adapter.RunCLISync(t.Context(), req, func(event api.CLISyncEvent) error {
				observed = true
				assert.True(t, jobs.Outstanding())
				if mode != "success" && event.Type == "stdout" {
					return outputErr
				}
				return nil
			})
			assert.True(t, observed)
			if mode == "success" {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, outputErr)
			}
			assert.Equal(t, !req.NoBuildCache, jobs.Outstanding())
			resume()
			require.True(t, jobs.WaitContext(t.Context()))
			assert.Equal(t, !req.NoBuildCache, built)
			assert.False(t, jobs.Outstanding())
		})
	}
}

func TestSyncOperationCancellationAndOutput(t *testing.T) {
	for _, mode := range []string{"before", "interrupted", "earlier failure", "outcome failure", "output", "panic", "success"} {
		t.Run(mode, func(t *testing.T) {
			addr, _ := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 1})
			st, src, cfg, _ := scheduledIMAPSyncFixture(t, addr)
			adapter := &storeAPIAdapter{store: st, config: cfg}
			_, err := st.CreateSyncOperation(src.ID, "operation-1")
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "before" {
				cancel()
			}
			outputErr := errors.New("stream closed")
			var outcome string
			var complete bool
			req := api.CLISyncRequest{Full: true, SourceIDSet: true, SourceID: src.ID, OperationID: "operation-1"}
			var stdout strings.Builder
			if mode == "earlier failure" {
				bad, err := st.GetOrCreateSource("imap", "bad@example.test")
				require.NoError(t, err)
				require.NoError(t, st.UpdateSourceSyncConfig(t.Context(), bad.ID, `{"host":42}`))
				req.SourceID, req.SourceIDSet = 0, false
			}
			err = adapter.RunCLISync(ctx, req, func(event api.CLISyncEvent) error {
				if event.Type == "outcome" {
					outcome = event.Data
					if mode == "outcome failure" {
						return outputErr
					}
				}
				if event.Type != "stdout" {
					return nil
				}
				switch mode {
				case "earlier failure":
					stdout.WriteString(event.Data)
					cancel()
				case "interrupted", "outcome failure":
					cancel()
				case "output":
					return outputErr
				case "panic":
					panic("broken output")
				case "success":
					if strings.Contains(event.Data, "Sync complete!") {
						op, readErr := st.GetSyncOperation("operation-1")
						require.NoError(t, readErr)
						assert.Equal(t, "running", op.Status)
						complete = true
					}
				}
				return nil
			})
			switch mode {
			case "before":
				require.ErrorIs(t, err, context.Canceled)
			case "interrupted":
				require.EqualError(t, err, cliSubprocessExitSentinel)
				assert.Equal(t, "interrupted", outcome)
			case "earlier failure":
				require.EqualError(t, err, cliSubprocessExitSentinel)
				require.NotErrorIs(t, err, errCLIInterrupted)
				assert.Empty(t, outcome)
				assert.Contains(t, stdout.String(), "bad@example.test")
			case "outcome failure":
				require.ErrorIs(t, err, outputErr)
				assert.Equal(t, "interrupted", outcome)
			case "output":
				require.ErrorIs(t, err, outputErr)
				assert.Empty(t, outcome)
			case "panic":
				require.ErrorContains(t, err, "mail sync failed unexpectedly")
			case "success":
				require.NoError(t, err)
				assert.True(t, complete)
			}
			op, err := st.GetSyncOperation("operation-1")
			require.NoError(t, err)
			assert.True(t, op.FinishedAt.Valid)
			if mode == "success" {
				assert.Equal(t, "done", op.Status)
				assert.Len(t, op.Runs, 1)
			} else {
				assert.Equal(t, "failed", op.Status)
			}
			if mode == "before" {
				assert.False(t, op.StartedAt.Valid)
				assert.Empty(t, op.Runs)
			}
		})
	}
}

func TestStoreAPIAdapterRunCLISyncDefersPacking(t *testing.T) {
	for _, fail := range []bool{false, true} {
		f := packfixture.New(t, attachmentjobs.New, true)
		hash := f.AddLoose([]byte("CLI sync attachment payload"))
		addr, _ := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 1})
		_, src, cfg, _ := scheduledIMAPSyncFixture(t, addr)
		target, err := f.Store.GetOrCreateSource("imap", src.Identifier)
		require.NoError(t, err)
		if !fail {
			require.NoError(t, f.Store.UpdateSourceSyncConfig(t.Context(), target.ID, src.SyncConfig.String))
		}
		adapter := &storeAPIAdapter{store: f.Store, config: cfg, attachmentMaintenance: f.Maintenance}
		err = adapter.RunCLISync(t.Context(), api.CLISyncRequest{SourceID: target.ID, SourceIDSet: true}, func(api.CLISyncEvent) error {
			assert.False(t, f.Maintenance.PackPending())
			return nil
		})
		if fail {
			require.EqualError(t, err, cliSubprocessExitSentinel)
		} else {
			require.NoError(t, err)
		}
		assert.Nil(t, f.PackedEntry(hash))
		assert.True(t, f.Maintenance.PackPending())
	}
}

// Serial because the daemon writes migration notices to process stderr.
func TestServeLegacyIdentityMigration(t *testing.T) {
	for _, when := range []string{"before startup", "after startup"} {
		t.Run(when, func(t *testing.T) {
			clearServerKeyEnvironment(t)
			addr, _ := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 1})
			st := lendTestArchive(t)
			cfg := lifecycleTestConfig(t.TempDir())
			cfg.Server.APIPort = 0
			cfg.Data.DatabaseURL = inventoryFixtureDSN(t, st)
			cfg.Identity.Addresses = []string{"owner@example.test"}
			var source *store.Source
			if when == "before startup" {
				source = addTestIMAPSource(t, st, cfg, addr)
				require.NoError(t, st.UpdateSourceDisplayName(source.ID, "primary@example.test"))
			}

			var archive *serveArchive
			state := testInvocationWithConfig(cfg)
			notice := captureStderrDuring(t, func() {
				app, err := startCommandGraph(t.Context(), fx.Supply(state),
					fx.Provide(openServeEndpoint, openServeArchive), fx.Populate(&archive))
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, app.Stop(context.WithoutCancel(t.Context()))) })
			})
			checkOwner := func() {
				t.Helper()
				ids, err := archive.store.ListAccountIdentitiesContext(t.Context(), source.ID)
				require.NoError(t, err)
				got := make(map[string]string)
				for _, id := range ids {
					got[id.Address] = id.SourceSignal
				}
				assert.Equal(t, map[string]string{
					"primary@example.test": "account-identifier",
					"owner@example.test":   "config_migration",
				}, got)
			}
			if source != nil {
				checkOwner()
			} else {
				assert.Contains(t, notice, "no accounts exist yet")
				// A source may be saved before registration finishes its post-create hook.
				source = addTestIMAPSource(t, archive.store, cfg, addr)
				require.NoError(t, archive.store.UpdateSourceDisplayName(source.ID, "primary@example.test"))
			}
			adapter := &storeAPIAdapter{store: archive.store, config: cfg, logger: state.logger}
			var output strings.Builder
			notice += captureStderrDuring(t, func() {
				err := adapter.RunCLISync(t.Context(), api.CLISyncRequest{
					Full: true, SourceID: source.ID, SourceIDSet: true, NoBuildCache: true,
				}, func(event api.CLISyncEvent) error {
					output.WriteString(event.Data)
					return nil
				})
				require.NoError(t, err, output.String())
			})
			assert.Contains(t, output.String(), "Sync complete!")
			assert.NotContains(t, output.String(), "legacy [identity]")
			assert.Equal(t, 1, strings.Count(notice, "Migrated legacy [identity]"))
			checkOwner()
		})
	}
}

// Serial because serviceAccountGmail intercepts Google's HTTP requests.
func TestSyncFullCreatesFirstGmailSourceWithLegacyIdentity(t *testing.T) {
	cfg, listed := serviceAccountGmail(t)
	cfg.Identity.Addresses = []string{"alias@example.test"}
	st := lendTestArchive(t)
	adapter := &storeAPIAdapter{store: st, config: cfg}
	const email = "user@example.com"
	var output strings.Builder
	var owners []string
	notice := captureStderrDuring(t, func() {
		err := adapter.RunCLISync(t.Context(), api.CLISyncRequest{
			Full: true, Email: email, NoBuildCache: true,
		}, func(event api.CLISyncEvent) error {
			output.WriteString(event.Data)
			if strings.Contains(event.Data, "Starting full sync") {
				src, err := st.GetSourceByTypeAndIdentifier(t.Context(), sourceTypeGmail, email)
				require.NoError(t, err)
				ids, err := st.ListAccountIdentitiesContext(t.Context(), src.ID)
				require.NoError(t, err)
				for _, id := range ids {
					owners = append(owners, id.Address)
				}
			}
			return nil
		})
		require.NoError(t, err, output.String())
	})
	assert.True(t, *listed)
	assert.ElementsMatch(t, []string{email, "alias@example.test"}, owners)
	assert.Contains(t, notice, "Migrated legacy [identity]")
	assert.NotContains(t, output.String(), "legacy [identity]")
}

// Only the generic add-account child is replaced, so the test can start
// an HTTP sync between its source write and default identity confirmation.
type mailRegistrationStore struct {
	*storeAPIAdapter

	register func(context.Context) error
}

func (s *mailRegistrationStore) RunCLICommand(ctx context.Context, _ api.CLIRunRequest, _ func(api.CLIRunEvent) error) error {
	return s.register(ctx)
}

func TestSyncWaitsForAccountIdentityConfirmation(t *testing.T) {
	cfg, listed := serviceAccountGmail(t)
	cfg.Identity.Addresses = []string{"alias@example.test"}
	dsn := inventoryFixtureDSN(t, testutil.NewTestStore(t))
	synctest.Test(t, func(t *testing.T) {
		// Keep pgx connection timers and their cleanup in the same bubble.
		st, err := store.Open(dsn)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, st.Close()) })
		logger := testDiscardLogger()
		gate := api.NewSerialOperationGate()
		adapter := &mailRegistrationStore{storeAPIAdapter: &storeAPIAdapter{
			store: st, config: cfg, logger: logger, operationGate: gate,
		}}
		srv := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: adapter, Logger: logger, OperationGate: gate})
		t.Cleanup(func() { assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
		router := srv.Router()
		post := func(path, body string) *http.Request {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/"+path, strings.NewReader(body))
			req.RemoteAddr = "127.0.0.1:12345"
			req.Header.Set("Content-Type", "application/json")
			return req
		}
		const email = "user@example.com"
		synced := httptest.NewRecorder()
		var sourceID int64
		adapter.register = func(ctx context.Context) error {
			src, err := st.GetOrCreateSourceContext(ctx, sourceTypeGmail, email)
			require.NoError(t, err)
			sourceID = src.ID
			go router.ServeHTTP(synced, post("sync-full?email="+email+"&no-build-cache=true", ""))
			synctest.Wait()
			assert.True(t, gate.HasRequestWaiters())
			ids, err := st.ListAccountIdentitiesContext(ctx, sourceID)
			require.NoError(t, err)
			assert.Empty(t, ids)
			identityops.ConfirmDefaultIdentity(ctx, io.Discard, st, sourceID, email, email, "account-identifier", logger)
			return runPostSourceCreateMigrationsForInvocation(ctx, st, testInvocationWithConfig(cfg))
		}
		added := httptest.NewRecorder()
		router.ServeHTTP(added, post("run", `{"args":["add-account","user@example.com"]}`))
		require.Contains(t, added.Body.String(), `"type":"complete"`)
		synctest.Wait()
		require.Contains(t, synced.Body.String(), `"type":"complete"`)
		assert.True(t, *listed)
		ids, err := st.ListAccountIdentitiesContext(t.Context(), sourceID)
		require.NoError(t, err)
		require.Len(t, ids, 2)
		assert.Equal(t, "alias@example.test", ids[0].Address)
		assert.Equal(t, email, ids[1].Address)
	})
}
