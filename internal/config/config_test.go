package config

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/vector"
)

func TestPersonMatchConfigLoadsWithoutCredentialValue(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(os.WriteFile(path, []byte(`[people.identity_scoring]
enabled = true
model_id = "jev-1.13.0"
minimum_probability = 0.8
credential_env = "JEV_SCORER_KEY"
batch_size = 12
retention_declaration = "operator-confirmed-retention-v1"
`), 0o600))
	cfg, err := Load(path, "")
	require.NoError(err)
	assert.True(cfg.People.IdentityScoring.Enabled)
	assert.Equal("JEV_SCORER_KEY", cfg.People.IdentityScoring.CredentialEnv)
	assert.Equal(12, cfg.People.IdentityScoring.BatchSize)

	var encoded bytes.Buffer
	require.NoError(toml.NewEncoder(&encoded).Encode(cfg))
	assert.Contains(encoded.String(), `credential_env = "JEV_SCORER_KEY"`)
}

func TestPersonMatchConfigRejectsInvalidEnabledSettings(t *testing.T) {
	for name, tc := range map[string]struct{ key, value, message string }{
		"model alias":           {"model_id", `"jev-latest"`, "model_id must be jev-1.13.0"},
		"threshold":             {"minimum_probability", "0.79", "minimum_probability must be at least"},
		"unreachable threshold": {"minimum_probability", "1.00", "minimum_probability must be at least"},
		"zero threshold":        {"minimum_probability", "0", "minimum_probability must be at least"},
		"zero batch":            {"batch_size", "0", "batch_size must be between"},
		"key name":              {"credential_env", `"BAD-NAME"`, "credential_env must be an environment variable name"},
		"missing key name":      {"credential_env", `""`, "credential_env is required"},
		"missing retention":     {"retention_declaration", `""`, "retention_declaration is required"},
	} {
		t.Run(name, func(t *testing.T) {
			fields := map[string]string{"enabled": "true", "credential_env": `"FIXTURE_SCORING_KEY"`, "retention_declaration": `"fixture retention"`}
			fields[tc.key] = tc.value
			var content strings.Builder
			content.WriteString("[people.identity_scoring]\n")
			for key, value := range fields {
				fmt.Fprintf(&content, "%s = %s\n", key, value)
			}
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(content.String()), 0o600))
			_, err := Load(path, "")
			assert.ErrorContains(t, err, tc.message)
		})
	}
}

func TestPersonMatchConfigRejectsUnrecognizedCredentialFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(`[people.identity_scoring]
api_key = ""
`), 0o600))
	_, err := Load(path, "")
	assert.ErrorContains(t, err, "unknown people.identity_scoring config key")
}

func TestCardDAVConfigLoadsWithoutSerializingAPassword(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(os.WriteFile(path, []byte(`[carddav]
base_url = "https://contacts.example/dav"
username = "alice"
schedule = "15 */6 * * *"
enabled = true
`), 0o600))
	cfg, err := Load(path, "")
	require.NoError(err)
	assert.Equal(CardDAVConfig{
		BaseURL: "https://contacts.example/dav", Username: "alice",
		Schedule: "15 */6 * * *", Enabled: true,
	}, cfg.CardDAV)

	var encoded bytes.Buffer
	require.NoError(toml.NewEncoder(&encoded).Encode(cfg))
	assert.NotContains(encoded.String(), "password")
}

func TestCardDAVTrustedDestinationLoadsBeforeAccountSetup(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(os.WriteFile(path, []byte(`[carddav]
trusted_origin = "https://contacts.example:8443/"
trusted_addresses = ["100.80.0.8", "10.1.2.3"]
`), 0o600))
	cfg, err := Load(path, "")
	require.NoError(err)
	assert.Empty(cfg.CardDAV.BaseURL)
	assert.Equal("https://contacts.example:8443/", cfg.CardDAV.TrustedOrigin)
	assert.Equal([]string{"100.80.0.8", "10.1.2.3"}, cfg.CardDAV.TrustedAddresses)
	require.NoError(cfg.Save())
	reloaded, err := Load(path, "")
	require.NoError(err)
	assert.Equal(cfg.CardDAV.TrustedAddresses, reloaded.CardDAV.TrustedAddresses)
}

func TestCardDAVTrustedDestinationRejectsInvalidPolicy(t *testing.T) {
	for name, tc := range map[string]struct{ policy, message string }{
		"missing origin":    {`trusted_addresses = ["10.1.2.3"]`, "trusted_origin must include a hostname"},
		"missing address":   {`trusted_origin = "https://contacts.example"`, "trusted_addresses must contain at least one address"},
		"http origin":       {"trusted_origin = \"http://contacts.example\"\ntrusted_addresses = [\"10.1.2.3\"]", "trusted_origin must use HTTPS"},
		"public address":    {"trusted_origin = \"https://contacts.example\"\ntrusted_addresses = [\"203.0.113.9\"]", "address 203.0.113.9 is not in an allowed private range"},
		"loopback address":  {"trusted_origin = \"https://contacts.example\"\ntrusted_addresses = [\"127.0.0.1\"]", "address 127.0.0.1 is not in an allowed private range"},
		"malformed address": {"trusted_origin = \"https://contacts.example\"\ntrusted_addresses = [\"invalid\"]", `invalid IP address "invalid"`},
		"invalid port":      {"trusted_origin = \"https://contacts.example:65536\"\ntrusted_addresses = [\"10.1.2.3\"]", "trusted_origin port must be between 1 and 65535"},
		"path":              {"trusted_origin = \"https://contacts.example/dav\"\ntrusted_addresses = [\"10.1.2.3\"]", "trusted_origin must not include a path"},
		"query":             {"trusted_origin = \"https://contacts.example?\"\ntrusted_addresses = [\"10.1.2.3\"]", "trusted_origin must not include a query"},
		"credentials":       {"trusted_origin = \"https://user@contacts.example\"\ntrusted_addresses = [\"10.1.2.3\"]", "trusted_origin must not include credentials"},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(os.WriteFile(path, []byte("[carddav]\n"+tc.policy+"\n"), 0o600))
			_, err := Load(path, "")
			require.Error(err)
			assert.Contains(err.Error(), "carddav")
			assert.Contains(err.Error(), tc.message)
		})
	}
}

func TestCardDAVConfigProvider(t *testing.T) {
	for _, provider := range []string{"", "google", "googl"} {
		t.Run(provider, func(t *testing.T) {
			required := require.New(t)
			path := filepath.Join(t.TempDir(), "config.toml")
			required.NoError(os.WriteFile(path, []byte(fmt.Sprintf("[carddav]\nprovider = %q\n", provider)), 0600))
			cfg, err := Load(path, "")
			if provider == "googl" {
				required.ErrorContains(err, "carddav.provider")
				return
			}
			required.NoError(err)
			assert.Equal(t, provider, cfg.CardDAV.Provider)
		})
	}
}

func TestIMAPDraftConfig(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	content := "[[imap.drafts]]\nsource_id = 42\nenabled = true\nmailbox = \"Drafts*2026\"\n"
	requirements.NoError(os.WriteFile(path, []byte(content), 0o600))
	t.Log("[[imap.drafts]] enabled source_id=42 mailbox=Drafts*2026")
	cfg, err := Load(path, "")
	requirements.NoError(err)
	requirements.Len(cfg.IMAP.Drafts, 1)
	assertions.Equal(int64(42), cfg.IMAP.Drafts[0].SourceID)
	assertions.True(cfg.IMAP.Drafts[0].Enabled)
	assertions.Equal("Drafts*2026", cfg.IMAP.Drafts[0].Mailbox)
	requirements.NoError(cfg.Save())
	reloaded, err := Load(path, "")
	requirements.NoError(err)
	requirements.Len(reloaded.IMAP.Drafts, 1)
	assertions.Equal("Drafts*2026", reloaded.IMAP.Drafts[0].Mailbox)
	t.Log("config Save/load round-trip kept enabled=true mailbox=Drafts*2026")

	for _, invalid := range []string{
		"[[imap.drafts]]\nsource_id = 0\nenabled = true\nmailbox = \"Drafts\"\n",
		"[[imap.drafts]]\nsource_id = 42\nenabled = true\nmailbox = \"\"\n",
		"[[imap.drafts]]\nsource_id = 42\nenabled = true\nmailbox = \"Drafts\"\n[[imap.drafts]]\nsource_id = 42\nenabled = false\nmailbox = \"Drafts\"\n",
		"[[imap.drafts]]\nsource_id = 42\nenabled = true\nmailbox = \"Drafts\"\nextra = true\n",
	} {
		requirements.NoError(os.WriteFile(path, []byte(invalid), 0o600))
		_, err := Load(path, "")
		requirements.Error(err)
	}
	t.Log("invalid [[imap.drafts]] entries reject bad source_id, mailbox, duplicate source_id, and unknown keys")
}

func TestGmailDraftConfig(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	content := "[[gmail.drafts]]\nsource_id = 42\nenabled = true\n"
	requirements.NoError(os.WriteFile(path, []byte(content), 0o600))
	cfg, err := Load(path, "")
	requirements.NoError(err)
	requirements.Len(cfg.Gmail.Drafts, 1)
	assertions.Equal(int64(42), cfg.Gmail.Drafts[0].SourceID)
	assertions.True(cfg.Gmail.Drafts[0].Enabled)

	for _, invalid := range []string{
		"[[gmail.drafts]]\nenabled = true\n",
		"[[gmail.drafts]]\nsource_id = 0\nenabled = true\n",
		"[[gmail.drafts]]\nsource_id = 42\nenabled = true\n[[gmail.drafts]]\nsource_id = 42\nenabled = false\n",
		"[[gmail.drafts]]\nsource_id = 42\nenabled = true\nextra = true\n",
	} {
		requirements.NoError(os.WriteFile(path, []byte(invalid), 0o600))
		_, err := Load(path, "")
		requirements.Error(err)
	}
}

func TestSenderAuthConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	const valid = "[[sender_auth.sources]]\nsource_id = 42\ntrusted_authserv_ids = [\"mx.google.com\"]\n"
	require.NoError(t, os.WriteFile(path, []byte(valid), 0o600))
	cfg, err := Load(path, "")
	require.NoError(t, err)
	pins := cfg.SenderAuth.Pins()
	cfg.SenderAuth.Sources[0].TrustedAuthservIDs[0] = "changed.example.test"
	assert.Equal(t, []string{"mx.google.com"}, pins[42])
	for _, tc := range []struct{ name, body, want string }{
		{"missing source", "trusted_authserv_ids = [\"mx.google.com\"]", "source_id is required"},
		{"missing pins", "source_id = 42", "trusted_authserv_ids must contain at least one ID"},
		{"blank pin", "source_id = 42\ntrusted_authserv_ids = [\"\"]", "trusted_authserv_ids must be nonblank"},
		{"whitespace pin", "source_id = 42\ntrusted_authserv_ids = [\"mx.google.com other\"]", "contain no whitespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte("[[sender_auth.sources]]\n"+tc.body+"\n"), 0o600))
			_, err := Load(path, "")
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestDraftSourceConfigErrorText(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	imap := func(body string) string { return "[[imap.drafts]]\n" + body + "\n" }
	for content, want := range map[string]string{
		imap("source_id = -5\nmailbox = \"Drafts\""): "[[imap.drafts]] entry 1: source_id must be positive",
		imap("mailbox = \"Drafts\""):                 "[[imap.drafts]] entry 1: source_id is required",
		imap("source_id = 7\nmailbox = \"A\"") + imap("source_id = 9\nmailbox = \"B\"") + imap("source_id = 7\nmailbox = \"C\""): "[[imap.drafts]] entry 3: duplicate source_id selector 7",
		imap("source_id = 1\nmailbox = \"   \""):                                           "[[imap.drafts]] entry 1: mailbox must be nonblank UTF-8",
		imap("source_id = 1\nmailbox = \"Drafts\\rOld\""):                                  "[[imap.drafts]] entry 1: mailbox contains control characters",
		"[[gmail.drafts]]\nsource_id = 4\n[[gmail.drafts]]\nenabled = true\n":              "[[gmail.drafts]] entry 2: source_id is required",
		"[[gmail.drafts]]\nsource_id = 0\n":                                                "[[gmail.drafts]] entry 1: source_id must be positive",
		"[[gmail.drafts]]\nsource_id = 4\n[[gmail.drafts]]\nsource_id = 4\n":               "[[gmail.drafts]] entry 2: duplicate source_id selector 4",
		imap("source_id = 1\nmailbox = \"Drafts\"") + "[[gmail.drafts]]\nsource_id = -1\n": "[[gmail.drafts]] entry 1: source_id must be positive",
		"[[beeper.drafts]]\nenabled = true\n":                                              "[[beeper.drafts]] entry 1: source_id is required",
		"[[beeper.drafts]]\nsource_id = 4\nchat = \"x\"\n":                                 `unknown Beeper draft config key "beeper.drafts.chat"`,
	} {
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		_, err := Load(path, "")
		assert.EqualError(t, err, want, content)
	}
}

func TestCardDAVConfigRejectsPasswordField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(`[carddav]
base_url = "https://contacts.example/dav"
username = "alice"
password = "must-not-live-here"
`), 0o600))

	_, err := Load(path, "")
	require.ErrorContains(t, err, "tokens/carddav.json")
	assert.NotContains(t, err.Error(), "must-not-live-here")
}

func TestConfigPeopleDefaultsKeepBothSubsystemsDisabled(t *testing.T) {
	checks := assert.New(t)
	cfg := NewDefaultConfig()
	checks.False(cfg.People.Sweep.Enabled)
	checks.False(cfg.People.Enrichment.Enabled)
	checks.Equal("*/15 * * * *", cfg.People.Enrichment.Schedule)
	checks.Equal(25, cfg.People.Enrichment.BatchSize)
	checks.Equal(5*time.Minute, cfg.People.Enrichment.LeaseDuration)
	checks.Empty(cfg.People.Enrichment.Providers)
}

func TestDeletionConfigDefaultsDisabledAndLoadsRemoteEnabled(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	assert.False(NewDefaultConfig().Deletion.RemoteEnabled)

	configPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(os.WriteFile(configPath, []byte("[deletion]\nremote_enabled = true\n"), 0o600))

	cfg, err := Load(configPath, "")
	require.NoError(err)
	assert.True(cfg.Deletion.RemoteEnabled)
}

func TestLoadWithAnalyticsMinRebuildInterval(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{name: "positive", value: `"6h"`, want: 6 * time.Hour},
		{name: "zero", value: `"0s"`, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "config.toml")
			content := "[analytics]\nmin_rebuild_interval = " + tt.value + "\n"
			require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))

			cfg, err := Load(configPath, "")
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.Analytics.MinRebuildInterval)
		})
	}
}

func TestLoadRejectsNegativeAnalyticsMinRebuildInterval(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(
		"[analytics]\nmin_rebuild_interval = \"-1m\"\n",
	), 0o600))

	_, err := Load(configPath, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid [analytics] min_rebuild_interval")
}

func TestLoadWithAnalyticsBuilderResourceLimits(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")
	requirements.NoError(os.WriteFile(configPath, []byte(`
[analytics]
builder_memory_limit = "1536mIb"
builder_threads = 3
builder_temp_limit = "12gB"
`), 0o600))

	cfg, err := Load(configPath, "")
	requirements.NoError(err)
	assertions.Equal("1536mIb", cfg.Analytics.BuilderMemoryLimit)
	assertions.Equal(3, cfg.Analytics.BuilderThreads)
	assertions.Equal("12gB", cfg.Analytics.BuilderTempLimit)
}

// The daemon-query knobs mirror the cache-builder ones: the InteractivePolicy
// temp-limit default is laptop-sized, and a large archive has to raise them or heavy
// queries fail once they spill past max_temp_directory_size.
func TestLoadWithAnalyticsQueryResourceLimits(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")
	requirements.NoError(os.WriteFile(configPath, []byte(`
[analytics]
query_memory_limit = "8GB"
query_threads = 6
query_temp_limit = "40GiB"
`), 0o600))

	cfg, err := Load(configPath, "")
	requirements.NoError(err)
	assertions.Equal("8GB", cfg.Analytics.QueryMemoryLimit)
	assertions.Equal(6, cfg.Analytics.QueryThreads)
	assertions.Equal("40GiB", cfg.Analytics.QueryTempLimit)
}

func TestLoadRejectsInvalidAnalyticsBuilderResourceLimits(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
	}{
		{name: "zero memory", key: "builder_memory_limit", value: `"0GB"`},
		{name: "fractional memory", key: "builder_memory_limit", value: `"1.5GB"`},
		{name: "missing memory unit", key: "builder_memory_limit", value: `"2"`},
		{name: "whitespace in memory", key: "builder_memory_limit", value: `" 2GB"`},
		{name: "zero temp", key: "builder_temp_limit", value: `"0GiB"`},
		{name: "negative temp", key: "builder_temp_limit", value: `"-8GB"`},
		{name: "missing temp number", key: "builder_temp_limit", value: `"GB"`},
		{name: "negative threads", key: "builder_threads", value: "-1"},
		{name: "zero query memory", key: "query_memory_limit", value: `"0GB"`},
		{name: "missing query memory unit", key: "query_memory_limit", value: `"2"`},
		{name: "negative query temp", key: "query_temp_limit", value: `"-8GB"`},
		{name: "negative query threads", key: "query_threads", value: "-1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, "config.toml")
			content := "[analytics]\n" + tt.key + " = " + tt.value + "\n"
			require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600))

			_, err := Load(configPath, "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid [analytics] "+tt.key)
		})
	}
}

func TestDiscordConfigDefaults(t *testing.T) {
	tests := []struct {
		name string
		load func(t *testing.T) *Config
	}{
		{
			name: "new default config",
			load: func(t *testing.T) *Config {
				t.Helper()
				return NewDefaultConfig()
			},
		},
		{
			name: "load reapplies zero values",
			load: func(t *testing.T) *Config {
				t.Helper()
				dir := t.TempDir()
				path := filepath.Join(dir, "config.toml")
				require.NoError(t, os.WriteFile(path, []byte("[discord]\nmax_media_bytes = 0\nedit_rescan_window = \"0s\"\n"), 0o600))

				cfg, err := Load(path, "")
				require.NoError(t, err)
				return cfg
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.load(t)
			assert.Equal(t, int64(50<<20), cfg.Discord.MaxMediaBytes)
			assert.Equal(t, 7*24*time.Hour, cfg.Discord.EditRescanWindow)
			assert.NotNil(t, cfg.Discord.Guilds)
		})
	}
}

func TestDiscordConfigTOMLRoundTrip(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dir := t.TempDir()
	cfg := NewDefaultConfig()
	cfg.HomeDir = dir
	cfg.Discord.MaxMediaBytes = 12_345_678
	cfg.Discord.EditRescanWindow = 36 * time.Hour
	cfg.Discord.Guilds["123456789012345678"] = DiscordGuildConfig{
		Include: []string{"111111111111111111", "333333333333333333"},
		Exclude: []string{"222222222222222222"},
	}

	require.NoError(cfg.Save())
	loaded, err := Load(cfg.ConfigFilePath(), "")
	require.NoError(err)

	assert.Equal(cfg.Discord.MaxMediaBytes, loaded.Discord.MaxMediaBytes)
	assert.Equal(cfg.Discord.EditRescanWindow, loaded.Discord.EditRescanWindow)
	assert.Equal(cfg.Discord.Guilds, loaded.Discord.Guilds)
}

func TestWebAndTaskIntegrationConfig(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	cfg := NewDefaultConfig()
	assert.Equal("full_text", cfg.Web.DefaultSearchMode)

	path := filepath.Join(t.TempDir(), "config.toml")
	content := "[web]\n" +
		"default_search_mode = \"hybrid\"\n" +
		// Removed keys that an older config.toml may still hold.
		"theme = \"dark\"\n" +
		"density = \"comfortable\"\n\n" +
		"[integrations.tasks]\n" +
		"enabled = true\n" +
		"endpoint = \"https://tasks.example.com\"\n" +
		"api_key = \"test-secret\"\n" +
		"default_project = \"archive\"\n"
	require.NoError(os.WriteFile(path, []byte(content), 0o600))
	loaded, err := Load(path, "")
	require.NoError(err)
	assert.Equal("hybrid", loaded.Web.DefaultSearchMode)
	assert.True(loaded.Integrations.Tasks.Enabled)
	assert.Equal("https://tasks.example.com", loaded.Integrations.Tasks.Endpoint)
	assert.Equal("test-secret", loaded.Integrations.Tasks.APIKey)
	assert.Equal("archive", loaded.Integrations.Tasks.DefaultProject)
}

func TestSearchConfigDefaultDeletionScope(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "omitted", content: "", want: "active"},
		{name: "any", content: "[search]\ndefault_deletion_scope = \"any\"\n", want: "any"},
		{name: "normalized", content: "[search]\ndefault_deletion_scope = \" Deleted \"\n", want: "deleted"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o600))
			loaded, err := Load(path, "")
			require.NoError(t, err)
			assert.Equal(t, tt.want, loaded.Search.DefaultDeletionScope)
		})
	}
}

func TestWebConfigRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		key   string
		value string
	}{
		{key: "default_search_mode", value: "magic"},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte("[web]\n"+tt.key+" = \""+tt.value+"\"\n"), 0o600))
			_, err := Load(path, "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid [web] "+tt.key)
		})
	}
}

func TestTaskIntegrationEndpointShapes(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		wantErr  string // empty means the endpoint must be accepted
	}{
		{name: "https", endpoint: "https://tasks.example.com"},
		{name: "https with port and path", endpoint: "https://tasks.example.com:8443/api"},
		{name: "http localhost", endpoint: "http://localhost:8080"},
		{name: "http loopback ip", endpoint: "http://127.0.0.1:8080"},
		{name: "unix absolute path", endpoint: "unix:///tmp/tasks.sock"},
		{name: "empty disables integration", endpoint: ""},
		{name: "userinfo", endpoint: "https://user:pass@tasks.example.com",
			wantErr: "must not contain userinfo"},
		{name: "query string", endpoint: "https://tasks.example.com/api?tenant=1",
			wantErr: "must not contain a query string"},
		{name: "fragment", endpoint: "https://tasks.example.com/api#section",
			wantErr: "must not contain a fragment"},
		{name: "unix with host", endpoint: "unix://somehost/tmp/tasks.sock",
			wantErr: "absolute socket path and no host"},
		{name: "unix relative path", endpoint: "unix:tasks.sock",
			wantErr: "absolute socket path and no host"},
		{name: "remote plaintext http", endpoint: "http://tasks.example.com",
			wantErr: "remote plaintext HTTP is not allowed"},
		{name: "unsupported scheme", endpoint: "ftp://tasks.example.com",
			wantErr: "unsupported scheme"},
		{name: "missing scheme", endpoint: "tasks.example.com",
			wantErr: "invalid [integrations.tasks] endpoint"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			path := filepath.Join(t.TempDir(), "config.toml")
			content := "[integrations.tasks]\nendpoint = \"" + tt.endpoint + "\"\n"
			require.NoError(os.WriteFile(path, []byte(content), 0o600))
			cfg, err := Load(path, "")
			if tt.wantErr == "" {
				require.NoError(err)
				assert.Equal(tt.endpoint, cfg.Integrations.Tasks.Endpoint)
				return
			}
			require.Error(err)
			assert.Contains(err.Error(), "invalid [integrations.tasks] endpoint")
			assert.Contains(err.Error(), tt.wantErr)
			assert.Contains(err.Error(), "valid forms:")
		})
	}
}

func TestKataIntegrationConfig(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    TaskIntegrationConfig
		wantErr string
	}{
		{name: "disabled by default", want: TaskIntegrationConfig{DefaultProject: "msgvault"}},
		{name: "enabled with local discovery", content: "enabled = true\n", want: TaskIntegrationConfig{Enabled: true, DefaultProject: "msgvault"}},
		{name: "whitespace endpoint", content: "enabled = true\nendpoint = '  '\n", want: TaskIntegrationConfig{Enabled: true, Endpoint: "  ", DefaultProject: "msgvault"}},
		{name: "reject remote plaintext", content: "endpoint = 'http://kata.example.com'\n", wantErr: "invalid [integrations.kata] endpoint"},
		{
			name:    "explicit connection with default project",
			content: "enabled = true\nendpoint = 'https://kata.example.com'\napi_key = 'kata-secret'\ndefault_project = '  '\n",
			want:    TaskIntegrationConfig{Enabled: true, Endpoint: "https://kata.example.com", APIKey: "kata-secret", DefaultProject: "msgvault"},
		},
		{
			name:    "explicit project",
			content: "endpoint = 'unix:///tmp/kata.sock'\ndefault_project = 'people'\n",
			want:    TaskIntegrationConfig{Endpoint: "unix:///tmp/kata.sock", DefaultProject: "people"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			path := filepath.Join(t.TempDir(), "config.toml")
			content := "[integrations.tasks]\nenabled = true\ndefault_project = 'messages'\n[integrations.kata]\n" + tt.content
			require.NoError(os.WriteFile(path, []byte(content), 0o600))
			cfg, err := Load(path, "")
			if tt.wantErr != "" {
				require.ErrorContains(err, tt.wantErr)
				return
			}
			require.NoError(err)
			assert.Equal(tt.want, cfg.Integrations.Kata)
			assert.Equal(TaskIntegrationConfig{Enabled: true, DefaultProject: "messages"}, cfg.Integrations.Tasks)
		})
	}
}

func TestLoadWithServerConfig(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	t.Setenv("MSGVAULT_HOME", tmpDir)

	configContent := `
[server]
api_port = 9090
api_key = "test-secret-key"

[[accounts]]
email = "test@gmail.com"
schedule = "0 2 * * *"
enabled = true

[[accounts]]
email = "other@gmail.com"
schedule = "0 3 * * *"
enabled = false
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0644), "WriteFile()")

	cfg, err := Load(configPath, "")
	require.NoError(err, "Load()")

	// Check server config
	assert.Equal(9090, cfg.Server.APIPort)
	assert.Equal("test-secret-key", cfg.Server.APIKey)

	// Check accounts
	require.Len(cfg.Accounts, 2)

	assert.Equal("test@gmail.com", cfg.Accounts[0].Email)
	assert.Equal("0 2 * * *", cfg.Accounts[0].Schedule)
	assert.True(cfg.Accounts[0].Enabled)
}

func TestLoadWithServerDaemonAutoStart(t *testing.T) {
	for _, tt := range []struct {
		name  string
		value string
		want  bool
	}{
		{name: "true", value: "true", want: true},
		{name: "false", value: "false", want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			configPath := filepath.Join(t.TempDir(), "config.toml")
			content := "[server]\ndaemon_auto_start = " + tt.value + "\n"
			require.NoError(os.WriteFile(configPath, []byte(content), 0o644), "WriteFile()")

			cfg, err := Load(configPath, "")
			require.NoError(err, "Load()")
			require.NotNil(cfg.Server.DaemonAutoStart)
			assert.Equal(tt.want, *cfg.Server.DaemonAutoStart)
			assert.Equal(tt.want, cfg.Server.DaemonAutoStartEnabled())
		})
	}
}

func TestServerDaemonAutoStartDefault(t *testing.T) {
	cfg := NewDefaultConfig()

	assert.Nil(t, cfg.Server.DaemonAutoStart)
	assert.True(t, cfg.Server.DaemonAutoStartEnabled())
}

func TestLoadWithServerDaemonAutoRestart(t *testing.T) {
	tmpDir := t.TempDir()

	configContent := `
[server]
daemon_auto_restart = "always"
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(configContent), 0o644), "WriteFile()")

	cfg, err := Load(configPath, "")
	require.NoError(t, err, "Load()")

	assert.Equal(t, DaemonAutoRestartAlways, cfg.Server.DaemonAutoRestart)
}

func TestLoadWithInvalidServerDaemonAutoRestart(t *testing.T) {
	tmpDir := t.TempDir()

	configContent := `
[server]
daemon_auto_restart = "sometimes"
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(configContent), 0o644), "WriteFile()")

	_, err := Load(configPath, "")

	require.Error(t, err, "Load()")
	assert.Contains(t, err.Error(), "invalid [server] daemon_auto_restart")
}

func TestLoadValidatesServerAPIPortBounds(t *testing.T) {
	tests := []struct {
		name    string
		port    string
		wantErr bool
	}{
		{name: "negative", port: "-1", wantErr: true},
		{name: "above range", port: "65536", wantErr: true},
		{name: "auto-select zero", port: "0", wantErr: false},
		{name: "minimum real port", port: "1", wantErr: false},
		{name: "maximum port", port: "65535", wantErr: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, "config.toml")
			content := "[server]\napi_port = " + tt.port + "\n"
			require.NoError(os.WriteFile(configPath, []byte(content), 0o644))

			_, err := Load(configPath, "")
			if tt.wantErr {
				require.Error(err)
				assert.Contains(t, err.Error(), "invalid [server] api_port")
			} else {
				require.NoError(err)
			}
		})
	}
}

func TestLoadWithServerTrustedProxies(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
[server]
trusted_proxies = ["127.0.0.1", "10.20.0.0/16", "2001:db8::1", "2001:db8:abcd::/48"]
`), 0o644))

	cfg, err := Load(configPath, "")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"127.0.0.1",
		"10.20.0.0/16",
		"2001:db8::1",
		"2001:db8:abcd::/48",
	}, cfg.Server.TrustedProxies)
}

func TestLoadRejectsMalformedServerTrustedProxy(t *testing.T) {
	tests := []struct {
		name  string
		entry string
	}{
		{name: "hostname", entry: "proxy.example.com"},
		{name: "invalid CIDR", entry: "10.0.0.0/99"},
		{name: "IP with port", entry: "127.0.0.1:8080"},
		{name: "empty", entry: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, "config.toml")
			content := "[server]\ntrusted_proxies = [\"" + tt.entry + "\"]\n"
			require.NoError(t, os.WriteFile(configPath, []byte(content), 0o644))

			_, err := Load(configPath, "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid [server] trusted_proxies entry")
		})
	}
}

func TestLoadWithAnalyticsConfig(t *testing.T) {
	assert := assert.
		New(t)
	require :=
		require.New(t)

	tmpDir := t.TempDir()

	configContent := `
[analytics]
engine = "SQL"
auto_build_cache = false
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(
		os.WriteFile(configPath, []byte(configContent), 0o644), "WriteFile()")

	cfg, err := Load(configPath, "")
	require.NoError(
		err, "Load()")

	assert.Equal(AnalyticsEngineSQL, cfg.Analytics.Engine)
	assert.False(cfg.Analytics.AutoBuildCache)
}

func TestLoadWithInvalidAnalyticsEngine(t *testing.T) {
	tmpDir := t.TempDir()

	configContent := `
[analytics]
engine = "sqlite"
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(configContent), 0o644), "WriteFile()")

	_, err := Load(configPath, "")
	require.Error(t, err, "Load()")
	assert.Contains(t, err.Error(), "invalid [analytics] engine")
}

func TestServerDaemonIdleTimeoutDefaultAndZero(t *testing.T) {
	assert := assert.New(t)
	cfg := NewDefaultConfig()
	assert.Equal(20*time.Minute, cfg.Server.DaemonIdleTimeout)

	tmpDir := t.TempDir()
	configContent := `
[server]
daemon_idle_timeout = "0s"
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(configContent), 0o644), "WriteFile()")

	loaded, err := Load(configPath, "")
	require.NoError(t, err, "Load()")
	assert.Equal(time.Duration(0), loaded.Server.DaemonIdleTimeout)
}

func TestScheduledAccounts(t *testing.T) {
	assert := assert.New(t)
	cfg := &Config{
		Accounts: []AccountSchedule{
			{Email: "enabled@gmail.com", Schedule: "0 2 * * *", Enabled: true},
			{Email: "disabled@gmail.com", Schedule: "0 3 * * *", Enabled: false},
			{Email: "noschedule@gmail.com", Schedule: "", Enabled: true},
			{Email: "both@gmail.com", Schedule: "0 4 * * *", Enabled: true},
		},
	}

	scheduled := cfg.ScheduledAccounts()

	require.Len(t, scheduled, 2)

	// Should contain only enabled accounts with schedules
	emails := make(map[string]bool)
	for _, acc := range scheduled {
		emails[acc.Email] = true
	}

	assert.True(emails["enabled@gmail.com"], "ScheduledAccounts() missing enabled@gmail.com")
	assert.True(emails["both@gmail.com"], "ScheduledAccounts() missing both@gmail.com")
	assert.False(emails["disabled@gmail.com"], "ScheduledAccounts() should not include disabled account")
	assert.False(emails["noschedule@gmail.com"], "ScheduledAccounts() should not include account without schedule")
}

func TestGetAccountSchedule(t *testing.T) {
	cfg := &Config{
		Accounts: []AccountSchedule{
			{Email: "test@gmail.com", Schedule: "0 2 * * *", Enabled: true},
			{Email: "other@gmail.com", Schedule: "0 3 * * *", Enabled: false},
		},
	}

	tests := []struct {
		email     string
		wantNil   bool
		wantSched string
	}{
		{"test@gmail.com", false, "0 2 * * *"},
		{"other@gmail.com", false, "0 3 * * *"},
		{"notfound@gmail.com", true, ""},
	}

	for _, tt := range tests {
		t.Run(tt.email, func(t *testing.T) {
			acc := cfg.GetAccountSchedule(tt.email)
			if tt.wantNil {
				assert.Nil(t, acc, "GetAccountSchedule(%q)", tt.email)
				return
			}
			require.NotNil(t, acc, "GetAccountSchedule(%q)", tt.email)
			assert.Equal(t, tt.wantSched, acc.Schedule, "GetAccountSchedule(%q).Schedule", tt.email)
		})
	}
}

func TestGetAccountScheduleReturnsCopy(t *testing.T) {
	assert := assert.New(t)
	cfg := &Config{
		Accounts: []AccountSchedule{
			{Email: "test@gmail.com", Schedule: "0 2 * * *", Enabled: true},
		},
	}

	// Get a reference and mutate it
	acc := cfg.GetAccountSchedule("test@gmail.com")
	require.NotNil(t, acc, "GetAccountSchedule returned nil")

	// Mutate the returned copy
	acc.Schedule = "modified"
	acc.Enabled = false
	acc.Email = "hacked@gmail.com"

	// Original config must be unchanged
	assert.Equal("0 2 * * *", cfg.Accounts[0].Schedule, "original Schedule (mutation leaked)")
	assert.True(cfg.Accounts[0].Enabled, "original Enabled (mutation leaked)")
	assert.Equal("test@gmail.com", cfg.Accounts[0].Email, "original Email (mutation leaked)")
}

func TestSynctechSMSSourcesConfig(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.toml")
	data := []byte(`
[[synctech_sms.sources]]
name = "pixel"
backend = "drive"
owner_phone = "+15550000001"
folder_id = "drive-folder-id"
google_account = "user@example.com"
schedule = "30 4 * * *"
include_sms = true
include_mms = true
include_calls = true
include_attachments = true
stable_after = "10m"
oauth_app = "personal"
`)
	require.NoError(os.WriteFile(configPath, data, 0o600), "write config")
	cfg, err := Load(configPath, "")
	require.NoError(err, "Load")
	src := cfg.GetSynctechSMSSource("pixel")
	require.NotNil(src, "GetSynctechSMSSource returned nil")
	require.Truef(src.Backend == "drive" && src.OwnerPhone == "+15550000001" && src.FolderID == "drive-folder-id" && src.GoogleAccount == "user@example.com" && src.StableAfter == "10m", "source mismatch: %#v", src)
}

func TestAddSynctechSMSSourcePreservesDisabledAccountSchedule(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	const original = `[[accounts]]
email = "disabled@example.com"
enabled = false
schedule = "@hourly"
`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	source := SynctechSMSSource{Name: "new", Backend: "drive", OwnerPhone: "+15550000002", FolderID: "new-folder", GoogleAccount: "user@example.com", IncludeSMS: true}
	require.NoError(t, AddSynctechSMSSource(path, source))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(got), original))
	require.Contains(t, string(got), "[[synctech_sms.sources]]")
}

func TestAddSynctechSMSSourceRejectsInlineSources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	const original = `[synctech_sms]
sources = [{name="old", backend="drive", owner_phone="+15550000001", folder_id="old-folder", google_account="user@example.com", include_sms=true}]
`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	source := SynctechSMSSource{Name: "new", Backend: "drive", OwnerPhone: "+15550000002", FolderID: "new-folder", GoogleAccount: "user@example.com", IncludeSMS: true}
	err := AddSynctechSMSSource(path, source)
	require.ErrorIs(t, err, ErrAmbiguousConfigTarget)
	require.ErrorContains(t, err, "synctech_sms sources must use array tables")
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, string(got))
}

func TestAddSynctechSMSSourcePreservesEmptyListComments(t *testing.T) {
	for _, original := range []string{
		"[synctech_sms]\nsources = [] # note",
		"synctech_sms = { sources = [] } # note",
		"[synctech_sms]\nsources = [\n  # { name = \"old\" },\n] # note",
		"synctech_sms = { sources = [\n  # { name = \"old\" },\n] } # note",
	} {
		t.Run(original, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
			source := SynctechSMSSource{Name: "new", Backend: "drive", OwnerPhone: "+15550000002", FolderID: "new-folder", GoogleAccount: "user@example.com", IncludeSMS: true}
			require.NoError(t, AddSynctechSMSSource(path, source))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Contains(t, string(data), "# note")
			if strings.Contains(original, "old") {
				require.Contains(t, string(data), `# { name = "old" },`)
			}
		})
	}
}

func TestAddSynctechSMSSourceEmptyList(t *testing.T) {
	for _, original := range []string{"[synctech_sms]\nsources = []", "synctech_sms = { sources = [] }"} {
		t.Run(original, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
			require.NoError(t, os.Chmod(path, 0o644))
			source := SynctechSMSSource{Name: "new", Backend: "drive", OwnerPhone: "+15550000002", FolderID: "new-folder", GoogleAccount: "user@example.com", IncludeSMS: true}
			require.NoError(t, AddSynctechSMSSource(path, source))
			cfg, err := Load(path, "")
			require.NoError(t, err)
			require.NotNil(t, cfg.GetSynctechSMSSource("new"))
			if runtime.GOOS != "windows" {
				info, err := os.Stat(path)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			}
		})
	}
}

func TestSynctechSMSScheduledSources(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.SynctechSMS.Sources = []SynctechSMSSource{
		{Name: "enabled", Enabled: true, Schedule: "30 4 * * *", OwnerPhone: "+15550000001", Backend: "local", Path: "/tmp/inbox"},
		{Name: "disabled", Enabled: false, Schedule: "30 4 * * *", OwnerPhone: "+15550000002", Backend: "local", Path: "/tmp/inbox"},
		{Name: "unscheduled", Enabled: true, OwnerPhone: "+15550000003", Backend: "local", Path: "/tmp/inbox"},
	}
	got := cfg.ScheduledSynctechSMSSources()
	require.Truef(t, len(got) == 1 && got[0].Name == "enabled", "ScheduledSynctechSMSSources = %#v", got)
}

func TestExpandPath(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err, "failed to get user home dir")

	tests := []struct {
		name        string
		input       string
		expected    string
		unixOnly    bool // skip on Windows (uses Unix-style absolute paths)
		windowsOnly bool // skip on non-Windows (quote stripping is Windows-only)
	}{
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "just tilde",
			input:    "~",
			expected: home,
		},
		{
			name:     "tilde with slash and path",
			input:    "~/foo",
			expected: filepath.Join(home, "foo"),
		},
		{
			name:     "tilde with trailing slash only",
			input:    "~/",
			expected: home,
		},
		{
			name:     "tilde user notation not expanded",
			input:    "~user",
			expected: "~user",
		},
		{
			name:     "tilde with double slash",
			input:    "~//foo",
			expected: filepath.Join(home, "foo"),
		},
		{
			name:        "single-quoted path (Windows CMD)",
			input:       `'C:\Users\wesmc\testing'`,
			expected:    `C:\Users\wesmc\testing`,
			windowsOnly: true,
		},
		{
			name:        "double-quoted path (Windows CMD)",
			input:       `"C:\Users\wesmc\testing"`,
			expected:    `C:\Users\wesmc\testing`,
			windowsOnly: true,
		},
		{
			name:        "single-quoted tilde path",
			input:       "'~/custom-data'",
			expected:    filepath.Join(home, "custom-data"),
			windowsOnly: true,
		},
		{
			name:     "mismatched quotes not stripped",
			input:    `'C:\Users\wesmc"`,
			expected: `'C:\Users\wesmc"`,
		},
		{
			name:     "single char not stripped",
			input:    "'",
			expected: "'",
		},
		{
			name:     "absolute path unchanged",
			input:    "/var/log/test",
			expected: "/var/log/test",
			unixOnly: true,
		},
		{
			name:     "relative path unchanged",
			input:    "relative/path",
			expected: "relative/path",
		},
		{
			name:     "tilde in middle not expanded",
			input:    "/home/~user/foo",
			expected: "/home/~user/foo",
			unixOnly: true,
		},
		{
			name:     "nested path after tilde",
			input:    "~/foo/bar/baz",
			expected: filepath.Join(home, "foo/bar/baz"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.unixOnly && runtime.GOOS == "windows" {
				t.Skip("skipping Unix-specific path test on Windows")
			}
			if tt.windowsOnly && runtime.GOOS != "windows" {
				t.Skip("skipping Windows-specific path test on non-Windows")
			}
			assert.Equal(t, tt.expected, expandPath(tt.input), "expandPath(%q)", tt.input)
		})
	}

	// Windows allows quotes in file names, so an import path must keep them.
	// expandPath strips them there, so this calls ExpandTilde directly.
	assert.Equal(t, "'archive.mbox'", ExpandTilde("'archive.mbox'"))
}

func TestLoadEmptyPath(t *testing.T) {
	assert := assert.New(t)
	// Use a temp directory as MSGVAULT_HOME
	tmpDir := t.TempDir()
	t.Setenv("MSGVAULT_HOME", tmpDir)

	// Load with empty path should use defaults
	cfg, err := Load("", "")
	require.NoError(t, err, "Load(\"\")")

	// Verify default values
	assert.Equal(tmpDir, cfg.HomeDir)
	assert.Equal(tmpDir, cfg.Data.DataDir)
	assert.Equal(filepath.Join(tmpDir, "exports"), cfg.ExportDir())
	assert.Equal(5, cfg.Sync.RateLimitQPS)

	// DatabaseDSN should return default path
	expectedDB := filepath.Join(tmpDir, "msgvault.db")
	assert.Equal(expectedDB, cfg.DatabaseDSN())
}

func TestLoadWithConfigFile(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	// Use a temp directory as MSGVAULT_HOME
	tmpDir := t.TempDir()
	t.Setenv("MSGVAULT_HOME", tmpDir)

	// Create a config file with custom values
	configPath := filepath.Join(tmpDir, "config.toml")
	configContent := `
[data]
data_dir = "~/custom/data"
export_dir = "~/custom/exports"

[oauth]
client_secrets = "~/secrets/client.json"

[matrix]
whatsapp_bridge_db = "~/bridge.db"

[sync]
rate_limit_qps = 10
`
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0o644), "failed to write config file")

	cfg, err := Load("", "")
	require.NoError(err, "Load(\"\")")

	home, err := os.UserHomeDir()
	require.NoError(err, "failed to get user home dir")

	// Verify paths were expanded
	expectedDataDir := filepath.Join(home, "custom/data")
	assert.Equal(expectedDataDir, cfg.Data.DataDir)
	assert.Equal(filepath.Join(home, "custom/exports"), cfg.ExportDir())

	expectedSecrets := filepath.Join(home, "secrets/client.json")
	assert.Equal(expectedSecrets, cfg.OAuth.ClientSecrets)
	assert.Equal(filepath.Join(home, "bridge.db"), cfg.Matrix.WhatsAppBridgeDB)

	assert.Equal(10, cfg.Sync.RateLimitQPS)
}

func TestLoadSlackConversationSelection(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	requirements.NoError(os.WriteFile(path, []byte(`[slack]
private_channels = false
dms = false
group_dms = true
`), 0o600))

	cfg, err := Load(path, "")
	requirements.NoError(err)
	requirements.NotNil(cfg.Slack.DMs)
	requirements.NotNil(cfg.Slack.GroupDMs)
	assertions.False(*cfg.Slack.DMs)
	assertions.True(*cfg.Slack.GroupDMs)
	assertions.False(cfg.Slack.DMsEnabled())
	assertions.True(cfg.Slack.GroupDMsEnabled())
	assertions.False(cfg.Slack.PrivateChannelsEnabled())

	defaults := NewDefaultConfig().Slack
	assertions.Nil(defaults.DMs)
	assertions.Nil(defaults.GroupDMs)
	assertions.True(defaults.DMsEnabled())
	assertions.True(defaults.GroupDMsEnabled())
	assertions.True(defaults.PrivateChannelsEnabled())
}

func TestLoadExplicitPathNotFound(t *testing.T) {
	// When --config explicitly specifies a file that doesn't exist, Load should error
	_, err := Load("/nonexistent/path/config.toml", "")
	require.Error(t, err, "Load with explicit nonexistent path should return error")
	assert.Contains(t, err.Error(), "config file not found")
}

func TestLoadExplicitPathDerivedHomeDir(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	// When --config points to a custom location, HomeDir and DataDir
	// should derive from the config file's parent directory
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")

	// Write a minimal config (no data_dir override)
	configContent := `
[oauth]
client_secrets = "/tmp/secret.json"

[sync]
rate_limit_qps = 3
`
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0o644), "failed to write config file")

	cfg, err := Load(configPath, "")
	require.NoError(err, "Load(%q)", configPath)

	assert.Equal(tmpDir, cfg.HomeDir)
	assert.Equal(tmpDir, cfg.Data.DataDir)
	assert.Equal(3, cfg.Sync.RateLimitQPS)

	// Derived paths should use the custom directory
	expectedDB := filepath.Join(tmpDir, "msgvault.db")
	assert.Equal(expectedDB, cfg.DatabaseDSN())
	expectedTokens := filepath.Join(tmpDir, "tokens")
	assert.Equal(expectedTokens, cfg.TokensDir())
}

func TestLoadExplicitPathWithDataDirOverride(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	// When config file explicitly sets data_dir, that should take precedence
	tmpDir := t.TempDir()
	customDataDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")

	// Use forward slashes in TOML (works cross-platform)
	configContent := `
[data]
data_dir = "` + filepath.ToSlash(customDataDir) + `"
`
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0o644), "failed to write config file")

	cfg, err := Load(configPath, "")
	require.NoError(err, "Load(%q)", configPath)

	// HomeDir should be config file's directory
	assert.Equal(tmpDir, cfg.HomeDir)
	// DataDir should be the explicit override from config.
	// Normalize both sides since TOML preserves forward slashes on Windows.
	assert.Equal(filepath.Clean(customDataDir), filepath.Clean(cfg.Data.DataDir))
}

func TestLoadExplicitPathRelativePaths(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	// When --config is used, relative data_dir and client_secrets should
	// resolve against the config file's directory, not the working directory.
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")

	configContent := `
[data]
data_dir = "data"
export_dir = "exports"

[oauth]
client_secrets = "secrets/client.json"

[matrix]
whatsapp_bridge_db = "bridge.db"
`
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0o644), "failed to write config file")

	cfg, err := Load(configPath, "")
	require.NoError(err, "Load(%q)", configPath)

	expectedDataDir := filepath.Join(tmpDir, "data")
	assert.Equal(expectedDataDir, cfg.Data.DataDir)
	assert.Equal(filepath.Join(tmpDir, "exports"), cfg.ExportDir())

	expectedSecrets := filepath.Join(tmpDir, "secrets/client.json")
	assert.Equal(expectedSecrets, cfg.OAuth.ClientSecrets)
	assert.Equal(filepath.Join(tmpDir, "bridge.db"), cfg.Matrix.WhatsAppBridgeDB)
}

func TestLoadExplicitPathWithTilde(t *testing.T) {
	require := require.New(t)
	// Explicit --config with ~ should be expanded before stat
	home, err := os.UserHomeDir()
	require.NoError(err, "failed to get user home dir")

	// Create a config file in a temp subdir of home to test ~ expansion
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte("[sync]\nrate_limit_qps = 7\n"), 0o644), "failed to write config file")

	// Construct a ~ path: replace the home prefix with ~
	if !strings.HasPrefix(tmpDir, home) {
		t.Skip("temp dir is not under home directory, cannot test ~ expansion")
	}
	tildePath := "~" + tmpDir[len(home):] + "/config.toml"

	cfg, err := Load(tildePath, "")
	require.NoError(err, "Load(%q)", tildePath)

	assert.Equal(t, 7, cfg.Sync.RateLimitQPS)
}

func TestLoadConfigFilePath(t *testing.T) {
	// ConfigFilePath should return the actual loaded path, not the default
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(""), 0o644), "failed to write config file")

	cfg, err := Load(configPath, "")
	require.NoError(t, err, "Load(%q)", configPath)

	assert.Equal(t, configPath, cfg.ConfigFilePath())
}

func TestDefaultHomeExpandsTilde(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err, "failed to get user home dir")

	t.Setenv("MSGVAULT_HOME", "~/.msgvault")
	expected := filepath.Join(home, ".msgvault")
	assert.Equal(t, expected, DefaultHome())
}

// assertTempDirSecured checks that a temp dir has permissions no more
// permissive than 0700. This is umask-tolerant (stricter is fine).
func assertTempDirSecured(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return // Windows uses DACLs, not Unix permission bits
	}
	info, err := os.Stat(dir)
	require.NoError(t, err, "Stat temp dir")
	got := info.Mode().Perm()
	assert.Zero(t, got&^os.FileMode(0700), "temp dir perm = %04o, has bits beyond 0700 (extra: %04o)", got, got&^0700)
}

func TestMkTempDir(t *testing.T) {
	t.Run("uses system temp when no preferred dirs", func(t *testing.T) {
		dir, err := MkTempDir("test-*")
		require.NoError(t, err, "MkTempDir failed")
		defer func() { _ = os.RemoveAll(dir) }()

		_, err = os.Stat(dir)
		require.NoError(t, err, "temp dir does not exist")
		assertTempDirSecured(t, dir)
	})

	t.Run("uses preferred dir when available", func(t *testing.T) {
		preferred := t.TempDir()
		dir, err := MkTempDir("test-*", preferred)
		require.NoError(t, err, "MkTempDir failed")
		defer func() { _ = os.RemoveAll(dir) }()

		assert.True(t, strings.HasPrefix(dir, preferred), "temp dir %q not under preferred %q", dir, preferred)
		assertTempDirSecured(t, dir)
	})

	t.Run("skips empty preferred dir strings", func(t *testing.T) {
		dir, err := MkTempDir("test-*", "")
		require.NoError(t, err, "MkTempDir failed")
		defer func() { _ = os.RemoveAll(dir) }()

		// Should have used system temp, not errored
		_, err = os.Stat(dir)
		require.NoError(t, err, "temp dir does not exist")
	})

	t.Run("falls back to system temp when preferred dir is inaccessible", func(t *testing.T) {
		dir, err := MkTempDir("test-*", "/nonexistent-dir-that-does-not-exist")
		require.NoError(t, err, "MkTempDir failed")
		defer func() { _ = os.RemoveAll(dir) }()

		// Should have fallen back to system temp
		assert.NotContains(t, dir, "nonexistent", "should not have used nonexistent dir")
	})

	t.Run("falls back to msgvault home when system temp is unavailable", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("cannot make system temp dir unwritable on Windows")
		}

		// Create a restricted temp dir so os.MkdirTemp("", ...) fails
		restrictedTmp := t.TempDir()
		require.NoError(t, os.Chmod(restrictedTmp, 0o500), "chmod failed")
		t.Cleanup(func() { _ = os.Chmod(restrictedTmp, 0o700) })

		// Probe whether the restriction actually works (root and some ACL
		// configurations can still write to 0500 directories). t.TempDir()
		// cannot target a specific parent and fails the test on error, which
		// is exactly the condition this probe needs to observe.
		probe, probeErr := os.MkdirTemp(restrictedTmp, "probe-*") //nolint:usetesting // intentional: probing a restricted parent dir
		if probeErr == nil {
			_ = os.Remove(probe)
			t.Skip("chmod 0500 did not restrict writes (running as root or permissive ACLs)")
		}

		// Point TMPDIR to the restricted dir and MSGVAULT_HOME to a writable dir
		msgvaultHome := t.TempDir()
		t.Setenv("TMPDIR", restrictedTmp)
		t.Setenv("MSGVAULT_HOME", msgvaultHome)

		dir, err := MkTempDir("test-*")
		require.NoError(t, err, "MkTempDir failed")
		defer func() { _ = os.RemoveAll(dir) }()

		expectedBase := filepath.Join(msgvaultHome, "tmp")
		assert.True(t, strings.HasPrefix(dir, expectedBase), "temp dir %q not under fallback %q", dir, expectedBase)

		// Verify the tmp dir was created with restrictive permissions
		assertTempDirSecured(t, expectedBase)
		assertTempDirSecured(t, dir)
	})
}

func TestLoadBackslashErrorHint(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{
			name: "invalid escape (backslash G)",
			// \G is not a valid TOML escape → "invalid escape" error
			content: "[data]\ndata_dir = \"C:\\Games\\msgvault\"\n",
		},
		{
			name: "unicode escape (backslash U)",
			// \U is a TOML Unicode escape expecting 8 hex digits → "hexadecimal digits" error
			content: "[data]\ndata_dir = \"C:\\Users\\wesmc\\msgvault\"\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			tmpDir := t.TempDir()
			t.Setenv("MSGVAULT_HOME", tmpDir)

			configPath := filepath.Join(tmpDir, "config.toml")
			require.NoError(os.WriteFile(configPath, []byte(tt.content), 0o644), "failed to write config file")

			_, err := Load("", "")
			require.Error(err, "Load should fail on TOML backslash error")

			errMsg := err.Error()
			assert.Contains(errMsg, "hint:", "error should contain hint")
			assert.Contains(errMsg, "forward slashes", "error should mention forward slashes")
			assert.Contains(errMsg, "single quotes", "error should mention single quotes")
		})
	}
}

func TestLoadWithHomeDir(t *testing.T) {
	assert := assert.New(t)
	homeDir := t.TempDir()

	cfg, err := Load("", homeDir)
	require.NoError(t, err, "Load failed")

	assert.Equal(homeDir, cfg.HomeDir)
	assert.Equal(homeDir, cfg.Data.DataDir)

	// Derived paths should use the home directory
	expectedDB := filepath.Join(homeDir, "msgvault.db")
	assert.Equal(expectedDB, cfg.DatabaseDSN())
	expectedTokens := filepath.Join(homeDir, "tokens")
	assert.Equal(expectedTokens, cfg.TokensDir())
}

func TestLoadWithHomeDirReadsConfig(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	// --home should load config.toml from that directory
	homeDir := t.TempDir()
	configPath := filepath.Join(homeDir, "config.toml")
	configContent := `[sync]
rate_limit_qps = 42
`
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0o644), "failed to write config file")

	cfg, err := Load("", homeDir)
	require.NoError(err, "Load failed")

	assert.Equal(42, cfg.Sync.RateLimitQPS)
	assert.Equal(homeDir, cfg.HomeDir)
}

func TestLoadWithHomeDirExpandsTilde(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	home, err := os.UserHomeDir()
	require.NoError(err, "failed to get user home dir")

	cfg, err := Load("", "~/custom-data")
	require.NoError(err, "Load failed")

	expected := filepath.Join(home, "custom-data")
	assert.Equal(expected, cfg.HomeDir)
	assert.Equal(expected, cfg.Data.DataDir)
}

func TestLoadRelativeHomeIsAbsolute(t *testing.T) {
	t.Chdir(t.TempDir())
	wd, err := os.Getwd()
	require.NoError(t, err)
	want := filepath.Join(wd, "vault")
	require.NoError(t, os.Mkdir(want, 0o700))
	configPath := filepath.Join(want, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte("[sync]\nrate_limit_qps = 42\n"), 0o600))

	for _, tt := range []struct {
		name, env, config, home string
	}{
		{name: "MSGVAULT_HOME", env: "./vault"},
		{name: "--home", home: "./vault"},
		{name: "--config", config: "vault/config.toml"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			t.Setenv("MSGVAULT_HOME", tt.env)

			cfg, err := Load(tt.config, tt.home)
			require.NoError(t, err)

			assert.Equal(want, cfg.HomeDir)
			assert.Equal(want, cfg.Data.DataDir)
			assert.Equal(configPath, cfg.ConfigFilePath())
			assert.Equal(42, cfg.Sync.RateLimitQPS)
		})
	}
}

// TestLoadDeprecatedMCPEnabled verifies that old config files containing the
// removed mcp_enabled field still load successfully. BurntSushi/toml silently
// ignores unknown keys, so existing configs should not break after the field
// was removed from ServerConfig.
func TestLoadDeprecatedMCPEnabled(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("MSGVAULT_HOME", tmpDir)

	configContent := `
[server]
api_port = 9090
mcp_enabled = true
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(configContent), 0644), "WriteFile()")

	cfg, err := Load("", "")
	require.NoError(t, err, "Load() should succeed with deprecated mcp_enabled")

	assert.Equal(t, 9090, cfg.Server.APIPort)
}

func TestDataLooseAttachmentsConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[data]\nloose_attachments = true\n"), 0o600))

	cfg, err := Load(path, "")
	require.NoError(t, err)
	assert.True(t, cfg.Data.LooseAttachments)
}

func TestSaveAndLoad_RoundTrip(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()

	cfg := NewDefaultConfig()
	cfg.HomeDir = tmpDir
	cfg.OAuth.ClientSecrets = filepath.Join(tmpDir, "secrets.json")
	cfg.Sync.RateLimitQPS = 10
	cfg.Server.APIPort = 9090
	cfg.Server.APIKey = "my-server-key"
	cfg.Remote.URL = "http://nas:8080"
	cfg.Remote.APIKey = "my-remote-key"
	cfg.Remote.AllowInsecure = true
	cfg.Accounts = []AccountSchedule{
		{Email: "user@gmail.com", Schedule: "0 2 * * *", Enabled: true},
	}

	require.NoError(cfg.Save(), "Save()")

	// Load it back
	loaded, err := Load(cfg.ConfigFilePath(), "")
	require.NoError(err, "Load()")

	// Verify all fields survived the round trip
	assert.Equal(cfg.OAuth.ClientSecrets, loaded.OAuth.ClientSecrets)
	assert.Equal(10, loaded.Sync.RateLimitQPS)
	assert.Equal(9090, loaded.Server.APIPort)
	assert.Equal("my-server-key", loaded.Server.APIKey)
	assert.Equal("http://nas:8080", loaded.Remote.URL)
	assert.Equal("my-remote-key", loaded.Remote.APIKey)
	assert.True(loaded.Remote.AllowInsecure)
	require.Len(loaded.Accounts, 1)
	assert.Equal("user@gmail.com", loaded.Accounts[0].Email)
}

func TestServerDaemonAutoStartSurvivesSave(t *testing.T) {
	for _, tt := range []struct {
		name      string
		autoStart *bool
	}{
		{name: "false", autoStart: new(false)},
		{name: "unset", autoStart: nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			cfg := NewDefaultConfig()
			cfg.HomeDir = t.TempDir()
			cfg.Server.DaemonAutoStart = tt.autoStart
			require.NoError(cfg.Save(), "Save()")

			loaded, err := Load(cfg.ConfigFilePath(), "")
			require.NoError(err, "Load()")
			if tt.autoStart == nil {
				assert.Nil(loaded.Server.DaemonAutoStart)
				assert.True(loaded.Server.DaemonAutoStartEnabled())
				return
			}
			require.NotNil(loaded.Server.DaemonAutoStart)
			assert.False(*loaded.Server.DaemonAutoStart)
			assert.False(loaded.Server.DaemonAutoStartEnabled())
		})
	}
}

func TestConfigFileModeOnSave(t *testing.T) {
	tmpDir := t.TempDir()

	cfg := NewDefaultConfig()
	cfg.HomeDir = tmpDir
	cfg.Fastmail = []FastmailSource{{
		SourceID: 14,
		APIToken: "fm_test_file_mode",
	}}

	require.NoError(t, cfg.Save(), "Save()")

	info, err := os.Stat(cfg.ConfigFilePath())
	require.NoError(t, err, "Stat config")

	// The config may contain provider API tokens, so its Unix mode must be exact.
	// Windows doesn't support Unix file permissions.
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestSaveCreatesMissingCustomConfigDirectories(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	cfg := NewDefaultConfig()
	cfg.HomeDir = filepath.Join(root, "home")
	cfg.configPath = filepath.Join(root, "custom", "nested", "config.toml")

	require.NoError(cfg.Save())
	_, err := os.Stat(cfg.configPath)
	require.NoError(err)
}

func TestSave_TightensWeakPermissions(t *testing.T) {
	require := require.New(t)
	if runtime.GOOS == "windows" {
		t.Skip("Unix file permissions not supported on Windows")
	}

	tmpDir := t.TempDir()
	cfg := NewDefaultConfig()
	cfg.HomeDir = tmpDir

	// Pre-create config file with overly permissive mode
	path := cfg.ConfigFilePath()
	require.NoError(os.WriteFile(path, []byte(""), 0644), "WriteFile")

	require.NoError(cfg.Save(), "Save()")

	info, err := os.Stat(path)
	require.NoError(err, "Stat")
	assert.Zero(t, info.Mode().Perm()&0077, "Save should tighten perms: got %04o, want 0600", info.Mode().Perm())
}

func TestSave_FollowsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on Windows")
	}

	t.Run("absolute target", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		tmpDir := t.TempDir()
		targetDir := t.TempDir()
		targetPath := filepath.Join(targetDir, "actual-config.toml")
		linkPath := filepath.Join(tmpDir, "config.toml")

		require.NoError(os.Symlink(targetPath, linkPath), "Symlink")

		cfg := NewDefaultConfig()
		cfg.HomeDir = tmpDir
		cfg.Sync.RateLimitQPS = 77

		require.NoError(cfg.Save(), "Save()")

		linkTarget, err := os.Readlink(linkPath)
		require.NoError(err, "symlink was replaced")
		assert.Equal(targetPath, linkTarget)

		loaded, err := Load(targetPath, "")
		require.NoError(err, "Load target")
		assert.Equal(77, loaded.Sync.RateLimitQPS)
	})

	t.Run("relative target", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		tmpDir := t.TempDir()
		// Create subdir for the actual file
		subDir := filepath.Join(tmpDir, "real")
		require.NoError(os.Mkdir(subDir, 0700), "Mkdir")
		targetPath := filepath.Join(subDir, "config.toml")
		linkPath := filepath.Join(tmpDir, "config.toml")

		// Relative symlink: config.toml → real/config.toml
		require.NoError(os.Symlink("real/config.toml", linkPath), "Symlink")

		cfg := NewDefaultConfig()
		cfg.HomeDir = tmpDir
		cfg.Sync.RateLimitQPS = 88

		require.NoError(cfg.Save(), "Save()")

		// Symlink must still be intact
		linkTarget, err := os.Readlink(linkPath)
		require.NoError(err, "symlink was replaced")
		assert.Equal("real/config.toml", linkTarget)

		// Target file should contain the saved config
		loaded, err := Load(targetPath, "")
		require.NoError(err, "Load target")
		assert.Equal(88, loaded.Sync.RateLimitQPS)
	})
}

func TestSave_FailurePreservesExisting(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	if runtime.GOOS == "windows" {
		t.Skip("cannot make directory unwritable on Windows")
	}

	tmpDir := t.TempDir()

	// Save initial valid config
	cfg := NewDefaultConfig()
	cfg.HomeDir = tmpDir
	cfg.Sync.RateLimitQPS = 5
	require.NoError(cfg.Save(), "initial Save")

	// Read back original content
	originalBytes, err := os.ReadFile(cfg.ConfigFilePath())
	require.NoError(err, "ReadFile")

	// Make directory unwritable so CreateTemp fails
	require.NoError(os.Chmod(tmpDir, 0500), "Chmod")
	t.Cleanup(func() { _ = os.Chmod(tmpDir, 0700) })

	// Probe whether the restriction actually works
	probe, probeErr := os.CreateTemp(tmpDir, "probe-*")
	if probeErr == nil {
		_ = probe.Close()
		_ = os.Remove(probe.Name())
		t.Skip("chmod 0500 did not restrict writes (running as root)")
	}

	// Save should fail
	cfg.Sync.RateLimitQPS = 99
	require.Error(cfg.Save(), "Save should fail when directory is unwritable")

	// Restore permissions to verify state
	require.NoError(os.Chmod(tmpDir, 0700), "Chmod restore")

	// Original config should be intact
	currentBytes, err := os.ReadFile(cfg.ConfigFilePath())
	require.NoError(err, "ReadFile")
	assert.Equal(string(originalBytes), string(currentBytes), "config file was corrupted after failed Save")

	// No temp files should be left behind
	entries, err := os.ReadDir(tmpDir)
	require.NoError(err, "ReadDir")
	for _, e := range entries {
		assert.False(strings.HasPrefix(e.Name(), ".config-"), "leftover temp file: %s", e.Name())
	}
}

func TestSave_OverwritesExisting(t *testing.T) {
	require := require.New(t)
	tmpDir := t.TempDir()

	// Save initial config
	cfg := NewDefaultConfig()
	cfg.HomeDir = tmpDir
	cfg.Sync.RateLimitQPS = 5
	require.NoError(cfg.Save(), "first Save()")

	// Update and save again
	cfg.Sync.RateLimitQPS = 42
	require.NoError(cfg.Save(), "second Save()")

	// Load and verify the update took effect
	loaded, err := Load(cfg.ConfigFilePath(), "")
	require.NoError(err, "Load()")
	assert.Equal(t, 42, loaded.Sync.RateLimitQPS)
}

func TestOAuthConfig_CredentialsFor(t *testing.T) {
	tests := []struct {
		name        string
		config      OAuthConfig
		appName     string
		want        string
		wantCommand []string
		wantErr     bool
	}{
		{name: "default command", config: OAuthConfig{ClientSecretsCommand: []string{"secret-store", "literal $HOME; value"}}, wantCommand: []string{"secret-store", "literal $HOME; value"}},
		{name: "named command", config: OAuthConfig{Apps: map[string]OAuthApp{"work": {ClientSecretsCommand: []string{"secret-store", "work"}}}}, appName: "work", wantCommand: []string{"secret-store", "work"}},
		{
			name:    "empty name returns default",
			config:  OAuthConfig{ClientSecrets: "/path/to/default.json"},
			appName: "",
			want:    "/path/to/default.json",
		},
		{
			name:    "empty name with no default returns error",
			config:  OAuthConfig{},
			appName: "",
			wantErr: true,
		},
		{
			name: "named app returns its path",
			config: OAuthConfig{
				ClientSecrets: "/path/to/default.json",
				Apps: map[string]OAuthApp{
					"acme": {ClientSecrets: "/path/to/acme.json"},
				},
			},
			appName: "acme",
			want:    "/path/to/acme.json",
		},
		{
			name: "named app not found returns error",
			config: OAuthConfig{
				ClientSecrets: "/path/to/default.json",
				Apps: map[string]OAuthApp{
					"acme": {ClientSecrets: "/path/to/acme.json"},
				},
			},
			appName: "missing",
			wantErr: true,
		},
		{
			name: "named app with empty path returns error",
			config: OAuthConfig{
				Apps: map[string]OAuthApp{
					"acme": {ClientSecrets: ""},
				},
			},
			appName: "acme",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			got, err := tt.config.CredentialsFor(tt.appName)
			if tt.wantErr {
				assert.Error(err, "CredentialsFor(%q)", tt.appName)
				return
			}
			require.NoError(err, "CredentialsFor(%q)", tt.appName)
			assert.Equal(tt.want, got.ClientSecrets, "CredentialsFor(%q)", tt.appName)
			assert.Equal(tt.wantCommand, got.ClientSecretsCommand, "CredentialsFor(%q)", tt.appName)
		})
	}
}

func TestOAuthConfig_ServiceAccountKeyFor(t *testing.T) {
	cfg := OAuthConfig{
		ServiceAccountKey: "/keys/default.json",
		Apps: map[string]OAuthApp{
			"workspace": {ServiceAccountKey: "/keys/workspace.json"},
			"oauth":     {ClientSecrets: "/secrets/oauth.json"},
		},
	}

	tests := []struct {
		name    string
		appName string
		want    string
	}{
		{"default", "", "/keys/default.json"},
		{"named app", "workspace", "/keys/workspace.json"},
		{"named app without service account", "oauth", ""},
		{"missing app", "missing", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, cfg.ServiceAccountKeyFor(tt.appName), "ServiceAccountKeyFor(%q)", tt.appName)
		})
	}
}

func TestOAuthConfig_HasAnyConfig(t *testing.T) {
	tests := []struct {
		name   string
		config OAuthConfig
		want   bool
	}{
		{
			name:   "empty config",
			config: OAuthConfig{},
			want:   false,
		},
		{
			name:   "default only",
			config: OAuthConfig{ClientSecrets: "/path/to/default.json"},
			want:   true,
		},
		{
			name: "named app only",
			config: OAuthConfig{
				Apps: map[string]OAuthApp{
					"acme": {ClientSecrets: "/path/to/acme.json"},
				},
			},
			want: true,
		},
		{
			name: "named app with empty path",
			config: OAuthConfig{
				Apps: map[string]OAuthApp{
					"acme": {ClientSecrets: ""},
				},
			},
			want: false,
		},
		{
			name:   "default service account only",
			config: OAuthConfig{ServiceAccountKey: "/path/to/service-account.json"},
			want:   true,
		},
		{
			name: "named service account only",
			config: OAuthConfig{
				Apps: map[string]OAuthApp{
					"workspace": {ServiceAccountKey: "/path/to/workspace.json"},
				},
			},
			want: true,
		},
		{
			name: "mixed oauth and service account",
			config: OAuthConfig{
				ClientSecrets: "/path/to/default.json",
				Apps: map[string]OAuthApp{
					"workspace": {ServiceAccountKey: "/path/to/workspace.json"},
				},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.config.HasAnyConfig())
		})
	}
}

func TestLoadWithNamedOAuthApps(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	t.Setenv("MSGVAULT_HOME", tmpDir)

	configContent := `
[oauth]
client_secrets = "~/secrets/default.json"

[oauth.apps.acme]
client_secrets = "~/secrets/acme.json"

[oauth.apps.personal]
client_secrets = "/absolute/personal.json"
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0644), "WriteFile")

	cfg, err := Load("", "")
	require.NoError(err, "Load()")

	home, err := os.UserHomeDir()
	require.NoError(err, "UserHomeDir")

	// Default should be expanded
	expectedDefault := filepath.Join(home, "secrets/default.json")
	assert.Equal(expectedDefault, cfg.OAuth.ClientSecrets)

	// Named apps should be expanded
	expectedAcme := filepath.Join(home, "secrets/acme.json")
	acme, ok := cfg.OAuth.Apps["acme"]
	require.True(ok, "Apps[acme] not found")
	assert.Equal(expectedAcme, acme.ClientSecrets)

	// Absolute paths should be unchanged
	personal, ok := cfg.OAuth.Apps["personal"]
	require.True(ok, "Apps[personal] not found")
	assert.Equal("/absolute/personal.json", personal.ClientSecrets)

	// HasAnyConfig should be true
	assert.True(cfg.OAuth.HasAnyConfig())
}

func TestLoadExpandsVectorDBPath(t *testing.T) {
	require := require.New(t)
	home, err := os.UserHomeDir()
	require.NoError(err, "UserHomeDir")

	tmpDir := t.TempDir()
	t.Setenv("MSGVAULT_HOME", tmpDir)

	configContent := `
[vector]
enabled = true
db_path = "~/custom/vectors.db"

[vector.embeddings]
endpoint = "http://localhost:8080/v1"
model = "nomic-embed-text-v1.5"
dimension = 768
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0o644), "WriteFile")

	cfg, err := Load("", "")
	require.NoError(err, "Load")

	expected := filepath.Join(home, "custom/vectors.db")
	assert.Equal(t, expected, cfg.Vector.DBPath)
}

func TestLoadResolvesRelativeVectorDBPath(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")

	configContent := `
[vector]
enabled = true
db_path = "sub/vectors.db"

[vector.embeddings]
endpoint = "http://localhost:8080/v1"
model = "nomic-embed-text-v1.5"
dimension = 768
`
	require.NoError(t, os.WriteFile(configPath, []byte(configContent), 0o644), "WriteFile")

	cfg, err := Load(configPath, "")
	require.NoError(t, err, "Load")

	expected := filepath.Join(tmpDir, "sub/vectors.db")
	assert.Equal(t, expected, cfg.Vector.DBPath)
}

// TestLoadReappliesVectorDefaults verifies that a zero-valued numeric
// field in the TOML file (e.g. max_retries = 0) gets normalized back to
// the documented default so users cannot accidentally disable retries or
// timeouts. Preprocess booleans use pointer semantics and are exempt
// from this re-defaulting.
func TestLoadReappliesVectorDefaults(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")

	configContent := `
[vector]
enabled = true

[vector.embeddings]
endpoint = "http://localhost:8080/v1"
model = "nomic-embed-text"
dimension = 768
max_retries = 0
timeout = "0s"

[vector.preprocess]
strip_signatures = false
`
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0o644), "WriteFile")

	cfg, err := Load(configPath, "")
	require.NoError(err, "Load")

	assert.Equal(3, cfg.Vector.Embeddings.MaxRetries, "MaxRetries should re-default from explicit 0")
	// NOTE: TOML "0s" currently decodes to time.Duration(0); post-decode
	// ApplyDefaults lifts it back to 30s to avoid a hang.
	assert.Positive(cfg.Vector.Embeddings.Timeout, "Timeout should re-default from explicit 0s")
	// Explicit false in the TOML file must survive.
	assert.False(cfg.Vector.Preprocess.StripSignaturesEnabled(), "StripSignaturesEnabled() should be false (user explicitly set)")
	// Omitted sibling stays at default true.
	assert.True(cfg.Vector.Preprocess.StripQuotesEnabled(), "StripQuotesEnabled() should be true (unset → default)")
}

func TestLoadEmbeddingTransportDefaults(t *testing.T) {
	for _, tc := range []struct {
		name, settings string
		batch          int
		timeout        time.Duration
	}{
		{"local", "local_only = true", 8, 5 * time.Minute},
		{"remote", `endpoint = "https://example.com/v1"`, 32, 30 * time.Second},
		{"local overrides", "local_only = true\nbatch_size = 17\ntimeout = \"45s\"", 17, 45 * time.Second},
		{"local batch override", "local_only = true\nbatch_size = 32", 32, 5 * time.Minute},
		{"local timeout override", "local_only = true\ntimeout = \"30s\"", 8, 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte("[vector.embeddings]\n"+tc.settings+"\n"), 0o600))
			cfg, err := Load(path, "")
			require.NoError(t, err)
			assert.Equal(t, []any{tc.batch, tc.timeout}, []any{cfg.Vector.Embeddings.BatchSize, cfg.Vector.Embeddings.Timeout})
		})
	}
}

func TestLoadAllowsIndependentMultimodalVectorLane(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(`
[vector]
enabled = false

[vector.multimodal]
enabled = true
include_images = false
include_video = true

[vector.multimodal.scope]
message_types = ["MMS", "beeper", "mms"]
`), 0o600))

	cfg, err := Load(configPath, "")
	require.NoError(err)
	assert.False(cfg.Vector.Enabled)
	assert.True(cfg.Vector.AnyLaneEnabled())
	assert.False(cfg.Vector.Multimodal.ImagesEnabled())
	assert.True(cfg.Vector.Multimodal.VideoEnabled())
	assert.Equal([]string{"beeper", "mms"},
		cfg.Vector.Multimodal.Scope.BuildScope().MessageTypes)
}

func TestLoadMultimodalSectionPresence(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		configured    bool
	}{
		{"absent", "", false},
		{"present", "[vector.multimodal]\nenabled = false\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
			cfg, err := Load(path, "")
			require.NoError(t, err)
			assert.Equal(t, tc.configured, cfg.MultimodalConfigured)
		})
	}
}

func TestLoadVectorEnabledPresence(t *testing.T) {
	for _, tc := range []struct {
		name, content                        string
		missingFile                          bool
		wantEnabled, wantSet, wantExplicitly bool
	}{
		{name: "missing file", missingFile: true},
		{name: "empty file"},
		{name: "vector table without enabled", content: "[vector]\nbackend = \"sqlite-vec\"\n"},
		{name: "multimodal disabled leaves vector enabled unset", content: "[vector.multimodal]\nenabled = false\n"},
		{name: "explicit false", content: "[vector]\nenabled = false\n", wantSet: true, wantExplicitly: true},
		{name: "mixed-case false", content: "[vector]\nEnabled = false\n", wantSet: true, wantExplicitly: true},
		{name: "mixed-case table and key false", content: "[Vector]\nEnabled = false\n", wantSet: true, wantExplicitly: true},
		{name: "dotted explicit false", content: "vector.enabled = false\n", wantSet: true, wantExplicitly: true},
		{name: "dotted mixed-case false", content: "Vector.Enabled = false\n", wantSet: true, wantExplicitly: true},
		{name: "explicit true", content: "[vector]\nenabled = true\n[vector.embeddings]\nendpoint = \"http://127.0.0.1:11434/v1\"\nmodel = \"test-model\"\ndimension = 384\n", wantEnabled: true, wantSet: true},
		{name: "mixed-case true", content: "[vector]\nEnabled = true\n[vector.embeddings]\nendpoint = \"http://127.0.0.1:11434/v1\"\nmodel = \"test-model\"\ndimension = 384\n", wantEnabled: true, wantSet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			var cfg *Config
			var err error
			if tc.missingFile {
				cfg, err = Load("", dir)
			} else {
				path := filepath.Join(dir, "config.toml")
				require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
				cfg, err = Load(path, "")
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantEnabled, cfg.Vector.Enabled)
			assert.Equal(t, tc.wantSet, cfg.Vector.EnabledSet)
			assert.Equal(t, tc.wantExplicitly, cfg.Vector.ExplicitlyDisabled())
		})
	}
}

func TestLoadRejectsInvalidEnabledMultimodalConfig(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
[vector.multimodal]
enabled = true
dimension = 768
`), 0o600))

	_, err := Load(configPath, "")
	require.Error(t, err)
	assert.ErrorContains(t, err, "vector.multimodal.dimension")
}

func TestLoadWithNamedOAuthApps_RelativePaths(t *testing.T) {
	require := require.New(t)
	tmpDir := t.TempDir()

	configContent := `
[oauth.apps.acme]
client_secrets = "secrets/acme.json"
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0644), "WriteFile")

	// Use explicit --config so relative paths resolve against config dir
	cfg, err := Load(configPath, "")
	require.NoError(err, "Load()")

	expectedAcme := filepath.Join(tmpDir, "secrets/acme.json")
	acme, ok := cfg.OAuth.Apps["acme"]
	require.True(ok, "Apps[acme] not found")
	assert.Equal(t, expectedAcme, acme.ClientSecrets)
}

func TestLoadWithServiceAccountKeysExpandsPaths(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	home, err := os.UserHomeDir()
	require.NoError(err, "UserHomeDir")

	tmpDir := t.TempDir()
	t.Setenv("MSGVAULT_HOME", tmpDir)

	configContent := `
[oauth]
service_account_key = "~/keys/default-service-account.json"

[oauth.apps.workspace]
service_account_key = "~/keys/workspace-service-account.json"
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0644), "WriteFile")

	cfg, err := Load("", "")
	require.NoError(err, "Load()")

	expectedDefault := filepath.Join(home, "keys/default-service-account.json")
	assert.Equal(expectedDefault, cfg.OAuth.ServiceAccountKey)

	expectedWorkspace := filepath.Join(home, "keys/workspace-service-account.json")
	workspace := cfg.OAuth.Apps["workspace"]
	assert.Equal(expectedWorkspace, workspace.ServiceAccountKey)
}

func TestLoadWithServiceAccountKeysResolvesRelativePaths(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()

	configContent := `
[oauth]
service_account_key = "keys/default-service-account.json"

[oauth.apps.workspace]
service_account_key = "keys/workspace-service-account.json"
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0644), "WriteFile")

	cfg, err := Load(configPath, "")
	require.NoError(err, "Load()")

	expectedDefault := filepath.Join(tmpDir, "keys/default-service-account.json")
	assert.Equal(expectedDefault, cfg.OAuth.ServiceAccountKey)

	expectedWorkspace := filepath.Join(tmpDir, "keys/workspace-service-account.json")
	workspace := cfg.OAuth.Apps["workspace"]
	assert.Equal(expectedWorkspace, workspace.ServiceAccountKey)
}

func TestLoadNamedAppsOnly_NoDefault(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	t.Setenv("MSGVAULT_HOME", tmpDir)

	configContent := `
[oauth.apps.acme]
client_secrets = "/path/to/acme.json"
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0644), "WriteFile")

	cfg, err := Load("", "")
	require.NoError(err, "Load()")

	// Default should be empty
	assert.Empty(cfg.OAuth.ClientSecrets)

	// HasAnyConfig should still be true
	assert.True(cfg.OAuth.HasAnyConfig())

	// CredentialsFor("") should fail
	_, err = cfg.OAuth.CredentialsFor("")
	require.Error(err, "CredentialsFor(\"\") should error with no default")

	// CredentialsFor("acme") should work
	path, err := cfg.OAuth.CredentialsFor("acme")
	require.NoError(err, "CredentialsFor(acme)")
	assert.Equal("/path/to/acme.json", path.ClientSecrets)
}

func TestSave_AllowInsecureRoundTrip(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()

	// Save with AllowInsecure = false (default)
	cfg := NewDefaultConfig()
	cfg.HomeDir = tmpDir
	cfg.Remote.URL = "https://nas:8080"
	cfg.Remote.APIKey = "key"
	require.NoError(cfg.Save(), "Save()")

	loaded, err := Load(cfg.ConfigFilePath(), "")
	require.NoError(err, "Load()")
	assert.False(loaded.Remote.AllowInsecure, "AllowInsecure should be false when not set")

	// Now save with AllowInsecure = true
	cfg.Remote.AllowInsecure = true
	require.NoError(cfg.Save(), "Save()")

	loaded, err = Load(cfg.ConfigFilePath(), "")
	require.NoError(err, "Load()")
	assert.True(loaded.Remote.AllowInsecure, "AllowInsecure should be true after saving with true")
}

func TestMicrosoftConfig(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	configContent := `
[microsoft]
client_id = "test-client-id-123"
tenant_id = "my-tenant"
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0644))

	cfg, err := Load(configPath, tmpDir)
	require.NoError(err)
	assert.Equal("test-client-id-123", cfg.Microsoft.ClientID)
	assert.Equal("my-tenant", cfg.Microsoft.TenantID)
}

func TestMicrosoftConfig_DefaultTenant(t *testing.T) {
	cfg := NewDefaultConfig()
	assert.Equal(t, "common", cfg.Microsoft.EffectiveTenantID())
}

func TestDatabasePath(t *testing.T) {
	t.Run("plain filesystem path passes through", func(t *testing.T) {
		cfg := &Config{}
		cfg.Data.DataDir = "/tmp/data"
		got, err := cfg.DatabasePath()
		require.NoError(t, err, "DatabasePath")
		want := filepath.Join("/tmp/data", "msgvault.db")
		assert.Equal(t, want, got)
	})

	t.Run("file: URI is stripped", func(t *testing.T) {
		cfg := &Config{}
		cfg.Data.DatabaseURL = "file:/var/lib/msgvault.db"
		got, err := cfg.DatabasePath()
		require.NoError(t, err, "DatabasePath")
		assert.Equal(t, filepath.FromSlash("/var/lib/msgvault.db"), got)
	})

	t.Run("file: URI with query string drops query", func(t *testing.T) {
		cfg := &Config{}
		cfg.Data.DatabaseURL = "file:/var/lib/msgvault.db?_journal_mode=WAL&_busy_timeout=5000"
		got, err := cfg.DatabasePath()
		require.NoError(t, err, "DatabasePath")
		assert.Equal(t, filepath.FromSlash("/var/lib/msgvault.db"), got)
	})

	t.Run("file: URI decodes percent-encoded path", func(t *testing.T) {
		cfg := &Config{}
		cfg.Data.DatabaseURL = "file:/var/lib/my%20vault.db"
		got, err := cfg.DatabasePath()
		require.NoError(t, err, "DatabasePath")
		assert.Equal(t, filepath.FromSlash("/var/lib/my vault.db"), got)
	})

	t.Run("file: URI relative path (Opaque)", func(t *testing.T) {
		// SQLite accepts file:rel/path; url.Parse routes that into u.Opaque.
		cfg := &Config{}
		cfg.Data.DatabaseURL = "file:msgvault.db"
		got, err := cfg.DatabasePath()
		require.NoError(t, err, "DatabasePath")
		assert.Equal(t, "msgvault.db", got)
	})

	t.Run("file: URI relative path with percent-encoding (Opaque)", func(t *testing.T) {
		// url.Parse decodes percent-encoding for u.Path but not u.Opaque,
		// so DatabasePath has to PathUnescape the relative-form bytes
		// itself. Without that, "file:my%20vault.db" never matches the
		// on-disk filename "my vault.db" and backups break.
		cfg := &Config{}
		cfg.Data.DatabaseURL = "file:my%20vault.db"
		got, err := cfg.DatabasePath()
		require.NoError(t, err, "DatabasePath")
		assert.Equal(t, "my vault.db", got)
	})

	t.Run("net/url Windows path form", func(t *testing.T) {
		cfg := &Config{}
		cfg.Data.DatabaseURL = `file://C:%5CUsers%5Crunner%5Cmsgvault.db`
		got, err := cfg.DatabasePath()
		require.NoError(t, err, "DatabasePath")
		assert.Equal(t, `C:\Users\runner\msgvault.db`, got)
	})

	t.Run("postgres:// is rejected", func(t *testing.T) {
		cfg := &Config{}
		cfg.Data.DatabaseURL = "postgres://user@host:5432/db"
		_, err := cfg.DatabasePath()
		require.Error(t, err, "DatabasePath: expected error for non-file DSN")
	})

	t.Run("empty file: URI is rejected", func(t *testing.T) {
		cfg := &Config{}
		cfg.Data.DatabaseURL = "file:"
		_, err := cfg.DatabasePath()
		require.Error(t, err, "DatabasePath: expected error for empty file: URI")
	})
}

func TestDatabaseLabelHidesCredentials(t *testing.T) {
	for dsn, want := range map[string]string{
		"/data/msgvault.db":        "/data/msgvault.db",
		"file:/data/my%20db?x=1":   "file:/data/my%20db?x=1",
		"file:///data/msgvault.db": "file:///data/msgvault.db",
		"postgres://user:synthetic-password@db.example.test:5432/mail":            "postgres://db.example.test:5432/mail",
		"postgresql://db.example.test/mail?user=user&password=synthetic-password": "postgresql://db.example.test/mail",
		"postgres://user:synthetic-password%zz@db.example.test/mail":              "postgres://<redacted>",
	} {
		cfg := &Config{}
		cfg.Data.DatabaseURL = dsn
		assert.Equal(t, want, cfg.DatabaseLabel())
		_, err := cfg.DatabasePath()
		if strings.HasPrefix(dsn, "postgres") {
			require.ErrorContains(t, err, want)
			assert.NotContains(t, err.Error(), "synthetic-password")
		}
	}
}

func TestLoadWithBackupConfig(t *testing.T) {
	tests := []struct {
		name            string
		configContent   string
		wantErrContains string
		wantRepo        string
		wantZstdLevel   int
	}{
		{
			name:          "valid empty",
			configContent: "",
			wantRepo:      "",
			wantZstdLevel: 0,
		},
		{
			// {{REPO}} is substituted with a platform-absolute path at run
			// time: a Unix-style "/mnt/..." literal is not absolute on
			// Windows and would be resolved relative to the home directory.
			name: "valid populated",
			configContent: `
[backup]
repo = "{{REPO}}"
zstd_level = 9
`,
			wantRepo:      "{{REPO}}",
			wantZstdLevel: 9,
		},
		{
			name: "invalid zstd level",
			configContent: `
[backup]
zstd_level = 20
`,
			wantErrContains: "invalid [backup] zstd_level",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, "config.toml")
			// Forward slashes keep the path TOML-safe on every platform.
			absRepo := filepath.ToSlash(filepath.Join(tmpDir, "backups", "msgvault"))
			content := strings.ReplaceAll(tt.configContent, "{{REPO}}", absRepo)
			require.NoError(os.WriteFile(configPath, []byte(content), 0o644), "WriteFile()")

			cfg, err := Load(configPath, "")

			if tt.wantErrContains != "" {
				require.Error(err, "Load()")
				assert.Contains(err.Error(), tt.wantErrContains)
				return
			}
			require.NoError(err, "Load()")
			assert.Equal(strings.ReplaceAll(tt.wantRepo, "{{REPO}}", absRepo), cfg.Backup.Repo)
			assert.Equal(tt.wantZstdLevel, cfg.Backup.ZstdLevel)
		})
	}
}

// TestLoadExpandsBackupRepoTilde pins the fix adding [backup] repo to the
// same tilde-expansion pass every other configured path gets (mirrors
// TestLoadExpandsVectorDBPath). Before the fix, repo = "~/backups" stayed
// literal instead of resolving to the user's home directory.
func TestLoadExpandsSynctechSMSSourcePathTilde(t *testing.T) {
	require := require.New(t)

	home, err := os.UserHomeDir()
	require.NoError(err)
	configPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(`
[[synctech_sms.sources]]
name = "phone"
path = "~/sms"
`), 0o600))

	cfg, err := Load(configPath, "")
	require.NoError(err)
	require.Len(cfg.SynctechSMS.Sources, 1)
	assert.Equal(t, filepath.Join(home, "sms"), cfg.SynctechSMS.Sources[0].Path)
}

func TestLoadExpandsBackupRepoTilde(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	home, err := os.UserHomeDir()
	require.NoError(err, "UserHomeDir")

	tmpDir := t.TempDir()
	t.Setenv("MSGVAULT_HOME", tmpDir)

	configContent := `
[backup]
repo = "~/backups"
`
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0o644), "WriteFile")

	cfg, err := Load("", "")
	require.NoError(err, "Load")

	expected := filepath.Join(home, "backups")
	assert.Equal(expected, cfg.Backup.Repo)
}

// TestLoadResolvesRelativeBackupRepo pins the fix adding [backup] repo to
// the same explicit-config resolveRelative pass every other configured path
// gets (mirrors TestLoadResolvesRelativeVectorDBPath). Before the fix,
// repo = "backups" resolved against the process's working directory instead
// of the config file's directory.
func TestLoadResolvesRelativeBackupRepo(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")

	configContent := `
[backup]
repo = "backups"
`
	require.NoError(os.WriteFile(configPath, []byte(configContent), 0o644), "WriteFile")

	cfg, err := Load(configPath, "")
	require.NoError(err, "Load")

	expected := filepath.Join(tmpDir, "backups")
	assert.Equal(expected, cfg.Backup.Repo)
}

func TestLoadResolvesDatabaseURL(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err, "UserHomeDir")
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "config.toml")
	absolutePath := filepath.Join(t.TempDir(), "m.db")
	t.Setenv("MSGVAULT_HOME", configDir)

	tests := []struct {
		name string
		url  string
		want string
	}{
		{"tilde path", "~/db/m.db", filepath.Join(home, "db", "m.db")},
		{"relative path", "db/m.db", filepath.Join(configDir, "db", "m.db")},
		{"bare file name", "m.db", filepath.Join(configDir, "m.db")},
		{"file name with equals sign", "archive=work.db", filepath.Join(configDir, "archive=work.db")},
		{"path with SQLite options", "db/m.db?_busy_timeout=120000", filepath.Join(configDir, "db", "m.db?_busy_timeout=120000")},
		{"absolute path", absolutePath, absolutePath},
		{"postgres URL", "postgres://user@host:5432/db?sslmode=require", "postgres://user@host:5432/db?sslmode=require"},
		{"postgresql URL", "postgresql://user@host/db", "postgresql://user@host/db"},
		{"in-memory database", ":memory:", ":memory:"},
		{"absolute file URI", "file:/var/lib/m.db?_busy_timeout=120000", "file:/var/lib/m.db?_busy_timeout=120000"},
		{"relative file URI", "file:m.db", "file:m.db"},
	}
	otherHome := t.TempDir()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := fmt.Sprintf("[data]\ndata_dir = %q\ndatabase_url = %q\n", t.TempDir(), tt.url)
			require.NoError(t, os.WriteFile(configPath, []byte(content), 0o600), "WriteFile")

			// Default config, --config, and --config with a different --home
			// must all open the same archive.
			cases := []struct {
				path    string
				homeDir string
			}{
				{"", ""},
				{configPath, ""},
				{configPath, otherHome},
			}
			for _, c := range cases {
				cfg, err := Load(c.path, c.homeDir)
				require.NoError(t, err, "Load(%q, %q)", c.path, c.homeDir)
				assert.Equal(t, tt.want, cfg.DatabaseDSN(), "Load(%q, %q)", c.path, c.homeDir)
			}
		})
	}

	t.Run("relative config path stays stable across save and reload", func(t *testing.T) {
		workDir := t.TempDir()
		relDir := filepath.Join(workDir, "conf")
		require.NoError(t, os.MkdirAll(relDir, 0o700))
		relConfig := filepath.Join("conf", "config.toml")
		require.NoError(t, os.WriteFile(filepath.Join(relDir, "config.toml"), []byte("[data]\ndatabase_url = \"m.db\"\n"), 0o600))
		t.Chdir(workDir)

		want := filepath.Join(relDir, "m.db")
		cfg, err := Load(relConfig, "")
		require.NoError(t, err)
		assert.Equal(t, want, cfg.DatabaseDSN())

		require.NoError(t, cfg.Save())
		reloaded, err := Load(relConfig, "")
		require.NoError(t, err)
		assert.Equal(t, want, reloaded.DatabaseDSN())
	})
}

func TestLoadNormalizesMultimodalCapabilitiesFile(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.toml")
	require.NoError(os.WriteFile(configPath, []byte(`
[vector.multimodal]
capabilities_file = "manifests/voyage.json"
`), 0o600))

	// With --config, relative paths resolve against the config directory so
	// the manifest does not depend on the daemon's working directory.
	cfg, err := Load(configPath, "")
	require.NoError(err)
	assert.Equal(filepath.Join(tmpDir, "manifests/voyage.json"),
		cfg.Vector.Multimodal.CapabilitiesFile)
}

// Agent access requires an effective owner key when starting the server.
func TestAgentAccessRequiresAPIKey(t *testing.T) {
	t.Run("agent_access without api_key rejected", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		configPath := filepath.Join(t.TempDir(), "config.toml")
		require.NoError(os.WriteFile(configPath, []byte(`
[server]
agent_access = true
`), 0o600))
		cfg, err := Load(configPath, "")
		require.NoError(err, "loading configuration must not prepare credentials")
		err = cfg.PrepareServerKey()
		require.Error(err)
		assert.Contains(err.Error(), "agent_access")
	})

	t.Run("agent_access with api_key accepted", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		configPath := filepath.Join(t.TempDir(), "config.toml")
		require.NoError(os.WriteFile(configPath, []byte(`
[server]
agent_access = true
api_key = "owner-secret"
`), 0o600))
		cfg, err := Load(configPath, "")
		require.NoError(err)
		assert.True(cfg.Server.AgentAccess)
		assert.NoError(cfg.PrepareServerKey())
	})

	t.Run("agent_access false without api_key accepted", func(t *testing.T) {
		cfg := NewDefaultConfig()
		assert.False(t, cfg.Server.AgentAccess)
	})
}

func TestLoadIMAPSkipFoldersRejectsBlank(t *testing.T) {
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	content := `[sync]
imap_skip_folders = { "imap://user@example.com" = ["Trash", " \t "] }
`
	require.NoError(os.WriteFile(path, []byte(content), 0o600))
	_, err := Load(path, "")
	require.ErrorContains(err, `sync.imap_skip_folders["imap://user@example.com"] contains a blank folder name`)
	cfg, err := LoadClientWithOverrides(path, "", RuntimeOverrides{})
	require.NoError(err)
	require.ErrorContains(cfg.DaemonConfigError(), "contains a blank folder name")
}

func TestLoadTrustedIMAPSentMailboxesPerSource(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	configPath := filepath.Join(t.TempDir(), "config.toml")
	content := `[sync]
trusted_imap_sent_mailboxes = { "imaps://alice@example.com@imap.example.com:993" = ["Gesendete Elemente", "Sent Items"] }
`
	require.NoError(os.WriteFile(configPath, []byte(content), 0o600))

	cfg, err := Load(configPath, "")
	require.NoError(err)
	require.Len(cfg.Sync.TrustedIMAPSentMailboxes, 1)
	assert.Equal(
		[]string{"Gesendete Elemente", "Sent Items"},
		cfg.Sync.TrustedIMAPSentMailboxes["imaps://alice@example.com@imap.example.com:993"])
	assert.Empty(
		cfg.Sync.TrustedIMAPSentMailboxes["imaps://bob@example.com@imap.example.com:993"],
		"a same-named mailbox in another account gains no trust")

	emptyPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(os.WriteFile(emptyPath, []byte(""), 0o600))
	cfg, err = Load(emptyPath, "")
	require.NoError(err)
	assert.Empty(cfg.Sync.TrustedIMAPSentMailboxes,
		"unconfigured archives carry no explicit Sent-folder trust")
}

func TestLoadAppleImportPaths(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	for _, tc := range []struct{ name, path string }{
		{name: "relative", path: "apple/chat.db"},
		{name: "tilde", path: "~/apple/chat.db"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			content := fmt.Sprintf("[[whatsapp_apple]]\nname = 'personal'\nenabled = true\nphone = '+15550000000'\nschedule = '*/10 * * * *'\npath = '%s'\n[imessage]\ndb_path = '%s'\n", tc.path, tc.path)
			require.NoError(os.WriteFile(path, []byte(content), 0o600))
			cfg, err := Load(path, "")
			require.NoError(err)
			wantPath := filepath.Join(dir, "apple/chat.db")
			if strings.HasPrefix(tc.path, "~/") {
				wantPath = filepath.Join(home, "apple/chat.db")
			}
			assert.Equal(wantPath, cfg.IMessage.DBPath)
			assert.Equal(wantPath, cfg.WhatsAppApple[0].Path)
		})
	}
}

func TestLoadApplePhonePrefix(t *testing.T) {
	for _, tc := range []struct {
		name      string
		content   string
		wantError string
	}{
		{name: "requires plus", content: "[[whatsapp_apple]]\nenabled = true\nphone = '15550000000'\n", wantError: "whatsapp_apple[0].phone must start with +"},
		{name: "disabled without phone", content: "[[whatsapp_apple]]\nenabled = false\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(os.WriteFile(path, []byte(tc.content), 0600))
			cfg, err := Load(path, "")
			if tc.wantError != "" {
				require.ErrorContains(err, tc.wantError)
			} else {
				require.NoError(err)
				require.NoError(cfg.DaemonConfigError())
				return
			}
			cfg, err = LoadClientWithOverrides(path, "", RuntimeOverrides{})
			require.NoError(err)
			require.ErrorContains(cfg.DaemonConfigError(), tc.wantError)
		})
	}
}

func TestRemovedDocumentConfigGuidesMigration(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	warnedRemovedDocuments.Store(false)
	t.Cleanup(func() { warnedRemovedDocuments.Store(false) })
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(os.WriteFile(path, []byte("[attachments.documents]\nenabled = true\nmodel = 'retired'\n"), 0o600))
	cfg, err := Load(path, "")
	require.NoError(err)
	require.NotNil(cfg)
	snapshot, err := ReadConfigFile(path)
	require.NoError(err)
	reloaded, err := cfg.ReloadConfigFile(snapshot)
	require.NoError(err)
	require.NotNil(reloaded)
	assert.Contains(logs.String(), "level=WARN")
	assert.Contains(logs.String(), "[attachments.documents] was removed; delete it and set [integrations.docbank] document_profile")
	assert.Contains(logs.String(), "for Mistral run docbank processing probe --profile <name> --seeds <dir>")
	assert.Equal(1, strings.Count(logs.String(), "[attachments.documents]"))
}

func TestMicrosoftNamedApps(t *testing.T) {
	cfg := MicrosoftConfig{ClientID: "default", TenantID: "tenant-a", RedirectURI: "http://localhost:9000/callback", Apps: map[string]MicrosoftApp{
		"orgb":  {ClientID: "client-b"},
		"empty": {},
	}}
	app, err := cfg.App("")
	require.NoError(t, err)
	assert.Equal(t, "default", app.ClientID)
	app, err = cfg.App("orgb")
	require.NoError(t, err)
	assert.Equal(t, "client-b", app.ClientID)
	assert.Equal(t, "common", app.EffectiveTenantID())
	assert.Equal(t, "http://localhost:8089/callback/microsoft", app.EffectiveRedirectURI())
	_, err = cfg.App("missing")
	require.ErrorContains(t, err, "[microsoft.apps.missing]")
	_, err = cfg.App("empty")
	require.ErrorContains(t, err, "[microsoft.apps.empty]")
}

func TestBuiltinVisualDefaults(t *testing.T) {
	for _, tc := range []struct {
		name, content, provider string
		enabled                 bool
		cron                    string
		after                   bool
	}{
		{"default", "[vector]\nenabled=true\n", "builtin", true, "", false},
		{"disabled", "[vector]\nenabled=true\n[vector.multimodal]\nenabled=false\n", "builtin", false, "", false},
		{"enabled again", "[vector]\nenabled=true\n[vector.multimodal]\nenabled=true\n", "builtin", true, "", false},
		{"images off", "[vector]\nenabled=true\n[vector.multimodal]\ninclude_images=false\n", "voyage", false, "", false},
		{"animated gifs", "[vector]\nenabled=true\n[vector.multimodal]\ninclude_animated_gifs=true\n", "voyage", false, "", false},
		{"video", "[vector]\nenabled=true\n[vector.multimodal]\ninclude_video=true\n", "voyage", false, "", false},
		{"voyage", "[vector]\nenabled=true\n[vector.multimodal]\nprovider='voyage'\n", "voyage", false, "", false},
		{"endpoint", "[vector]\nenabled=true\n[vector.multimodal]\nendpoint='https://example.com/v1'\n", "voyage", false, "", false},
		{"credential", "[vector]\nenabled=true\n[vector.multimodal]\napi_key_env='CUSTOM_KEY'\n", "voyage", false, "", false},
		{"model", "[vector]\nenabled=true\n[vector.multimodal]\nmodel='custom'\n", "voyage", false, "", false},
		{"capabilities", "[vector]\nenabled=true\n[vector.multimodal]\ncapabilities_file='manifest.json'\n", "voyage", false, "", false},
		{"empty automatic schedule", "[vector]\nenabled=true\n[vector.embed.schedule]\ncron=''\nrun_after_sync=false\n", "builtin", true, "*/15 * * * *", true},
		{"empty explicit schedule", "[vector]\nenabled=true\n[vector.multimodal]\nprovider='builtin'\nenabled=true\n[vector.embed.schedule]\ncron=''\nrun_after_sync=false\n", "builtin", true, "*/15 * * * *", true},
		{"text schedule", "[vector]\nenabled=true\n[vector.multimodal]\nprovider='builtin'\nenabled=true\n[vector.embed.schedule]\ncron='0 * * * *'\nrun_after_sync=false\n", "builtin", true, "0 * * * *", false},
		{"text off", "[vector]\nenabled=false\n", "voyage", false, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.content+"\n[vector.embeddings]\nendpoint='http://localhost:8080/v1'\nmodel='test'\ndimension=768\n"), 0o600))
			cfg, err := Load(path, "")
			require.NoError(t, err)
			assert.Equal(t, tc.provider, cfg.Vector.Multimodal.Provider)
			assert.Equal(t, tc.enabled, cfg.Vector.Multimodal.Enabled)
			if tc.cron != "" {
				assert.Equal(t, tc.cron, cfg.Vector.Multimodal.Schedule.Cron)
				assert.Equal(t, tc.after, cfg.Vector.Multimodal.Schedule.RunAfterSync)
			}
			if tc.provider == "builtin" {
				assert.Equal(t, vector.BuiltinVisualModel, cfg.Vector.Multimodal.Model)
			}
		})
	}
}

func TestLoadVectorRerankConfigGuards(t *testing.T) {
	assert, require := assert.New(t), require.New(t)

	// Custom rerank endpoint must not inherit OPENROUTER_API_KEY from defaults.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	require.NoError(os.WriteFile(path, []byte(`
[vector]
enabled = true

[vector.embeddings]
endpoint = "http://127.0.0.1:11434/v1"
model = "nomic-embed-text"
dimension = 768

[vector.rerank]
enabled = true
endpoint = "http://127.0.0.1:8000/v1"
model = "BAAI/bge-reranker-v2-m3"
`), 0o600))
	cfg, err := Load(path, dir)
	require.NoError(err)
	assert.Empty(cfg.Vector.Rerank.APIKeyEnv)
	assert.Empty(cfg.Vector.Rerank.EffectiveAPIKeyEnv())

	// Saving default config and later switching to a custom rerank endpoint must
	// not persist or forward OPENROUTER_API_KEY.
	savedDir := t.TempDir()
	savedPath := filepath.Join(savedDir, "config.toml")
	defCfg, err := Load("", savedDir)
	require.NoError(err)
	assert.Empty(defCfg.Vector.Rerank.APIKeyEnv)
	assert.Equal("OPENROUTER_API_KEY", defCfg.Vector.Rerank.EffectiveAPIKeyEnv())
	require.NoError(defCfg.Save())
	rawSaved, err := os.ReadFile(savedPath)
	require.NoError(err)
	assert.NotContains(string(rawSaved), "OPENROUTER_API_KEY")

	defCfg.Vector.Rerank.Endpoint = "https://custom.example/v1"
	require.NoError(defCfg.Save())
	reloaded, err := Load(savedPath, savedDir)
	require.NoError(err)
	assert.Empty(reloaded.Vector.Rerank.APIKeyEnv)
	assert.Empty(reloaded.Vector.Rerank.EffectiveAPIKeyEnv())

	// Enabling rerank with omitted vector.enabled and no configured text
	// provider is valid so shared/automatic built-in search servers can enable
	// reranking at startup, while invalid rerank settings still fail.
	sharedPath := filepath.Join(dir, "shared.toml")
	require.NoError(os.WriteFile(sharedPath, []byte(`
[vector.rerank]
enabled = true
`), 0o600))
	sharedCfg, err := Load(sharedPath, dir)
	require.NoError(err)
	assert.False(sharedCfg.Vector.Enabled)
	assert.True(sharedCfg.Vector.Rerank.Enabled)

	// Saving writes vector.enabled = false for the omitted setting. The daemon
	// must still start from the file it saved.
	require.NoError(sharedCfg.Save())
	resavedCfg, err := Load(sharedCfg.ConfigFilePath(), sharedCfg.HomeDir)
	require.NoError(err)
	assert.False(resavedCfg.Vector.Enabled)
	assert.True(resavedCfg.Vector.Rerank.Enabled)

	sharedBadPath := filepath.Join(dir, "shared_bad.toml")
	require.NoError(os.WriteFile(sharedBadPath, []byte(`
[vector.rerank]
enabled = true
candidates = 101
`), 0o600))
	_, err = Load(sharedBadPath, dir)
	require.ErrorContains(err, "vector.rerank.candidates")

	// Reranking cannot run while the configured provider is disabled.
	badPath := filepath.Join(dir, "configured_provider_disabled.toml")
	require.NoError(os.WriteFile(badPath, []byte("[vector.embeddings]\nendpoint = \"http://127.0.0.1:11434/v1\"\nmodel = \"nomic-embed-text\"\n\n[vector.rerank]\nenabled = true\n"), 0o600))
	_, err = Load(badPath, dir)
	require.ErrorContains(err, "vector.rerank.enabled")
}
