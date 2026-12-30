package cmd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personenrollment"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/providerconsent"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
)

func savePeopleCredentialForTest(t *testing.T, store peoplesweep.CredentialStore, name, endpoint, value string) {
	t.Helper()
	revision, _, err := store.Revision(name, endpoint)
	require.NoError(t, err)
	_, err = store.SaveIfRevision(name, endpoint, value, revision)
	require.NoError(t, err)
}

// writeLegacyPeopleCredentialForTest writes a key file in the format older
// releases used. Windows drops inherited access from older children when the
// shared store first secures the tokens directory, so the store is created first
// there; other OSes keep the real upgrade order, with no store yet.
func writeLegacyPeopleCredentialForTest(t *testing.T, tokensDir, name, contents string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		unused := providercredentials.PeopleProviderID("unused-fixture")
		empty, err := providercredentials.Read(tokensDir)
		require.NoError(t, err)
		absent, err := empty.Revision(unused)
		require.NoError(t, err)
		_, err = providercredentials.DeleteIfRevision(tokensDir, absent, unused, func() error { return nil })
		require.NoError(t, err)
	}
	path := filepath.Join(tokensDir, "people-providers", name+".json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	return path
}

func personProviderTestConfig() peoplesweep.Config {
	config := peoplesweep.Config{
		Enabled:  true,
		Provider: peoplesweep.ProviderSelection{Name: "default"},
		Providers: map[string]peoplesweep.ProviderConfig{"default": {
			Protocol: peoplesweep.ProtocolOpenAIChat, Endpoint: "https://provider.example/v1",
			Model: "test-model", Auth: peoplesweep.AuthBearer,
			Credential: peoplesweep.CredentialEnv, CredentialEnv: "TEST_PROVIDER_KEY",
			OutputMode:          peoplesweep.OutputModeNativeJSONSchema,
			TokenLimitParameter: "max_completion_tokens",
			RetentionPosture:    "zero_data_retention", TrainingPosture: "no_training",
			AllowedSources: []peoplesweep.SourceClass{
				peoplesweep.SourceMeetingText, peoplesweep.SourceConversationText,
			},
			SourceSince: "2025-01-01", SourceUntil: "2025-12-31",
			RequestTimeout: time.Second,
		}},
	}
	config.ApplyDefaults()
	return config
}

func retainedPersonProviderTestConfig(
	t *testing.T,
	configured peoplesweep.Config,
) (string, config.ConfigFile) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	before, err := config.ReadConfigFile(path)
	require.NoError(t, err)
	edits := []config.TableEdit{{
		Path: []string{"people", "sweep"}, Values: map[string]any{
			"enabled": configured.Enabled, "provider": configured.Provider.Name,
		},
	}}
	for name, provider := range configured.Providers {
		edits = append(edits, config.TableEdit{
			Path: []string{"people", "sweep", "providers", name}, Values: personProviderTableValues(provider),
		})
	}
	after, err := config.EditConfigTables(path, before.ETag, edits)
	require.NoError(t, err)
	return path, after
}

func configuredPersonProvider(config peoplesweep.Config) peoplesweep.ProviderConfig {
	return config.Providers[config.Provider.Name]
}

func mutateConfiguredPersonProvider(
	config *peoplesweep.Config,
	mutate func(*peoplesweep.ProviderConfig),
) {
	provider := configuredPersonProvider(*config)
	mutate(&provider)
	config.Providers[config.Provider.Name] = provider
}

type fixedPersonProviderChecker struct {
	response peoplesweep.StructuredResponse
	err      error
	calls    atomic.Int64
}

type grantFailingPersonProviderStore struct {
	personProviderStore

	err error
}

func (s *grantFailingPersonProviderStore) GrantPersonInferenceConsent(
	context.Context,
	string,
	string,
) (*providerconsent.Record, bool, error) {
	return nil, false, s.err
}

func (c *fixedPersonProviderChecker) Check(context.Context) (peoplesweep.StructuredResponse, error) {
	c.calls.Add(1)
	return c.response, c.err
}

func localPersonProviderDeps(
	config peoplesweep.Config,
	st personProviderStore,
	checker personProviderChecker,
) personProviderCommandDeps {
	return personProviderCommandDeps{
		config: func() peoplesweep.Config { return config },
		openStore: func() (personProviderStore, func(), error) {
			return st, func() {}, nil
		},
		openReadStore: func() (personProviderStore, func(), error) {
			return st, func() {}, nil
		},
		newChecker: func(peoplesweep.Config, personProviderStore, personProviderSetupDeps) (personProviderChecker, error) {
			return checker, nil
		},
		isDaemonSubprocess: func() bool { return true },
	}
}

func historicalPersonProviderProfile(
	t *testing.T,
	st *store.Store,
	profile peoplesweep.ProviderProfile,
	withCheck bool,
	withActiveConsent bool,
) peoplesweep.ProviderProfile {
	t.Helper()
	return historicalPersonProviderProfileWithMutation(
		t, st, profile, "", nil, withCheck, withActiveConsent)
}

func historicalPersonProviderProfileWithMutation(
	t *testing.T,
	st *store.Store,
	profile peoplesweep.ProviderProfile,
	oldProgram string,
	mutate func(*peoplesweep.ProviderProfile),
	withCheck bool,
	withActiveConsent bool,
) peoplesweep.ProviderProfile {
	t.Helper()
	_, err := st.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(t, err)
	if withCheck {
		require.NoError(t, st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
			ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now().UTC(),
			DriverVersion: profile.DriverVersion, OutputMode: profile.OutputMode,
			ModelVersion: "historical-model-v1",
		}))
	}
	if withActiveConsent {
		_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "cli")
		require.NoError(t, err)
	}
	historical := profile
	if mutate != nil {
		mutate(&historical)
	}
	if oldProgram == "" {
		oldProgram = strings.Repeat("a", len(profile.ProgramFingerprint))
	}
	historical.ProgramFingerprint = oldProgram
	historical.PolicyJSON = testProviderPolicyJSON(t, historical)
	digest := sha256.Sum256(historical.PolicyJSON)
	historical.Fingerprint = hex.EncodeToString(digest[:])
	allowedSources, err := json.Marshal(historical.AllowedSources)
	require.NoError(t, err)
	disclosedFields, err := json.Marshal(historical.DisclosedPacketFields)
	require.NoError(t, err)
	if withCheck {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
			DELETE FROM person_inference_checks WHERE profile_fingerprint = ?`), profile.Fingerprint)
		require.NoError(t, err)
	}
	if withActiveConsent {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
			DELETE FROM provider_consents WHERE purpose = 'people_inference' AND fingerprint = ?`), profile.Fingerprint)
		require.NoError(t, err)
	}
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE person_inference_profiles
		SET fingerprint = ?, provider_kind = ?, endpoint = ?, model = ?,
			api_key_env = ?, allow_anonymous = ?, auth_scheme = ?,
			credential_source = ?, credential_ref = ?, output_mode = ?,
			token_limit_parameter = ?, reasoning_effort = ?, reasoning_mode = ?,
			driver_version = ?, retention_posture = ?, training_posture = ?,
			allowed_sources = ?, source_since = ?, source_until = NULLIF(?, ''),
			allow_sensitive = ?, execution_boundary = ?, packet_renderer_policy = ?,
			program_fingerprint = ?, disclosed_packet_fields = ?, policy_json = ?
		WHERE fingerprint = ?`), historical.Fingerprint, string(historical.Protocol),
		historical.Endpoint, historical.Model, historical.CredentialRef,
		historical.Auth == peoplesweep.AuthNone, string(historical.Auth),
		string(historical.Credential), historical.CredentialRef,
		string(historical.OutputMode), historical.TokenLimitParameter,
		historical.ReasoningEffort, historical.ReasoningMode, historical.DriverVersion,
		historical.RetentionPosture, historical.TrainingPosture, string(allowedSources),
		historical.SourceSince, historical.SourceUntil, historical.AllowSensitive,
		historical.ExecutionBoundary, historical.PacketRendererPolicy,
		historical.ProgramFingerprint, string(disclosedFields), string(historical.PolicyJSON),
		profile.Fingerprint)
	require.NoError(t, err)
	if withCheck {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
			INSERT INTO person_inference_checks
				(profile_fingerprint, checked_at, driver_version, output_mode, model_version)
			VALUES (?, CURRENT_TIMESTAMP, ?, ?, ?)`), historical.Fingerprint,
			historical.DriverVersion, historical.OutputMode, "historical-model-v1")
		require.NoError(t, err)
	}
	if withActiveConsent {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
			INSERT INTO provider_consents (purpose, id, fingerprint, granted_by)
			SELECT 'people_inference', COALESCE(MAX(id), 0) + 1, ?, ?
			FROM provider_consents WHERE purpose = 'people_inference'`), historical.Fingerprint, "cli")
		require.NoError(t, err)
	}
	return historical
}

func testProviderPolicyJSON(
	t *testing.T,
	profile peoplesweep.ProviderProfile,
) json.RawMessage {
	t.Helper()
	typeOfProfile := reflect.TypeOf(profile)
	value := reflect.ValueOf(profile)
	fields := make([]reflect.StructField, 0, value.NumField()-2)
	values := make([]reflect.Value, 0, value.NumField()-2)
	for index := range value.NumField() {
		field := typeOfProfile.Field(index)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "fingerprint" || name == "" || name == "-" {
			continue
		}
		fields = append(fields, field)
		values = append(values, value.Field(index))
	}
	policy := reflect.New(reflect.StructOf(fields)).Elem()
	for index, fieldValue := range values {
		policy.Field(index).Set(fieldValue)
	}
	encoded, err := json.Marshal(policy.Interface())
	require.NoError(t, err)
	return encoded
}

func semanticPersonProviderTestConfig() vector.Config {
	return vector.Config{
		Enabled: true,
		Backend: "sqlite-vec",
		Embeddings: vector.EmbeddingsConfig{
			Endpoint: "https://embedding.example.test/v1", APIFormat: vector.APIFormatOpenAI,
			Model: "semantic-person-model", APIKeyEnv: "SEMANTIC_PERSON_KEY",
			Dimension: 4, BatchSize: 8,
		},
		People: vector.PeopleConfig{
			Enabled: true, RetentionPosture: "zero_data_retention", TrainingPosture: "no_training",
		},
	}
}

func historicalSemanticPersonProviderProfile(t *testing.T) vector.SemanticPersonEmbeddingProfile {
	t.Helper()
	profile := vector.SemanticPersonEmbeddingProfile{
		Fingerprint:      "f002512c98b050443ebd3c113fc18199c48ed6ef2d27d70b62328c6bbac3d250",
		Purpose:          "semantic_person_embeddings",
		Destination:      "https://embedding.example.test/v1/embeddings",
		APIFormat:        vector.APIFormatOpenAI,
		Model:            "semantic-person-model",
		APIKeyEnv:        "SEMANTIC_PERSON_KEY",
		RetentionPosture: "zero_data_retention",
		TrainingPosture:  "no_training",
		RendererPolicy:   "person-semantic-v1",
		DisclosedFieldClasses: []string{
			"active_relationship_counterpart_labels_and_display_names",
			"current_employment_title_role_department_location_description",
			"current_organization_alternate_names_categories_description_domain_kind",
			"current_organization_coarse_locations",
			"current_organization_name",
			"person_alternate_names",
			"person_categories",
			"person_coarse_locations",
			"person_display_name",
			"person_searchable_non_sensitive_custom_attributes_excluding_email_phone_date_timestamp",
		},
		CorpusScope: "all_durable_people",
		PolicyJSON:  json.RawMessage(`{"purpose":"semantic_person_embeddings","destination":"https://embedding.example.test/v1/embeddings","api_format":"openai","model":"semantic-person-model","api_key_env":"SEMANTIC_PERSON_KEY","retention_posture":"zero_data_retention","training_posture":"no_training","renderer_policy":"person-semantic-v1","disclosed_field_classes":["active_relationship_counterpart_labels_and_display_names","current_employment_title_role_department_location_description","current_organization_alternate_names_categories_description_domain_kind","current_organization_coarse_locations","current_organization_name","person_alternate_names","person_categories","person_coarse_locations","person_display_name","person_searchable_non_sensitive_custom_attributes_excluding_email_phone_date_timestamp"],"corpus_scope":"all_durable_people"}`),
	}
	require.NoError(t, profile.Validate())
	return profile
}

func executePersonProviderCommand(
	t *testing.T,
	deps personProviderCommandDeps,
	args ...string,
) (string, error) {
	t.Helper()
	return executePersonProviderCommandContext(t.Context(), t, deps, args...)
}

func executePersonProviderCommandContext(
	ctx context.Context,
	t *testing.T,
	deps personProviderCommandDeps,
	args ...string,
) (string, error) {
	t.Helper()
	root := &cobra.Command{Use: "msgvault"}
	person := &cobra.Command{Use: "person"}
	person.AddCommand(newPersonProviderCommand(deps))
	root.AddCommand(person)
	root.SetArgs(append([]string{"person", "provider"}, args...))
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&output)
	err := root.ExecuteContext(ctx)
	return output.String(), err
}

func TestPersonProviderStatusReportsExactPolicyWithoutMutation(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	config := personProviderTestConfig()
	profile, err := config.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	deps := localPersonProviderDeps(config, st, nil)

	human, err := executePersonProviderCommand(t, deps, "status")
	require.NoError(err)
	assert.Contains(human, profile.Fingerprint)
	assert.Contains(human, "https://provider.example/v1")
	assert.Contains(human, "test-model")
	assert.Contains(human, "zero_data_retention")
	assert.Contains(human, "conversation_text, meeting_text")
	assert.Contains(human, "2025-01-01 through 2025-12-31")
	assert.Contains(human, "Sensitive content: denied")
	assert.Contains(human, "Packet renderer: person-sweep-packet-v1")
	assert.Contains(human, "Extraction program fingerprint: "+peoplesweep.ProgramFingerprint())
	assert.Contains(human, personBriefProviderDisclosureLine)
	assert.Contains(human, personFactProviderDisclosureLine)
	assert.Contains(human, "Disclosed packet field classes:")
	for _, field := range []string{
		"person_id", "program_identity", "catalog", "current_projection",
		"unresolved_claims", "seed_evidence", "retrieved_context",
	} {
		assert.Contains(human, "- "+field)
	}
	assert.Contains(human, "Consent: inactive")

	jsonOutput, err := executePersonProviderCommand(t, deps, "status", "--json")
	require.NoError(err)
	var got personProviderStatusOutput
	require.NoError(json.Unmarshal([]byte(jsonOutput), &got))
	assert.Equal(profile.Fingerprint, got.Profile.Fingerprint)
	assert.False(got.Consent.Active)
	assert.False(got.Consent.ProfileExists)
}

func TestPersonProviderStatusReportsStaleProgram(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	config := personProviderTestConfig()
	current, err := config.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	historicalPersonProviderProfile(t, st, current, true, true)
	deps := localPersonProviderDeps(config, st, nil)

	human, err := executePersonProviderCommand(t, deps, "status")
	require.NoError(err)
	assert.Contains(human, "different extraction program")
	assert.Contains(human, "msgvault person provider reverify default --yes")
	jsonOutput, err := executePersonProviderCommand(t, deps, "status", "--json")
	require.NoError(err)
	var got map[string]any
	require.NoError(json.Unmarshal([]byte(jsonOutput), &got))
	assert.Equal("default", got["name"])
	assert.Equal(true, got["stale_program_check"])
	assert.Equal(true, got["stale_program_consent"])
}

func TestPersonProviderStatusStaleProgramNegativeSpace(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	changed := personProviderTestConfig()
	mutateConfiguredPersonProvider(&changed, func(provider *peoplesweep.ProviderConfig) {
		provider.Model = "different-model"
	})
	changedProfile, err := changed.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	historicalPersonProviderProfile(t, st, changedProfile, true, true)
	deps := localPersonProviderDeps(personProviderTestConfig(), st, nil)
	output, err := executePersonProviderCommand(t, deps, "status", "default", "--json")
	require.NoError(err)
	assert.NotContains(output, "stale_program_check")
	assert.NotContains(output, "stale_program_consent")

	st = testutil.NewSQLiteTestStore(t)
	current, err := personProviderTestConfig().Profile()
	require.NoError(err)
	historicalPersonProviderProfile(t, st, current, false, false)
	deps = localPersonProviderDeps(personProviderTestConfig(), st, nil)
	output, err = executePersonProviderCommand(t, deps, "status", "default", "--json")
	require.NoError(err)
	assert.NotContains(output, "stale_program_check")
	assert.NotContains(output, "stale_program_consent")

	st = testutil.NewSQLiteTestStore(t)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), current)
	require.NoError(err)
	require.NoError(st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
		ProfileFingerprint: current.Fingerprint, CheckedAt: time.Now().UTC(),
		DriverVersion: current.DriverVersion, OutputMode: current.OutputMode,
		ModelVersion: "current-model-v1",
	}))
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), current.Fingerprint, "cli")
	require.NoError(err)
	deps = localPersonProviderDeps(personProviderTestConfig(), st, nil)
	output, err = executePersonProviderCommand(t, deps, "status", "default", "--json")
	require.NoError(err)
	assert.NotContains(output, "stale_program_check")
	assert.NotContains(output, "stale_program_consent")

	st = testutil.NewSQLiteTestStore(t)
	current, err = personProviderTestConfig().Profile()
	require.NoError(err)
	historicalPersonProviderProfile(t, st, current, false, true)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), current)
	require.NoError(err)
	require.NoError(st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
		ProfileFingerprint: current.Fingerprint, CheckedAt: time.Now().UTC(),
		DriverVersion: current.DriverVersion, OutputMode: current.OutputMode,
		ModelVersion: "current-model-v1",
	}))
	deps = localPersonProviderDeps(personProviderTestConfig(), st, nil)
	output, err = executePersonProviderCommand(t, deps, "status", "default", "--json")
	require.NoError(err)
	var checkPresent map[string]any
	require.NoError(json.Unmarshal([]byte(output), &checkPresent))
	_, hasStaleCheck := checkPresent["stale_program_check"]
	assert.False(hasStaleCheck)
	assert.Equal(true, checkPresent["stale_program_consent"])

	for _, test := range []struct {
		name   string
		mutate func(*peoplesweep.ProviderProfile)
	}{
		{name: "endpoint", mutate: func(profile *peoplesweep.ProviderProfile) {
			profile.Endpoint = "https://changed.example/v1"
		}},
		{name: "source scope", mutate: func(profile *peoplesweep.ProviderProfile) {
			profile.AllowedSources = []peoplesweep.SourceClass{peoplesweep.SourceConversationText}
		}},
		{name: "renderer", mutate: func(profile *peoplesweep.ProviderProfile) {
			profile.PacketRendererPolicy = "changed-renderer"
		}},
		{name: "disclosed fields", mutate: func(profile *peoplesweep.ProviderProfile) {
			profile.DisclosedPacketFields = []string{"person_id"}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			st := testutil.NewSQLiteTestStore(t)
			current, err := personProviderTestConfig().Profile()
			require.NoError(err)
			historicalPersonProviderProfileWithMutation(
				t, st, current, "", test.mutate, true, true)
			deps := localPersonProviderDeps(personProviderTestConfig(), st, nil)
			output, err := executePersonProviderCommand(t, deps, "status", "default", "--json")
			require.NoError(err)
			assert.NotContains(output, "stale_program_check")
			assert.NotContains(output, "stale_program_consent")
		})
	}

	st = testutil.NewSQLiteTestStore(t)
	current, err = personProviderTestConfig().Profile()
	require.NoError(err)
	historical := historicalPersonProviderProfile(t, st, current, true, true)
	_, err = st.RevokePersonInferenceConsent(t.Context(), historical.Fingerprint, "cli")
	require.NoError(err)
	deps = localPersonProviderDeps(personProviderTestConfig(), st, nil)
	output, err = executePersonProviderCommand(t, deps, "status", "default", "--json")
	require.NoError(err)
	var revoked map[string]any
	require.NoError(json.Unmarshal([]byte(output), &revoked))
	assert.Equal(true, revoked["stale_program_check"])
	assert.NotContains(output, "stale_program_consent")

	st = testutil.NewSQLiteTestStore(t)
	current, err = personProviderTestConfig().Profile()
	require.NoError(err)
	historicalPersonProviderProfileWithMutation(
		t, st, current, strings.Repeat("a", len(current.ProgramFingerprint)), nil, true, true)
	historicalPersonProviderProfileWithMutation(
		t, st, current, strings.Repeat("b", len(current.ProgramFingerprint)), nil, true, true)
	deps = localPersonProviderDeps(personProviderTestConfig(), st, nil)
	output, err = executePersonProviderCommand(t, deps, "status", "default", "--json")
	require.NoError(err)
	assert.Contains(output, `"stale_program_check":true`)
	assert.Contains(output, `"stale_program_consent":true`)
}

func TestPersonProviderReverifyRequiresConfirmation(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	config := personProviderTestConfig()
	checker := &fixedPersonProviderChecker{}
	storeOpens := 0
	deps := localPersonProviderDeps(config, nil, checker)
	deps.openStore = func() (personProviderStore, func(), error) {
		storeOpens++
		return nil, func() {}, errors.New("store must not open")
	}
	output, err := executePersonProviderCommand(t, deps, "reverify", "default")
	require.ErrorContains(err, "--yes")
	assert.Contains(output, "People inference provider disclosure")
	assert.Zero(storeOpens)
	assert.Zero(checker.calls.Load())
}

func TestPersonProviderReverifyDoesNotGrantAfterCheckFailure(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	config := personProviderTestConfig()
	profile, err := config.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(err)
	require.NoError(st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
		ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now().UTC(),
		DriverVersion: profile.DriverVersion, OutputMode: profile.OutputMode,
		ModelVersion: "prior-model-v1",
	}))
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "cli")
	require.NoError(err)
	checker := &fixedPersonProviderChecker{err: errors.New("synthetic check failed")}
	deps := localPersonProviderDeps(config, st, checker)
	_, err = executePersonProviderCommand(t, deps, "reverify", "default", "--yes")
	require.ErrorContains(err, "synthetic check failed")
	assert.Equal(int64(1), checker.calls.Load())
	status, err := st.GetPersonInferenceConsentStatus(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.True(status.Active)
	check, err := st.GetPersonInferenceCheck(t.Context(), profile.Fingerprint)
	require.NoError(err)
	require.NotNil(check)
	assert.Equal("prior-model-v1", check.ModelVersion)
}

func TestPersonProviderReverifyRunsCheckThenGrantsExactConsent(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	config := personProviderTestConfig()
	profile, err := config.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	historical := historicalPersonProviderProfile(t, st, profile, true, true)
	checker := &fixedPersonProviderChecker{response: peoplesweep.StructuredResponse{
		Output: []byte(`{"ok":true,"secret":"provider-output"}`), ProviderRequestID: "req-reverify",
		ProviderVersion: profile.DriverVersion, ModelVersion: "current-model-v1",
	}}
	deps := localPersonProviderDeps(config, st, checker)
	output, err := executePersonProviderCommand(t, deps, "reverify", "--yes", "--json")
	require.NoError(err)
	var status personProviderStatusOutput
	require.NoError(json.Unmarshal([]byte(output), &status))
	assert.Equal(profile.Fingerprint, status.Profile.Fingerprint)
	assert.True(status.Consent.Active)
	assert.Equal(int64(1), checker.calls.Load())
	active, err := st.HasActivePersonInferenceConsent(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.True(active)
	oldActive, err := st.HasActivePersonInferenceConsent(t.Context(), historical.Fingerprint)
	require.NoError(err)
	assert.True(oldActive)
	assert.NotContains(output, "provider-output")
	firstConsentID := status.Consent.Consent.ID
	output, err = executePersonProviderCommand(t, deps, "reverify", "default", "--yes", "--json")
	require.NoError(err)
	require.NoError(json.Unmarshal([]byte(output), &status))
	assert.Equal(firstConsentID, status.Consent.Consent.ID)
	assert.Equal(int64(2), checker.calls.Load())
}

func TestPersonProviderReverifyReturnsGrantFailureAfterCheck(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	config := personProviderTestConfig()
	profile, err := config.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	checker := &fixedPersonProviderChecker{response: peoplesweep.StructuredResponse{
		ProviderRequestID: "req-reverify", ProviderVersion: profile.DriverVersion,
		ModelVersion: "current-model-v1",
	}}
	grantErr := errors.New("synthetic consent grant failed")
	wrapped := &grantFailingPersonProviderStore{personProviderStore: st, err: grantErr}
	deps := localPersonProviderDeps(config, wrapped, checker)

	_, err = executePersonProviderCommand(t, deps, "reverify", "default", "--yes")
	require.ErrorIs(err, grantErr)
	assert.Equal(int64(1), checker.calls.Load())
	check, err := st.GetPersonInferenceCheck(t.Context(), profile.Fingerprint)
	require.NoError(err)
	require.NotNil(check)
	assert.Equal("current-model-v1", check.ModelVersion)
	consent, err := st.GetPersonInferenceConsentStatus(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.False(consent.Active)
}

func TestPersonProviderReverifySelectsDisabledNamedProfile(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	config := personProviderTestConfig()
	config.Enabled = false
	profileConfig := config
	profileConfig.Enabled = true
	profile, err := profileConfig.Profile()
	require.NoError(err)
	checker := &fixedPersonProviderChecker{response: peoplesweep.StructuredResponse{
		Output: []byte(`{"ok":true}`), ProviderVersion: profile.DriverVersion,
		ModelVersion: "disabled-profile-v1",
	}}
	st := testutil.NewSQLiteTestStore(t)
	deps := localPersonProviderDeps(config, st, checker)
	output, err := executePersonProviderCommand(t, deps, "reverify", "default", "--yes", "--json")
	require.NoError(err)
	var status personProviderStatusOutput
	require.NoError(json.Unmarshal([]byte(output), &status))
	assert.Equal(profile.Fingerprint, status.Profile.Fingerprint)
	assert.True(status.Consent.Active)
	assert.Equal(int64(1), checker.calls.Load())
}

func TestPersonProviderDisclosureDestination(t *testing.T) {
	for _, test := range []struct {
		name, preset, supplier, want, absent string
	}{
		{"shared", "shared", "Partner", "Provider: the provider set in Partner", "Destination:"},
		{"other", "openai", "", "Destination: https://example.test/v1", "Provider: the provider set in"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			printPersonProviderDisclosure(&output, peoplesweep.ProviderProfile{
				PresetID: test.preset, SupplierLabel: test.supplier, Endpoint: "https://example.test/v1",
			})
			assert.Contains(t, output.String(), test.want)
			assert.NotContains(t, output.String(), test.absent)
		})
	}
}

func TestPersonProviderConsentDisclosesBeforeConfirmationAndIsIdempotent(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	config := personProviderTestConfig()
	profile, err := config.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	deps := localPersonProviderDeps(config, st, nil)

	disclosure, err := executePersonProviderCommand(t, deps, "consent")
	require.ErrorContains(err, "--yes")
	assert.Contains(disclosure, "People inference provider disclosure")
	assert.Contains(disclosure, "Authentication: environment variable TEST_PROVIDER_KEY")
	status, err := st.GetPersonInferenceConsentStatus(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.False(status.ProfileExists, "unconfirmed disclosure must not mutate the store")

	first, err := executePersonProviderCommand(t, deps, "consent", "--yes", "--json")
	require.NoError(err)
	var firstStatus personProviderStatusOutput
	require.NoError(json.Unmarshal([]byte(first), &firstStatus))
	require.NotNil(firstStatus.Consent.Consent)
	assert.True(firstStatus.Consent.Active)
	assert.Equal("cli", firstStatus.Consent.Consent.GrantedBy)

	second, err := executePersonProviderCommand(t, deps, "consent", "--yes", "--json")
	require.NoError(err)
	var secondStatus personProviderStatusOutput
	require.NoError(json.Unmarshal([]byte(second), &secondStatus))
	require.NotNil(secondStatus.Consent.Consent)
	assert.Equal(firstStatus.Consent.Consent.ID, secondStatus.Consent.Consent.ID)
}

// TestPersonProviderSemanticSelectorDisclosesGlobalCorpusAndPersistsOnlyExactPolicy
// catches the CLI hiding curated egress scope or granting people-sweep consent
// instead of the selected semantic-person policy.
func TestPersonProviderSemanticSelectorDisclosesGlobalCorpusAndPersistsOnlyExactPolicy(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	deps := localPersonProviderDeps(personProviderTestConfig(), st, nil)
	semanticConfig := semanticPersonProviderTestConfig()
	deps.vectorConfig = func() vector.Config { return semanticConfig }
	t.Setenv("SEMANTIC_PERSON_KEY", "credential-value-must-not-be-disclosed")

	disclosure, err := executePersonProviderCommand(
		t, deps, "consent", "--semantic-embeddings",
	)
	must.ErrorContains(err, "--yes")
	profile, profileErr := semanticConfig.SemanticPersonEmbeddingProfile()
	must.NoError(profileErr)
	check.Contains(disclosure, "Semantic person embedding provider disclosure")
	check.Contains(disclosure, "Purpose: semantic_person_embeddings")
	check.Contains(disclosure, "Fingerprint: "+profile.Fingerprint)
	check.Contains(disclosure, "Destination: https://embedding.example.test/v1/embeddings")
	check.Contains(disclosure, "API format: openai")
	check.Contains(disclosure, "Model: semantic-person-model")
	check.Contains(disclosure, "Authentication: environment variable SEMANTIC_PERSON_KEY")
	check.Contains(disclosure, "Provider assertions: retention=zero_data_retention, training=no_training")
	check.Contains(disclosure, "Renderer policy: person-semantic-v1")
	check.Contains(disclosure, "Disclosed curated document field classes:")
	check.Contains(disclosure,
		"Caller-supplied query egress: free-text semantic person search queries are sent to the embedding provider.")
	check.Contains(disclosure, "Corpus scope: all_durable_people")
	check.Contains(disclosure, "[vector.embed.scope] does not filter curated people")
	const queryDisclosureToken = "caller_supplied_free_text_query_for_semantic_person_search"
	for _, field := range vector.SemanticPersonDisclosedFieldClasses() {
		if field == queryDisclosureToken {
			continue
		}
		check.Contains(disclosure, "- "+field)
	}
	check.NotContains(disclosure, "- "+queryDisclosureToken)
	check.NotContains(disclosure, "credential-value-must-not-be-disclosed")
	statusDisclosure, err := executePersonProviderCommand(
		t, deps, "status", "--semantic-embeddings",
	)
	must.NoError(err)
	check.Contains(statusDisclosure, "Corpus scope: all_durable_people")
	check.Contains(statusDisclosure, "Consent: inactive")

	status, err := st.GetPersonSemanticEmbeddingConsentStatus(t.Context(), profile.Fingerprint)
	must.NoError(err)
	check.False(status.ProfileExists, "disclosure without --yes must not persist")

	output, err := executePersonProviderCommand(
		t, deps, "consent", "--semantic-embeddings", "--yes", "--json",
	)
	must.NoError(err)
	var got personSemanticProviderStatusOutput
	must.NoError(json.Unmarshal([]byte(output), &got))
	check.Equal(profile.Fingerprint, got.Profile.Fingerprint)
	check.True(got.Consent.Active)
	inferenceProfiles, err := st.ListPersonInferenceProfiles(t.Context())
	must.NoError(err)
	check.Empty(inferenceProfiles, "semantic selector must not create a people-sweep grant")

	_, err = executePersonProviderCommand(
		t, deps, "revoke", "--semantic-embeddings", "--json",
	)
	must.NoError(err)
	active, err := st.HasActivePersonSemanticEmbeddingConsent(t.Context(), profile.Fingerprint)
	must.NoError(err)
	check.False(active)
}

// TestSemanticPersonProviderStatusAllPreservesHistoricalQueryDisclosure
// catches status --all claiming that a stored pre-expansion profile disclosed
// caller search queries when its immutable policy did not.
func TestSemanticPersonProviderStatusAllPreservesHistoricalQueryDisclosure(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	historical := historicalSemanticPersonProviderProfile(t)
	_, err := st.EnsurePersonSemanticEmbeddingProfile(t.Context(), historical)
	must.NoError(err)
	deps := localPersonProviderDeps(personProviderTestConfig(), st, nil)

	output, err := executePersonProviderCommand(
		t, deps, "status", "--semantic-embeddings", "--all",
	)
	must.NoError(err)
	check.Contains(output, "Fingerprint: "+historical.Fingerprint)
	check.Contains(output, "Disclosed curated document field classes:")
	check.NotContains(output, "Caller-supplied query egress:")
	check.NotContains(output, "caller_supplied_free_text_query_for_semantic_person_search")

	profiles, err := st.ListPersonSemanticEmbeddingProfiles(t.Context())
	must.NoError(err)
	must.Len(profiles, 1)
	check.Equal(historical.Fingerprint, profiles[0].Fingerprint)
	check.Equal(historical.DisclosedFieldClasses, profiles[0].DisclosedFieldClasses)
	check.JSONEq(string(historical.PolicyJSON), string(profiles[0].PolicyJSON))
}

func TestSemanticPersonProviderStatusAndRevokeResolveDisabledCurrentPolicy(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	semanticConfig := semanticPersonProviderTestConfig()
	profile, err := semanticConfig.SemanticPersonEmbeddingProfile()
	must.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	_, err = st.EnsurePersonSemanticEmbeddingProfile(t.Context(), profile)
	must.NoError(err)
	_, _, err = st.GrantPersonSemanticEmbeddingConsent(
		t.Context(), profile.Fingerprint, "cli",
	)
	must.NoError(err)
	semanticConfig.Enabled = false
	semanticConfig.People.Enabled = false
	deps := localPersonProviderDeps(personProviderTestConfig(), st, nil)
	deps.vectorConfig = func() vector.Config { return semanticConfig }

	statusOutput, err := executePersonProviderCommand(
		t, deps, "status", "--semantic-embeddings", "--json",
	)
	must.NoError(err)
	var status personSemanticProviderStatusOutput
	must.NoError(json.Unmarshal([]byte(statusOutput), &status))
	checks.Equal(profile.Fingerprint, status.Profile.Fingerprint)
	checks.True(status.Consent.Active)

	revokeOutput, err := executePersonProviderCommand(
		t, deps, "revoke", "--semantic-embeddings", "--json",
	)
	must.NoError(err)
	var revoked personSemanticProviderStatusOutput
	must.NoError(json.Unmarshal([]byte(revokeOutput), &revoked))
	checks.Equal(profile.Fingerprint, revoked.Profile.Fingerprint)
	checks.False(revoked.Consent.Active)

	_, err = executePersonProviderCommand(
		t, deps, "consent", "--semantic-embeddings", "--yes",
	)
	must.ErrorIs(err, vector.ErrSemanticPersonEmbeddingsDisabled,
		"only consent requires semantic person embeddings to be enabled")
}

func TestPersonProviderRevokeIsIdempotent(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	config := personProviderTestConfig()
	profile, err := config.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(err)
	require.NoError(st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
		ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now(),
		DriverVersion: profile.DriverVersion, OutputMode: profile.OutputMode, ModelVersion: profile.Model,
	}))
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "cli")
	require.NoError(err)
	deps := localPersonProviderDeps(config, st, nil)

	first, err := executePersonProviderCommand(t, deps, "revoke", "--json")
	require.NoError(err)
	var firstStatus personProviderStatusOutput
	require.NoError(json.Unmarshal([]byte(first), &firstStatus))
	assert.False(firstStatus.Consent.Active)
	assert.NotNil(firstStatus.Check, "ordinary consent revocation preserves the successful check")
	require.NotNil(firstStatus.Consent.LastRevoked)
	assert.Equal("cli", *firstStatus.Consent.LastRevoked.RevokedBy)

	second, err := executePersonProviderCommand(t, deps, "revoke", "--json")
	require.NoError(err)
	var secondStatus personProviderStatusOutput
	require.NoError(json.Unmarshal([]byte(second), &secondStatus))
	assert.Equal(firstStatus.Consent.LastRevoked.ID, secondStatus.Consent.LastRevoked.ID)
}

func TestPersonProviderListsAndRevokesAllGrantsWhenConfigIsDisabled(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	config := personProviderTestConfig()
	profile, err := config.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(err)
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "cli")
	require.NoError(err)

	config.Enabled = false
	deps := localPersonProviderDeps(config, st, nil)
	listed, err := executePersonProviderCommand(t, deps, "status", "--all", "--json")
	require.NoError(err)
	var listOutput personProviderStatusesOutput
	require.NoError(json.Unmarshal([]byte(listed), &listOutput))
	require.Len(listOutput.Profiles, 1)
	assert.Equal(profile.Fingerprint, listOutput.Profiles[0].Profile.Fingerprint)
	assert.True(listOutput.Profiles[0].Consent.Active)

	revoked, err := executePersonProviderCommand(t, deps, "revoke", "--all", "--json")
	require.NoError(err)
	var revokeOutput personProviderRevokeAllOutput
	require.NoError(json.Unmarshal([]byte(revoked), &revokeOutput))
	assert.Equal(int64(1), revokeOutput.Revoked)
	require.Len(revokeOutput.Profiles, 1)
	assert.False(revokeOutput.Profiles[0].Consent.Active)
	require.NotNil(revokeOutput.Profiles[0].Consent.LastRevoked)

	active, err := st.HasActivePersonInferenceConsent(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.False(active)
}

func TestPersonProviderCheckOmitsProviderOutput(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	checker := &fixedPersonProviderChecker{response: peoplesweep.StructuredResponse{
		Output:            json.RawMessage(`{"ok":true,"secret":"provider-output"}`),
		ProviderRequestID: "req-safe",
		ProviderVersion:   peoplesweep.OpenAIChatProviderVersion,
		ModelVersion:      "test-model-v1",
		Usage:             peoplesweep.TokenUsage{InputTokens: 12, OutputTokens: 3},
	}}
	deps := localPersonProviderDeps(personProviderTestConfig(), st, checker)

	output, err := executePersonProviderCommand(t, deps, "check", "--json")
	require.NoError(err)
	assert.JSONEq(`{
		"ok":true,
		"provider_request_id":"req-safe",
		"model":"test-model",
		"usage":{"input_tokens":12,"output_tokens":3}
	}`, output)
	assert.NotContains(output, "provider-output")
	assert.Equal(int64(1), checker.calls.Load())
	profile, profileErr := personProviderTestConfig().Profile()
	require.NoError(profileErr)
	check, checkErr := st.GetPersonInferenceCheck(t.Context(), profile.Fingerprint)
	require.NoError(checkErr)
	require.NotNil(check)
	assert.Equal(profile.Fingerprint, check.ProfileFingerprint)
	assert.Equal("test-model-v1", check.ModelVersion)
}

// TestPersonProviderCheckAcceptsAProfileName catches the command checking the
// active provider when the operator explicitly named a different saved one.
func TestPersonProviderCheckAcceptsAProfileName(t *testing.T) {
	newAssert := assert.New
	assert := assert.New(t)
	require := require.New(t)
	config := personProviderTestConfig()
	beta := configuredPersonProvider(config)
	beta.Endpoint = "https://beta.example.test/v1"
	beta.Model = "beta-model"
	config.Providers["beta"] = beta
	selected := config
	selected.Provider = peoplesweep.ProviderSelection{Name: "beta"}
	betaProfile, err := selected.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	checker := &fixedPersonProviderChecker{response: peoplesweep.StructuredResponse{
		Output:            json.RawMessage(`{"ok":true}`),
		ProviderRequestID: "req-beta",
		ProviderVersion:   betaProfile.DriverVersion,
		ModelVersion:      "beta-model-v1",
	}}
	deps := localPersonProviderDeps(config, st, checker)
	deps.newChecker = func(got peoplesweep.Config, _ personProviderStore, _ personProviderSetupDeps) (personProviderChecker, error) {
		assert := newAssert(t)
		assert.Equal("beta", got.Provider.Name)
		return checker, nil
	}

	output, err := executePersonProviderCommand(t, deps, "check", "beta", "--json")
	require.NoError(err)
	assert.Contains(output, `"model":"beta-model"`)
	checked, err := st.HasSuccessfulPersonInferenceCheck(t.Context(), betaProfile.Fingerprint)
	require.NoError(err)
	assert.True(checked)
	activeProfile, err := config.Profile()
	require.NoError(err)
	activeChecked, err := st.HasSuccessfulPersonInferenceCheck(t.Context(), activeProfile.Fingerprint)
	require.NoError(err)
	assert.False(activeChecked)
}

// TestPersonProviderCheckAcceptsAttestedCodexDriverIdentity catches the
// check gate rejecting the codex_app_server driver's attested
// "codex-app-server-v2:<attestation-digest>" identity: profiles configure
// the bare driver family, so eligibility must accept the family prefix while
// still requiring a canonical attestation digest suffix.
func TestPersonProviderCheckAcceptsAttestedCodexDriverIdentity(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	config := commandCodexConfig()
	profile, err := config.Profile()
	require.NoError(err)
	attested := peoplesweep.CodexAppServerProviderVersion + ":" +
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	st := testutil.NewSQLiteTestStore(t)
	checker := &fixedPersonProviderChecker{response: peoplesweep.StructuredResponse{
		Output: json.RawMessage(`{"ok":true}`), ProviderRequestID: "req-codex",
		ProviderVersion: attested, ModelVersion: "gpt-test-v1",
	}}
	deps := localPersonProviderDeps(config, st, checker)

	output, err := executePersonProviderCommand(t, deps, "check", "--json")
	require.NoError(err)
	assert.Contains(output, `"ok":true`)
	checked, err := st.GetPersonInferenceCheck(t.Context(), profile.Fingerprint)
	require.NoError(err)
	require.NotNil(checked)
	assert.Equal(profile.DriverVersion, checked.DriverVersion)
}

func TestPersonProviderCheckRejectsUnsafeAttestedCodexDriverIdentity(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	config := commandCodexConfig()
	profile, err := config.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	checker := &fixedPersonProviderChecker{response: peoplesweep.StructuredResponse{
		Output: json.RawMessage(`{"ok":true}`), ProviderRequestID: "req-codex",
		ProviderVersion: peoplesweep.CodexAppServerProviderVersion + ":not-an-attestation-digest",
		ModelVersion:    "gpt-test-v1",
	}}
	deps := localPersonProviderDeps(config, st, checker)

	_, err = executePersonProviderCommand(t, deps, "check")
	require.ErrorContains(err, "mismatched driver version")
	checked, err := st.GetPersonInferenceCheck(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.Nil(checked)
}

// TestPersonProviderListAndUseRequireExactVerification catches list resolving
// credentials or use selecting a profile whose immutable fingerprint has not
// passed the saved synthetic check gate.
func TestPersonProviderListAndUseRequireExactVerification(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	configured := personProviderTestConfig()
	beta := configuredPersonProvider(configured)
	beta.Endpoint = "https://beta.example.test/v1"
	beta.Model = "beta-model"
	beta.Credential = peoplesweep.CredentialStored
	beta.CredentialEnv = ""
	configured.Providers["beta"] = beta
	path, snapshot := retainedPersonProviderTestConfig(t, configured)
	st := testutil.NewSQLiteTestStore(t)
	var edits []config.TableEdit
	deps := localPersonProviderDeps(configured, st, nil)
	deps.openReadStore = deps.openStore
	deps.openStore = func() (personProviderStore, func(), error) {
		require.FailNow(t, "provider use must not acquire the direct-writer store")
		return nil, nil, assert.AnError
	}
	deps.readConfigFile = func() (config.ConfigFile, error) {
		return snapshot, nil
	}
	deps.editConfigTables = func(ifMatch string, got []config.TableEdit) (config.ConfigFile, error) {
		checks.Equal(snapshot.ETag, ifMatch)
		edits = append([]config.TableEdit(nil), got...)
		return config.ConfigFile{ETag: `"sha256-new"`, Exists: true}, nil
	}
	deps.configHomeDir = func() string { return filepath.Dir(path) }

	listed, err := executePersonProviderCommand(t, deps, "list", "--json")
	must.NoError(err)
	checks.Contains(listed, `"name":"default"`)
	checks.Contains(listed, `"name":"beta"`)
	checks.Contains(listed, `"active":true`)
	checks.NotContains(listed, "provider-secret-canary")

	_, err = executePersonProviderCommand(t, deps, "use", "beta")
	must.ErrorContains(err, "successful check")
	checks.Empty(edits)

	selected := configured
	selected.Provider = peoplesweep.ProviderSelection{Name: "beta"}
	profile, err := selected.Profile()
	must.NoError(err)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
	must.NoError(err)
	must.NoError(st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
		ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now().UTC(),
		DriverVersion: profile.DriverVersion, OutputMode: profile.OutputMode,
		ModelVersion: "beta-model-v1",
	}))

	used, err := executePersonProviderCommand(t, deps, "use", "beta")
	must.NoError(err)
	checks.Contains(used, `beta`)
	must.Len(edits, 1)
	checks.Equal([]string{"people", "sweep"}, edits[0].Path)
	checks.Equal(map[string]any{"enabled": true, "provider": "beta"}, edits[0].Values)
}

func TestPersonProviderUseVerifiesFingerprintFromSameConfigSnapshot(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	path, loaded := providerSetupConfigFile(t)
	startup := loaded.People.Sweep
	startup.Enabled = true
	startupProfile, err := startup.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), startupProfile)
	require.NoError(err)
	require.NoError(st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
		ProfileFingerprint: startupProfile.Fingerprint, CheckedAt: time.Now().UTC(),
		DriverVersion: startupProfile.DriverVersion, OutputMode: startupProfile.OutputMode,
		ModelVersion: "startup-model-v1",
	}))
	snapshot, err := config.ReadConfigFile(path)
	require.NoError(err)
	changed := configuredPersonProvider(startup)
	changed.Model = "operator-changed-model"
	_, err = config.EditConfigTables(path, snapshot.ETag, []config.TableEdit{{
		Path:   []string{"people", "sweep", "providers", "default"},
		Values: personProviderTableValues(changed),
	}})
	require.NoError(err)

	deps := localPersonProviderDeps(startup, st, nil)
	deps.config = func() peoplesweep.Config { return startup }
	deps.readConfigFile = func() (config.ConfigFile, error) { return config.ReadConfigFile(path) }
	editCalls := 0
	deps.editConfigTables = func(string, []config.TableEdit) (config.ConfigFile, error) {
		editCalls++
		return config.ConfigFile{}, nil
	}

	_, err = executePersonProviderCommand(t, deps, "use", "default")
	require.ErrorContains(err, "successful check")
	assert.Zero(editCalls)
}

// TestPersonProviderUseAndRemoveRejectRemoteDaemonBeforeAnyLocalWrite pins
// the remote trust boundary for config mutations: with a configured remote
// daemon, provider use and remove must refuse before reading config,
// probing stores, or proxying anything. The remote daemon reads its own
// host's config file, so a local edit would report success while the
// daemon's scheduled sweeps keep their startup configuration forever.
func TestPersonProviderUseAndRemoveRejectRemoteDaemonBeforeAnyLocalWrite(t *testing.T) {
	for _, operation := range []string{"use", "remove"} {
		t.Run(operation, func(t *testing.T) {
			assertAnError := assert.AnError
			assert := assert.New(t)
			require := require.New(t)
			calls := 0
			deps := personProviderCommandDeps{
				remoteConfigured:   func() bool { return true },
				config:             func() peoplesweep.Config { calls++; return personProviderTestConfig() },
				isDaemonSubprocess: func() bool { calls++; return false },
				providerStoreOwnedByDaemon: func(context.Context) (bool, error) {
					calls++
					return true, nil
				},
				openStore: func() (personProviderStore, func(), error) {
					calls++
					return nil, nil, assertAnError
				},
				openReadStore: func() (personProviderStore, func(), error) {
					calls++
					return nil, nil, assertAnError
				},
				readConfigFile: func() (config.ConfigFile, error) {
					calls++
					return config.ConfigFile{}, assertAnError
				},
				editConfigTables: func(string, []config.TableEdit) (config.ConfigFile, error) {
					calls++
					return config.ConfigFile{}, assertAnError
				},
				restoreConfigFile: func(config.ConfigFile, config.ConfigFile) (config.ConfigFile, error) {
					calls++
					return config.ConfigFile{}, assertAnError
				},
				configHomeDir: func() string { calls++; return "" },
				proxy: func(*cobra.Command, []string, map[string]string) error {
					calls++
					return assertAnError
				},
				setup: personProviderSetupDeps{
					credentials: countingCredentialStore{calls: &calls},
				},
			}

			_, err := executePersonProviderCommand(t, deps, operation, "remote-provider")
			require.Error(err)
			assert.Contains(err.Error(), "remote daemon")
			assert.Contains(err.Error(), "--local")
			assert.Zero(calls,
				"remote %s must not read config, open stores, touch credentials, or proxy anything", operation)
		})
	}
}

// personProviderMutationNoticeFixture builds deps whose retained config file
// holds a checked "beta" profile and records which routing boundaries a
// mutation crossed (ownership probe, direct store, proxied revoke, edits).
func personProviderMutationNoticeFixture(
	t *testing.T,
	isDaemonSubprocess bool,
	daemonOwnsStore bool,
) (personProviderCommandDeps, *[]string) {
	t.Helper()
	configured := personProviderTestConfig()
	beta := configuredPersonProvider(configured)
	beta.Model = "beta-model"
	configured.Providers["beta"] = beta
	path, _ := retainedPersonProviderTestConfig(t, configured)
	selected := configured
	selected.Provider = peoplesweep.ProviderSelection{Name: "beta"}
	selected.Enabled = true
	profile, err := selected.Profile()
	require.NoError(t, err)
	st := testutil.NewSQLiteTestStore(t)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(t, err)
	require.NoError(t, st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
		ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now().UTC(),
		DriverVersion: profile.DriverVersion, OutputMode: profile.OutputMode,
		ModelVersion: "beta-model-v1",
	}))
	events := []string{}
	record := func(event string) { events = append(events, event) }
	deps := personProviderCommandDeps{
		config:             func() peoplesweep.Config { return configured },
		isDaemonSubprocess: func() bool { return isDaemonSubprocess },
		providerStoreOwnedByDaemon: func(context.Context) (bool, error) {
			record("ownership")
			return daemonOwnsStore, nil
		},
		openStore: func() (personProviderStore, func(), error) {
			record("store")
			return st, func() {}, nil
		},
		openReadStore: func() (personProviderStore, func(), error) {
			record("read-store")
			return st, func() {}, nil
		},
		readConfigFile: func() (config.ConfigFile, error) {
			record("read")
			return config.ReadConfigFile(path)
		},
		editConfigTables: func(etag string, edits []config.TableEdit) (config.ConfigFile, error) {
			record("edit")
			return config.EditConfigTables(path, etag, edits)
		},
		restoreConfigFile: func(published, before config.ConfigFile) (config.ConfigFile, error) {
			record("restore")
			return config.RestoreConfigFile(path, published, before)
		},
		configHomeDir: func() string { return filepath.Dir(path) },
		removeWithDaemon: func(ctx context.Context, name, etag string) error {
			record("daemon-remove")
			_, err := personenrollment.NewService(&config.Config{HomeDir: filepath.Dir(path)}, st, "cli").RemoveProfile(ctx, etag, name, nil)
			return err
		},
		proxy: func(*cobra.Command, []string, map[string]string) error {
			record("proxy")
			return nil
		},
	}
	return deps, &events
}

// TestPersonProviderUseAndRemoveRecommendDaemonRestartWhenDaemonKeepsStartupConfig
// pins the local half of the mutation boundary: a successful local config
// mutation reports a pending restart only when a daemon keeps its startup
// config. Removal refuses subprocess execution because it needs the parent
// daemon's running policy, and uses the Settings operation from the frontend.
func TestPersonProviderUseAndRemoveRecommendDaemonRestartWhenDaemonKeepsStartupConfig(t *testing.T) {
	scenarios := []struct {
		name               string
		isDaemonSubprocess bool
		daemonOwnsStore    bool
		wantNotice         bool
	}{
		{name: "daemon subprocess", isDaemonSubprocess: true, daemonOwnsStore: false, wantNotice: true},
		{name: "frontend with running local daemon", isDaemonSubprocess: false, daemonOwnsStore: true, wantNotice: true},
		{name: "frontend without daemon", isDaemonSubprocess: false, daemonOwnsStore: false, wantNotice: false},
	}
	for _, operation := range []struct {
		verb    string
		success string
	}{
		{verb: "use", success: "Selected people provider profile"},
		{verb: "remove", success: "Removed people provider profile"},
	} {
		for _, scenario := range scenarios {
			t.Run(operation.verb+" "+scenario.name, func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				deps, events := personProviderMutationNoticeFixture(
					t, scenario.isDaemonSubprocess, scenario.daemonOwnsStore)
				output, err := executePersonProviderCommand(t, deps, operation.verb, "beta")
				if operation.verb == "remove" && scenario.isDaemonSubprocess {
					require.ErrorContains(err, "cannot identify the running people provider policy")
					assert.NotContains(*events, "store")
					assert.NotContains(*events, "edit")
					return
				}
				require.NoError(err)
				assert.Contains(output, operation.success)
				if scenario.wantNotice {
					assert.Contains(output, "running daemon")
					assert.Contains(output, "msgvault daemon restart")
				} else {
					assert.NotContains(output, "restart")
				}
				if operation.verb == "remove" {
					if scenario.daemonOwnsStore {
						assert.Contains(*events, "daemon-remove")
					} else {
						assert.Contains(*events, "store")
						assert.NotContains(*events, "proxy")
					}
				}
			})
		}
	}
}

// TestPersonProviderUseAndRemoveNoticeLiveIncompatibleDaemon pins the
// restart guidance for a daemon that responds but fails the API
// compatibility check. The compatibility-sensitive ownership signal finds
// no daemon, yet that live process still serves its startup policy. Use
// recommends a restart. Removal must refuse because it cannot revoke the
// running policy through the incompatible daemon. The test uses a responding
// ping endpoint and the runtime record pattern from the restore guards.
func TestPersonProviderUseAndRemoveNoticeLiveIncompatibleDaemon(t *testing.T) {
	cfg := testConfigValue()

	newAssert := assert.New
	newRequire := require.New
	require := require.New(t)
	dataDir := t.TempDir()
	server := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: "v-test",
	}))
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(err, "split listener address")

	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, portText),
		Service: daemonService,
		Version: "v-test",
		Metadata: map[string]string{
			runtimeHost:       host,
			runtimePort:       portText,
			runtimeAPIVersion: strconv.Itoa(daemonAPIVersion + 1),
			runtimeCreateTime: matchingProcessCreateTime(t),
		},
	})
	require.NoError(err, "write incompatible daemon runtime record")

	ctx := t.Context()
	compatible, compatErr := findCompatibleDaemonRuntimeContext(ctx, dataDir)
	require.NoError(compatErr)
	require.Nil(compatible,
		"precondition: the live daemon must fail the compatibility check")
	require.NotNil(findAnyDaemonRuntimeContext(ctx, dataDir),
		"precondition: the incompatible daemon still responds")

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{Data: config.DataConfig{DataDir: dataDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	defaults := defaultPersonProviderCommandDeps()

	for _, operation := range []struct {
		verb    string
		success string
	}{
		{verb: "use", success: "Selected people provider profile"},
		{verb: "remove", success: "Removed people provider profile"},
	} {
		t.Run(operation.verb, func(t *testing.T) {
			assert := newAssert(t)
			require := newRequire(t)
			deps, events := personProviderMutationNoticeFixture(t, false, false)
			defaultOwnership := defaults.providerStoreOwnedByDaemon
			deps.providerStoreOwnedByDaemon = func(ctx context.Context) (bool, error) {
				*events = append(*events, "ownership")
				return defaultOwnership(ctx)
			}
			deps.daemonAliveForRestartNotice = defaults.daemonAliveForRestartNotice
			output, err := executePersonProviderCommandContext(testCtx, t, deps, operation.verb, "beta")
			if operation.verb == "remove" {
				require.ErrorContains(err, "cannot identify the running people provider policy")
				assert.NotContains(*events, "store")
				assert.NotContains(*events, "edit")
				assert.NotContains(*events, "daemon-remove")
				return
			}
			require.NoError(err)
			assert.Contains(output, operation.success)
			assert.Contains(output, "running daemon")
			assert.Contains(output, "msgvault daemon restart")
			assert.Contains(*events, "ownership",
				"routing must still consult the compatibility-sensitive ownership signal")
			assert.NotContains(*events, "proxy",
				"nothing may be proxied to the incompatible daemon")
		})
	}
}

// TestPersonProviderNamedConsentAndRevoke catches profile arguments being
// accepted syntactically but still mutating consent for the active provider.
func TestPersonProviderNamedConsentAndRevoke(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	configured := personProviderTestConfig()
	beta := configuredPersonProvider(configured)
	beta.Endpoint = "https://beta.example.test/v1"
	beta.Model = "beta-model"
	configured.Providers["beta"] = beta
	selected := configured
	selected.Provider = peoplesweep.ProviderSelection{Name: "beta"}
	betaProfile, err := selected.Profile()
	require.NoError(err)
	activeProfile, err := configured.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	deps := localPersonProviderDeps(configured, st, nil)

	_, err = executePersonProviderCommand(t, deps, "consent", "beta", "--yes")
	require.NoError(err)
	betaActive, err := st.HasActivePersonInferenceConsent(t.Context(), betaProfile.Fingerprint)
	require.NoError(err)
	assert.True(betaActive)
	active, err := st.HasActivePersonInferenceConsent(t.Context(), activeProfile.Fingerprint)
	require.NoError(err)
	assert.False(active)

	status, err := executePersonProviderCommand(t, deps, "status", "beta", "--json")
	require.NoError(err)
	assert.Contains(status, betaProfile.Fingerprint)
	_, err = executePersonProviderCommand(t, deps, "revoke", "beta")
	require.NoError(err)
	betaActive, err = st.HasActivePersonInferenceConsent(t.Context(), betaProfile.Fingerprint)
	require.NoError(err)
	assert.False(betaActive)
}

func TestPersonProviderGuardedRevokeRejectsChangedNamedFingerprint(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	configured := personProviderTestConfig()
	profile, err := configured.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(err)
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, personProviderConsentActor)
	require.NoError(err)
	deps := localPersonProviderDeps(configured, st, nil)

	_, err = executePersonProviderCommand(t, deps,
		"revoke", "default", "--if-fingerprint", strings.Repeat("0", 64))
	require.ErrorContains(err, "changed since removal began")
	status, err := st.GetPersonInferenceConsentStatus(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.True(status.Active)
}

func TestPersonProviderNamedStatusAndRevokeWorkWhileSweepDisabled(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	configured := personProviderTestConfig()
	configured.Enabled = false
	selected := configured
	selected.Enabled = true
	profile, err := selected.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(err)
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "cli")
	require.NoError(err)
	deps := localPersonProviderDeps(configured, st, nil)

	status, err := executePersonProviderCommand(t, deps, "status", "default", "--json")
	require.NoError(err)
	assert.Contains(status, profile.Fingerprint)
	_, err = executePersonProviderCommand(t, deps, "revoke", "default")
	require.NoError(err)
	active, err := st.HasActivePersonInferenceConsent(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.False(active)
	_, err = executePersonProviderCommand(t, deps, "consent", "default", "--yes")
	require.NoError(err)
	active, err = st.HasActivePersonInferenceConsent(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.True(active)
}

func TestPersonProviderCommandsRejectInputAndDisabledConfigBeforeStore(t *testing.T) {
	config := personProviderTestConfig()
	var opens atomic.Int64
	deps := localPersonProviderDeps(config, nil, nil)
	deps.openStore = func() (personProviderStore, func(), error) {
		opens.Add(1)
		return nil, func() {}, nil
	}

	for _, operation := range []string{"status", "consent", "revoke", "check"} {
		t.Run(operation+" input", func(t *testing.T) {
			_, err := executePersonProviderCommand(t, deps, operation, "archive.txt")
			require.ErrorContains(t, err, "not configured")
		})
	}
	assert.Zero(t, opens.Load())

	config.Enabled = false
	disabled := localPersonProviderDeps(config, nil, nil)
	disabled.openStore = deps.openStore
	_, err := executePersonProviderCommand(t, disabled, "consent", "--yes")
	require.ErrorContains(t, err, "disabled")
	assert.Zero(t, opens.Load())
}

type unreleasedOperationStarter struct {
	starts atomic.Int64
}

func (s *unreleasedOperationStarter) Start(
	context.Context, peoplesweep.CodexExecutable, []string, []string, string,
) (peoplesweep.RPCProcess, error) {
	s.starts.Add(1)
	return nil, errors.New("unexpected Codex process start")
}

func unreleasedCodexCommandConfig(t *testing.T) peoplesweep.Config {
	t.Helper()
	// Verification hashes the whole file, so a small one stands in for Codex.
	executable := filepath.Join(t.TempDir(), "codex.exe")
	require.NoError(t, os.WriteFile(executable, []byte("not a released codex"), 0o700))
	config := commandCodexConfig()
	mutateConfiguredPersonProvider(&config, func(provider *peoplesweep.ProviderConfig) {
		provider.Executable = executable
	})
	return config
}

func unreleasedCodexCommandDeps(
	t *testing.T,
	config peoplesweep.Config,
	st personProviderStore,
	starter *unreleasedOperationStarter,
) personProviderCommandDeps {
	t.Helper()
	deps := localPersonProviderDeps(config, st, nil)
	deps.newChecker = func(config peoplesweep.Config, st personProviderStore, _ personProviderSetupDeps) (personProviderChecker, error) {
		registry, err := peoplesweep.NewDriverRegistry(nil, starter, peoplesweep.NewReleasedCodexIsolationGate())
		if err != nil {
			return nil, err
		}
		return peoplesweep.NewRunner(config, st, registry,
			peoplesweep.NewCredentialResolver(nil, os.LookupEnv))
	}
	deps.newCodexClient = func(config peoplesweep.Config, _ personProviderSetupDeps) (personProviderCodexClient, error) {
		provider := configuredPersonProvider(config)
		registry, err := peoplesweep.NewDriverRegistry(nil, starter, peoplesweep.NewReleasedCodexIsolationGate())
		if err != nil {
			return nil, err
		}
		driver, err := registry.Driver(provider.Protocol, provider)
		if err != nil {
			return nil, err
		}
		codex, ok := driver.(*peoplesweep.CodexAppServerDriver)
		if !ok {
			return nil, errors.New("expected Codex transport")
		}
		return codex, nil
	}
	return deps
}

// TestCodexUnreleasedOperationsLaunchNothing catches any process-capable CLI
// or transport path bypassing the empty production release registry. Consent
// and revoke remain durable host-only operations.
func TestCodexUnreleasedOperationsLaunchNothing(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	config := unreleasedCodexCommandConfig(t)
	st := testutil.NewSQLiteTestStore(t)
	starter := &unreleasedOperationStarter{}
	deps := unreleasedCodexCommandDeps(t, config, st, starter)
	transport, err := peoplesweep.NewCodexAppServerDriver(
		configuredPersonProvider(config), starter, peoplesweep.NewReleasedCodexIsolationGate(),
	)
	must.NoError(err)
	profile, err := config.Profile()
	must.NoError(err)
	request := peoplesweep.StructuredRequest{
		ProgramID: "unreleased-test", ProgramVersion: "1",
		Sources:   []peoplesweep.SourceDescriptor{{Class: peoplesweep.SourceConversationText, ObservedOn: "2026-08-23"}},
		InputText: `{"synthetic":"packet"}`, SchemaName: "empty",
		JSONSchema:      json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		MaxOutputTokens: 16,
	}
	prepared, err := transport.Prepare(profile, request)
	must.NoError(err)

	operations := []struct {
		name        string
		processable bool
		run         func() error
	}{
		{name: "generation", processable: true, run: func() error {
			_, callErr := transport.GeneratePrepared(t.Context(), profile, peoplesweep.Credential{}, prepared)
			return callErr
		}},
		{name: "login", processable: true, run: func() error {
			_, callErr := executePersonProviderCommand(t, deps, "login")
			return callErr
		}},
		{name: "models", processable: true, run: func() error {
			_, callErr := executePersonProviderCommand(t, deps, "models")
			return callErr
		}},
		{name: "status", run: func() error {
			_, callErr := executePersonProviderCommand(t, deps, "status")
			return callErr
		}},
		{name: "check", processable: true, run: func() error {
			_, callErr := executePersonProviderCommand(t, deps, "check")
			return callErr
		}},
		{name: "consent", run: func() error {
			_, callErr := executePersonProviderCommand(t, deps, "consent", "--yes")
			return callErr
		}},
		{name: "revoke", run: func() error {
			_, callErr := executePersonProviderCommand(t, deps, "revoke")
			return callErr
		}},
	}
	for _, operation := range operations {
		t.Run(operation.name, func(t *testing.T) {
			err := operation.run()
			if operation.processable {
				require.ErrorIs(t, err, peoplesweep.ErrCodexIsolationUnreleased)
				return
			}
			require.NoError(t, err)
		})
	}
	checks.Zero(starter.starts.Load())
	active, err := st.HasActivePersonInferenceConsent(t.Context(), profile.Fingerprint)
	must.NoError(err)
	checks.False(active, "revoke must remain a durable operation after consent")
}

// TestPersonProviderStatusCodexUnreleased catches status leaking operational
// paths or environment values while reporting an unavailable boundary.
func TestPersonProviderStatusCodexUnreleased(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	config := unreleasedCodexCommandConfig(t)
	st := testutil.NewSQLiteTestStore(t)
	starter := &unreleasedOperationStarter{}
	deps := unreleasedCodexCommandDeps(t, config, st, starter)
	authStore := filepath.Join(t.TempDir(), "auth-sensitive-path")
	t.Setenv("CODEX_HOME", authStore)
	t.Setenv("MSGVAULT_STATUS_SECRET", "environment-sensitive-value")

	output, err := executePersonProviderCommand(t, deps, "status")
	must.NoError(err)
	checks.Contains(output, "Codex isolation: unavailable")
	checks.Contains(output, "Execution boundary: "+peoplesweep.CodexExecutionBoundaryV1)
	checks.Contains(output, "Reason: "+peoplesweep.ErrCodexIsolationUnreleased.Error())
	checks.NotContains(output, configuredPersonProvider(config).Executable)
	checks.NotContains(output, authStore)
	checks.NotContains(output, "environment-sensitive-value")
	checks.Zero(starter.starts.Load())
}

type commandCodexProcess struct {
	stdin     *io.PipeWriter
	stdout    *io.PipeReader
	stderr    *io.PipeReader
	serverIn  *io.PipeReader
	serverOut *io.PipeWriter
	serverErr *io.PipeWriter
	done      chan struct{}
	once      sync.Once
}

func newCommandCodexProcess(
	serve func(*bufio.Reader, io.Writer) error,
) *commandCodexProcess {
	serverIn, stdin := io.Pipe()
	stdout, serverOut := io.Pipe()
	stderr, serverErr := io.Pipe()
	process := &commandCodexProcess{
		stdin: stdin, stdout: stdout, stderr: stderr,
		serverIn: serverIn, serverOut: serverOut, serverErr: serverErr,
		done: make(chan struct{}),
	}
	go func() {
		_ = serve(bufio.NewReader(serverIn), serverOut)
		_ = serverOut.Close()
		_ = serverErr.Close()
		_ = serverIn.Close()
		close(process.done)
	}()
	return process
}

func (p *commandCodexProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *commandCodexProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *commandCodexProcess) Stderr() io.ReadCloser { return p.stderr }
func (p *commandCodexProcess) Wait() error           { <-p.done; return nil }
func (p *commandCodexProcess) Kill() error {
	p.once.Do(func() {
		_ = p.serverIn.CloseWithError(context.Canceled)
		_ = p.serverOut.CloseWithError(context.Canceled)
		_ = p.serverErr.CloseWithError(context.Canceled)
	})
	return nil
}

type commandCodexStarter struct {
	t       *testing.T
	mu      sync.Mutex
	scripts []func(*bufio.Reader, io.Writer) error
	starts  atomic.Int64
}

func commandCodexTestAbsolutePath() string {
	if runtime.GOOS == "windows" {
		return `C:\attested\codex.exe`
	}
	return "/attested/codex"
}

func (s *commandCodexStarter) Start(
	_ context.Context, executable peoplesweep.CodexExecutable, _ []string, env []string, _ string,
) (peoplesweep.RPCProcess, error) {
	s.starts.Add(1)
	assert.Equal(s.t, commandCodexTestAbsolutePath(), executable.Path())
	assert.NotContains(s.t, env, "ARCHIVE_CREDENTIAL=must-not-forward")
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.scripts) == 0 {
		return nil, errors.New("unexpected Codex process")
	}
	script := s.scripts[0]
	s.scripts = s.scripts[1:]
	return newCommandCodexProcess(func(reader *bufio.Reader, writer io.Writer) error {
		return script(reader, writer)
	}), nil
}

type commandCodexGate struct{}

func (commandCodexGate) Verify(_ context.Context, _, boundary string) (peoplesweep.CodexAttestation, error) {
	return peoplesweep.CodexAttestation{
		ExecutablePath: commandCodexTestAbsolutePath(), Version: "codex-cli 0.149.0",
		ExecutableSHA256:  "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		ExecutionBoundary: boundary,
		LaunchArtifact:    peoplesweep.CodexLaunchArtifactNativeStandaloneV1,
	}, nil
}

func (commandCodexGate) ReverifyForLaunch(peoplesweep.CodexAttestation) error { return nil }

func commandCodexConfig() peoplesweep.Config {
	config := personProviderTestConfig()
	mutateConfiguredPersonProvider(&config, func(provider *peoplesweep.ProviderConfig) {
		*provider = peoplesweep.ProviderConfig{
			Protocol: peoplesweep.ProtocolCodexAppServer, Model: "gpt-test", ReasoningEffort: "high",
			Auth: peoplesweep.AuthNone, Credential: peoplesweep.CredentialNone,
			OutputMode:       peoplesweep.OutputModeNativeJSONSchema,
			RetentionPosture: "zero_data_retention", TrainingPosture: "no_training",
			AllowedSources: []peoplesweep.SourceClass{peoplesweep.SourceConversationText},
			SourceSince:    "2025-01-01", Executable: "codex",
			ExecutionBoundary: peoplesweep.CodexExecutionBoundaryV1, RequestTimeout: time.Second,
		}
	})
	config.ApplyDefaults()
	return config
}

func commandCodexScript(
	t *testing.T,
	methods *[]string,
	operation string,
	result map[string]any,
) func(*bufio.Reader, io.Writer) error {
	t.Helper()
	return func(reader *bufio.Reader, writer io.Writer) error {
		for step, want := range []string{"initialize", "initialized", operation} {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return fmt.Errorf("read command Codex request: %w", err)
			}
			var request struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(line, &request); err != nil {
				return err
			}
			*methods = append(*methods, request.Method)
			wantID := int64(0)
			switch step {
			case 0:
				wantID = 1
			case 2:
				wantID = 2
			}
			if request.Method != want || request.ID != wantID {
				return errors.New("unexpected Codex command transcript")
			}
			if step == 1 {
				continue
			}
			if operation == "account/login/start" && step == 2 {
				assert.Equal(t, "chatgptDeviceCode", request.Params["type"])
			}
			response := map[string]any{"id": request.ID, "result": map[string]any{}}
			if step == 2 {
				response["result"] = result
			}
			encoded, err := json.Marshal(response)
			if err != nil {
				return err
			}
			if _, err := writer.Write(append(encoded, '\n')); err != nil {
				return err
			}
			if operation == "account/login/start" && step == 2 {
				completed, err := json.Marshal(map[string]any{
					"method": "account/login/completed",
					"params": map[string]any{"success": true, "loginId": result["loginId"]},
				})
				if err != nil {
					return err
				}
				if _, err := writer.Write(append(completed, '\n')); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

func codexCommandDeps(
	t *testing.T,
	starter *commandCodexStarter,
	opens *atomic.Int64,
) personProviderCommandDeps {
	t.Helper()
	config := commandCodexConfig()
	deps := localPersonProviderDeps(config, nil, nil)
	deps.openStore = func() (personProviderStore, func(), error) {
		opens.Add(1)
		return nil, func() {}, errors.New("archive store must not be opened")
	}
	deps.newCodexClient = func(config peoplesweep.Config, _ personProviderSetupDeps) (personProviderCodexClient, error) {
		return peoplesweep.NewCodexAppServerDriver(
			configuredPersonProvider(config), starter, commandCodexGate{},
		)
	}
	return deps
}

func TestPersonProviderLoginUsesDeviceCode(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	var methods []string
	starter := &commandCodexStarter{t: t}
	starter.scripts = []func(*bufio.Reader, io.Writer) error{commandCodexScript(t, &methods, "account/login/start", map[string]any{
		"type": "chatgptDeviceCode", "loginId": "login-safe",
		"verificationUrl": "https://auth.example.test/device", "userCode": "ABCD-1234",
		"expiresAt": "2026-08-23T12:30:00Z",
	})}
	var opens atomic.Int64
	t.Setenv("ARCHIVE_CREDENTIAL", "must-not-forward")
	deps := codexCommandDeps(t, starter, &opens)

	output, err := executePersonProviderCommand(t, deps, "login")
	must.NoError(err)
	checks.Contains(output, "https://auth.example.test/device")
	checks.Contains(output, "ABCD-1234")
	checks.Contains(output, "2026-08-23T12:30:00Z")
	checks.NotContains(output, "login-safe")
	checks.Equal([]string{"initialize", "initialized", "account/login/start"}, methods)
	checks.Zero(opens.Load())
}

func TestPersonProviderModelsListsSupportedEfforts(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	var methods []string
	starter := &commandCodexStarter{t: t}
	starter.scripts = []func(*bufio.Reader, io.Writer) error{commandCodexScript(t, &methods, "model/list", map[string]any{
		"data": []any{map[string]any{
			"id": "gpt-test", "model": "gpt-test", "displayName": "Test Model",
			"defaultReasoningEffort": "medium",
			"supportedReasoningEfforts": []any{
				map[string]any{"reasoningEffort": "low", "description": "Fast"},
				map[string]any{"reasoningEffort": "medium", "description": "Balanced"},
			},
		}}, "nextCursor": nil,
	})}
	var opens atomic.Int64
	t.Setenv("ARCHIVE_CREDENTIAL", "must-not-forward")
	deps := codexCommandDeps(t, starter, &opens)

	output, err := executePersonProviderCommand(t, deps, "models")
	must.NoError(err)
	checks.Contains(output, "gpt-test")
	checks.Contains(output, "Test Model")
	checks.Contains(output, "medium")
	checks.Contains(output, "low, medium")
	checks.Equal([]string{"initialize", "initialized", "model/list"}, methods)
	checks.Zero(opens.Load())
}

func TestPersonProviderLoginAndModelsUseConfiguredTimeout(t *testing.T) {
	for _, operation := range []string{"login", "models"} {
		t.Run(operation, func(t *testing.T) {
			// Advance deadlines only once the in-memory provider is waiting; real
			// filesystem setup and runner scheduling must not consume the timeout.
			synctest.Test(t, func(t *testing.T) {
				checks := assert.New(t)
				must := require.New(t)
				starter := &commandCodexStarter{t: t, scripts: []func(*bufio.Reader, io.Writer) error{
					func(reader *bufio.Reader, _ io.Writer) error {
						if _, err := reader.ReadBytes('\n'); err != nil {
							return fmt.Errorf("read silent command Codex request: %w", err)
						}
						_, err := reader.ReadBytes('\n')
						if err != nil {
							return fmt.Errorf("wait for silent command Codex request: %w", err)
						}
						return nil
					},
				}}
				var opens atomic.Int64
				deps := codexCommandDeps(t, starter, &opens)
				config := commandCodexConfig()
				mutateConfiguredPersonProvider(&config, func(provider *peoplesweep.ProviderConfig) {
					provider.RequestTimeout = 30 * time.Millisecond
				})
				deps.config = func() peoplesweep.Config { return config }
				parentCtx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
				defer cancel()
				_, err := executePersonProviderCommandContext(parentCtx, t, deps, operation)
				must.ErrorIs(err, context.DeadlineExceeded)
				must.NoError(parentCtx.Err(), "the provider deadline must expire before the parent deadline")
				checks.Equal(int64(1), starter.starts.Load())
				checks.Zero(opens.Load())
			})
		})
	}
}

func TestPersonProviderCommitmentConsentDisclosure(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	cfg := personProviderTestConfig()
	mutateConfiguredPersonProvider(&cfg, func(provider *peoplesweep.ProviderConfig) {
		provider.AllowSensitive = true
	})
	profile, err := cfg.Profile()
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	deps := localPersonProviderDeps(cfg, st, nil)

	out, err := executePersonProviderCommand(t, deps, "consent", "--commitments")
	require.Error(err)
	assert.Contains(err.Error(), "--yes")
	assert.Contains(out, profile.Fingerprint)
	assert.Contains(out, "email they sent to you", "the disclosure covers mail you receive")
	assert.Contains(out, "This grant covers reading promises only.")
	assert.NotContains(out, personBriefProviderDisclosureLine)

	out, err = executePersonProviderCommand(t, deps, "consent", "--commitments", "--yes")
	require.NoError(err)
	assert.Contains(out, "Commitment consent active.")
	assert.NotContains(out, personBriefProviderDisclosureLine)

	active, err := st.HasActivePersonCommitmentConsent(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.True(active)

	// The daemon can still run a policy that differs from the saved one.
	running := cfg
	running.Providers = maps.Clone(cfg.Providers)
	mutateConfiguredPersonProvider(&running, func(provider *peoplesweep.ProviderConfig) {
		provider.Model = "running-model"
	})
	runningProfile, err := running.Profile()
	require.NoError(err)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), runningProfile)
	require.NoError(err)
	_, _, err = st.GrantPersonCommitmentConsent(t.Context(), runningProfile.Fingerprint, "owner")
	require.NoError(err)
	t.Setenv(runningPeopleProviderEnv, runningProfile.Fingerprint+" "+cfg.Provider.Name)

	_, err = executePersonProviderCommand(t, deps, "revoke", "--commitments")
	require.NoError(err)
	for _, fingerprint := range []string{profile.Fingerprint, runningProfile.Fingerprint} {
		active, err = st.HasActivePersonCommitmentConsent(t.Context(), fingerprint)
		require.NoError(err)
		assert.False(active)
	}
}

var _ personProviderStore = (*store.Store)(nil)

func TestLocalPersonConsentCarryAndRevoke(t *testing.T) {
	st := testutil.NewTestStore(t)
	cfg := semanticPersonProviderTestConfig()
	cfg.Embeddings = vector.EmbeddingsConfig{LocalOnly: true, Model: "nomic-embed-text", Dimension: 768}
	cfg.Enabled, cfg.People.Enabled = true, true
	first, err := cfg.ExactSemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	gate := vector.NewExactSemanticPersonEmbeddingGate(func() (vector.Config, error) { return cfg, nil }, st)
	require.NoError(t, carryLocalPersonConsent(t.Context(), st, cfg))
	require.ErrorIs(t, gate.Check(t.Context()), vector.ErrSemanticPersonEmbeddingConsentRequired)
	_, err = st.EnsurePersonSemanticEmbeddingProfile(t.Context(), first)
	require.NoError(t, err)
	_, _, err = st.GrantPersonSemanticEmbeddingConsent(t.Context(), first.Fingerprint, "test")
	require.NoError(t, err)
	require.NoError(t, carryLocalPersonConsent(t.Context(), st, cfg))
	cfg.Embeddings.Model, cfg.Embeddings.Dimension = embedlocal.Granite30MModel, 384
	require.NoError(t, gate.Check(t.Context()))
	deps := localPersonProviderDeps(personProviderTestConfig(), st, nil)
	deps.vectorConfig = func() vector.Config { return cfg }
	_, err = executePersonProviderCommand(t, deps, "revoke", "--semantic-embeddings")
	require.NoError(t, err)
	cfg.Embeddings = vector.EmbeddingsConfig{LocalOnly: true, Model: "nomic-embed-text", Dimension: 768}
	require.NoError(t, carryLocalPersonConsent(t.Context(), st, cfg))
	require.ErrorIs(t, gate.Check(t.Context()), vector.ErrSemanticPersonEmbeddingConsentRequired)
}

func TestLocalPersonRevokeBeforeCarry(t *testing.T) {
	st := testutil.NewTestStore(t)
	cfg := semanticPersonProviderTestConfig()
	cfg.Embeddings = vector.EmbeddingsConfig{LocalOnly: true, Model: "nomic-embed-text", Dimension: 768}
	exact, err := cfg.ExactSemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	_, err = st.EnsurePersonSemanticEmbeddingProfile(t.Context(), exact)
	require.NoError(t, err)
	_, _, err = st.GrantPersonSemanticEmbeddingConsent(t.Context(), exact.Fingerprint, "test")
	require.NoError(t, err)
	deps := localPersonProviderDeps(personProviderTestConfig(), st, nil)
	deps.vectorConfig = func() vector.Config { return cfg }
	_, err = executePersonProviderCommand(t, deps, "revoke", "--semantic-embeddings")
	require.NoError(t, err)
	require.NoError(t, carryLocalPersonConsent(t.Context(), st, cfg))
	local, err := cfg.SemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	for _, profile := range []vector.SemanticPersonEmbeddingProfile{exact, local} {
		active, err := st.HasActivePersonSemanticEmbeddingConsent(t.Context(), profile.Fingerprint)
		require.NoError(t, err)
		assert.False(t, active)
	}
}

type revokeFailingPersonProviderStore struct {
	personProviderStore

	calls int
	fail  bool
}

func (s *revokeFailingPersonProviderStore) RevokePersonSemanticEmbeddingConsent(ctx context.Context, fingerprint, actor string) (bool, error) {
	s.calls++
	if s.fail && s.calls == 2 {
		return false, errors.New("revoke failed")
	}
	return s.personProviderStore.RevokePersonSemanticEmbeddingConsent(ctx, fingerprint, actor)
}

func TestLocalPersonRevokeRetryAfterLegacyFailure(t *testing.T) {
	st := testutil.NewTestStore(t)
	cfg := semanticPersonProviderTestConfig()
	cfg.Embeddings = vector.EmbeddingsConfig{LocalOnly: true, Model: "nomic-embed-text", Dimension: 768}
	first, err := cfg.ExactSemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	cfg.Embeddings.Model, cfg.Embeddings.Dimension = embedlocal.Granite30MModel, 384
	second, err := cfg.ExactSemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	current, err := cfg.SemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	for _, profile := range []vector.SemanticPersonEmbeddingProfile{first, second, current} {
		_, err = st.EnsurePersonSemanticEmbeddingProfile(t.Context(), profile)
		require.NoError(t, err)
		_, _, err = st.GrantPersonSemanticEmbeddingConsent(t.Context(), profile.Fingerprint, "test")
		require.NoError(t, err)
	}
	externalCfg := cfg
	externalCfg.Embeddings.LocalOnly = false
	externalCfg.Embeddings.Endpoint = "http://localhost:11434/v1"
	external, err := externalCfg.SemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	externalCfg.Embeddings = vector.EmbeddingsConfig{Endpoint: "http://localhost:11434/v1", Model: setupNomicTextModel, Dimension: 768, APIKeyEnv: "MY_OLLAMA_KEY"}
	keyed, err := externalCfg.SemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	otherCfg := cfg
	otherCfg.People.RetentionPosture = "other retention"
	otherCfg.People.TrainingPosture = "other training"
	other, err := otherCfg.ExactSemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	independent := []vector.SemanticPersonEmbeddingProfile{external, keyed, other}
	for _, profile := range independent {
		require.NoError(t, grantPersonSemanticConsent(t.Context(), st, profile))
	}
	wrapped := &revokeFailingPersonProviderStore{personProviderStore: st, fail: true}
	deps := localPersonProviderDeps(personProviderTestConfig(), wrapped, nil)
	deps.vectorConfig = func() vector.Config { return cfg }
	_, err = executePersonProviderCommand(t, deps, "revoke", "--semantic-embeddings")
	require.ErrorContains(t, err, "revoke failed")
	active, err := st.HasActivePersonSemanticEmbeddingConsent(t.Context(), current.Fingerprint)
	require.NoError(t, err)
	assert.True(t, active)
	wrapped.fail = false
	_, err = executePersonProviderCommand(t, deps, "revoke", "--semantic-embeddings")
	require.NoError(t, err)
	for _, profile := range []vector.SemanticPersonEmbeddingProfile{first, second, current} {
		active, err := st.HasActivePersonSemanticEmbeddingConsent(t.Context(), profile.Fingerprint)
		require.NoError(t, err)
		assert.False(t, active)
	}
	for _, profile := range independent {
		active, err := st.HasActivePersonSemanticEmbeddingConsent(t.Context(), profile.Fingerprint)
		require.NoError(t, err)
		assert.True(t, active, "expected consent to remain active for %s (%s)", profile.Model, profile.APIKeyEnv)
	}
}

func TestPersonProviderDisclosureFileCredential(t *testing.T) {
	var out bytes.Buffer
	printPersonProviderDisclosure(&out, peoplesweep.ProviderProfile{Credential: peoplesweep.CredentialFile, CredentialRef: "/tmp/key"})
	assert.Contains(t, out.String(), "credential file /tmp/key")
}

func TestPersonProviderRevokeCoversTheRunningPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, runningName string
		wantActive        bool
	}{
		{"same provider", "default", false},
		{"daemon runs another provider", "beta", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			running := config.NewDefaultConfig()
			running.People.Sweep = personProviderTestConfig()
			saved := personProviderTestConfig()
			changed := configuredPersonProvider(saved)
			running.People.Sweep.Provider.Name = tc.runningName
			running.People.Sweep.Providers[tc.runningName] = changed
			changed.Model = "saved-model"
			saved.Providers["default"] = changed
			runningProfile, err := running.People.Sweep.Profile()
			require.NoError(err)
			st := testutil.NewSQLiteTestStore(t)
			_, err = st.EnsurePersonInferenceProfile(t.Context(), runningProfile)
			require.NoError(err)
			_, _, err = st.GrantPersonInferenceConsent(t.Context(), runningProfile.Fingerprint, "test")
			require.NoError(err)

			// Run the request through the daemon, and the command it starts here.
			adapter := &storeAPIAdapter{store: st, config: running}
			err = adapter.runCLICommandWithRunner(t.Context(), api.CLIRunRequest{
				Args: []string{"person", "provider", "revoke", "default"},
				Env:  map[string]string{runningPeopleProviderEnv: "supplied by the caller"},
			}, nil, func(_ context.Context, args []string, env map[string]string, _ string, _ func(string, string) error) error {
				t.Setenv(runningPeopleProviderEnv, env[runningPeopleProviderEnv])
				_, err := executePersonProviderCommand(t, localPersonProviderDeps(saved, st, nil), args[2:]...)
				return err
			})
			require.NoError(err)
			active, err := st.HasActivePersonInferenceConsent(t.Context(), runningProfile.Fingerprint)
			require.NoError(err)
			assert.Equal(t, tc.wantActive, active)
		})
	}
}
