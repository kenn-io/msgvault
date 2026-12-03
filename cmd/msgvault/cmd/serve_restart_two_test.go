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

func TestServeRestartKeepsAutomaticPort(t *testing.T) {
	testServeRestartKeepsListener(t, false)
}

func TestServeRestartKeepsOverriddenListener(t *testing.T) {
	testServeRestartKeepsListener(t, true)
}

func testServeRestartKeepsListener(t *testing.T, overridden bool) {
	home := t.TempDir()
	configPath := filepath.Join(home, "config.toml")
	config := fmt.Sprintf("[data]\ndata_dir = %q\n[server]\nbind_addr = '127.0.0.1'\napi_key = 'test-restart-api-key'\n[analytics]\nengine = 'sql'\n[vector]\nenabled = false\n[people.sweep]\nenabled = false\n", home)
	if overridden {
		config = strings.Replace(config, "[analytics]", fmt.Sprintf("api_port = %d\n[analytics]", freeTCPPort(t)), 1)
	}
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
	originalArgs, originalReexec := os.Args, reexecServe
	t.Cleanup(func() { os.Args, reexecServe = originalArgs, originalReexec })
	type invocation struct{ args, env []string }
	replaced := make(chan invocation, 1)
	reexecServe = func(_ context.Context, args, env []string) error {
		replaced <- invocation{args, env}
		return nil
	}
	args := []string{"msgvault", "--home", home, "--config", configPath, "serve"}
	if overridden {
		args = append(args, "--bind", "127.0.0.2", "--port", strconv.Itoa(freeTCPPort(t)))
	}
	var oldPort int
	for cycle := range 3 {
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
		runtime, ready, err := waitForDaemonRuntime(ctx, home, 45*time.Second, daemonRuntimeReady, done)
		require.NoError(t, err)
		require.True(t, ready)
		address := "http://" + net.JoinHostPort(runtime.Host, strconv.Itoa(runtime.Port))
		if cycle == 0 {
			oldPort = runtime.Port
			if overridden {
				assert.Equal(t, "127.0.0.2", runtime.Host)
			}
		} else {
			assert.Equal(t, oldPort, runtime.Port)
			if overridden {
				assert.Equal(t, "127.0.0.2", runtime.Host)
			}
		}
		if cycle == 2 {
			cancel()
			require.NoError(t, <-done)
			continue
		}
		if cycle == 1 && !overridden {
			for _, change := range []struct{ text, setting string }{
				{"bind_addr = '127.0.0.2'", "server.bind_addr"},
				{fmt.Sprintf("bind_addr = '127.0.0.1'\napi_port = %d", freeTCPPort(t)), "server.api_port"},
			} {
				require.NoError(t, os.WriteFile(configPath, []byte(strings.Replace(config, "bind_addr = '127.0.0.1'", change.text, 1)), 0o600))
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, address+"/api/v1/daemon/restart", nil)
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer test-restart-api-key")
				response, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				body, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				assert.Equal(t, http.StatusBadRequest, response.StatusCode)
				assert.Contains(t, string(body), change.setting)
			}
			require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, address+"/api/v1/daemon/restart", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer test-restart-api-key")
		response, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, response.StatusCode)
		require.NoError(t, response.Body.Close())
		var next invocation
		select {
		case next = <-replaced:
			assert.Nil(t, findAnyDaemonRuntimeContext(t.Context(), home))
		case <-time.After(serveLifecycleTestTimeout):
			require.FailNow(t, "replacement was not invoked")
		}
		require.NoError(t, <-done)
		cancel()
		args = next.args
		if overridden && cycle == 0 {
			args = []string{"msgvault", "--home", home, "--config", configPath, "serve"}
		}
		for _, entry := range next.env {
			key, value, ok := strings.Cut(entry, "=")
			if ok && key == "MSGVAULT_RESTART_PORT" {
				if cycle == 0 {
					// A concurrent CLI start wins without the replacement's environment.
					t.Setenv(key, "")
				} else {
					t.Setenv(key, value)
				}
			}
		}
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

func TestServeRestartRejectsInvalidConfig(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(home, "config.toml")
	config := fmt.Sprintf("[data]\ndata_dir = %q\n[server]\nbind_addr = '127.0.0.1'\napi_key = 'test-restart-api-key'\n[analytics]\nengine = 'sql'\n[vector]\nenabled = false\n[people.sweep]\nenabled = false\n", home)
	require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
	originalArgs, originalReexec := os.Args, reexecServe
	t.Cleanup(func() { os.Args, reexecServe = originalArgs, originalReexec })
	replaced := make(chan struct{}, 1)
	reexecServe = func(context.Context, []string, []string) error { replaced <- struct{}{}; return nil }
	os.Args = []string{"msgvault", "--home", home, "--config", configPath, "serve"}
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
	address := "http://" + net.JoinHostPort(runtime.Host, strconv.Itoa(runtime.Port))
	rejected := []struct{ name, old, updated, want, key string }{
		{"port", "bind_addr = '127.0.0.1'", fmt.Sprintf("bind_addr = '127.0.0.1'\napi_port = %d", freeTCPPort(t)), "server.api_port changed", ""},
		{"bind", "bind_addr = '127.0.0.1'", "bind_addr = '0.0.0.0'", "server.bind_addr changed", ""},
		{"server key", "api_key = 'test-restart-api-key'", "api_key_file = 'missing-key'", "server API key", ""},
		{"log level", "[analytics]", "[log]\nlevel = 'loud'\n[analytics]", "invalid log level", ""},
		{"sweep", "[people.sweep]\nenabled = false", invalidSweep, "invalid cron expression", ""},
		{"activity", "[analytics]", "[activity]\nschedule = '0 2 * * ,'\n[analytics]", "invalid cron expression", ""},
		{"enrichment schedule", "[analytics]", strings.Replace(invalidEnrichment, "enabled = true", "enabled = true\nschedule = '0 2 * * ,'", 1) + "\n[analytics]", "invalid cron expression", "01234567890123456789012345678901"},
		{"vector", "[vector]\nenabled = false", "[vector]\nenabled = true\n[vector.embeddings]\nendpoint = 'http://localhost:11434/v1/embeddings'\nmodel = 'test-model'\ndimension = 768", "without vector support", ""},
		{"default CardDAV", "[analytics]", "[carddav]\nenabled = true\nschedule = '0 2 * * ,'\n[analytics]", "invalid cron expression", ""},
		{"named CardDAV", "[analytics]", "[carddav_connections.work]\nenabled = true\nschedule = '0 2 * * ,'\n[analytics]", "invalid cron expression", ""},
		{"missing suppression key", "[analytics]", invalidEnrichment + "\n[analytics]", "is not set", ""},
		{"short suppression key", "[analytics]", invalidEnrichment + "\n[analytics]", "at least 32 bytes", "short"},
		{"unknown enrichment target", "[analytics]", invalidEnrichment + "\n[analytics]", "not present in catalog", "01234567890123456789012345678901"},
	}
	for _, change := range rejected {
		name := change.name
		if name == "vector" && pgvector.Available() {
			continue
		}
		t.Setenv("TEST_RESTART_SUPPRESSION_KEY", change.key)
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
