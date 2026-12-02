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

func TestRestartArgumentsPreserveFlags(t *testing.T) {
	t.Setenv(daemonStartupCacheBuildEnv, string(startupCacheBuildIntentFull))
	originalArgs := os.Args
	originalReexec := reexecServe
	t.Cleanup(func() { os.Args = originalArgs; reexecServe = originalReexec })
	for _, tc := range []struct {
		name string
		args []string
		port int
		want []string
	}{
		{"explicit zero", []string{"msgvault", "--home", "/example", "serve", "--port", "0"}, 4321, []string{"msgvault", "--home", "/example", "serve", "--port", "0", "--port", "4321"}},
		{"config zero", []string{"msgvault", "--home", "/example", "serve"}, 4321, []string{"msgvault", "--home", "/example", "serve", "--port", "4321"}},
		{"fixed", []string{"msgvault", "--home", "/example", "serve", "--port", "4321"}, 4321, []string{"msgvault", "--home", "/example", "serve", "--port", "4321", "--port", "4321"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Args = append([]string(nil), tc.args...)
			var got, gotEnv []string
			reexecServe = func(_ context.Context, args, env []string) error { got, gotEnv = args, env; return nil }
			root := &cobra.Command{Use: "probe", RunE: func(command *cobra.Command, _ []string) error {
				invocationFromCommand(command).restart.Store(&restartError{port: tc.port})
				return nil
			}}
			root.SetArgs([]string{})
			require.NoError(t, executeAndRestart(t.Context(), root))
			assert.Equal(t, tc.want, got)
			assert.False(t, containsEnvKey(gotEnv, daemonStartupCacheBuildEnv))
			assert.Equal(t, tc.args, os.Args)
			serve := &cobra.Command{Use: "serve"}
			addServeConfigFlags(serve)
			require.NoError(t, serve.ParseFlags(got[4:]))
			port, err := serve.Flags().GetInt("port")
			require.NoError(t, err)
			assert.Equal(t, 4321, port)
		})
	}
}

func TestRestartAfterContextCancellation(t *testing.T) {
	originalReexec := reexecServe
	t.Cleanup(func() { reexecServe = originalReexec })
	reexecServe = func(ctx context.Context, _, _ []string) error { return ctx.Err() }
	ctx, cancel := context.WithCancel(t.Context())
	root := &cobra.Command{Use: "probe", RunE: func(command *cobra.Command, _ []string) error {
		invocationFromCommand(command).restart.Store(&restartError{})
		cancel()
		return nil
	}}
	root.SetArgs([]string{})
	require.NoError(t, executeAndRestart(ctx, root))
}

func containsEnvKey(env []string, key string) bool {
	for _, entry := range env {
		if strings.HasPrefix(entry, key+"=") {
			return true
		}
	}
	return false
}

func TestServeRestartValidatesAndReexecutes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fixed bool
	}{{"automatic port", false}, {"same fixed port", true}} {
		t.Run(tc.name, func(t *testing.T) { testServeRestartValidatesAndReexecutes(t, tc.fixed, "", false) })
	}
	t.Run("command line overrides", func(t *testing.T) { testServeRestartValidatesAndReexecutes(t, false, "", true) })
}

func TestServeRestartRejectsSavedConfig(t *testing.T) {
	for _, name := range []string{"backend", "activity schedule", "missing key", "log level", "bind address", "port"} {
		t.Run(name, func(t *testing.T) { testServeRestartValidatesAndReexecutes(t, false, name, false) })
	}
}

func testServeRestartValidatesAndReexecutes(t *testing.T, fixed bool, invalid string, overrides bool) {
	t.Helper()
	home := t.TempDir()
	configPath := filepath.Join(home, "custom.toml")
	content := fmt.Sprintf("[data]\ndata_dir = %q\n[server]\nbind_addr = '127.0.0.1'\napi_key = 'test-restart-api-key'\n[analytics]\nengine = 'sql'\n[vector]\nenabled = false\n[people.sweep]\nenabled = false\n", home)
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))
	root := newRootCommand()
	leaf := markStrictConfig(&cobra.Command{Use: "serve", RunE: runServe})
	addServeConfigFlags(leaf)
	root.AddCommand(leaf)
	args := []string{"--home", home, "--config", configPath, "serve"}
	if overrides {
		args = append(args, "--bind", "127.0.0.1", "--port", "0")
	}
	root.SetArgs(args)
	replaced := make(chan []string, 1)
	original := reexecServe
	reexecServe = func(_ context.Context, _ []string, env []string) error {
		replaced <- env
		return nil
	}
	t.Cleanup(func() { reexecServe = original })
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
	var responseBody string
	request := func() int {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, address+"/api/v1/daemon/restart", nil)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer test-restart-api-key")
		response, reqErr := http.DefaultClient.Do(req)
		require.NoError(t, reqErr)
		body, readErr := io.ReadAll(response.Body)
		require.NoError(t, response.Body.Close())
		require.NoError(t, readErr)
		responseBody = string(body)
		return response.StatusCode
	}
	if invalid != "" {
		var changed, message string
		switch invalid {
		case "missing key":
			changed = strings.Replace(content, "api_key = 'test-restart-api-key'", "api_key_file = 'missing-key'", 1)
			message = "server API key"
		case "log level":
			changed = content + "\n[log]\nlevel = 'invalid'\n"
			message = "invalid"
		case "bind address":
			changed = strings.Replace(content, "bind_addr = '127.0.0.1'", "bind_addr = '127.0.0.2'", 1)
			message = "server.bind_addr"
		case "port":
			port := runtime.Port + 1
			if port > 65535 {
				port = runtime.Port - 1
			}
			changed = strings.Replace(content, "bind_addr = '127.0.0.1'", fmt.Sprintf("bind_addr = '127.0.0.1'\napi_port = %d", port), 1)
			message = "server.api_port"
		case "activity schedule":
			changed = content + "\n[activity]\nschedule = '0 2 * * ,'\n"
			message = "cron"
		case "backend":
			if pgvector.Available() {
				t.Skip("PostgreSQL vector support is available")
			}
			changed = strings.Replace(content, "[server]", "database_url = 'postgres://user:pass@localhost/example'\n[server]", 1)
			changed = strings.Replace(changed, "[vector]\nenabled = false", "[vector]\nenabled = true\n[vector.embeddings]\nendpoint = 'http://localhost:11434/v1/embeddings'\nmodel = 'test-model'\ndimension = 768", 1)
			message = "without vector support"
		}
		require.NoError(t, os.WriteFile(configPath, []byte(changed), 0o600))
		require.Equal(t, http.StatusBadRequest, request(), responseBody)
		assert.Contains(t, responseBody, message)
		assert.Empty(t, replaced)
	}
	if fixed {
		content = strings.Replace(content, "bind_addr = '127.0.0.1'", fmt.Sprintf("bind_addr = '127.0.0.1'\napi_port = %d", runtime.Port), 1)
		content += "\n[activity]\nschedule = ''\n"
	}
	if overrides {
		content = strings.Replace(content, "bind_addr = '127.0.0.1'", "bind_addr = '127.0.0.2'\napi_port = 12345", 1)
	}
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))
	require.Equal(t, http.StatusAccepted, request())
	select {
	case got := <-replaced:
		assert.Equal(t, os.Environ(), got)
		assert.Nil(t, findAnyDaemonRuntimeContext(t.Context(), home))
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow(t, "replacement was not invoked")
	}
	select {
	case err = <-done:
		require.NoError(t, err)
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow(t, "restart did not finish")
	}
}
