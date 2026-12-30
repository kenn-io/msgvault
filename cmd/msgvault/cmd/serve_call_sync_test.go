package cmd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/bland"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/twilio"
)

func callSyncConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cfg.Analytics.AutoBuildCache = false
	return cfg
}

func runManualCallSync(t *testing.T, a *storeAPIAdapter, args ...string) (string, string, error) {
	t.Helper()
	require.NoError(t, a.config.Save())
	var out, stderr strings.Builder
	err := a.RunCLICommand(t.Context(), api.CLIRunRequest{Args: args}, func(event api.CLIRunEvent) error {
		switch event.Type {
		case "stdout":
			out.WriteString(event.Data)
		case "stderr":
			stderr.WriteString(event.Data)
		default:
			assert.Fail(t, "unexpected event", event.Type)
		}
		return nil
	})
	return out.String(), stderr.String(), err
}

func blandSyncFixture(t *testing.T) *storeAPIAdapter {
	t.Helper()
	cfg := callSyncConfig(t)
	cfg.Bland = []config.BlandSource{{Identifier: "work", APIKey: "synthetic-key", AccountEmail: "owner@example.com"}}
	require.NoError(t, cfg.Save())
	running, err := config.Load("", cfg.HomeDir)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	_, err = st.GetOrCreateSource("bland", "work")
	require.NoError(t, err)
	a := &storeAPIAdapter{store: st, config: running}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "synthetic-key", r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"count":0,"calls":[]}`))
	}))
	t.Cleanup(srv.Close)
	previous := newBlandClient
	t.Cleanup(func() { newBlandClient = previous })
	newBlandClient = func(_, key string) *bland.Client { return bland.NewClient(srv.URL+"/v1", key) }
	return a
}

func TestCallSyncWithoutConfigFile(t *testing.T) {
	a := blandSyncFixture(t)
	// The file disappeared after startup. Bland's key is in the running config.
	require.NoError(t, os.Remove(a.config.ConfigFilePath()))
	var stderr strings.Builder
	err := a.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-bland", "work"}}, func(e api.CLIRunEvent) error {
		if e.Type == "stderr" {
			stderr.WriteString(e.Data)
		}
		return nil
	})
	require.NoError(t, err, "%s", stderr.String())
	src, err := a.store.GetSourceByTypeAndIdentifier(t.Context(), "bland", "work")
	require.NoError(t, err)
	_, err = a.store.GetLastSuccessfulSyncContext(t.Context(), src.ID)
	require.NoError(t, err)
	assert.NoFileExists(t, a.config.ConfigFilePath())
}

func TestCallSyncSQLPanicReleasesSource(t *testing.T) {
	for _, name := range []string{"sync-bland", "sync-twilio"} {
		t.Run(name, func(t *testing.T) {
			var a *storeAPIAdapter
			if name == "sync-bland" {
				a = blandSyncFixture(t)
			} else {
				a = twilioSyncFixture(t, "processing", http.StatusOK)
				require.NoError(t, a.config.Save())
			}
			hit := false
			req := api.CLIRunRequest{Args: []string{name, "--log-sql"}}
			err := a.RunCLICommand(t.Context(), req, func(e api.CLIRunEvent) error {
				// The source lifecycle check runs after acquiring the execution lock.
				if e.Type == "stderr" && strings.Contains(e.Data, "SELECT EXISTS (SELECT 1 FROM source_settings") {
					hit = true
					panic("sensitive payload")
				}
				return nil
			})
			require.True(t, hit)
			require.EqualError(t, err, "unexpected internal failure")
			_, stderr, err := runManualCallSync(t, a, name)
			require.NoError(t, err, "%s", stderr)
		})
	}
}

func TestCallSyncCancellationAndScheduledYield(t *testing.T) {
	cfg := callSyncConfig(t)
	src := config.BlandSource{Identifier: "work", APIKey: "scheduled-key", AccountEmail: "owner@example.com"}
	cfg.Bland = []config.BlandSource{src}
	cfg.Bland[0].APIKey = "manual-key"
	require.NoError(t, cfg.Save())
	cfg.Bland[0] = src
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource("bland", "work")
	require.NoError(t, err)
	adapter := &storeAPIAdapter{store: st, config: cfg}
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	manual, cancel := context.WithCancel(ctx)
	defer cancel()
	scheduled, yield := context.WithCancelCause(ctx)
	defer yield(nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "manual-key":
			if r.URL.Query().Get("ascending") == "false" {
				assert.Empty(t, r.URL.Query().Get("start_date"))
				_, _ = w.Write([]byte(`{"count":0,"calls":[]}`))
				return
			}
			// A second request must have its own flags and output.
			var probe strings.Builder
			err := adapter.RunCLICommand(ctx, api.CLIRunRequest{Args: []string{"sync-bland", "work", "--probe"}}, func(e api.CLIRunEvent) error {
				probe.WriteString(e.Data)
				return nil
			})
			assert.NoError(t, err)
			assert.Contains(t, probe.String(), "Sampled calls: 0")
			assert.Equal(t, "2026-01-01T00:00:00Z", r.URL.Query().Get("start_date"))
			// The manual sync already holds the source lock while listing calls.
			assert.ErrorIs(t, runConfiguredBlandSync(ctx, st, src), store.ErrSyncAlreadyActive)
			cancel()
		case "scheduled-key":
			if manual.Err() == nil {
				w.WriteHeader(http.StatusConflict)
				return
			}
			assert.Empty(t, r.URL.Query().Get("start_date"))
			yield(jobctx.ErrYieldedToWaiter)
		default:
			assert.Fail(t, "unexpected provider credentials")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	previous := newBlandClient
	t.Cleanup(func() { newBlandClient = previous })
	newBlandClient = func(_, key string) *bland.Client { return bland.NewClient(srv.URL+"/v1", key) }
	var stderr strings.Builder
	err = adapter.RunCLICommand(manual, api.CLIRunRequest{Args: []string{"sync-bland", "--after=2026-01-01", "--log-sql"}}, func(e api.CLIRunEvent) error {
		if e.Type == "stderr" {
			stderr.WriteString(e.Data)
		}
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, stderr.String(), "UPDATE sync_runs SET status")
	err = runConfiguredBlandSync(scheduled, st, src)
	require.ErrorIs(t, err, context.Canceled)
	assert.NoError(t, jobctx.ErrorAfterYield(scheduled, err))
}

func TestCallSyncUsesRunningArchive(t *testing.T) {
	a := twilioSyncFixture(t, "completed", http.StatusOK)
	pending := *a.config
	pending.Data.DataDir = filepath.Join(t.TempDir(), "next")
	require.NoError(t, pending.Save())
	require.NoError(t, a.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-twilio", "--limit=1"}}, nil))
	messages, _, err := a.store.ListMessages(0, 10)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	refs, err := a.store.MessageProviderAttachments(t.Context(), messages[0].ID, "twilio:")
	require.NoError(t, err)
	require.Len(t, refs, 1)
	blobs, err := attachmentstore.New(packcatalog.New(a.store), a.config.AttachmentsDir())
	require.NoError(t, err)
	for _, ref := range refs {
		data, _, err := blobs.ReadBounded(ref.ContentHash, 512)
		require.NoError(t, err)
		assert.Equal(t, syntheticTwilioAudio, string(data))
	}
	assert.NoDirExists(t, pending.Data.DataDir)
}

func TestCallSyncSQLDiagnostics(t *testing.T) {
	a := twilioSyncFixture(t, "processing", http.StatusOK)
	for _, flag := range []string{"--log-sql", "--verbose", "--log-level=debug"} {
		_, stderr, err := runManualCallSync(t, a, "sync-twilio", flag)
		require.NoError(t, err)
		assert.Contains(t, stderr, "FROM sources")
		assert.NotContains(t, stderr, "synthetic-token")
		if flag == "--verbose" {
			assert.Contains(t, stderr, "sql tx begin")
		}
	}
	_, stderr, err := runManualCallSync(t, a, "sync-twilio")
	require.NoError(t, err)
	assert.NotContains(t, stderr, "FROM sources")
}

func TestCallSyncProviderTimeout(t *testing.T) {
	a := twilioSyncFixture(t, "processing", http.StatusOK)
	newTwilioClient = func(opts twilio.Options) (*twilio.Client, error) {
		opts.HTTPClient = &http.Client{Transport: testTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(context.DeadlineExceeded))}, nil
		})}
		return twilio.NewClient(opts)
	}
	_, stderr, err := runManualCallSync(t, a, "sync-twilio", "--log-sql")
	require.EqualError(t, err, cliSubprocessExitSentinel)
	assert.Contains(t, stderr, "read response: context deadline exceeded")
	assert.NotContains(t, stderr, "daemon status")
	assert.Contains(t, stderr, "UPDATE sync_runs SET status")
}

func TestCallSyncStreamFailure(t *testing.T) {
	adapter := twilioSyncFixture(t, "processing", http.StatusOK)
	require.NoError(t, adapter.config.Save())
	failure := errors.New("closed output")
	for _, args := range [][]string{
		{"sync-twilio", "work"}, {"sync-twilio", "--probe"},
		{"sync-twilio", "--log-sql"}, {"sync-twilio", "--after=bad"},
	} {
		err := adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: args}, func(api.CLIRunEvent) error { return failure })
		require.ErrorIs(t, err, failure)
	}
	// A failed start line must not start discovery.
	source, err := adapter.store.GetSourceByTypeAndIdentifier(t.Context(), "twilio", "work")
	require.NoError(t, err)
	assert.Empty(t, source.SyncCursor.String)
}

func TestCallSyncPanicReleasesSource(t *testing.T) {
	adapter := twilioSyncFixture(t, "processing", http.StatusOK)
	open := newTwilioClient
	newTwilioClient = func(opts twilio.Options) (*twilio.Client, error) {
		opts.HTTPClient = &http.Client{Transport: testTransport(func(*http.Request) (*http.Response, error) { panic("sensitive payload") })}
		return twilio.NewClient(opts)
	}
	out, stderr, err := runManualCallSync(t, adapter, "sync-twilio")
	require.EqualError(t, err, cliSubprocessExitSentinel)
	assert.NotContains(t, out+stderr, "sensitive payload")
	assert.Contains(t, stderr, "unexpected internal failure")
	newTwilioClient = open
	out, stderr, err = runManualCallSync(t, adapter, "sync-twilio")
	require.NoError(t, err, "%s", stderr)
	assert.Contains(t, out, "Meetings added:     2")
}
