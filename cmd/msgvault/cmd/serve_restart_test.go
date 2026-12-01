package cmd

import (
	"context"
	"fmt"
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

func TestRestartPort(t *testing.T) {
	port := freeTCPPort(t)
	t.Setenv(restartPortEnv, strconv.Itoa(port))
	listener, err := listenServeAPI(t.Context(), "127.0.0.1", restartPort(0))
	require.NoError(t, err)
	defer listener.Close()
	bound, err := listenerPort(listener)
	require.NoError(t, err)
	assert.Equal(t, port, bound)
	assert.Empty(t, os.Getenv(restartPortEnv))
	t.Setenv(restartPortEnv, strconv.Itoa(port))
	assert.Equal(t, 54321, restartPort(54321))
	assert.Empty(t, os.Getenv(restartPortEnv))
}

func TestServeRestartValidatesAndReexecutes(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(home, "custom.toml")
	content := fmt.Sprintf("[data]\ndata_dir = %q\n[server]\nbind_addr = '127.0.0.1'\napi_key = 'test-restart-api-key'\n[analytics]\nengine = 'sql'\n[vector]\nenabled = false\n[people.sweep]\nenabled = false\n", home)
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))
	root := newRootCommand()
	leaf := markStrictConfig(&cobra.Command{Use: "serve", RunE: runServe})
	addServeConfigFlags(leaf)
	root.AddCommand(leaf)
	root.SetArgs([]string{"--home", home, "--config", configPath, "serve", "--port", "0"})
	type replacement struct {
		executable string
		args, env  []string
	}
	replaced := make(chan replacement, 1)
	original := reexecServe
	reexecServe = func(_ context.Context, exe string, args, env []string) error {
		replaced <- replacement{exe, args, env}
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
	address := fmt.Sprintf("http://%s:%d", runtime.Host, runtime.Port)
	request := func() int {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, address+"/api/v1/daemon/restart", nil)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer test-restart-api-key")
		response, reqErr := http.DefaultClient.Do(req)
		require.NoError(t, reqErr)
		defer response.Body.Close()
		return response.StatusCode
	}
	for _, invalid := range []string{"[server\n", content + "\n[log]\nlevel = 'invalid'\n"} {
		require.NoError(t, os.WriteFile(configPath, []byte(invalid), 0o600))
		assert.Equal(t, http.StatusBadRequest, request())
		health, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, address+"/health", nil)
		require.NoError(t, reqErr)
		response, reqErr := http.DefaultClient.Do(health)
		require.NoError(t, reqErr)
		assert.Equal(t, http.StatusOK, response.StatusCode)
		require.NoError(t, response.Body.Close())
	}
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))
	require.Equal(t, http.StatusAccepted, request())
	select {
	case got := <-replaced:
		executable, exeErr := os.Executable()
		require.NoError(t, exeErr)
		assert.Equal(t, executable, got.executable)
		assert.Equal(t, os.Args, got.args)
		assert.Contains(t, got.env, restartPortEnv+"="+strconv.Itoa(runtime.Port))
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
