package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/fileutil"
)

func TestGitHubToken(t *testing.T) {
	t.Run("default environment", func(t *testing.T) {
		t.Setenv(DefaultGitHubTokenEnv, " from-default \n")
		token, err := loadConfigText(t, "[github]\nenabled = true\n").GitHubToken()
		require.NoError(t, err)
		assert.Equal(t, "from-default", token)
	})
	t.Run("named environment", func(t *testing.T) {
		t.Setenv(DefaultGitHubTokenEnv, "ignored")
		t.Setenv("EXAMPLE_GITHUB_TOKEN", "from-named")
		token, err := loadConfigText(t, "[github]\ntoken_env = \"EXAMPLE_GITHUB_TOKEN\"\n").GitHubToken()
		require.NoError(t, err)
		assert.Equal(t, "from-named", token)
	})
	t.Run("file relative to config", func(t *testing.T) {
		t.Setenv(DefaultGitHubTokenEnv, "ignored")
		dir := t.TempDir()
		require.NoError(t, fileutil.SecureWriteFile(filepath.Join(dir, "github-token"), []byte("from-file\n"), 0o600))
		path := filepath.Join(dir, "config.toml")
		require.NoError(t, os.WriteFile(path, []byte("[github]\ntoken_file = \"github-token\"\n"), 0o600))
		cfg, err := Load(path, "")
		require.NoError(t, err)
		token, err := cfg.GitHubToken()
		require.NoError(t, err)
		assert.Equal(t, "from-file", token)
	})
	t.Run("missing", func(t *testing.T) {
		t.Setenv(DefaultGitHubTokenEnv, "")
		_, err := loadConfigText(t, "").GitHubToken()
		require.ErrorContains(t, err, DefaultGitHubTokenEnv)
	})
	t.Run("invalid", func(t *testing.T) {
		require.ErrorContains(t, loadConfigTextError(t, "[github]\ntoken_env = \"X\"\ntoken_file = \"token\"\n"), "not both")
		require.ErrorContains(t, loadConfigTextError(t, "[github]\ntoken_env = \"not a name\"\n"), "github.token_env")
	})
}
