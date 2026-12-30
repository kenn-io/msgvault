// Package enrichmenttest builds person enrichment profiles, workers and attempts for tests.
package enrichmenttest

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type Provider struct {
	StartFunc func(context.Context, personenrichment.Request) (personenrichment.Attempt, error)
	PollFunc  func(context.Context, personenrichment.Attempt) (personenrichment.Result, error)
}

func (p *Provider) Start(
	ctx context.Context, request personenrichment.Request,
) (personenrichment.Attempt, error) {
	return p.StartFunc(ctx, request)
}

func (p *Provider) Poll(
	ctx context.Context, attempt personenrichment.Attempt,
) (personenrichment.Result, error) {
	return p.PollFunc(ctx, attempt)
}

func WorkerProfile(
	t *testing.T, f *storetest.Fixture, name, credentialEnv string,
) (personenrichment.ProviderConfig, personenrichment.ProviderProfile, personfacts.TargetDescriptor) {
	t.Helper()
	description := "Public location for provider scheduling tests"
	_, err := f.Store.GetAttributeDefinitionBySlugContext(
		t.Context(), store.AttributeObjectPerson, "location")
	if errors.Is(err, store.ErrAttributeDefinitionNotFound) {
		_, err = f.Store.CreateAttributeDefinitionContext(t.Context(), store.AttributeDefinitionInput{
			UniversalID: "test-person-location", ObjectType: store.AttributeObjectPerson,
			Slug: "location", Label: "Location", Description: &description,
			ValueType: store.AttributeValueText, FieldType: store.AttributeFieldText,
			Cardinality: store.AttributeCardinalitySingle, Ownership: store.AttributeOwnershipUser,
			UICreatable: true, UIEditable: true, APIMutable: true, IsAudited: true, IsDeletable: true,
		})
	}
	require.NoError(t, err)
	catalog, err := f.Store.BuildPersonFactCatalogContext(t.Context(), false)
	require.NoError(t, err)
	var target personfacts.TargetDescriptor
	for _, candidate := range catalog.Targets {
		if candidate.Slug == "location" {
			target = candidate
			break
		}
	}
	require.NotEmpty(t, target.Key)
	config := personenrichment.ProviderConfig{
		Name: name, Kind: personenrichment.ProviderExa, Enabled: true,
		Endpoint: "https://" + name + ".example.test/search", APIKeyEnv: credentialEnv,
		Mode: "people", NumResults: 1,
		AllowedIdentifiers: []personenrichment.IdentifierClass{
			personenrichment.IdentifierName,
			personenrichment.IdentifierEmail,
			personenrichment.IdentifierCurrentCompany,
		},
		TargetKeys: []string{target.Key}, RetentionPosture: "zero_retention", TrainingPosture: "no_training",
		RefreshInterval: time.Hour, RequestTimeout: time.Minute, PollInterval: time.Minute,
		MaxJobAge: time.Hour, MaxRetries: 2, MaxRequestsPerRun: 100, MaxRequestsPerDay: 1000,
	}
	profile, err := config.Profile(catalog)
	require.NoError(t, err)
	_, err = enrichment.New(f.Store).EnsurePersonEnrichmentProfile(t.Context(), profile)
	require.NoError(t, err)
	return config, profile, target
}

func Worker(
	t *testing.T, st *store.Store, now time.Time,
	factories map[string]personenrichment.ProviderFactory,
	configs map[string]personenrichment.ProviderConfig,
	credential personenrichment.CredentialLookup,
) *personenrichment.Worker {
	t.Helper()
	hasher, err := personenrichment.NewSuppressionHasher(bytes.Repeat([]byte{0x73}, 32))
	require.NoError(t, err)
	repo := enrichment.New(st)
	gate, err := personenrichment.NewEgressGate(repo, repo, hasher, credential)
	require.NoError(t, err)
	catalog, err := st.BuildPersonFactCatalogContext(t.Context(), true)
	require.NoError(t, err)
	fingerprints := make(map[string]string, len(configs))
	for name, config := range configs {
		profile, err := repo.ResolvePersonEnrichmentProfile(t.Context(), config, catalog)
		require.NoError(t, err)
		fingerprints[name] = profile.Fingerprint
	}
	worker, err := personenrichment.NewWorker(repo, st, *gate, factories, personenrichment.WorkerOptions{
		Owner: "schedule-real-worker", LeaseDuration: time.Minute, RenewEvery: 10 * time.Second,
		Clock: func() time.Time { return now }, Jitter: func(delay time.Duration) time.Duration { return delay },
		ProviderConfigs: configs, ProviderFingerprints: fingerprints,
	})
	require.NoError(t, err)
	return worker
}

func ProgramFingerprint(t *testing.T) string {
	t.Helper()
	fingerprint, err := personenrichment.ProgramFingerprint(personenrichment.ProgramDescriptor{
		HostMappingVersion: personenrichment.HostClaimMappingVersion,
		AdapterVersion:     "schedule-adapter-v1", WireSchemaVersion: "schedule-wire-v1",
	})
	require.NoError(t, err)
	return fingerprint
}

func Result(
	t *testing.T, request personenrichment.Request, target personfacts.TargetDescriptor,
	requestID, jobID string,
) personenrichment.Result {
	t.Helper()
	return personenrichment.Result{
		State: personenrichment.ResultComplete, RequestID: requestID, JobID: jobID,
		AdapterVersion: "schedule-adapter-v1", SchemaVersion: "schedule-wire-v1",
		ProviderVersion: "schedule-provider-v1", FreshAsOf: time.Now().UTC(),
		IdentityMatches: []personenrichment.IdentityMatch{{
			Class: personenrichment.IdentifierEmail, Value: request.Identity.Email, Confidence: 1000,
		}},
		Claims: []personfacts.ProposedClaim{{
			Target: target, Relation: personfacts.RelationSupport,
			SubmittedValue: jsontext.Value(`"Synthetic schedule fact"`),
			Origin:         personfacts.OriginEnrichment,
			Confidence:     personfacts.ConfidenceInputs{ReportedScore: 900},
			Evidence: []personfacts.EvidenceInput{{
				SourceClass: personfacts.EvidenceProviderAssertion,
				Directness:  personfacts.Indirect, Authority: personfacts.AuthorityAggregator,
				Excerpt: "Synthetic scheduler provider assertion.",
			}},
		}},
	}
}

func Person(t *testing.T, f *storetest.Fixture, email string) *store.Person {
	t.Helper()
	participant := f.EnsureParticipant(email, "Schedule Person", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(), participant)
	require.NoError(t, err)
	organization, err := f.Store.CreateOrganizationContext(t.Context(), store.OrganizationInput{
		Name: "Synthetic Schedule Company", Kind: store.OrganizationKindCompany,
	})
	require.NoError(t, err)
	_, err = f.Store.AddEmploymentContext(t.Context(), store.EmploymentInput{
		PersonID: person.ID, OrganizationID: organization.ID, Source: store.ProvenanceUser,
	})
	require.NoError(t, err)
	return person
}

func Profile(t *testing.T) personenrichment.ProviderProfile {
	t.Helper()
	target := personfacts.TargetDescriptor{
		Kind: personfacts.TargetAttribute, Key: "attribute:bio", Revision: "revision-1",
		UniversalID: "attribute:bio", Slug: "bio", Description: "Synthetic biography",
		ValueType: personfacts.ValueText, Cardinality: personfacts.CardinalitySingle,
		Choices: []personfacts.ChoiceDescriptor{}, Fields: []personfacts.FieldDescriptor{},
	}
	profile, err := (personenrichment.ProviderConfig{
		Name: "schedule-provider", Kind: personenrichment.ProviderExa, Enabled: true,
		Endpoint: "https://schedule.example.test/search", APIKeyEnv: "SCHEDULE_PROVIDER_KEY",
		Mode: "deep", NumResults: 1,
		AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierEmail},
		TargetKeys:         []string{target.Key}, RetentionPosture: "zero_retention", TrainingPosture: "no_training",
		RefreshInterval: 24 * time.Hour, RequestTimeout: time.Minute, PollInterval: time.Minute,
		MaxJobAge: time.Hour, MaxRetries: 2, MaxRequestsPerRun: 1000, MaxRequestsPerDay: 10000,
	}).Profile(personfacts.Catalog{Version: "schedule-v1", Targets: []personfacts.TargetDescriptor{target}})
	require.NoError(t, err)
	return profile
}

func Attempt(
	t *testing.T, st *store.Store, profile personenrichment.ProviderProfile, runID int64,
	person *store.Person, now time.Time, owner, hashByte string,
) *personenrichment.DurableAttempt {
	t.Helper()
	repo := enrichment.New(st)
	lease, err := repo.ClaimWork(t.Context(), personenrichment.ClaimOptions{
		RunID: runID, Owner: owner, ProviderName: profile.Name, ProfileFingerprint: profile.Fingerprint,
		Now: now, LeaseDuration: time.Minute,
	})
	require.NoError(t, err)
	require.NotNil(t, lease)
	require.Equal(t, person.ID, lease.PersonID)
	attempt, _, err := repo.BeginAttempt(t.Context(), lease.Token, personenrichment.AttemptStart{
		RunID: runID, PersonID: person.ID, ProfileFingerprint: profile.Fingerprint,
		PayloadHash: strings.Repeat(hashByte, 64), RequestHash: strings.Repeat(hashByte, 64),
		PersonRevision: person.Revision, Trigger: lease.Trigger,
	})
	require.NoError(t, err)
	return attempt
}

// Config returns a config whose data directory is a
// private temporary tree, so the daemon's credential lookups read a throwaway
// provider credential store and fall back to the test environment.
func Config(t *testing.T) *config.Config {
	t.Helper()
	testConfig := config.NewDefaultConfig()
	testConfig.Data.DataDir = t.TempDir()
	return testConfig
}

// CLIConfig configures one provider for CLI credential and suppression tests.
func CLIConfig(suppressionEnv string) personenrichment.Config {
	provider := personenrichment.ProviderConfig{
		Name: "exa-default", Kind: personenrichment.ProviderExa, Enabled: true,
		Endpoint: "https://exa.example.test/search", APIKeyEnv: "TEST_PROVIDER_KEY",
		Mode: "people", NumResults: 1,
		AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierEmail},
		TargetKeys:         []string{"attribute:bio"}, RetentionPosture: "zero_retention",
		TrainingPosture: "no_training", RefreshInterval: time.Hour,
		RequestTimeout: time.Minute, PollInterval: time.Minute, MaxJobAge: time.Hour,
		MaxRetries: 2, MaxRequestsPerRun: 10, MaxRequestsPerDay: 100,
	}
	return personenrichment.Config{Enabled: true, SuppressionKeyEnv: suppressionEnv, Providers: []personenrichment.ProviderConfig{provider}}
}
