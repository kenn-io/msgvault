package enrichmentcmd

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/enrichmentjob"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment"
	"go.kenn.io/msgvault/internal/testutil/enrichmenttest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestPersonEnrichmentStatusExplainsSetupFailure(t *testing.T) {
	f := storetest.New(t)
	cfg := enrichmenttest.CLIConfig("TEST_MISSING_KEY")
	for _, tc := range []struct{ key, schedule, want string }{
		{"", "0 * * * *", "TEST_MISSING_KEY"},
		{strings.Repeat("s", 32), "bad", "schedule"},
	} {
		t.Setenv(cfg.SuppressionKeyEnv, tc.key)
		cfg.Schedule = tc.schedule
		out, _, err := executePersonEnrichmentCommand(t, testPersonEnrichmentCommandDeps(t, cfg, f.Store), "", "status")
		require.NoError(t, err)
		assert.Contains(t, out, tc.want)
	}
}

func TestPersonEnrichmentDescriptionChange(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	provider, profile, target := enrichmenttest.WorkerProfile(t, f, "description", "DESCRIPTION_KEY")
	_, _, err := enrichment.New(f.Store).GrantPersonEnrichmentConsent(ctx, profile.Fingerprint, "test")
	require.NoError(t, err)
	def, err := f.Store.GetAttributeDefinitionBySlugContext(ctx, store.AttributeObjectPerson, target.Slug)
	require.NoError(t, err)
	deep := provider
	deep.Name = "deep"
	deep.Mode = "deep"
	deep.AllowedIdentifiers = []personenrichment.IdentifierClass{personenrichment.IdentifierPublicProfileURL}
	old, err := deep.Profile(personfacts.Catalog{Targets: []personfacts.TargetDescriptor{target}})
	require.NoError(t, err)
	_, err = enrichment.New(f.Store).EnsurePersonEnrichmentProfile(ctx, old)
	require.NoError(t, err)
	_, _, err = enrichment.New(f.Store).GrantPersonEnrichmentConsent(ctx, old.Fingerprint, "test")
	require.NoError(t, err)
	description := "New description"
	value := &description
	_, err = f.Store.UpdateAttributeDefinitionContext(ctx, def.ID, def.Revision, store.AttributeDefinitionUpdate{Description: &value})
	require.NoError(t, err)
	deepCfg := personenrichment.Config{Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY", Providers: []personenrichment.ProviderConfig{deep}}
	deepCfg.ApplyDefaults()
	states, problem, err := enrichmentjob.States(ctx, f.Store, deepCfg, func(string) (string, bool) { return strings.Repeat("s", 32), true }, nil)
	require.Empty(t, problem)
	require.NoError(t, err)
	require.Len(t, states, 1)
	assert.False(t, states[0].Consent)
	assert.Contains(t, states[0].Notice, target.Slug)
	person := enrichmenttest.Person(t, f, "description@example.test")
	_, err = f.Store.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(t, err)
	deps := testPersonEnrichmentCommandDeps(t, deepCfg, f.Store)
	_, _, err = executePersonEnrichmentCommand(t, deps, "", "run", "--person", strconv.FormatInt(person.ID, 10), "--provider", deep.Name, "--idempotency-key", "description")
	require.ErrorContains(t, err, "active exact consent")
	states, _, err = enrichmentjob.States(ctx, f.Store, deps.config(), deps.lookupEnv, nil)
	require.NoError(t, err)
	require.Len(t, states, 1)
	assert.True(t, strings.HasSuffix(states[0].Notice, "Needs consent. Restart msgvault after running: msgvault person enrichment consent "+states[0].Fingerprint), states[0].Notice)
	cfg := personenrichment.Config{Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY", Providers: []personenrichment.ProviderConfig{provider}}
	cfg.ApplyDefaults()
	lookup := func(string) (string, bool) { return strings.Repeat("s", 32), true }
	_, profiles, err := enrichmentjob.Prepare(ctx, f.Store, cfg, lookup)
	require.NoError(t, err)
	require.Equal(t, profile.Fingerprint, profiles[provider.Name].Fingerprint)
	now := time.Now().UTC().Add(time.Minute)
	factory := func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
		return &enrichmenttest.Provider{StartFunc: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
			assert.Equal(t, description, request.Targets[0].Description)
			result := enrichmenttest.Result(t, request, request.Targets[0], "description-request", "")
			return personenrichment.Attempt{State: personenrichment.AttemptComplete, RequestID: result.RequestID, AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion, ProgramFingerprint: enrichmenttest.ProgramFingerprint(t), Result: &result}, nil
		}}, nil
	}
	worker := enrichmenttest.Worker(t, f.Store, now, map[string]personenrichment.ProviderFactory{provider.Name: factory}, map[string]personenrichment.ProviderConfig{provider.Name: provider}, lookup)
	run, _, err := enrichment.New(f.Store).StartRun(ctx, personenrichment.RunStart{Kind: "scheduled", RequestedBy: "description", RequestedAt: now})
	require.NoError(t, err)
	processed, err := worker.RunOnce(ctx, run.ID)
	require.NoError(t, err)
	require.True(t, processed)
	claims, err := f.Store.ListPersonFactClaimsContext(ctx, person.ID, personfacts.ClaimFilter{})
	require.NoError(t, err)
	require.Len(t, claims, 1)
}

func TestPersonEnrichmentStopsAllProvidersAfterFieldDeletion(t *testing.T) {
	f := storetest.New(t)
	cfg := enrichmenttest.CLIConfig("TEST_SUPPRESSION_KEY")
	t.Setenv(cfg.SuppressionKeyEnv, strings.Repeat("s", 32))
	broken := cfg.Providers[0]
	healthy, _, _ := enrichmenttest.WorkerProfile(t, f, "research", "TEST_RESEARCH_KEY")
	cfg.Providers = []personenrichment.ProviderConfig{broken, healthy}
	deps := testPersonEnrichmentCommandDeps(t, cfg, f.Store)
	cfg = deps.config()
	sched := scheduler.New(nil)
	require.ErrorContains(t, enrichmentjob.Register(t.Context(), sched, f.Store, cfg, enrichmentjob.CredentialsForConfig(enrichmenttest.Config(t))), "attribute:bio")
	assert.False(t, sched.IsJobScheduled(enrichmentjob.Name))
	states, problem, err := enrichmentjob.States(t.Context(), f.Store, cfg, deps.lookupEnv, nil)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(problem, "No lookups will run after a restart until this is fixed: "), problem)
	require.Contains(t, problem, "attribute:bio")
	require.Len(t, states, 2)
	for _, state := range states {
		assert.Equal(t, problem, state.Notice)
	}
	_, _, err = executePersonEnrichmentCommand(t, deps, "", "run", "--person", "1", "--provider", healthy.Name, "--idempotency-key", "blocked")
	require.ErrorContains(t, err, "attribute:bio")
}
