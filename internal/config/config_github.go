package config

import (
	"cmp"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/envutil"
	"go.kenn.io/msgvault/internal/providercredentials"
)

// DefaultGitHubTokenEnv is read when neither token_env nor token_file is set.
const DefaultGitHubTokenEnv = "MSGVAULT_GITHUB_TOKEN" // #nosec G101 -- environment variable name, not a credential value

// GitHubConfig controls polling of threads touched by the authenticated account.
type GitHubConfig struct {
	Enabled  bool   `toml:"enabled"`
	Schedule string `toml:"schedule"`
	// TokenEnv names the daemon environment variable holding the token.
	TokenEnv string `toml:"token_env"`
	// TokenFile is an owner-only file holding the token; a relative path
	// resolves against the config file's directory.
	TokenFile string `toml:"token_file"`
}

func (g GitHubConfig) validate() error {
	if g.TokenEnv != "" && g.TokenFile != "" {
		return errors.New("github: set token_env or token_file, not both")
	}
	if g.TokenEnv != "" && !envutil.ValidName(g.TokenEnv) {
		return errors.New("github.token_env must name an environment variable")
	}
	return nil
}

// GitHubToken reads the token from token_file, token_env, or MSGVAULT_GITHUB_TOKEN
// in the environment of the process running the sync.
func (c *Config) GitHubToken() (string, error) {
	token, err := providercredentials.ResolveSecret("", c.credentialPath(c.GitHub.TokenFile), cmp.Or(c.GitHub.TokenEnv, DefaultGitHubTokenEnv))
	if err != nil {
		return "", fmt.Errorf("GitHub token: %w", err)
	}
	return token, nil
}
