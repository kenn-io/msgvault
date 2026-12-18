package peoplesweep_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
)

func validConfig() peoplesweep.Config {
	config := peoplesweep.Config{
		Enabled:  true,
		Provider: peoplesweep.ProviderSelection{Name: "default"},
		Providers: map[string]peoplesweep.ProviderConfig{"default": {
			Protocol:            peoplesweep.ProtocolOpenAIChat,
			Endpoint:            "https://api.example.test/v1/",
			Model:               "gpt-test",
			Auth:                peoplesweep.AuthBearer,
			Credential:          peoplesweep.CredentialEnv,
			CredentialEnv:       "TEST_KEY",
			OutputMode:          peoplesweep.OutputModeNativeJSONSchema,
			TokenLimitParameter: "max_completion_tokens",
			RetentionPosture:    "zero_retention",
			TrainingPosture:     "no_training",
			AllowedSources: []peoplesweep.SourceClass{
				peoplesweep.SourceMeetingText,
				peoplesweep.SourceConversationText,
			},
			SourceSince:    "2025-01-01",
			SourceUntil:    "2025-12-31",
			RequestTimeout: 45 * time.Second,
		}},
	}
	config.ApplyDefaults()
	return config
}

func activeProvider(config peoplesweep.Config) peoplesweep.ProviderConfig {
	return config.Providers[config.Provider.Name]
}

func setActiveProvider(config *peoplesweep.Config, provider peoplesweep.ProviderConfig) {
	providers := make(map[string]peoplesweep.ProviderConfig, len(config.Providers))
	maps.Copy(providers, config.Providers)
	providers[config.Provider.Name] = provider
	config.Providers = providers
}

func mutateActiveProvider(config *peoplesweep.Config, mutate func(*peoplesweep.ProviderConfig)) {
	provider := activeProvider(*config)
	provider.AllowedSources = slices.Clone(provider.AllowedSources)
	mutate(&provider)
	setActiveProvider(config, provider)
}

func cloneConfig(config peoplesweep.Config) peoplesweep.Config {
	mutateActiveProvider(&config, func(*peoplesweep.ProviderConfig) {})
	return config
}

func providerMutation(mutate func(*peoplesweep.ProviderConfig)) func(*peoplesweep.Config) {
	return func(config *peoplesweep.Config) { mutateActiveProvider(config, mutate) }
}

func configWithProvider(provider peoplesweep.ProviderConfig) peoplesweep.Config {
	config := peoplesweep.Config{
		Enabled: true, Provider: peoplesweep.ProviderSelection{Name: "default"},
		Providers: map[string]peoplesweep.ProviderConfig{"default": provider},
	}
	config.ApplyDefaults()
	return config
}

func TestConfigDefaultsStayDisabled(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	var config peoplesweep.Config
	config.ApplyDefaults()
	provider := activeProvider(config)

	assert.False(config.Enabled)
	assert.Equal(peoplesweep.ProtocolOpenAIChat, provider.Protocol)
	assert.Equal("https://api.openai.com/v1", provider.Endpoint)
	assert.Equal("OPENAI_API_KEY", provider.CredentialEnv)
	assert.Equal(time.Minute, provider.RequestTimeout)
	require.NoError(config.Validate())
	_, err := config.Profile()
	require.ErrorContains(err, "disabled")
}

func TestConfigExtractionMaxOutputTokens(t *testing.T) {
	var config peoplesweep.Config
	config.ApplyDefaults()
	require.Equal(t, 4096, config.ExtractionMaxOutputTokens)
	require.NoError(t, config.Validate())

	config.ExtractionMaxOutputTokens = 16_384
	config.Budgets.MaxOutputTokensPerPerson = 65_536
	require.NoError(t, config.Validate())

	config.Budgets.MaxOutputTokensPerPerson = 16_000
	require.ErrorContains(t, config.Validate(), "max_output_tokens_per_person: must be at least 16384")

	config.Budgets.MaxOutputTokensPerPerson = 1_000_000
	config.ExtractionMaxOutputTokens = 32_769
	require.ErrorContains(t, config.Validate(), "extraction_max_output_tokens")
}

func TestConfigRejectsUnsafeActiveAndInactiveProviderProfileNames(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*peoplesweep.Config)
	}{
		{name: "active", mutate: func(config *peoplesweep.Config) {
			provider := config.Providers[config.Provider.Name]
			delete(config.Providers, config.Provider.Name)
			config.Provider.Name = "bad\nname"
			config.Providers[config.Provider.Name] = provider
		}},
		{name: "inactive", mutate: func(config *peoplesweep.Config) {
			config.Providers["--help"] = config.Providers[config.Provider.Name]
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			configured := validConfig()
			test.mutate(&configured)

			err := configured.Validate()
			require.ErrorContains(t, err, "invalid people provider profile name")
			assert.NotContains(t, err.Error(), "bad\nname")
			assert.NotContains(t, err.Error(), "--help")
		})
	}
}

func TestCodexProviderFingerprintIncludesExecutionBoundaryAndEffort(t *testing.T) {
	base := validConfig()
	setActiveProvider(&base, peoplesweep.ProviderConfig{
		Protocol:          peoplesweep.ProtocolCodexAppServer,
		Auth:              peoplesweep.AuthNone,
		Credential:        peoplesweep.CredentialNone,
		OutputMode:        peoplesweep.OutputModeNativeJSONSchema,
		Model:             "gpt-test",
		RetentionPosture:  "zero_retention",
		TrainingPosture:   "no_training",
		AllowedSources:    []peoplesweep.SourceClass{peoplesweep.SourceConversationText},
		SourceSince:       "2025-01-01",
		ReasoningEffort:   "high",
		ExecutionBoundary: peoplesweep.CodexExecutionBoundaryV1,
	})
	base.ApplyDefaults()
	want, err := base.Profile()
	require.NoError(t, err)

	for _, mutation := range []struct {
		name   string
		mutate func(*peoplesweep.Config)
	}{
		{"effort", providerMutation(func(p *peoplesweep.ProviderConfig) { p.ReasoningEffort = "medium" })},
		{"boundary", providerMutation(func(p *peoplesweep.ProviderConfig) { p.ExecutionBoundary = "different-boundary" })},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			checks := assert.New(t)
			requirements := require.New(t)
			gotConfig := cloneConfig(base)
			mutation.mutate(&gotConfig)
			got, profileErr := gotConfig.Profile()
			if mutation.name == "boundary" {
				requirements.ErrorContains(profileErr, "execution_boundary")
				return
			}
			requirements.NoError(profileErr)
			checks.NotEqual(want.Fingerprint, got.Fingerprint)
			checks.False(bytes.Equal(want.PolicyJSON, got.PolicyJSON))
		})
	}
}

// TestCodexProviderExecutableCannotSelfAttest catches a configured executable
// path being incorporated as if it were a released binary identity.
func TestCodexProviderExecutableCannotSelfAttest(t *testing.T) {
	base := validConfig()
	setActiveProvider(&base, peoplesweep.ProviderConfig{
		Protocol: peoplesweep.ProtocolCodexAppServer, Model: "gpt-test", ReasoningEffort: "high",
		Auth: peoplesweep.AuthNone, Credential: peoplesweep.CredentialNone,
		OutputMode:       peoplesweep.OutputModeNativeJSONSchema,
		RetentionPosture: "zero_retention", TrainingPosture: "no_training",
		AllowedSources: []peoplesweep.SourceClass{peoplesweep.SourceConversationText},
		SourceSince:    "2025-01-01", Executable: "/synthetic/path/codex-one",
		ExecutionBoundary: peoplesweep.CodexExecutionBoundaryV1,
	})
	base.ApplyDefaults()
	want, err := base.Profile()
	require.NoError(t, err)

	mutateActiveProvider(&base, func(p *peoplesweep.ProviderConfig) { p.Executable = "/synthetic/path/codex-two" })
	got, err := base.Profile()
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestPositiveCostBudgetRequiresPrices(t *testing.T) {
	config := validConfig()
	config.Budgets.MaxEstimatedCostMicroUSDPerDay = 1
	config.Budgets.InputCostMicroUSDPerMillionTokens = 0
	config.Budgets.OutputCostMicroUSDPerMillionTokens = 0

	require.ErrorContains(t, config.Validate(), "cost prices are required")
}

func TestOpenAIProviderProfileOperationalFieldsExcluded(t *testing.T) {
	base := validConfig()
	want, err := base.Profile()
	require.NoError(t, err)

	for _, mutation := range []struct {
		name   string
		mutate func(*peoplesweep.Config)
	}{
		{"timeout", providerMutation(func(p *peoplesweep.ProviderConfig) { p.RequestTimeout = 2 * time.Minute })},
		{"executable", providerMutation(func(p *peoplesweep.ProviderConfig) { p.Executable = "other-codex" })},
		{"schedule", func(c *peoplesweep.Config) { c.Schedule = "0 3 * * *" }},
		{"lease", func(c *peoplesweep.Config) { c.LeaseDuration = 30 * time.Minute }},
		{"retry", func(c *peoplesweep.Config) { c.RetryBase = 2 * time.Minute }},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			gotConfig := cloneConfig(base)
			mutation.mutate(&gotConfig)
			got, profileErr := gotConfig.Profile()
			require.NoError(t, profileErr)
			assert.Equal(t, want, got)
		})
	}
}

func TestProviderFingerprintIncludesProtocolCapabilities(t *testing.T) {
	newAssert := assert.New
	newRequire := require.New
	assert := assert.New(t)
	require := require.New(t)
	base := peoplesweep.Config{
		Enabled:  true,
		Provider: peoplesweep.ProviderSelection{Name: "glm"},
		Providers: map[string]peoplesweep.ProviderConfig{
			"glm": {
				Protocol: peoplesweep.ProtocolOpenAIChat, Endpoint: "https://api.example.test/v1",
				Model: "gpt-test", Auth: peoplesweep.AuthBearer,
				Credential: peoplesweep.CredentialEnv, CredentialEnv: "TEST_KEY",
				OutputMode: peoplesweep.OutputModeJSONObject, TokenLimitParameter: "max_tokens",
				ReasoningEffort: "high", DriverVersion: "openai-chat-v1",
				RetentionPosture: "zero_retention", TrainingPosture: "no_training",
				AllowedSources: []peoplesweep.SourceClass{peoplesweep.SourceConversationText},
				SourceSince:    "2025-01-01", RequestTimeout: time.Minute,
			},
		},
	}
	base.ApplyDefaults()
	encodedSelection, err := base.Provider.MarshalTOML()
	require.NoError(err)
	assert.Equal(`"glm"`, string(encodedSelection))
	want, err := base.Profile()
	require.NoError(err)

	for _, mutation := range []struct {
		name   string
		mutate func(*peoplesweep.ProviderConfig)
	}{
		{"protocol", func(p *peoplesweep.ProviderConfig) {
			p.Protocol = peoplesweep.ProtocolOpenAIResponses
			p.TokenLimitParameter = ""
		}},
		{"endpoint", func(p *peoplesweep.ProviderConfig) { p.Endpoint = "https://other.example.test/v1" }},
		{"model", func(p *peoplesweep.ProviderConfig) { p.Model = "other-model" }},
		{"auth", func(p *peoplesweep.ProviderConfig) { p.Auth = peoplesweep.AuthXAPIKey }},
		{"credential source", func(p *peoplesweep.ProviderConfig) { p.Credential = peoplesweep.CredentialStored; p.CredentialEnv = "" }},
		{"credential reference", func(p *peoplesweep.ProviderConfig) { p.CredentialEnv = "OTHER_KEY" }},
		{"output mode", func(p *peoplesweep.ProviderConfig) { p.OutputMode = peoplesweep.OutputModePromptJSON }},
		{"token parameter", func(p *peoplesweep.ProviderConfig) { p.TokenLimitParameter = "max_completion_tokens" }},
		{"reasoning effort", func(p *peoplesweep.ProviderConfig) { p.ReasoningEffort = "medium" }},
		{"reasoning mode", func(p *peoplesweep.ProviderConfig) { p.ReasoningMode = "enabled" }},
		{"driver version", func(p *peoplesweep.ProviderConfig) { p.DriverVersion = "openai-chat-v2" }},
		{"privacy", func(p *peoplesweep.ProviderConfig) { p.AllowSensitive = true }},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			assert := newAssert(t)
			require := newRequire(t)
			changed := base
			provider := changed.Providers["glm"]
			provider.AllowedSources = slices.Clone(provider.AllowedSources)
			mutation.mutate(&provider)
			changed.Providers = map[string]peoplesweep.ProviderConfig{"glm": provider}
			got, profileErr := changed.Profile()
			require.NoError(profileErr)
			assert.NotEqual(want.Fingerprint, got.Fingerprint)
		})
	}

	t.Run("operational values", func(t *testing.T) {
		assert := newAssert(t)
		require := newRequire(t)
		changed := base
		provider := changed.Providers["glm"]
		provider.RequestTimeout = 2 * time.Minute
		changed.Providers = map[string]peoplesweep.ProviderConfig{"glm": provider}
		got, profileErr := changed.Profile()
		require.NoError(profileErr)
		assert.Equal(want.Fingerprint, got.Fingerprint)
	})

	assert.Contains(string(want.PolicyJSON), peoplesweep.PacketRendererPolicyV1)
	assert.Contains(string(want.PolicyJSON), peoplesweep.ProgramFingerprint())
	mutated := want
	mutated.PacketRendererPolicy = "other-renderer"
	require.Error(mutated.Validate())
	mutated = want
	mutated.ProgramFingerprint = "other-program"
	require.Error(mutated.Validate())
}

func TestProviderProfileHasStableCanonicalPolicy(t *testing.T) {
	assert := assert.New(t)
	profile, err := validConfig().Profile()
	require.NoError(t, err)

	assert.Equal("https://api.example.test/v1", profile.Endpoint)
	assert.Equal([]peoplesweep.SourceClass{
		peoplesweep.SourceConversationText,
		peoplesweep.SourceMeetingText,
	}, profile.AllowedSources)
	assert.JSONEq(strings.ReplaceAll(`{
		"protocol":"openai_chat",
		"endpoint":"https://api.example.test/v1",
		"model":"gpt-test",
		"auth":"bearer",
		"credential":"env",
		"credential_ref":"TEST_KEY",
		"output_mode":"native_json_schema",
		"token_limit_parameter":"max_completion_tokens",
		"reasoning_effort":"",
		"reasoning_mode":"",
		"driver_version":"openai-chat-completions-json-schema-v1",
		"retention_posture":"zero_retention",
		"training_posture":"no_training",
		"allowed_sources":["conversation_text","meeting_text"],
		"source_since":"2025-01-01",
		"source_until":"2025-12-31",
		"allow_sensitive":false,
		"execution_boundary":"",
		"packet_renderer_policy":"person-sweep-packet-v1",
		"program_fingerprint":"PROGRAM_FINGERPRINT",
		"disclosed_packet_fields":["person_id","program_identity","catalog","current_projection","unresolved_claims","seed_evidence","retrieved_context"]
	}`, "PROGRAM_FINGERPRINT", peoplesweep.ProgramFingerprint()), string(profile.PolicyJSON))
	assert.Contains(string(profile.PolicyJSON), peoplesweep.ProgramFingerprint())
	assert.NoError(profile.Validate())
}

func TestProviderProfileProjectionRoundTrip(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	t.Setenv("TEST_KEY", "credential-value-must-not-persist")
	profile, err := validConfig().Profile()
	require.NoError(err)

	var decoded peoplesweep.ProviderProfile
	require.NoError(json.Unmarshal(profile.PolicyJSON, &decoded))
	decoded.Fingerprint = profile.Fingerprint
	decoded.PolicyJSON = append(json.RawMessage(nil), profile.PolicyJSON...)
	assert.Equal(profile, decoded)
	assert.NotContains(string(profile.PolicyJSON), "credential-value-must-not-persist")
	assert.NotContains(string(profile.PolicyJSON), "request_timeout")
	assert.NoError(profile.Validate())
}

func TestStoredProviderProfilePreservesHistoricalProgramPolicy(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	profile, err := validConfig().Profile()
	require.NoError(err)
	oldProgram := strings.Repeat("a", len(profile.ProgramFingerprint))
	historical := profile
	historical.ProgramFingerprint = oldProgram
	historical.PolicyJSON = bytes.Replace(
		profile.PolicyJSON, []byte(profile.ProgramFingerprint), []byte(oldProgram), 1)
	digest := sha256.Sum256(historical.PolicyJSON)
	historical.Fingerprint = hex.EncodeToString(digest[:])
	_, err = peoplesweep.CanonicalStoredProviderProfile(historical)
	require.NoError(err)
	require.Error(historical.Validate())

	for _, mutate := range []func(*peoplesweep.ProviderProfile){
		func(p *peoplesweep.ProviderProfile) { p.Model = "changed-model" },
		func(p *peoplesweep.ProviderProfile) { p.Endpoint = "https://changed.example/v1" },
		func(p *peoplesweep.ProviderProfile) { p.PacketRendererPolicy = "changed-renderer" },
		func(p *peoplesweep.ProviderProfile) { p.DisclosedPacketFields = []string{"different"} },
	} {
		changed := historical
		mutate(&changed)
		_, err = peoplesweep.CanonicalStoredProviderProfile(changed)
		assert.Error(err)
	}
}

func TestStoredProviderProfilePreservesDocumentTextPolicy(t *testing.T) {
	for _, sources := range []string{`"conversation_text","document_text","meeting_text"`, `"document_text"`} {
		t.Run(sources, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			profile, err := validConfig().Profile()
			require.NoError(err)
			policy := bytes.Replace(profile.PolicyJSON, []byte(`"conversation_text","meeting_text"`), []byte(sources), 1)
			require.NoError(json.Unmarshal(policy, &profile))
			digest := sha256.Sum256(policy)
			profile.Fingerprint = hex.EncodeToString(digest[:])
			profile.PolicyJSON = policy

			stored, err := peoplesweep.CanonicalStoredProviderProfile(profile)
			require.NoError(err)
			assert.Equal(profile, stored)
		})
	}
}

func TestProviderConfigTOMLValuesUseTaggedOptionalFields(t *testing.T) {
	assert := assert.New(t)
	provider := validConfig().Providers["default"]
	provider.AllowedSources = []peoplesweep.SourceClass{
		peoplesweep.SourceMeetingText,
		peoplesweep.SourceConversationText,
	}
	values := peoplesweep.ProviderTOMLValues(provider)

	assert.Equal([]string{"conversation_text", "meeting_text"}, values["allowed_sources"])
	assert.Equal(provider.RequestTimeout, values["request_timeout"])
	assert.Equal(provider.Endpoint, values["endpoint"])

	provider.PresetID = "shared"
	values = peoplesweep.ProviderTOMLValues(provider)
	for _, key := range []string{"protocol", "endpoint", "model", "auth", "credential", "credential_env", "output_mode", "token_limit_parameter"} {
		assert.NotContains(values, key)
	}
	assert.Equal("shared", values["preset_id"])
	assert.Equal(provider.RetentionPosture, values["retention_posture"])
	provider.PresetID = ""

	provider.Endpoint = ""
	provider.CredentialEnv = ""
	provider.TokenLimitParameter = ""
	provider.ReasoningEffort = ""
	provider.ReasoningMode = ""
	provider.Executable = ""
	provider.ExecutionBoundary = ""
	provider.SourceUntil = ""
	values = peoplesweep.ProviderTOMLValues(provider)
	for _, key := range []string{
		"endpoint", "credential_env", "token_limit_parameter", "reasoning_effort",
		"reasoning_mode", "executable", "execution_boundary", "source_until",
	} {
		assert.NotContains(values, key)
	}
}

func TestProviderProfileFingerprintCoversConsentPolicy(t *testing.T) {
	base := validConfig()
	want, err := base.Profile()
	require.NoError(t, err)

	mutations := []struct {
		name   string
		mutate func(*peoplesweep.Config)
	}{
		{"protocol", providerMutation(func(p *peoplesweep.ProviderConfig) { p.Protocol = "other" })},
		{"endpoint", providerMutation(func(p *peoplesweep.ProviderConfig) { p.Endpoint = "https://other.example.test/v1" })},
		{"model", providerMutation(func(p *peoplesweep.ProviderConfig) { p.Model = "another-model" })},
		{"key env", providerMutation(func(p *peoplesweep.ProviderConfig) { p.CredentialEnv = "OTHER_API_KEY" })},
		{"anonymous", providerMutation(func(p *peoplesweep.ProviderConfig) {
			p.Endpoint = "http://127.0.0.1:11434/v1"
			p.Auth = peoplesweep.AuthNone
			p.Credential = peoplesweep.CredentialNone
			p.CredentialEnv = ""
		})},
		{"retention", providerMutation(func(p *peoplesweep.ProviderConfig) { p.RetentionPosture = "provider_policy" })},
		{"training", providerMutation(func(p *peoplesweep.ProviderConfig) { p.TrainingPosture = "provider_policy" })},
		{"sources", providerMutation(func(p *peoplesweep.ProviderConfig) {
			p.AllowedSources = []peoplesweep.SourceClass{peoplesweep.SourceMeetingText}
		})},
		{"source since", providerMutation(func(p *peoplesweep.ProviderConfig) { p.SourceSince = "2024-01-01" })},
		{"source until", providerMutation(func(p *peoplesweep.ProviderConfig) { p.SourceUntil = "2026-01-01" })},
		{"sensitive", providerMutation(func(p *peoplesweep.ProviderConfig) { p.AllowSensitive = true })},
	}
	for _, mutation := range mutations {
		t.Run(mutation.name, func(t *testing.T) {
			gotConfig := cloneConfig(base)
			mutation.mutate(&gotConfig)
			got, profileErr := gotConfig.Profile()
			if mutation.name == "protocol" {
				require.Error(t, profileErr)
				return
			}
			require.NoError(t, profileErr)
			assert.NotEqual(t, want.Fingerprint, got.Fingerprint)
		})
	}

	t.Run("source order is canonical", func(t *testing.T) {
		reordered := cloneConfig(base)
		mutateActiveProvider(&reordered, func(p *peoplesweep.ProviderConfig) {
			p.AllowedSources = []peoplesweep.SourceClass{
				peoplesweep.SourceConversationText,
				peoplesweep.SourceMeetingText,
			}
		})
		got, profileErr := reordered.Profile()
		require.NoError(t, profileErr)
		assert.Equal(t, want.Fingerprint, got.Fingerprint)
	})

	t.Run("timeout is operational", func(t *testing.T) {
		changed := cloneConfig(base)
		mutateActiveProvider(&changed, func(p *peoplesweep.ProviderConfig) { p.RequestTimeout = 2 * time.Minute })
		got, profileErr := changed.Profile()
		require.NoError(t, profileErr)
		assert.Equal(t, want.Fingerprint, got.Fingerprint)
	})
}

func TestProviderProfileValidateRejectsTampering(t *testing.T) {
	profile, err := validConfig().Profile()
	require.NoError(t, err)

	changedField := profile
	changedField.Model = "changed"
	require.ErrorContains(t, changedField.Validate(), "fingerprint")

	changedPolicy := profile
	changedPolicy.PolicyJSON = []byte(`{"different":true}`)
	require.ErrorContains(t, changedPolicy.Validate(), "policy")
}

func TestProviderProfileValidateRejectsNonCanonicalPublicFields(t *testing.T) {
	profile, err := validConfig().Profile()
	require.NoError(t, err)

	mutations := []struct {
		name   string
		mutate func(*peoplesweep.ProviderProfile)
	}{
		{"endpoint slash", func(p *peoplesweep.ProviderProfile) { p.Endpoint += "/" }},
		{"model whitespace", func(p *peoplesweep.ProviderProfile) { p.Model = " " + p.Model }},
		{"retention whitespace", func(p *peoplesweep.ProviderProfile) { p.RetentionPosture += " " }},
		{"training whitespace", func(p *peoplesweep.ProviderProfile) { p.TrainingPosture += " " }},
		{"source order", func(p *peoplesweep.ProviderProfile) {
			p.AllowedSources = []peoplesweep.SourceClass{
				peoplesweep.SourceMeetingText,
				peoplesweep.SourceConversationText,
			}
		}},
	}
	for _, mutation := range mutations {
		t.Run(mutation.name, func(t *testing.T) {
			changed := profile
			changed.AllowedSources = slices.Clone(profile.AllowedSources)
			mutation.mutate(&changed)
			require.ErrorContains(t, changed.Validate(), "canonical")
		})
	}
}

func TestConfigValidationRejectsUnsafeOrAmbiguousPolicies(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*peoplesweep.Config)
		want   string
	}{
		{"missing model", providerMutation(func(p *peoplesweep.ProviderConfig) { p.Model = "" }), "model"},
		{"unsupported protocol", providerMutation(func(p *peoplesweep.ProviderConfig) { p.Protocol = "other" }), "protocol"},
		{"remote http", providerMutation(func(p *peoplesweep.ProviderConfig) { p.Endpoint = "http://api.example.test/v1" }), "HTTPS"},
		{"URL credentials", providerMutation(func(p *peoplesweep.ProviderConfig) { p.Endpoint = "https://user:pass@api.example.test/v1" }), "credentials"},
		{"URL query", providerMutation(func(p *peoplesweep.ProviderConfig) { p.Endpoint = "https://api.example.test/v1?x=1" }), "query"},
		{"URL fragment", providerMutation(func(p *peoplesweep.ProviderConfig) { p.Endpoint = "https://api.example.test/v1#x" }), "fragment"},
		{"invalid key env", providerMutation(func(p *peoplesweep.ProviderConfig) { p.CredentialEnv = "bad-name" }), "credential_env"},
		{"missing credential", providerMutation(func(p *peoplesweep.ProviderConfig) { p.CredentialEnv = "" }), "credential_env"},
		{"anonymous remote", providerMutation(func(p *peoplesweep.ProviderConfig) {
			p.CredentialEnv = ""
			p.Auth = peoplesweep.AuthNone
			p.Credential = peoplesweep.CredentialNone
		}), "loopback"},
		{"missing retention", providerMutation(func(p *peoplesweep.ProviderConfig) { p.RetentionPosture = "" }), "retention"},
		{"unknown retention", providerMutation(func(p *peoplesweep.ProviderConfig) { p.RetentionPosture = "unknown" }), "retention"},
		{"missing training", providerMutation(func(p *peoplesweep.ProviderConfig) { p.TrainingPosture = "" }), "training"},
		{"unknown training", providerMutation(func(p *peoplesweep.ProviderConfig) { p.TrainingPosture = "unknown" }), "training"},
		{"missing sources", providerMutation(func(p *peoplesweep.ProviderConfig) { p.AllowedSources = nil }), "allowed_sources"},
		{"unknown source", providerMutation(func(p *peoplesweep.ProviderConfig) {
			p.AllowedSources = []peoplesweep.SourceClass{"raw_image"}
		}), "allowed_sources"},
		{"attachment caption without hydration", providerMutation(func(p *peoplesweep.ProviderConfig) {
			p.AllowedSources = []peoplesweep.SourceClass{peoplesweep.SourceAttachmentCaption}
		}), "not yet supported"},
		{"attachment OCR without hydration", providerMutation(func(p *peoplesweep.ProviderConfig) {
			p.AllowedSources = []peoplesweep.SourceClass{peoplesweep.SourceAttachmentOCR}
		}), "not yet supported"},
		{"duplicate source", providerMutation(func(p *peoplesweep.ProviderConfig) {
			p.AllowedSources = []peoplesweep.SourceClass{
				peoplesweep.SourceConversationText,
				peoplesweep.SourceConversationText,
			}
		}), "duplicate"},
		{"missing start", providerMutation(func(p *peoplesweep.ProviderConfig) { p.SourceSince = "" }), "source_since"},
		{"invalid start", providerMutation(func(p *peoplesweep.ProviderConfig) { p.SourceSince = "2025-02-30" }), "source_since"},
		{"invalid end", providerMutation(func(p *peoplesweep.ProviderConfig) { p.SourceUntil = "tomorrow" }), "source_until"},
		{"reversed dates", providerMutation(func(p *peoplesweep.ProviderConfig) { p.SourceUntil = "2024-12-31" }), "before"},
		{"zero timeout", providerMutation(func(p *peoplesweep.ProviderConfig) { p.RequestTimeout = 0 }), "request_timeout"},
		{"negative timeout", providerMutation(func(p *peoplesweep.ProviderConfig) { p.RequestTimeout = -time.Second }), "request_timeout"},
		{"output budget below one request", func(c *peoplesweep.Config) {
			c.Budgets.MaxOutputTokensPerPerson = 4095
		}, "at least 4096"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := validConfig()
			test.mutate(&config)
			_, err := config.Profile()
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestConfigAllowsExplicitAnonymousLoopback(t *testing.T) {
	for _, endpoint := range []string{
		"http://127.0.0.1:11434/v1",
		"http://[::1]:11434/v1",
		"http://localhost:11434/v1",
	} {
		t.Run(endpoint, func(t *testing.T) {
			config := validConfig()
			mutateActiveProvider(&config, func(p *peoplesweep.ProviderConfig) {
				p.Endpoint = endpoint
				p.Auth = peoplesweep.AuthNone
				p.Credential = peoplesweep.CredentialNone
				p.CredentialEnv = ""
			})

			profile, err := config.Profile()
			require.NoError(t, err)
			assert.Equal(t, peoplesweep.AuthNone, profile.Auth)
			assert.Empty(t, profile.CredentialRef)
		})
	}
}

func TestConfigAllowsAuthenticatedLoopbackHTTP(t *testing.T) {
	config := validConfig()
	mutateActiveProvider(&config, func(p *peoplesweep.ProviderConfig) {
		p.Endpoint = "http://127.0.0.1:11434/v1"
	})

	require.NoError(t, config.Validate())
}

// compatibleHTTPProvider returns a provider profile that satisfies every
// per-protocol contract the corresponding HTTP driver enforces at Prepare.
func compatibleHTTPProvider(protocol peoplesweep.Protocol) peoplesweep.ProviderConfig {
	provider := peoplesweep.ProviderConfig{
		Protocol: protocol, Endpoint: "https://api.example.test/v1", Model: "model-test",
		Credential: peoplesweep.CredentialEnv, CredentialEnv: "TEST_KEY",
		OutputMode:       peoplesweep.OutputModeNativeJSONSchema,
		RetentionPosture: "zero_retention", TrainingPosture: "no_training",
		AllowedSources: []peoplesweep.SourceClass{peoplesweep.SourceConversationText},
		SourceSince:    "2025-01-01", RequestTimeout: time.Minute,
	}
	switch protocol {
	case peoplesweep.ProtocolOpenAIChat:
		provider.Auth = peoplesweep.AuthBearer
		provider.TokenLimitParameter = "max_completion_tokens"
	case peoplesweep.ProtocolAnthropicMessages:
		provider.Auth = peoplesweep.AuthXAPIKey
	case peoplesweep.ProtocolGoogleGenerateContent:
		provider.Auth = peoplesweep.AuthGoogleAPIKey
	default:
		provider.Auth = peoplesweep.AuthBearer
	}
	return provider
}

// TestConfigValidationRejectsProtocolIncompatibleHTTPProfiles pins the
// protocol-specific contracts at startup/profile validation time. These
// combinations are rejected by the corresponding driver at request
// preparation, so accepting them in config validation only defers the same
// permanent failure to every scheduled sweep.
func TestConfigValidationRejectsProtocolIncompatibleHTTPProfiles(t *testing.T) {
	tests := []struct {
		name     string
		protocol peoplesweep.Protocol
		mutate   func(*peoplesweep.ProviderConfig)
		want     string
	}{
		{
			name:     "anthropic bearer auth",
			protocol: peoplesweep.ProtocolAnthropicMessages,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.Auth = peoplesweep.AuthBearer },
			want:     `anthropic_messages requires auth "x_api_key"`,
		},
		{
			name:     "anthropic google api key auth",
			protocol: peoplesweep.ProtocolAnthropicMessages,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.Auth = peoplesweep.AuthGoogleAPIKey },
			want:     `anthropic_messages requires auth "x_api_key"`,
		},
		{
			name:     "anthropic empty auth",
			protocol: peoplesweep.ProtocolAnthropicMessages,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.Auth = "" },
			want:     `anthropic_messages requires auth "x_api_key"`,
		},
		{
			name:     "anthropic unknown auth",
			protocol: peoplesweep.ProtocolAnthropicMessages,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.Auth = "unknown" },
			want:     `anthropic_messages requires auth "x_api_key"`,
		},
		{
			name:     "anthropic json object output",
			protocol: peoplesweep.ProtocolAnthropicMessages,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.OutputMode = peoplesweep.OutputModeJSONObject },
			want:     `not supported by anthropic_messages`,
		},
		{
			name:     "anthropic reasoning effort",
			protocol: peoplesweep.ProtocolAnthropicMessages,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.ReasoningEffort = "high" },
			want:     "reasoning settings are not supported by anthropic_messages",
		},
		{
			name:     "anthropic enabled reasoning mode",
			protocol: peoplesweep.ProtocolAnthropicMessages,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.ReasoningMode = "enabled" },
			want:     "reasoning settings are not supported by anthropic_messages",
		},
		{
			name:     "google bearer auth",
			protocol: peoplesweep.ProtocolGoogleGenerateContent,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.Auth = peoplesweep.AuthBearer },
			want:     `google_generate_content requires auth "google_api_key"`,
		},
		{
			name:     "google x api key auth",
			protocol: peoplesweep.ProtocolGoogleGenerateContent,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.Auth = peoplesweep.AuthXAPIKey },
			want:     `google_generate_content requires auth "google_api_key"`,
		},
		{
			name:     "google unknown auth",
			protocol: peoplesweep.ProtocolGoogleGenerateContent,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.Auth = "unknown" },
			want:     `google_generate_content requires auth "google_api_key"`,
		},
		{
			name:     "google json object output",
			protocol: peoplesweep.ProtocolGoogleGenerateContent,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.OutputMode = peoplesweep.OutputModeJSONObject },
			want:     "not supported by google_generate_content",
		},
		{
			name:     "google reasoning effort",
			protocol: peoplesweep.ProtocolGoogleGenerateContent,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.ReasoningEffort = "high" },
			want:     "reasoning settings are not supported by google_generate_content",
		},
		{
			name:     "google disabled reasoning mode",
			protocol: peoplesweep.ProtocolGoogleGenerateContent,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.ReasoningMode = "disabled" },
			want:     "reasoning settings are not supported by google_generate_content",
		},
		{
			name:     "openai responses enabled reasoning mode",
			protocol: peoplesweep.ProtocolOpenAIResponses,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.ReasoningMode = "enabled" },
			want:     `reasoning_mode "enabled" is not supported by openai_responses`,
		},
		{
			name:     "openai responses disabled reasoning mode",
			protocol: peoplesweep.ProtocolOpenAIResponses,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.ReasoningMode = "disabled" },
			want:     `reasoning_mode "disabled" is not supported by openai_responses`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			provider := compatibleHTTPProvider(test.protocol)
			test.mutate(&provider)

			_, err := configWithProvider(provider).Profile()
			require.ErrorContains(t, err, test.want)
		})
	}
}

// TestConfigValidationAcceptsNegotiatedProtocolCapabilities proves the
// centralized contract accepts exactly the combinations capability
// negotiation can persist for onboarding candidates, including all
// negotiated output modes, token-limit parameters, and reasoning settings
// each supported protocol can emit.
func TestConfigValidationAcceptsNegotiatedProtocolCapabilities(t *testing.T) {
	tests := []struct {
		name     string
		protocol peoplesweep.Protocol
		mutate   func(*peoplesweep.ProviderConfig)
	}{
		{
			name:     "chat native schema max completion tokens",
			protocol: peoplesweep.ProtocolOpenAIChat,
		},
		{
			name:     "chat native schema max tokens",
			protocol: peoplesweep.ProtocolOpenAIChat,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.TokenLimitParameter = "max_tokens" },
		},
		{
			name:     "chat json object",
			protocol: peoplesweep.ProtocolOpenAIChat,
			mutate: func(p *peoplesweep.ProviderConfig) {
				p.OutputMode = peoplesweep.OutputModeJSONObject
				p.TokenLimitParameter = "max_tokens"
			},
		},
		{
			name:     "chat prompt json",
			protocol: peoplesweep.ProtocolOpenAIChat,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.OutputMode = peoplesweep.OutputModePromptJSON },
		},
		{
			name:     "chat negotiated reasoning",
			protocol: peoplesweep.ProtocolOpenAIChat,
			mutate: func(p *peoplesweep.ProviderConfig) {
				p.OutputMode = peoplesweep.OutputModePromptJSON
				p.ReasoningEffort = "high"
				p.ReasoningMode = "enabled"
			},
		},
		{
			name:     "chat disabled reasoning mode",
			protocol: peoplesweep.ProtocolOpenAIChat,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.ReasoningMode = "disabled" },
		},
		{
			name:     "responses json object",
			protocol: peoplesweep.ProtocolOpenAIResponses,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.OutputMode = peoplesweep.OutputModeJSONObject },
		},
		{
			name:     "responses prompt json",
			protocol: peoplesweep.ProtocolOpenAIResponses,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.OutputMode = peoplesweep.OutputModePromptJSON },
		},
		{
			name:     "responses negotiated reasoning effort",
			protocol: peoplesweep.ProtocolOpenAIResponses,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.ReasoningEffort = "high" },
		},
		{
			name:     "responses provider default reasoning mode",
			protocol: peoplesweep.ProtocolOpenAIResponses,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.ReasoningMode = "provider_default" },
		},
		{
			name:     "anthropic native schema",
			protocol: peoplesweep.ProtocolAnthropicMessages,
		},
		{
			name:     "anthropic prompt json",
			protocol: peoplesweep.ProtocolAnthropicMessages,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.OutputMode = peoplesweep.OutputModePromptJSON },
		},
		{
			name:     "anthropic provider default reasoning mode",
			protocol: peoplesweep.ProtocolAnthropicMessages,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.ReasoningMode = "provider_default" },
		},
		{
			name:     "google native schema",
			protocol: peoplesweep.ProtocolGoogleGenerateContent,
		},
		{
			name:     "google prompt json",
			protocol: peoplesweep.ProtocolGoogleGenerateContent,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.OutputMode = peoplesweep.OutputModePromptJSON },
		},
		{
			name:     "google provider default reasoning mode",
			protocol: peoplesweep.ProtocolGoogleGenerateContent,
			mutate:   func(p *peoplesweep.ProviderConfig) { p.ReasoningMode = "provider_default" },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			provider := compatibleHTTPProvider(test.protocol)
			if test.mutate != nil {
				test.mutate(&provider)
			}

			profile, err := configWithProvider(provider).Profile()
			require.NoError(t, err)
			require.NoError(t, profile.Validate())
		})
	}
}

func TestRemovedDocumentSourceIsIgnored(t *testing.T) {
	for name, documentOnly := range map[string]bool{"mixed sources": false, "document only": true} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			peoplesweep.ResetDocumentTextWarningForTest()
			t.Cleanup(peoplesweep.ResetDocumentTextWarningForTest)
			var warnings bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&warnings, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			cfg := validConfig()
			for name, provider := range cfg.Providers {
				if documentOnly {
					provider.AllowedSources = nil
				}
				provider.AllowedSources = append(provider.AllowedSources, peoplesweep.SourceDocumentText)
				cfg.Providers[name] = provider
			}
			original := cfg
			original.Providers = maps.Clone(cfg.Providers)
			cfg.ApplyDefaults()
			if documentOnly {
				assert.Contains(warnings.String(), "people sweep disabled because allowed_sources contains only retired sources")
			} else {
				assert.NotContains(warnings.String(), "people sweep disabled because allowed_sources contains only retired sources")
			}
			assert.Contains(warnings.String(), "document_text was removed; drop it from allowed_sources")
			original.ApplyDefaults()
			assert.Equal(1, strings.Count(warnings.String(), "document_text was removed; drop it from allowed_sources"))
			require.NoError(cfg.Validate())
			assert.Equal(!documentOnly, cfg.Enabled)
			for _, provider := range cfg.Providers {
				assert.NotContains(provider.AllowedSources, peoplesweep.SourceDocumentText)
			}
			if cfg.Enabled {
				profile, err := cfg.Profile()
				require.NoError(err)
				assert.NotContains(profile.AllowedSources, peoplesweep.SourceDocumentText)
			}
		})
	}
}

func TestSharedProvider(t *testing.T) {
	shared := &peoplesweep.SharedProvider{Version: 1, Label: "Local app", Endpoint: "http://127.0.0.1:8080/v1", Model: "model", Generation: "one", CredentialEnv: "SHARED_TEST_KEY"}
	require.NoError(t, shared.Validate())
	t.Setenv("SHARED_TEST_KEY", "synthetic")
	assert.True(t, shared.Available())
	for _, mutate := range []func(*peoplesweep.SharedProvider){
		func(s *peoplesweep.SharedProvider) { s.Version = 2 },
		func(s *peoplesweep.SharedProvider) { s.Endpoint = "https://example.test/v1" },
		func(s *peoplesweep.SharedProvider) { s.Model = "" },
		func(s *peoplesweep.SharedProvider) { s.Generation = "" },
		func(s *peoplesweep.SharedProvider) { s.CredentialEnv = "bad-name" },
	} {
		invalid := *shared
		mutate(&invalid)
		assert.Error(t, invalid.Validate())
	}
	config := validConfig()
	config.Shared = shared
	provider := config.Providers["default"]
	provider.PresetID = "shared"
	config.Providers["default"] = provider
	config.ApplyDefaults()
	first, err := config.Profile()
	require.NoError(t, err)
	changed := *shared
	changed.Generation = "two"
	config.Shared = &changed
	config.ApplyDefaults()
	second, err := config.Profile()
	require.NoError(t, err)
	assert.NotEqual(t, first.Fingerprint, second.Fingerprint)
	var absent *peoplesweep.SharedProvider
	assert.False(t, absent.Available())
	t.Setenv("SHARED_TEST_KEY", "")
	assert.False(t, shared.Available())
}
