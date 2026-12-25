package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personenrichment"
)

func TestEditPersonEnrichmentProviderPreservesTargetExtensionsAndUnrelatedProviders(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	before := `[people.enrichment]
enabled = false

[[people.enrichment.providers]] # target table comment
name = "exa-primary" # stable identity
kind = "exa"
enabled = false # old value
endpoint = "https://old.example.test/search"
api_key_env = "HOST_OWNED_EXA_KEY" # must remain host-owned
future_target_option = "keep-target" # unknown target field

# unrelated provider comment
[[people.enrichment.providers]]
name = "exa-secondary"
kind = "exa"
enabled = false
endpoint = "https://secondary.example.test/search"
api_key_env = "SECONDARY_EXA_KEY"
future_unrelated_option = { nested = true } # unknown unrelated field
`
	requirements.NoError(os.WriteFile(path, []byte(before), 0o600))
	snapshot, err := ReadConfigFile(path)
	requirements.NoError(err)

	unrelated := `# unrelated provider comment
[[people.enrichment.providers]]
name = "exa-secondary"
kind = "exa"
enabled = false
endpoint = "https://secondary.example.test/search"
api_key_env = "SECONDARY_EXA_KEY"
future_unrelated_option = { nested = true } # unknown unrelated field
`
	updated := personenrichment.ProviderConfig{
		Name:               "exa-primary",
		Kind:               personenrichment.ProviderExa,
		Enabled:            false,
		Endpoint:           "https://new.example.test/search",
		Mode:               "people",
		NumResults:         1,
		AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierName},
		TargetKeys:         []string{"attribute:bio"},
		RetentionPosture:   "zero_retention",
		TrainingPosture:    "no_training",
		RefreshInterval:    24 * time.Hour,
		RequestTimeout:     time.Minute,
		PollInterval:       30 * time.Second,
		MaxJobAge:          15 * time.Minute,
		MaxRetries:         5,
		MaxRequestsPerRun:  20,
		MaxRequestsPerDay:  100,
	}

	written, err := EditPersonEnrichmentProvider(path, snapshot.ETag, "exa-primary", updated)
	requirements.NoError(err)
	content := string(written.Content)
	assertions.Contains(content, `[[people.enrichment.providers]] # target table comment`)
	assertions.Contains(content, `name = "exa-primary" # stable identity`)
	assertions.Contains(content, `endpoint = "https://new.example.test/search"`)
	assertions.Contains(content, `api_key_env = "HOST_OWNED_EXA_KEY" # must remain host-owned`)
	assertions.Contains(content, `future_target_option = "keep-target" # unknown target field`)
	assertions.Contains(content, unrelated)
}

func TestEditPersonEnrichmentProviderRejectsAmbiguousOrMissingStoredNames(t *testing.T) {
	tests := map[string]string{
		"duplicate": `[[people.enrichment.providers]]
name = "exa-primary"
[[people.enrichment.providers]]
name = "exa-primary"
`,
		"missing": `[[people.enrichment.providers]]
kind = "exa"
`,
	}
	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			snapshot, err := ReadConfigFile(path)
			require.NoError(t, err)

			_, err = EditPersonEnrichmentProvider(path, snapshot.ETag, "exa-primary", personenrichment.ProviderConfig{
				Name: "exa-primary", Kind: personenrichment.ProviderExa,
			})
			assert.ErrorIs(t, err, ErrAmbiguousConfigTarget)
		})
	}
}

func TestEditConfigRejectsOnlyAddedEnrichmentProblems(t *testing.T) {
	requirements := require.New(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	broken := func(name string) string {
		return `[[people.enrichment.providers]]
name = "` + name + `"
kind = "exa"
enabled = true
allowed_identifiers = ["name"]
target_keys = ["attribute:bio"]
retention_posture = "zero_retention"
training_posture = "no_training"
refresh_interval = "24h"
max_requests_per_run = 20
max_requests_per_day = 0
`
	}
	requirements.NoError(os.WriteFile(path, []byte(broken("a")+broken("b")), 0o600))
	before, err := ReadConfigFile(path)
	requirements.NoError(err)

	unrelated, err := EditConfigFile(path, before.ETag, []Edit{{Key: "sync.rate_limit_qps", Value: 3}})
	requirements.NoError(err)

	_, err = EditConfigFile(path, unrelated.ETag, []Edit{{Key: "people.enrichment.enabled", Value: true}})
	requirements.ErrorIs(err, ErrInvalidConfigCandidate)
	requirements.ErrorContains(err, "max_requests_per_day")

	loaded, err := LoadConfigFile(unrelated, "")
	requirements.NoError(err)
	for key, value := range map[string]any{"schedule": "bad", "batch_size": -1} {
		_, err = EditConfigFile(path, unrelated.ETag, []Edit{{Key: "people.enrichment." + key, Value: value}})
		requirements.ErrorContains(err, key)
	}
	reserved := loaded.People.Enrichment.Providers[1]
	reserved.Name, reserved.Enabled = "suppression", false
	_, err = EditPersonEnrichmentProvider(path, unrelated.ETag, "suppression", reserved)
	requirements.ErrorIs(err, ErrInvalidConfigCandidate)

	stillBroken := loaded.People.Enrichment.Providers[1]
	stillBroken.MaxRequestsPerDay = -1
	_, err = EditPersonEnrichmentProvider(path, unrelated.ETag, "b", stillBroken)
	requirements.ErrorIs(err, ErrInvalidConfigCandidate)

	repaired := loaded.People.Enrichment.Providers[0]
	repaired.MaxRequestsPerDay = 100
	written, err := EditPersonEnrichmentProvider(path, unrelated.ETag, "a", repaired)
	requirements.NoError(err)

	// Rolling the repair back restores the broken settings.
	_, err = RestoreConfigFile(path, written, unrelated)
	requirements.NoError(err)
}

func TestEditPersonEnrichmentProviderKeepsOneEnabledWithoutSuppressionKey(t *testing.T) {
	requirements := require.New(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	requirements.NoError(os.WriteFile(path, []byte(`[people.enrichment]
enabled = true

[[people.enrichment.providers]]
name = "a"
kind = "exa"
enabled = true
allowed_identifiers = ["name"]
target_keys = ["attribute:bio"]
`), 0o600))
	before, err := ReadConfigFile(path)
	requirements.NoError(err)

	loaded, err := LoadConfigFile(before, "")
	requirements.NoError(err)
	off := loaded.People.Enrichment.Providers[0]
	off.Enabled = false
	_, err = EditPersonEnrichmentProvider(path, before.ETag, "a", off)
	requirements.ErrorIs(err, ErrInvalidConfigCandidate)

	_, err = EditConfigFile(path, before.ETag, []Edit{{Key: "people.enrichment.enabled", Value: false}})
	requirements.NoError(err)
}
