package cmd

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		invocationFromCommand(command).restart.Store(true)
		cancel()
		return nil
	}}
	root.SetArgs([]string{})
	require.NoError(t, executeAndRestart(ctx, root))
	assert.Equal(t, args, got)
	assert.False(t, containsEnvKey(gotEnv, daemonStartupCacheBuildEnv))
}

func containsEnvKey(env []string, key string) bool {
	for _, entry := range env {
		if strings.HasPrefix(entry, key+"=") {
			return true
		}
	}
	return false
}
