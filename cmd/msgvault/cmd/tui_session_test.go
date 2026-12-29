package cmd

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/telemetry/clientevents"
	"go.kenn.io/msgvault/internal/testutil/clitest"
)

func TestTUISessionUsesSelectedDaemonAfterCancellation(t *testing.T) {
	// Serving tests permanently disable telemetry in the CLI test process.
	const subprocessEnv = "MSGVAULT_TUI_SESSION_REPORT_TEST"
	if os.Getenv(subprocessEnv) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestTUISessionUsesSelectedDaemonAfterCancellation$", "-test.count=1") //nolint:gosec // The test binary and flags are fixed.
		cmd.Env = append(os.Environ(), subprocessEnv+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return
	}
	require.NoError(t, clitest.SetTelemetryEnv(t, "1"))
	for _, tc := range []struct {
		name            string
		timeout, envOff bool
	}{
		{name: "delivery"},
		{name: "timeout", timeout: true},
		{name: "environment opt-out", envOff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envOff {
				t.Setenv("DO_NOT_TRACK", "1")
			}
			synctest.Test(t, func(t *testing.T) {
				assert, require := assert.New(t), require.New(t)
				requests := 0
				release := make(chan struct{})
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests++
					assert.Equal("/api/v1/telemetry/events", r.URL.Path)
					assert.Equal("selected-daemon-key", r.Header.Get("X-Api-Key"))
					var body map[string]any
					assert.NoError(json.UnmarshalRead(r.Body, &body))
					assert.Equal(map[string]any{"event": "session_ended", "properties": map[string]any{"surface": "tui", "duration_bucket": "1_to_5m"}}, body)
					if tc.timeout {
						<-release
					} else {
						time.Sleep(5 * time.Millisecond)
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(`{"status":"queued"}`))
				}))
				transport := http.DefaultTransport
				http.DefaultTransport = server.Client().Transport
				t.Cleanup(func() { http.DefaultTransport = transport })
				var exitStart time.Time
				root := &cobra.Command{Use: "tui", RunE: func(cmd *cobra.Command, _ []string) error {
					ctx, cancel := context.WithCancel(cmd.Context())
					cfg := &config.Config{}
					cfg.Data.DataDir = t.TempDir()
					cfg.Remote.APIKey = "selected-daemon-key"
					cfg.Remote.AllowInsecure = true
					cancel()
					require.ErrorIs(ctx.Err(), context.Canceled)
					reportTUISession(ctx, cfg, HTTPStoreInfo{Kind: HTTPStoreConfiguredRemote, URL: server.URL}, 2*time.Minute, clientevents.NewTUIGate(cfg.Data.DataDir, server.URL))
					exitStart = time.Now()
					return nil
				}}
				root.SetArgs([]string{})
				require.NoError(executeRootContext(t.Context(), root))
				synctest.Wait()
				if tc.envOff {
					invocationFromCommand(root).sends.Wait(time.Second)
					assert.Zero(requests)
					close(release)
					return
				}
				want := 5 * time.Millisecond
				if tc.timeout {
					want = 50 * time.Millisecond
				}
				assert.Equal(want, time.Since(exitStart))
				assert.Equal(1, requests)
				close(release)
				invocationFromCommand(root).sends.Wait(time.Second)
			})
		})
	}
}
