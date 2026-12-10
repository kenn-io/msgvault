package config

// MCPEventsConfig controls opt-in native MCP Events webhook subscriptions.
type MCPEventsConfig struct {
	Enabled bool `toml:"enabled"`
}
