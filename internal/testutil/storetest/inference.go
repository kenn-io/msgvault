package storetest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
)

func InferenceProfile(t *testing.T) peoplesweep.ProviderProfile {
	t.Helper()
	config := peoplesweep.Config{
		Enabled:  true,
		Provider: peoplesweep.ProviderSelection{Name: "default"},
		Providers: map[string]peoplesweep.ProviderConfig{"default": {
			Protocol:            peoplesweep.ProtocolOpenAIChat,
			Endpoint:            "https://api.example.test/v1",
			Model:               "gpt-test",
			Auth:                peoplesweep.AuthBearer,
			Credential:          peoplesweep.CredentialEnv,
			CredentialEnv:       "TEST_KEY",
			OutputMode:          peoplesweep.OutputModeNativeJSONSchema,
			TokenLimitParameter: "max_completion_tokens",
			RetentionPosture:    "zero_retention",
			TrainingPosture:     "no_training",
			AllowedSources: []peoplesweep.SourceClass{
				peoplesweep.SourceConversationText,
			},
			SourceSince:    "2025-01-01",
			RequestTimeout: time.Minute,
		}},
	}
	config.ApplyDefaults()
	profile, err := config.Profile()
	require.NoError(t, err)
	return profile
}

func TrackingPerson(t *testing.T) (*store.Store, *store.Person) {
	t.Helper()
	fixture := New(t)
	participant := fixture.EnsureParticipant(
		"tracked@example.com", "tracked", "example.com")
	person, _, err := fixture.Store.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	return fixture.Store, person
}
