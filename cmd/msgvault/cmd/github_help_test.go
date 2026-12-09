package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestGitHubSourceHelpGoldens(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
	ensureHelpLayout(rootCmd)
	for _, path := range [][]string{
		{"source"}, {"source", "github"}, {"source", "github", "sync"},
	} {
		t.Run(strings.Join(path, " "), func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			var output bytes.Buffer
			rootCmd.SetOut(&output)
			rootCmd.SetErr(&output)
			rootCmd.SetArgs(append(append([]string{}, path...), "--help"))
			require.NoError(executeRootContext(t.Context(), rootCmd))
			file := filepath.Join("testdata/help", strings.Join(path, "-")+".golden")
			if *updateGolden {
				require.NoError(os.WriteFile(file, output.Bytes(), 0o644))
			}
			want, err := os.ReadFile(file)
			require.NoError(err)
			assert.Equal(strings.ReplaceAll(string(want), "\r\n", "\n"), strings.ReplaceAll(output.String(), "\r\n", "\n"))
			assert.Contains(output.String(), "msgvault source")
		})
	}
}

func TestGitHubSyncSummaryShowsFailuresAndSkips(t *testing.T) {
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	t.Setenv("MSGVAULT_GITHUB_TOKEN", "")
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cfg.Analytics.AutoBuildCache = false
	cmd := newSyncGitHubCmd()
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	require.Error(t, cmd.Execute())
	assert.Contains(t, output.String(), "Failed: 0")
	assert.Contains(t, output.String(), "Skipped: 0")
}
