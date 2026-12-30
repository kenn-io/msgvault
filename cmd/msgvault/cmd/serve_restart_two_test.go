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
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector/pgvector"
)

const invalidSweep = `[people.sweep]
enabled = true
schedule = 'not a schedule'
provider = 'primary'
[people.sweep.providers.primary]
protocol = 'openai_chat'
endpoint = 'https://api.example.test/v1/'
model = 'test-model'
auth = 'bearer'
credential = 'env'
credential_env = 'TEST_KEY'
output_mode = 'native_json_schema'
token_limit_parameter = 'max_completion_tokens'
retention_posture = 'zero_retention'
training_posture = 'no_training'
allowed_sources = ['meeting_text']
source_since = '2025-01-01'`

type restartInvocation struct{ args []string }

func TestServeRestartKeepsListener(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		overridden, clearPort bool
	}{{"automatic", false, false}, {"overridden", true, false}, {"clear fixed port", false, true}} {
		t.Run(tc.name, func(t *testing.T) { testServeRestartKeepsListener(t, tc.overridden, tc.clearPort) })
	}
}

func testServeRestartKeepsListener(t *testing.T, overridden, clearPort bool) {
	t.Helper()
	home := t.TempDir()
	dataDir := home
	configPath := filepath.Join(home, "config.toml")
	configBindAddr := "127.0.0.1"
	var configPortLine string
	var overridePort int
	if overridden {
		// Configure a different loopback address in config.toml so --bind 127.0.0.1
		// overrides it while only binding 127.0.0.1, which works on macOS where lo0
		// only has 127.0.0.1 assigned by default.
		configBindAddr = "127.0.0.2"
		configPort := freeTCPPort(t)
		overridePort = freeTCPPort(t)
		for overridePort == configPort {
			overridePort = freeTCPPort(t)
		}
		configPortLine = fmt.Sprintf("api_port = %d\n", configPort)
	} else if clearPort {
		configPortLine = fmt.Sprintf("api_port = %d\n", freeTCPPort(t))
	}
	config := fmt.Sprintf("[data]\ndata_dir = %q\n[server]\nbind_addr = '%s'\n%sapi_key = 'test-restart-api-key'\n[analytics]\nengine = 'sql'\n[vector]\nenabled = false\n[people.sweep]\nenabled = false\n", home, configBindAddr, configPortLine)
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
	testutil.WriteSQLiteTestArchive(t, filepath.Join(home, "msgvault.db"))
	originalArgs, originalReexec := os.Args, reexecServe
	t.Cleanup(func() { os.Args, reexecServe = originalArgs, originalReexec })
	replaced := make(chan restartInvocation, 1)
	reexecServe = func(_ context.Context, args, _ []string) error {
		replaced <- restartInvocation{args}
		return nil
	}
	args := []string{"msgvault", "--home", home, "--config", configPath, "serve"}
	if overridden {
		args = append(args, "--bind", "127.0.0.1", "--port", strconv.Itoa(overridePort))
	}
	var oldPort int
	// Only the automatic port also covers rejected and changed settings, which
	// need a third start.
	cycles := 2
	if !overridden && !clearPort {
		cycles = 3
	}
	for cycle := range cycles {
		os.Args = args
		root := newRootCommand()
		leaf := markStrictConfig(&cobra.Command{Use: "serve", RunE: runServe})
		addServeConfigFlags(leaf)
		root.AddCommand(leaf)
		root.SetArgs(args[1:])
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		finished := make(chan struct{})
		go func() { defer close(finished); done <- executeAndRestart(ctx, root) }()
		t.Cleanup(func() {
			cancel()
			select {
			case <-finished:
			case <-time.After(serveLifecycleTestTimeout):
				assert.Fail(t, "serve did not stop")
			}
		})
		// waitForDaemonRuntime looks four times a second, and this test starts
		// seven daemons.
		var runtime *DaemonRuntime
		require.Eventually(t, func() bool {
			found, err := findCompatibleDaemonRuntimeContext(ctx, dataDir)
			runtime = found
			return err == nil && found != nil || len(done) > 0
		}, 45*time.Second, 10*time.Millisecond)
		require.NotNil(t, runtime, "serve ended before it was ready")
		address := "http://" + net.JoinHostPort(runtime.Host, strconv.Itoa(runtime.Port))
		if cycle == 0 {
			oldPort = runtime.Port
			if overridden {
				assert.Equal(t, "127.0.0.1", runtime.Host)
				assert.Equal(t, overridePort, runtime.Port)
			}
		} else {
			assert.Equal(t, oldPort, runtime.Port)
			if overridden {
				assert.Equal(t, "127.0.0.1", runtime.Host)
			}
		}
		if cycle == cycles-1 {
			cancel()
			require.NoError(t, <-done)
			continue
		}
		if cycle == 0 && !overridden && !clearPort {
			require.NoError(t, os.Remove(servePortPath(home)))
		}
		if cycle == 0 && clearPort {
			config = strings.Replace(config, configPortLine, "", 1)
			require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
		}
		if cycle == 1 {
			testServeRestartRejectsInvalidConfig(t, configPath, config, address, replaced)
			dataDir = filepath.Join(home, "new-data")
			testutil.WriteSQLiteTestArchive(t, filepath.Join(dataDir, "msgvault.db"))
			config = strings.Replace(config, fmt.Sprintf("data_dir = %q", home), fmt.Sprintf("data_dir = %q", dataDir), 1)
			config = strings.Replace(config, "[analytics]", invalidEnrichment+"\n[analytics]", 1)
			require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, address+"/api/v1/daemon/restart", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer test-restart-api-key")
		response, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, response.StatusCode)
		require.NoError(t, response.Body.Close())
		var next restartInvocation
		select {
		case next = <-replaced:
			assert.Nil(t, findAnyDaemonRuntimeContext(t.Context(), home))
		case <-time.After(serveLifecycleTestTimeout):
			require.FailNow(t, "replacement was not invoked")
		}
		require.NoError(t, <-done)
		cancel()
		args = next.args
	}
}

const invalidEnrichment = `[people.enrichment]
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
max_requests_per_day = 100`

func testServeRestartRejectsInvalidConfig(t *testing.T, configPath, config, address string, replaced <-chan restartInvocation) {
	t.Helper()
	rejected := []struct{ name, old, updated, want string }{
		{"port", "bind_addr = '127.0.0.1'", fmt.Sprintf("bind_addr = '127.0.0.1'\napi_port = %d", freeTCPPort(t)), "server.api_port changed"},
		{"bind", "bind_addr = '127.0.0.1'", "bind_addr = '0.0.0.0'", "server.bind_addr changed"},
		{"server key", "api_key = 'test-restart-api-key'", "api_key_file = 'missing-key'", "server API key"},
		{"log level", "[analytics]", "[log]\nlevel = 'loud'\n[analytics]", "invalid log level"},
		{"sweep", "[people.sweep]\nenabled = false", invalidSweep, "invalid cron expression"},
		{"activity", "[analytics]", "[activity]\nschedule = '0 2 * * ,'\n[analytics]", "invalid cron expression"},
		{"vector", "[vector]\nenabled = false", "[vector]\nenabled = true\n[vector.embeddings]\nendpoint = 'http://localhost:11434/v1/embeddings'\nmodel = 'test-model'\ndimension = 768", "without vector support"},
		{"default CardDAV", "[analytics]", "[carddav]\nenabled = true\nschedule = '0 2 * * ,'\n[analytics]", "invalid cron expression"},
		{"named CardDAV", "[analytics]", "[carddav_connections.work]\nenabled = true\nschedule = '0 2 * * ,'\n[analytics]", "invalid cron expression"},
	}
	for _, change := range rejected {
		name := change.name
		if name == "vector" && pgvector.Available() {
			continue
		}
		updated := strings.Replace(config, change.old, change.updated, 1)
		if name == "vector" {
			updated = strings.Replace(updated, "[server]", "database_url = 'postgres://user:pass@localhost/example'\n[server]", 1)
		}
		require.NoError(t, os.WriteFile(configPath, []byte(updated), 0o600))
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, address+"/api/v1/daemon/restart", nil)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer test-restart-api-key")
		response, reqErr := http.DefaultClient.Do(req)
		require.NoError(t, reqErr)
		body, readErr := io.ReadAll(response.Body)
		require.NoError(t, readErr)
		require.NoError(t, response.Body.Close())
		assert.Equal(t, http.StatusBadRequest, response.StatusCode, name)
		assert.Contains(t, string(body), change.want, name)
		assert.Empty(t, replaced, name)
		healthReq, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, address+"/health", nil)
		require.NoError(t, reqErr)
		health, reqErr := http.DefaultClient.Do(healthReq)
		require.NoError(t, reqErr, name)
		assert.Equal(t, http.StatusOK, health.StatusCode, name)
		require.NoError(t, health.Body.Close())
	}
}
