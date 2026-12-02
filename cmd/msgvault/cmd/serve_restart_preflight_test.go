package cmd

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRestartRejectsInvalidCardDAVSchedule(t *testing.T) {
	for _, section := range []string{"carddav", "carddav_connections.work"} {
		t.Run(section, func(t *testing.T) {
			checkRestartRefused(t, fmt.Sprintf("\n[%s]\nenabled = true\nschedule = '0 2 * * ,'\n", section), "invalid cron expression")
		})
	}
}

func TestRestartRejectsInvalidSuppressionKey(t *testing.T) {
	for _, tc := range []struct{ name, key, want string }{
		{"missing", "", "is not set"},
		{"short", "short", "at least 32 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_RESTART_SUPPRESSION_KEY", tc.key)
			checkRestartRefused(t, `
[people.enrichment]
enabled = true
suppression_key_env = 'TEST_RESTART_SUPPRESSION_KEY'
[[people.enrichment.providers]]
name = 'test'
kind = 'exa'
enabled = true
api_key_env = 'TEST_PROVIDER_KEY'
allowed_identifiers = ['name', 'email']
target_keys = ['attribute:bio']
retention_posture = 'zero_retention'
training_posture = 'no_training'
refresh_interval = '24h'
max_requests_per_run = 10
max_requests_per_day = 100
`, tc.want)
		})
	}
}

func checkRestartRefused(t *testing.T, addition, want string) {
	t.Helper()
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	base := fmt.Sprintf("[data]\ndata_dir = %q\n[server]\nbind_addr = '127.0.0.1'\napi_key = 'test-restart-api-key'\n[analytics]\nengine = 'sql'\n[vector]\nenabled = false\n[people.sweep]\nenabled = false\n", home)
	require.NoError(t, os.WriteFile(path, []byte(base), 0o600))
	originalArgs, originalReexec := os.Args, reexecServe
	t.Cleanup(func() { os.Args, reexecServe = originalArgs, originalReexec })
	replaced := make(chan struct{}, 1)
	reexecServe = func(context.Context, []string, []string) error { replaced <- struct{}{}; return nil }
	os.Args = []string{"msgvault", "--home", home, "--config", path, "serve"}
	root := newRootCommand()
	leaf := markStrictConfig(&cobra.Command{Use: "serve", RunE: runServe})
	addServeConfigFlags(leaf)
	root.AddCommand(leaf)
	root.SetArgs(os.Args[1:])
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- executeAndRestart(ctx, root) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(serveLifecycleTestTimeout):
			assert.Fail(t, "serve did not stop")
		}
	})
	runtime, ready, err := waitForDaemonRuntime(ctx, home, 45*time.Second, daemonRuntimeReady, done)
	require.NoError(t, err)
	require.True(t, ready)
	require.NoError(t, os.WriteFile(path, []byte(base+addition), 0o600))
	address := "http://" + net.JoinHostPort(runtime.Host, strconv.Itoa(runtime.Port))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, address+"/api/v1/daemon/restart", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer test-restart-api-key")
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	assert.Equal(t, http.StatusBadRequest, response.StatusCode)
	assert.Contains(t, string(body), want)
	assert.Empty(t, replaced)
}
