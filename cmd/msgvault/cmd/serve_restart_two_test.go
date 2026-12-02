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

func TestServeRestartUsesSavedPortOnSecondRestart(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(home, "config.toml")
	config := fmt.Sprintf("[data]\ndata_dir = %q\n[server]\nbind_addr = '127.0.0.1'\napi_key = 'test-restart-api-key'\n[analytics]\nengine = 'sql'\n[vector]\nenabled = false\n[people.sweep]\nenabled = false\n", home)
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
	var oldPort, savedPort int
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
		if cycle == 0 {
			oldPort = runtime.Port
			if !pgvector.Available() {
				invalid := strings.Replace(config, "[server]", "database_url = 'postgres://user:pass@localhost/example'\n[server]", 1)
				invalid = strings.Replace(invalid, "[vector]\nenabled = false", "[vector]\nenabled = true\n[vector.embeddings]\nendpoint = 'http://localhost:11434/v1/embeddings'\nmodel = 'test-model'\ndimension = 768", 1)
				require.NoError(t, os.WriteFile(configPath, []byte(invalid), 0o600))
				address := "http://" + net.JoinHostPort(runtime.Host, strconv.Itoa(runtime.Port))
				req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, address+"/api/v1/daemon/restart", nil)
				require.NoError(t, reqErr)
				req.Header.Set("Authorization", "Bearer test-restart-api-key")
				response, reqErr := http.DefaultClient.Do(req)
				require.NoError(t, reqErr)
				assert.Equal(t, http.StatusBadRequest, response.StatusCode)
				body, readErr := io.ReadAll(response.Body)
				require.NoError(t, readErr)
				require.NoError(t, response.Body.Close())
				assert.Contains(t, string(body), "without vector support")
				assert.Empty(t, replaced)
				require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
			}
		}
		if cycle == 1 {
			assert.Equal(t, oldPort, runtime.Port)
			savedPort = freeTCPPort(t)
			updated := strings.Replace(config, "bind_addr = '127.0.0.1'", fmt.Sprintf("bind_addr = '127.0.0.1'\napi_port = %d", savedPort), 1)
			require.NoError(t, os.WriteFile(configPath, []byte(updated), 0o600))
		}
		if cycle == 2 {
			assert.Equal(t, savedPort, runtime.Port)
			cancel()
			require.NoError(t, <-done)
			continue
		}
		address := "http://" + net.JoinHostPort(runtime.Host, strconv.Itoa(runtime.Port))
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
		for _, entry := range next.env {
			key, value, ok := strings.Cut(entry, "=")
			if ok && key == "MSGVAULT_RESTART_PORT" {
				t.Setenv(key, value)
			}
		}
	}
}
