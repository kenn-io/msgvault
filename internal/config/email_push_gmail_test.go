package config

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

func validGmailPushConfig() GmailPushConfig {
	return GmailPushConfig{SourceID: 1, Topic: "projects/example/topics/mail", Subscription: "projects/example/subscriptions/mail", CredentialsFile: "/synthetic/subscriber.json"}
}

func TestGmailPushConfigAcceptanceProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		sourceID := rapid.Int64Range(1, math.MaxInt64).Draw(rt, "sourceID")
		suffix := rapid.Uint64Range(0, math.MaxUint64).Draw(rt, "suffix")
		c := GmailPushConfig{SourceID: sourceID, Topic: fmt.Sprintf("projects/example/topics/mail-%d", suffix), Subscription: fmt.Sprintf("projects/other/subscriptions/mail-%d", suffix), CredentialsFile: fmt.Sprintf("/synthetic/subscriber-%d.json", suffix)}
		require.NoError(rt, c.Validate())
		require.NoError(rt, ValidateGmailPushConfigs([]GmailPushConfig{c}))
	})
}

func TestGmailPushConfigRejectsIncomplete(t *testing.T) {
	for _, field := range []string{"source", "topic", "subscription", "credentials"} {
		t.Run(field, func(t *testing.T) {
			c := validGmailPushConfig()
			switch field {
			case "source":
				c.SourceID = 0
			case "topic":
				c.Topic = ""
			case "subscription":
				c.Subscription = ""
			case "credentials":
				c.CredentialsFile = " "
			}
			require.Error(t, c.Validate())
			require.Error(t, ValidateGmailPushConfigs([]GmailPushConfig{c}))
		})
	}
}

func TestGmailPushConfigRejectsNegativeIDProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := validGmailPushConfig()
		c.SourceID = rapid.Int64Range(math.MinInt64, 0).Draw(rt, "SourceID")
		require.Error(rt, c.Validate())
	})
}

func TestGmailPushConfigRejectsDuplicateSourceProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := validGmailPushConfig()
		c.SourceID = rapid.Int64Range(1, math.MaxInt64).Draw(rt, "SourceID")
		other := c
		other.Subscription = "projects/example/subscriptions/other"
		require.Error(rt, ValidateGmailPushConfigs([]GmailPushConfig{c, other}))
	})
}

func TestGmailPushConfigRejectsSharedSubscriptionProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := validGmailPushConfig()
		c.SourceID = rapid.Int64Range(1, math.MaxInt64-1).Draw(rt, "SourceID")
		other := c
		other.SourceID = c.SourceID + 1
		require.Error(rt, ValidateGmailPushConfigs([]GmailPushConfig{c, other}))
	})
}

func TestGmailPushConfigAllowsSeparateSubscriptions(t *testing.T) {
	first := validGmailPushConfig()
	second := first
	second.SourceID = 2
	second.Subscription = "projects/example/subscriptions/other"
	require.NoError(t, ValidateGmailPushConfigs([]GmailPushConfig{first, second}))
	require.NoError(t, ValidateGmailPushConfigs(nil))
}

func TestGmailPushConfigResourceInjectionProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		suffix := rapid.StringN(0, 60, -1).Draw(rt, "suffix")
		c := validGmailPushConfig()
		c.Subscription += "?" + suffix
		err := c.Validate()
		require.Error(rt, err)
		assert.NotContains(rt, err.Error(), c.Subscription)
	})
}

func TestEmailPushGmailConfigurationWiring(t *testing.T) {
	requirements := require.New(t)
	cfg := NewDefaultConfig()
	requirements.Empty(cfg.EmailPush.Gmail, "Gmail push defaults off")
	cfg.EmailPush.Gmail = []GmailPushConfig{validGmailPushConfig()}
	requirements.NoError(cfg.EmailPush.Validate())
	cfg.EmailPush.Gmail = append(cfg.EmailPush.Gmail, cfg.EmailPush.Gmail[0])
	cfg.EmailPush.Gmail[1].SourceID = 2
	requirements.Error(cfg.EmailPush.Validate(), "shared subscriptions across sources fail before startup")
}
