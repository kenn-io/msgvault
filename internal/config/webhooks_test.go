package config

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	Assert "github.com/stretchr/testify/assert"   //nolint:importas // Keep constructors available in nested test scopes.
	Require "github.com/stretchr/testify/require" //nolint:importas // Keep constructors available in nested test scopes.
	"go.kenn.io/msgvault/internal/fileutil"
)

func TestWebhookValidationAndDefaults(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)

	base := WebhookConfig{Name: "inbox", URL: "https://example.com/hook", SecretEnv: "HOOK_SECRET"}
	configs := []WebhookConfig{base}
	require.NoError(prepareWebhooks(configs))
	assert.Equal(10*time.Second, configs[0].Timeout)
	assert.Equal(72*time.Hour, configs[0].MaxMessageAge)
	require.NotNil(configs[0].IncomingOnly)
	assert.True(*configs[0].IncomingOnly)
	for _, tc := range []struct {
		name   string
		mutate func(*WebhookConfig)
	}{
		{"name", func(c *WebhookConfig) { c.Name = "Bad Name" }},
		{"scheme", func(c *WebhookConfig) { c.URL = "http://example.com" }},
		{"port", func(c *WebhookConfig) { c.URL = "https://example.com:444/" }},
		{"userinfo", func(c *WebhookConfig) { c.URL = "https://user@example.com/" }},
		{"fragment", func(c *WebhookConfig) { c.URL = "https://example.com/#fragment" }},
		{"private", func(c *WebhookConfig) { c.URL = "https://127.0.0.1/" }},
		{"missing secret", func(c *WebhookConfig) { c.SecretEnv = "" }},
		{"both secrets", func(c *WebhookConfig) { c.SecretFile = "secret" }},
		{"timeout", func(c *WebhookConfig) { c.Timeout = 61 * time.Second }},
		{"age", func(c *WebhookConfig) { c.MaxMessageAge = -time.Second }},
		{"person", func(c *WebhookConfig) { c.PersonID = func() *int64 { v := int64(-1); return &v }() }},
		{"source", func(c *WebhookConfig) { c.SourceIDs = []int64{0} }},
		{"conversation", func(c *WebhookConfig) { c.ConversationIDs = []int64{-1} }},
	} {
		t.Run(tc.name, func(t *testing.T) { c := base; tc.mutate(&c); Require.Error(t, prepareWebhooks([]WebhookConfig{c})) })
	}
	require.Error(prepareWebhooks([]WebhookConfig{base, base}))
	entries := make([]WebhookConfig, 33)
	for i := range entries {
		entries[i] = base
		entries[i].Name = fmt.Sprintf("inbox-%d", i)
	}
	require.NoError(prepareWebhooks(entries[:32]))
	require.Error(prepareWebhooks(entries))
}

func TestInlineWebhookSecretRejectedByConfigLoader(t *testing.T) {
	path := writeDaemonSectionConfig(t, "[[webhooks]]\nname='inbox'\nurl='https://example.com/hook'\nsecret_env='WEBHOOK_KEY'\nsecret='not-allowed'\n")
	_, err := Load(path, "")
	Require.ErrorContains(t, err, "unknown webhooks config key")
}

func TestWebhookPersonSelectorPresence(t *testing.T) {
	for _, tc := range []struct {
		selector string
		valid    bool
	}{{"", true}, {"person_id=0\n", false}, {"person_id=42\n", true}} {
		path := writeDaemonSectionConfig(t, "[[webhooks]]\nname='inbox'\nurl='https://example.com/hook'\nsecret_env='WEBHOOK_KEY'\n"+tc.selector)
		_, err := Load(path, "")
		if tc.valid {
			Assert.NoError(t, err)
		} else {
			Require.Error(t, err)
		}
	}
}

func TestWebhookSecretFileResolutionPreservesConfig(t *testing.T) {
	require := Require.New(t)
	assert := Assert.New(t)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32)))
	require.NoError(fileutil.SecureWriteFile(filepath.Join(dir, "secret"), []byte(secret), 0600))
	path := filepath.Join(dir, "config.toml")
	require.NoError(os.WriteFile(path, []byte("[[webhooks]]\nname='relative'\nurl='https://example.com'\nsecret_file='secret'\n[[webhooks]]\nname='home'\nurl='https://example.com'\nsecret_file='~/secret'\n"), 0600))
	cfg, err := Load(path, "")
	require.NoError(err)
	for _, entry := range cfg.Webhooks {
		got, err := cfg.ResolveWebhookSecret(entry)
		require.NoError(err)
		assert.Equal(secret, got)
	}
	require.NoError(cfg.Save())
	saved, err := os.ReadFile(path)
	require.NoError(err)
	assert.Contains(string(saved), "secret_file = \"secret\"")
	assert.Contains(string(saved), "secret_file = \"~/secret\"")
}
