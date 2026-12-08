package config

// GitHubConfig controls polling of threads touched by the authenticated account.
type GitHubConfig struct {
	Enabled  bool   `toml:"enabled"`
	Schedule string `toml:"schedule"`
}
