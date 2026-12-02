package config

// ReloadMailClients applies only the client fields saved by mail sign-in.
// Other settings retain the daemon's startup values until their own activation.
func (c *Config) ReloadMailClients() *Config {
	if c == nil {
		return nil
	}
	snapshot, err := ReadConfigFile(c.ConfigFilePath())
	if err != nil {
		return c
	}
	if !snapshot.Exists {
		return c
	}
	loaded, err := c.ReloadConfigFile(snapshot)
	if err != nil {
		return c
	}
	current := *c
	current.OAuth.ClientSecrets = loaded.OAuth.ClientSecrets
	current.OAuth.ClientSecretsCommand = loaded.OAuth.ClientSecretsCommand
	current.Microsoft.ClientID = loaded.Microsoft.ClientID
	return &current
}
