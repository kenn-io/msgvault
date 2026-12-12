package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validGmailPushConfig() GmailPushConfig {
	return GmailPushConfig{
		SourceID:        1,
		Topic:           "projects/example/topics/mail",
		Subscription:    "projects/example/subscriptions/mail",
		CredentialsFile: "/synthetic/subscriber.json",
	}
}

func TestGmailPushConfigValidation(t *testing.T) {
	t.Run("valid-single-and-shared-topic", func(t *testing.T) {
		first := validGmailPushConfig()
		second := first
		second.SourceID = 2
		second.Subscription = "projects/example/subscriptions/other"
		require.NoError(t, ValidateGmailPushConfigs(nil))
		require.NoError(t, ValidateGmailPushConfigs([]GmailPushConfig{first, second}))
	})

	for _, tc := range []struct {
		name   string
		mutate func(*GmailPushConfig)
	}{
		{"zero-source", func(c *GmailPushConfig) { c.SourceID = 0 }},
		{"negative-source", func(c *GmailPushConfig) { c.SourceID = -3 }},
		{"empty-topic", func(c *GmailPushConfig) { c.Topic = "" }},
		{"malformed-topic", func(c *GmailPushConfig) { c.Topic = "projects/example/subscriptions/mail" }},
		{"empty-subscription", func(c *GmailPushConfig) { c.Subscription = "" }},
		{"query-injection", func(c *GmailPushConfig) { c.Subscription += "?alt=json" }},
		{"blank-credentials", func(c *GmailPushConfig) { c.CredentialsFile = "  " }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := validGmailPushConfig()
			tc.mutate(&c)
			err := c.Validate()
			require.Error(t, err)
			if tc.name == "query-injection" {
				assert.NotContains(t, err.Error(), c.Subscription)
			}
			require.Error(t, ValidateGmailPushConfigs([]GmailPushConfig{c}))
		})
	}

	t.Run("duplicate-source", func(t *testing.T) {
		first := validGmailPushConfig()
		second := first
		second.Subscription = "projects/example/subscriptions/other"
		require.Error(t, ValidateGmailPushConfigs([]GmailPushConfig{first, second}))
	})

	t.Run("shared-subscription", func(t *testing.T) {
		cfg := NewDefaultConfig()
		require.Empty(t, cfg.EmailPush.Gmail)
		first := validGmailPushConfig()
		second := first
		second.SourceID = 2
		cfg.EmailPush.Gmail = []GmailPushConfig{first, second}
		require.Error(t, cfg.EmailPush.Validate())
	})

	t.Run("resolve-credential-path", func(t *testing.T) {
		dir := t.TempDir()
		cfg := NewDefaultConfig()
		cfg.configPath = filepath.Join(dir, "config.toml")
		assert.Equal(t, filepath.Join(dir, "subscriber.json"), cfg.ResolveCredentialPath("subscriber.json"))
		home, err := os.UserHomeDir()
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, "subscriber.json"), cfg.ResolveCredentialPath("~/subscriber.json"))
	})
}
