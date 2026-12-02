package cmd

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRestartArgumentsPreserveFlags(t *testing.T) {
	t.Setenv(daemonStartupCacheBuildEnv, string(startupCacheBuildIntentFull))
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
	assert.Equal(t, args, os.Args)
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
