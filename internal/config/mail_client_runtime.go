package config

import "log/slog"

// ReloadMailClients applies only the client fields saved by mail sign-in.
// Other settings retain the daemon's startup values until their own activation.
func (c *Config) ReloadMailClients() *Config {
	if c == nil {
		return nil
	}
	snapshot, err := ReadConfigFile(c.ConfigFilePath())
	if err != nil {
		slog.Warn("failed to reload mail clients", "error", err)
		return c
	}
	if !snapshot.Exists {
		return c
	}
	loaded, err := c.ReloadConfigFile(snapshot)
	if err != nil {
		slog.Warn("failed to reload mail clients", "error", err)
		return c
	}
	current := *c
	current.OAuth.ClientSecrets, current.OAuth.ClientSecretsCommand, current.Microsoft.ClientID = loaded.OAuth.ClientSecrets, loaded.OAuth.ClientSecretsCommand, loaded.Microsoft.ClientID
	return &current
}
