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
)

func TestRestartArgumentsPreserveFlags(t *testing.T) {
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
		{"fixed", []string{"msgvault", "--home", "/example", "serve", "--port", "4321"}, 0, []string{"msgvault", "--home", "/example", "serve", "--port", "4321"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Args = append([]string(nil), tc.args...)
			var got []string
			reexecServe = func(_ context.Context, args, _ []string) error { got = args; return nil }
			root := &cobra.Command{Use: "probe", RunE: func(command *cobra.Command, _ []string) error {
				invocationFromCommand(command).restart.Store(&restartRequest{port: tc.port})
				return nil
			}}
			root.SetArgs([]string{})
			require.NoError(t, executeAndRestart(t.Context(), root))
			assert.Equal(t, tc.want, got)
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

func TestServeRestartValidatesAndReexecutes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fixed bool
	}{{"automatic port", false}, {"same fixed port", true}} {
		t.Run(tc.name, func(t *testing.T) { testServeRestartValidatesAndReexecutes(t, tc.fixed) })
	}
}

func testServeRestartValidatesAndReexecutes(t *testing.T, fixed bool) {
	t.Helper()
	home := t.TempDir()
	configPath := filepath.Join(home, "custom.toml")
	content := fmt.Sprintf("[data]\ndata_dir = %q\n[server]\nbind_addr = '127.0.0.1'\napi_key = 'test-restart-api-key'\n[analytics]\nengine = 'sql'\n[vector]\nenabled = false\n[people.sweep]\nenabled = false\n", home)
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))
	root := newRootCommand()
	leaf := markStrictConfig(&cobra.Command{Use: "serve", RunE: runServe})
	addServeConfigFlags(leaf)
	root.AddCommand(leaf)
	root.SetArgs([]string{"--home", home, "--config", configPath, "serve"})
	type replacement struct {
		args, env []string
	}
	replaced := make(chan replacement, 1)
	original := reexecServe
	reexecServe = func(_ context.Context, args, env []string) error {
		replaced <- replacement{args, env}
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
	var responseBody string
	request := func() int {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, address+"/api/v1/daemon/restart", nil)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer test-restart-api-key")
		response, reqErr := http.DefaultClient.Do(req)
		require.NoError(t, reqErr)
		defer response.Body.Close()
		body, readErr := io.ReadAll(response.Body)
		require.NoError(t, readErr)
		responseBody = string(body)
		return response.StatusCode
	}
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer busy.Close()
	busyPort, err := listenerPort(busy)
	require.NoError(t, err)
	for _, changed := range []struct{ content, setting string }{
		{strings.Replace(content, "bind_addr = '127.0.0.1'", "bind_addr = '127.0.0.2'", 1), "server.bind_addr"},
		{strings.Replace(content, "bind_addr = '127.0.0.1'", fmt.Sprintf("bind_addr = '127.0.0.1'\napi_port = %d", busyPort), 1), "server.api_port"},
		{strings.Replace(content, "bind_addr = '127.0.0.1'", fmt.Sprintf("bind_addr = '127.0.0.1'\napi_port = %d", freeTCPPort(t)), 1), "server.api_port"},
	} {
		require.NoError(t, os.WriteFile(configPath, []byte(changed.content), 0o600))
		assert.Equal(t, http.StatusBadRequest, request())
		assert.Contains(t, responseBody, changed.setting)
		assert.Contains(t, responseBody, "still running")
		assert.Empty(t, replaced)
		health, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, address+"/health", nil)
		require.NoError(t, reqErr)
		response, reqErr := http.DefaultClient.Do(health)
		require.NoError(t, reqErr)
		assert.Equal(t, http.StatusOK, response.StatusCode)
		require.NoError(t, response.Body.Close())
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
	if fixed {
		content = strings.Replace(content, "bind_addr = '127.0.0.1'", fmt.Sprintf("bind_addr = '127.0.0.1'\napi_port = %d", runtime.Port), 1)
	}
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))
	require.Equal(t, http.StatusAccepted, request())
	select {
	case got := <-replaced:
		want := append([]string(nil), os.Args...)
		if !fixed {
			want = append(want, "--port", strconv.Itoa(runtime.Port))
		}
		assert.Equal(t, want, got.args)
		assert.Equal(t, os.Environ(), got.env)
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
