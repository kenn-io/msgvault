package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadBeeperConfig(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	tmpDir := t.TempDir()
	t.Setenv("MSGVAULT_HOME", tmpDir)

	configContent := `
[beeper]
url = "http://localhost:9999"
enabled = true
schedule = "*/30 * * * *"
accounts = ["signal", "telegram"]
exclude_accounts = ["whatsapp"]
rate_limit_qps = 10
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0644))

	cfg, err := Load(configPath, "")
	require.NoError(err)

	assert.Equal("http://localhost:9999", cfg.Beeper.URL)
	assert.Equal("http://localhost:9999", cfg.Beeper.URL)
	assert.True(cfg.Beeper.Enabled)
	assert.Equal("*/30 * * * *", cfg.Beeper.Schedule)
	assert.Equal([]string{"signal", "telegram"}, cfg.Beeper.Accounts)
	assert.Equal([]string{"whatsapp"}, cfg.Beeper.ExcludeAccounts)
	assert.InEpsilon(10.0, cfg.Beeper.RateLimitQPS, 0.001)
}

func TestBeeperConfigDefaults(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	tmpDir := t.TempDir()
	t.Setenv("MSGVAULT_HOME", tmpDir)

	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(""), 0644))

	cfg, err := Load(configPath, "")
	require.NoError(err)

	assert.Empty(cfg.Beeper.URL, "empty URL selects the client loopback default")
	assert.False(cfg.Beeper.Enabled)
	assert.Empty(cfg.Beeper.Schedule)
	assert.True(cfg.Beeper.MediaEnabled(), "media defaults on")
	assert.Equal(DefaultChatMaxMediaBytes, cfg.Beeper.MaxMediaBytes(), "default 250 MiB cap")
}

func TestBeeperMediaConfig(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	tmpDir := t.TempDir()
	t.Setenv("MSGVAULT_HOME", tmpDir)

	configContent := `
[beeper]
media = false
max_media_mb = 5
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0644))

	cfg, err := Load(configPath, "")
	require.NoError(err)
	assert.False(cfg.Beeper.MediaEnabled())
	assert.Equal(int64(5<<20), cfg.Beeper.MaxMediaBytes())
}

func TestBeeperAccountIncluded(t *testing.T) {
	tests := []struct {
		name      string
		cfg       BeeperConfig
		accountID string
		want      bool
	}{
		{"no filters includes all", BeeperConfig{}, "signal", true},
		{"include list match", BeeperConfig{Accounts: []string{"signal"}}, "signal", true},
		{"include list miss", BeeperConfig{Accounts: []string{"signal"}}, "telegram", false},
		{"exclude wins", BeeperConfig{ExcludeAccounts: []string{"whatsapp"}}, "whatsapp", false},
		{"exclude beats include", BeeperConfig{Accounts: []string{"whatsapp"}, ExcludeAccounts: []string{"whatsapp"}}, "whatsapp", false},
		{"exclude other passes", BeeperConfig{ExcludeAccounts: []string{"whatsapp"}}, "signal", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.cfg.AccountIncluded(tt.accountID))
		})
	}
}

func TestSourceFilterReason(t *testing.T) {
	cfg := &Config{
		Beeper: BeeperConfig{
			Accounts:        []string{"signal", "whatsapp"},
			ExcludeAccounts: []string{"whatsapp"},
		},
		Chatwoot: []ChatwootSource{{
			Identifier:     "support",
			URL:            "https://chatwoot.example.com/",
			AccountID:      7,
			Inboxes:        []int64{10, 11},
			ExcludeInboxes: []int64{11},
		}},
		GCal: []GCalSource{
			{
				Name:      "disabled-old",
				Email:     "User@Example.com",
				Enabled:   false,
				Schedule:  "0 */6 * * *",
				Calendars: []string{"old-only"},
			},
			{
				Name:      "active-first",
				Email:     "User@Example.com",
				Enabled:   true,
				Schedule:  "0 */6 * * *",
				Calendars: []string{"old-only"},
			},
			{
				Name:      "active-last",
				Email:     "User@Example.com",
				Enabled:   true,
				Schedule:  "0 */6 * * *",
				Calendars: []string{"primary"},
			},
		},
	}
	tests := []struct {
		name       string
		sourceType string
		identifier string
		want       string
	}{
		{"beeper allowed", "beeper", "signal", ""},
		{"beeper exclude beats allowlist", "beeper", "whatsapp", SourceFilterExcludedByConfig},
		{"beeper not in allowlist", "beeper", "telegram", SourceFilterNotInAllowlist},
		{"chatwoot allowed inbox", "chatwoot", "https://chatwoot.example.com/accounts/7/inboxes/10", ""},
		{"chatwoot excluded inbox", "chatwoot", "https://chatwoot.example.com/accounts/7/inboxes/11", SourceFilterExcludedByConfig},
		{"chatwoot unlisted inbox", "chatwoot", "https://chatwoot.example.com/accounts/7/inboxes/12", SourceFilterNotInAllowlist},
		{"gcal allowed calendar from last scheduled profile", "gcal", "user@example.com/primary", ""},
		{"gcal unlisted calendar despite earlier profile", "gcal", "user@example.com/old-only", SourceFilterNotInAllowlist},
		{"gcal unlisted calendar", "gcal", "user@example.com/holidays", SourceFilterNotInAllowlist},
		{"mscalendar unaffected by gcal allowlist", "mscalendar", "user@example.com/holidays", ""},
		{"gmail unaffected", "gmail", "user@example.com", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, cfg.SourceFilterReason(tt.sourceType, tt.identifier))
		})
	}
	var nilCfg *Config
	assert.Empty(t, nilCfg.SourceFilterReason("beeper", "signal"))
}
