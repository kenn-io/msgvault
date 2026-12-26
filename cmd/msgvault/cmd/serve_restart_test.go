package cmd

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonanalytics"
)

func TestRestartArgumentsPreserveFlags(t *testing.T) {
	t.Setenv(daemonStartupCacheBuildEnv, string(daemonanalytics.IntentFull))
	originalArgs, originalReexec := os.Args, reexecServe
	t.Cleanup(func() { os.Args, reexecServe = originalArgs, originalReexec })
	args := []string{"msgvault", "--home", "/example", "serve", "--port", "0"}
	os.Args = args
	ctx, cancel := context.WithCancel(t.Context())
	var got, gotEnv []string
	reexecServe = func(ctx context.Context, args, env []string) error { got, gotEnv = args, env; return ctx.Err() }
	root := &cobra.Command{Use: "probe", RunE: func(command *cobra.Command, _ []string) error {
		invocationFromCommand(command).restart.Store(&restartError{port: 4321})
		cancel()
		return nil
	}}
	root.SetArgs([]string{})
	require.NoError(t, executeAndRestart(ctx, root))
	assert.Equal(t, args, got)
	assert.Contains(t, gotEnv, restartPortEnv+"=4321")
	assert.False(t, containsEnvKey(gotEnv, daemonStartupCacheBuildEnv))
}

func TestRestartPortIsOneShot(t *testing.T) {
	t.Setenv(restartPortEnv, "4321")
	port, err := restartListenPort(0)
	require.NoError(t, err)
	assert.Equal(t, 4321, port)
	assert.Empty(t, os.Getenv(restartPortEnv))
	t.Setenv(restartPortEnv, "4321")
	port, err = restartListenPort(5678)
	require.NoError(t, err)
	assert.Equal(t, 5678, port)
	assert.Empty(t, os.Getenv(restartPortEnv))
}

func containsEnvKey(env []string, key string) bool {
	for _, entry := range env {
		if strings.HasPrefix(entry, key+"=") {
			return true
		}
	}
	return false
}

func TestRestartServeConfigAppliesSavedListener(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		bind string
		port int
	}{
		{"ipv4_non_default", "127.0.0.2", 4321},
		{"ipv6_loopback", "::1", 4322},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			configPath := filepath.Join(home, "config.toml")
			cfgText := fmt.Sprintf("[data]\ndata_dir = %q\n[server]\nbind_addr = '127.0.0.1'\napi_port = 8181\n", home)
			require.NoError(t, os.WriteFile(configPath, []byte(cfgText), 0o600))
			initial, err := config.LoadWithOverrides(configPath, home, config.RuntimeOverrides{})
			require.NoError(t, err)
			saved := net.JoinHostPort(tc.bind, strconv.Itoa(tc.port))
			require.NoError(t, os.WriteFile(restartPortPath(home), []byte(saved), 0o600))

			cmd := &cobra.Command{Use: "serve"}
			state := &invocation{
				cfg: initial,
				options: invocationOptions{
					cfgFile: configPath,
					homeDir: home,
				},
			}
			gotCfg, gotOverrides, err := restartServeConfig(cmd, state)
			require.NoError(t, err)
			assert.Equal(t, tc.bind, gotCfg.Server.BindAddr)
			assert.Equal(t, tc.port, gotCfg.Server.APIPort)
			assert.Same(t, gotCfg, state.cfg)
			require.NotNil(t, gotOverrides.BindAddr)
			require.NotNil(t, gotOverrides.APIPort)
			assert.Equal(t, tc.bind, *gotOverrides.BindAddr)
			assert.Equal(t, tc.port, *gotOverrides.APIPort)
		})
	}
}
