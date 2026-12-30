package cmd

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/bland"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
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

func runMeetingCLI(t *testing.T, a *storeAPIAdapter, args ...string) (string, string, error) {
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

func TestCallSyncProviderTimeout(t *testing.T) {
	a := twilioSyncFixture(t, "processing", http.StatusOK)
	newTwilioClient = func(opts twilio.Options) (*twilio.Client, error) {
		opts.HTTPClient = &http.Client{Transport: testTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(context.DeadlineExceeded))}, nil
		})}
		return twilio.NewClient(opts)
	}
	_, stderr, err := runMeetingCLI(t, a, "sync-twilio", "--log-sql")
	require.EqualError(t, err, cliSubprocessExitSentinel)
	assert.Contains(t, stderr, "read response: context deadline exceeded")
	assert.NotContains(t, stderr, "daemon status")
	assert.Contains(t, stderr, "UPDATE sync_runs SET status")
}

func TestCallSyncPanicReleasesSource(t *testing.T) {
	adapter := twilioSyncFixture(t, "processing", http.StatusOK)
	open := newTwilioClient
	newTwilioClient = func(opts twilio.Options) (*twilio.Client, error) {
		opts.HTTPClient = &http.Client{Transport: testTransport(func(*http.Request) (*http.Response, error) { panic("sensitive payload") })}
		return twilio.NewClient(opts)
	}
	out, stderr, err := runMeetingCLI(t, adapter, "sync-twilio")
	require.EqualError(t, err, cliSubprocessExitSentinel)
	assert.NotContains(t, out+stderr, "sensitive payload")
	assert.Contains(t, stderr, "unexpected internal failure")
	newTwilioClient = open
	out, stderr, err = runMeetingCLI(t, adapter, "sync-twilio")
	require.NoError(t, err, "%s", stderr)
	assert.Contains(t, out, "Meetings added:     2")
}
