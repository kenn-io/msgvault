package config

// ReloadMailClients applies only the client fields saved by mail sign-in.
// Other settings retain the daemon's startup values until their own activation.
func (c *Config) ReloadMailClients() (*Config, error) {
	if c == nil {
		return nil, nil
	}
	snapshot, err := ReadConfigFile(c.ConfigFilePath())
	if err != nil {
		return nil, err
	}
	if !snapshot.Exists {
		return c, nil
	}
	loaded, err := c.ReloadConfigFile(snapshot)
	if err != nil {
		return nil, err
	}
	current := *c
	current.OAuth.ClientSecrets = loaded.OAuth.ClientSecrets
	current.OAuth.ClientSecretsCommand = loaded.OAuth.ClientSecretsCommand
	current.Microsoft.ClientID = loaded.Microsoft.ClientID
	return &current, nil
}
