package cmd

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/twilio"
)

func TestResolveTwilioSources(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg := &config.Config{Twilio: []config.TwilioSource{{Identifier: "personal"}, {Identifier: "work"}}}
	sources, err := twilioSources(cfg).selected(nil)
	require.NoError(err)
	assert.Len(sources, 2)
	_, err = twilioSources(cfg).one(nil)
	require.ErrorContains(err, "pass an identifier")
	sources, err = twilioSources(cfg).selected([]string{"WORK"})
	require.NoError(err)
	require.Len(sources, 1)
	assert.Equal("work", sources[0].Identifier)
}

func TestTwilioProbeDoesNotPrintCallEvidence(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		assert.Equal("1", r.URL.Query().Get("PageSize"))
		_, _ = fmt.Fprint(w, `{"recordings":[{"sid":"RE00000000000000000000000000000001","account_sid":"AC00000000000000000000000000000001","call_sid":"CA00000000000000000000000000000001","status":"completed"}],"next_page_uri":"/2010-04-01/Accounts/AC00000000000000000000000000000001/Recordings.json?Page=1&PageSize=1"}`)
	}))
	t.Cleanup(server.Close)
	client, err := twilio.NewClient(twilio.Options{AccountSID: "AC00000000000000000000000000000001", AuthToken: "synthetic-token", Endpoints: map[string]string{"voice": server.URL}})
	require.NoError(err)
	var out bytes.Buffer
	require.NoError(runTwilioProbe(t.Context(), &out, client))
	assert.Contains(out.String(), "Recordings on first page (sample): 1")
	assert.NotContains(out.String(), "RE0000")
	assert.NotContains(out.String(), "CA0000")
	assert.NotContains(out.String(), "synthetic-token")
	assert.Equal(1, requests, "the probe reads one page")
}

// Caches refresh after a sync that succeeded or still wrote something.
func TestFinishTwilioSyncRefreshesAfterWrites(t *testing.T) {
	failure := errors.New("recording failed")
	for _, tc := range []struct {
		name      string
		err       error
		written   *twilio.ImportSummary
		refreshed bool
	}{
		{"success", nil, &twilio.ImportSummary{}, true},
		{"failure with audio written", failure, &twilio.ImportSummary{AttachmentsStored: 1}, true},
		{"failure with nothing written", failure, &twilio.ImportSummary{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refreshed := false
			err := finishCallSync(tc.err, tc.written, func() error { refreshed = true; return nil })
			assert.Equal(t, tc.refreshed, refreshed)
			if tc.err == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.err)
			}
		})
	}
}

func TestTwilioCommandsUseDaemonRunner(t *testing.T) {
	t.Setenv(daemonCLISubprocessEnv, "")
	for _, command := range []*cobra.Command{addTwilioCmd, newSyncTwilioCmd(&callSyncFlags{})} {
		t.Run(command.Name(), func(t *testing.T) {
			server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
				assert.Equal(t, []string{command.Name(), "work"}, req.Args)
			}, `{"type":"stdout","data":"Twilio operation completed\n"}`, `{"type":"complete"}`)
			cmd := &cobra.Command{Use: command.Use}
			cmd.SetContext(configureRemoteDaemonForTest(t, server.URL))
			var out bytes.Buffer
			cmd.SetOut(&out)
			require.NoError(t, command.RunE(cmd, []string{"work"}))
			assert.Equal(t, int32(1), requests.Load())
			assert.Equal(t, "Twilio operation completed\n", out.String())
		})
	}
}

func TestTwilioAddRegistersPrimaryIdentity(t *testing.T) {
	require := require.New(t)
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Analytics.AutoBuildCache = false
	cfg.Twilio = []config.TwilioSource{{Identifier: "work", AccountEmail: "owner@example.com", AccountSID: "AC00000000000000000000000000000001", AuthToken: "synthetic-token"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"recordings":[],"next_page_uri":null}`)
	}))
	t.Cleanup(server.Close)
	previous := newTwilioClient
	t.Cleanup(func() { newTwilioClient = previous })
	newTwilioClient = func(opts twilio.Options) (*twilio.Client, error) {
		opts.Endpoints = map[string]string{"voice": server.URL}
		return twilio.NewClient(opts)
	}
	cmd := &cobra.Command{}
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	require.NoError(addTwilioCmd.RunE(cmd, []string{"work"}))
	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), "twilio", "work")
	require.NoError(err)
	identities, err := st.ListAccountIdentitiesContext(t.Context(), source.ID)
	require.NoError(err)
	require.Len(identities, 1)
	assert.Equal(t, "owner@example.com", identities[0].Address)
}

const syntheticTwilioAudio = "RIFF\x10\x00\x00\x00WAVEfmt \x00synthetic"

// twilioSyncFixture registers a source whose account lists two calls across two
// pages. Transcript endpoints answer 404 so every run carries a coverage diagnostic.
func twilioSyncFixture(t *testing.T, recordingStatus string, mediaStatus int) *storeAPIAdapter {
	t.Helper()
	require := require.New(t)

	cfg := callSyncConfig(t)
	cfg.Twilio = []config.TwilioSource{{Identifier: "work", AccountEmail: "owner@example.com", AccountSID: "AC00000000000000000000000000000001", AuthToken: "synthetic-token"}}
	const accountPath = "/2010-04-01/Accounts/AC00000000000000000000000000000001"
	recording := func(n int) string {
		return fmt.Sprintf(`{"sid":"RE0000000000000000000000000000000%d","account_sid":"AC00000000000000000000000000000001","call_sid":"CA0000000000000000000000000000000%d","status":"%s"}`, n, n, recordingStatus)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == accountPath+"/Recordings.json" && r.URL.Query().Get("Page") == "":
			_, _ = fmt.Fprintf(w, `{"recordings":[%s],"next_page_uri":"%s/Recordings.json?Page=1&PageSize=1000"}`, recording(1), accountPath)
		case r.URL.Path == accountPath+"/Recordings.json":
			_, _ = fmt.Fprintf(w, `{"recordings":[%s],"next_page_uri":null}`, recording(2))
		case strings.HasSuffix(r.URL.Path, "/Recordings.json"):
			_, _ = fmt.Fprint(w, `{"recordings":[],"next_page_uri":null}`)
		case strings.HasSuffix(r.URL.Path, ".wav"):
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(mediaStatus)
			if mediaStatus == http.StatusOK {
				_, _ = fmt.Fprint(w, syntheticTwilioAudio)
			}
		case strings.HasPrefix(r.URL.Path, accountPath+"/Calls/"):
			n := 1
			if strings.Contains(r.URL.Path, "CA00000000000000000000000000000002") {
				n = 2
			}
			_, _ = fmt.Fprintf(w, `{"sid":"CA0000000000000000000000000000000%d","account_sid":"AC00000000000000000000000000000001"}`, n)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	previous := newTwilioClient
	t.Cleanup(func() { newTwilioClient = previous })
	newTwilioClient = func(opts twilio.Options) (*twilio.Client, error) {
		opts.Endpoints = map[string]string{"voice": server.URL, "intelligence": server.URL}
		return twilio.NewClient(opts)
	}
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource("twilio", "work")
	require.NoError(err)
	return &storeAPIAdapter{config: cfg, store: st}
}

// A limited run that stops early, or a failed one, says so, shows its
// diagnostics, and prints the command that resumes it.
func TestTwilioSyncPrintsResumeHint(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		audio        int
		wantErr      bool
		want         []string
	}{
		{"paused", "processing", http.StatusOK, false, []string{"Twilio sync paused with more calls to discover."}},
		{"failed", "completed", http.StatusServiceUnavailable, true, []string{"Twilio sync failed; later syncs retry the calls that errored, even after they leave the seven-day window.", "legacy transcription coverage unavailable (HTTP 404)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			out, _, err := runManualCallSync(t, twilioSyncFixture(t, tc.status, tc.audio), "sync-twilio", "work", "--limit=1")
			assert.Equal(tc.wantErr, err != nil)
			for _, want := range tc.want {
				assert.Contains(out, want)
			}
			assert.Contains(out, "Run: msgvault sync-twilio work --limit 1")
			assert.NotContains(out, "sync complete")
		})
	}
}

// A source with bad credentials must not stop the others,
// and the cache refreshes once.
func TestSyncTwilioRunsEverySourceAndRefreshesOnce(t *testing.T) {
	assert := assert.New(t)
	adapter := twilioSyncFixture(t, "processing", http.StatusOK)
	cfg := adapter.config
	noCredentials := cfg.Twilio[0]
	noCredentials.Identifier, noCredentials.AuthToken = "no-credentials", ""
	cfg.Twilio = []config.TwilioSource{noCredentials, cfg.Twilio[0]}
	_, err := adapter.store.GetOrCreateSource("twilio", "no-credentials")
	require.NoError(t, err)
	refreshes := 0
	adapter.cacheJobs = daemonanalytics.NewJobs(t.Context(), nil, nil, func(context.Context, daemonanalytics.RefreshMode) error { refreshes++; return nil })
	out, stderr, err := runManualCallSync(t, adapter, "source", "twilio", "sync", "--build-cache")
	require.True(t, adapter.cacheJobs.WaitContext(t.Context()))
	require.EqualError(t, err, cliSubprocessExitSentinel)
	assert.Contains(stderr, "twilio sync no-credentials failed")
	assert.Contains(out, "Syncing Twilio calls for work")
	assert.Contains(out, "Meetings added:     2")
	assert.Equal(1, refreshes)
}

func TestScheduledTwilioSyncLogsDiagnostics(t *testing.T) {
	require := require.New(t)
	adapter := twilioSyncFixture(t, "processing", http.StatusOK)
	cfg := adapter.config
	previousRefresh := rebuildTwilioCacheAfterScheduledSync
	t.Cleanup(func() { rebuildTwilioCacheAfterScheduledSync = previousRefresh })
	rebuildTwilioCacheAfterScheduledSync = func(context.Context, string) error { return nil }
	var logs bytes.Buffer
	state := newInvocation()
	state.cfg = cfg
	state.logger = slog.New(slog.NewTextHandler(&logs, nil))
	require.NoError(runConfiguredTwilioSync(withInvocation(t.Context(), state), adapter.store, cfg.Twilio[0]))
	assert.Contains(t, logs.String(), "legacy transcription coverage unavailable (HTTP 404)")
}

func retiredTwilioFixture(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	require := require.New(t)
	cfg := callSyncConfig(t)
	cfg.Twilio = []config.TwilioSource{{Identifier: "history", AccountEmail: "owner@example.com"}}
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	from, err := st.GetOrCreateSource(twilio.SourceType, "history")
	require.NoError(err)
	into, err := st.GetOrCreateSource(twilio.SourceType, "live")
	require.NoError(err)
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: from.ID,
		IntoSourceID: into.ID,
	})
	require.NoError(err)
	return cfg, st
}

func TestConfiguredTwilioSyncSkipsRetiredSourceBeforeClientCreation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg, st := retiredTwilioFixture(t)
	previousClient := newTwilioClient
	t.Cleanup(func() { newTwilioClient = previousClient })
	clientCalls := 0
	newTwilioClient = func(twilio.Options) (*twilio.Client, error) {
		clientCalls++
		return nil, errors.New("retired source should not create a provider client")
	}
	previousRefresh := rebuildTwilioCacheAfterScheduledSync
	t.Cleanup(func() { rebuildTwilioCacheAfterScheduledSync = previousRefresh })
	refreshCalls := 0
	rebuildTwilioCacheAfterScheduledSync = func(context.Context, string) error {
		refreshCalls++
		return nil
	}
	state := newInvocation()
	state.cfg = cfg

	err := runConfiguredTwilioSync(withInvocation(t.Context(), state), st, cfg.Twilio[0])
	require.NoError(err)
	assert.Zero(clientCalls, "retired sources do not construct provider clients")
	assert.Zero(refreshCalls, "skipped sources do not rebuild the call cache")
}

func TestManualTwilioSyncRetiredSource(t *testing.T) {
	cfg, st := retiredTwilioFixture(t)
	adapter := &storeAPIAdapter{config: cfg, store: st}
	out, stderr, err := runManualCallSync(t, adapter, "sync-twilio")
	require.NoError(t, err)
	assert.Empty(t, out)
	assert.Empty(t, stderr)
	out, stderr, err = runManualCallSync(t, adapter, "sync-twilio", "history")
	require.EqualError(t, err, cliSubprocessExitSentinel)
	assert.Empty(t, out)
	assert.Contains(t, stderr, `twilio source "history" is retired`)
}

func TestTwilioDaemonDispatchesRegisteredScheduledSource(t *testing.T) {
	require := require.New(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Server.APIPort = 0
	cfg.Analytics.Engine = config.AnalyticsEngineSQL
	cfg.Analytics.AutoBuildCache = false
	cfg.Vector.Enabled = false
	cfg.Twilio = []config.TwilioSource{{Identifier: "work", AccountEmail: "owner@example.com", AccountSID: "AC00000000000000000000000000000001", AuthToken: "synthetic-token", Enabled: true, Schedule: "0 0 1 1 *"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"recordings":[],"next_page_uri":null}`)
	}))
	t.Cleanup(server.Close)
	previous := newTwilioClient
	t.Cleanup(func() { newTwilioClient = previous })
	newTwilioClient = func(opts twilio.Options) (*twilio.Client, error) {
		opts.Endpoints = map[string]string{"voice": server.URL}
		return twilio.NewClient(opts)
	}
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	_, err := st.GetOrCreateSource("twilio", "work")
	require.NoError(err)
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
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: serveLifecycleTestTimeout}
	syncRequest, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/api/v1/sync/work?source_type=twilio", nil)
	require.NoError(err)
	syncRequest.Header.Set("Content-Type", "application/json")
	response, err := client.Do(syncRequest)
	require.NoError(err)
	require.NoError(response.Body.Close())
	require.Equal(http.StatusAccepted, response.StatusCode)
	var status api.SourceStatusResponse
	require.Eventually(func() bool {
		statusRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/v1/sources/status?source_type=twilio", nil)
		if err != nil {
			return false
		}
		response, err := client.Do(statusRequest)
		if err != nil {
			return false
		}
		defer func() { assert.NoError(t, response.Body.Close()) }()
		return json.UnmarshalRead(response.Body, &status) == nil && len(status.Sources) == 1 && status.Sources[0].LastSuccessfulSync != nil && status.Sources[0].CanSync
	}, serveLifecycleTestTimeout, 20*time.Millisecond, "scheduled Twilio import did not finish")
	assert.Empty(t, status.Sources[0].SchedulerLastError, "scheduled refresh must receive daemon configuration")
}

func TestTwilioRemovalDoesNotRecreateScheduledSource(t *testing.T) {
	require := require.New(t)
	cfg := lifecycleTestConfig(t.TempDir())
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	_, err := st.GetOrCreateSource("twilio", "work")
	require.NoError(err)
	require.NoError(st.Close())
	root := newTestRootCmd()
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "work", "--yes", "--type", "twilio"})
	require.NoError(root.Execute())
	check, err := store.Open(cfg.DatabaseDSN())
	require.NoError(err)
	t.Cleanup(func() { require.NoError(check.Close()) })
	err = runConfiguredTwilioSync(t.Context(), check, config.TwilioSource{Identifier: "work"})
	require.ErrorContains(err, "add-twilio work")
	_, err = check.GetSourceByTypeAndIdentifier(t.Context(), "twilio", "work")
	require.ErrorIs(err, store.ErrSourceNotFound)
}
