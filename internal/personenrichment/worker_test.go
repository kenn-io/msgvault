package personenrichment_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type workerFixture struct {
	repo    *enrichment.Store
	db      *storetest.Fixture
	store   *store.Store
	person  *store.Person
	config  personenrichment.ProviderConfig
	profile personenrichment.ProviderProfile
	target  personfacts.TargetDescriptor
	hasher  *personenrichment.SuppressionHasher
	run     *personenrichment.DurableRun
	now     time.Time
}

func newWorkerFixture(t *testing.T, name string, mutate func(*personenrichment.ProviderConfig)) *workerFixture {
	t.Helper()
	fixture := storetest.New(t)
	person := addTrackedWorkerPerson(t, fixture, "worker-person", "Worker Person")
	catalog, err := fixture.Store.BuildPersonFactCatalogContext(t.Context(), true)
	require.NoError(t, err)
	var target personfacts.TargetDescriptor
	for _, candidate := range catalog.Targets {
		if candidate.Kind == personfacts.TargetAttribute && candidate.ValueType == personfacts.ValueText &&
			candidate.Cardinality == personfacts.CardinalitySingle && !candidate.Sensitive {
			target = candidate
			break
		}
	}
	require.NotEmpty(t, target.Key)
	cfg := personenrichment.ProviderConfig{
		Name: name, Kind: personenrichment.ProviderExa, Enabled: true,
		Endpoint: "https://api.example.test/search", APIKeyEnv: "TEST_PROVIDER_KEY",
		Mode: "deep", NumResults: 1,
		AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierPublicProfileURL},
		TargetKeys:         []string{target.Key},
		RetentionPosture:   "zero_retention", TrainingPosture: "no_training",
		RefreshInterval: 24 * time.Hour, RequestTimeout: 5 * time.Second,
		PollInterval: time.Nanosecond, MaxJobAge: 15 * time.Minute, MaxRetries: 3,
		MaxRequestsPerRun: 10, MaxRequestsPerDay: 100,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	profile, err := cfg.Profile(catalog)
	require.NoError(t, err)
	_, err = enrichment.New(fixture.Store).EnsurePersonEnrichmentProfile(t.Context(), profile)
	require.NoError(t, err)
	_, _, err = enrichment.New(fixture.Store).GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	require.NoError(t, err)
	now := time.Now().UTC().Add(-time.Second)
	run, created, err := enrichment.New(fixture.Store).StartRun(t.Context(), personenrichment.RunStart{
		Kind: "scheduled", RequestedBy: "worker:" + name, RequestedAt: now,
	})
	require.NoError(t, err)
	require.True(t, created)
	hasher, err := personenrichment.NewSuppressionHasher([]byte("0123456789abcdef0123456789abcdef"))
	require.NoError(t, err)
	return &workerFixture{
		db: fixture, store: fixture.Store, repo: enrichment.New(fixture.Store), person: person, config: cfg, profile: profile,
		target: target, hasher: hasher, run: run, now: now,
	}
}

// addTrackedWorkerPerson creates a tracked person with one public profile URL,
// the identifier the worker fixture's provider is allowed to send.
func addTrackedWorkerPerson(t *testing.T, fixture *storetest.Fixture, name, displayName string) *store.Person {
	t.Helper()
	participantID := fixture.EnsureParticipant(name+"@example.test", displayName, "example.test")
	person, _, err := fixture.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
	require.NoError(t, err)
	_, err = fixture.Store.SetPersonTrackingContext(t.Context(), person.ID, true)
	require.NoError(t, err)
	_, err = fixture.Store.AddPersonContactPointContext(t.Context(), person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressURL, OriginalValue: "https://profiles.example.test/" + name,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	person, err = fixture.Store.GetPersonContext(t.Context(), person.ID)
	require.NoError(t, err)
	return person
}

func (f *workerFixture) enqueue(t *testing.T) {
	t.Helper()
	f.enqueuePerson(t, f.person.ID, f.now)
}

func (f *workerFixture) enqueuePerson(t *testing.T, personID int64, dueAt time.Time) {
	t.Helper()
	require.NoError(t, f.repo.PutPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkInput{
		PersonID: personID, ProfileFingerprint: f.profile.Fingerprint,
		Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "revision:1"},
		DueAt:   dueAt,
	}))
}

func (f *workerFixture) gate(t *testing.T, credential func(string) (string, bool)) personenrichment.EgressGate {
	t.Helper()
	gate, err := personenrichment.NewEgressGate(f.repo, f.repo, f.hasher, credential)
	require.NoError(t, err)
	return *gate
}

func (f *workerFixture) options(configs map[string]personenrichment.ProviderConfig) personenrichment.WorkerOptions {
	return personenrichment.WorkerOptions{
		Owner: "worker-test", LeaseDuration: time.Minute, RenewEvery: 20 * time.Second,
		Clock: time.Now, Jitter: func(time.Duration) time.Duration { return 0 },
		ProviderConfigs: configs, ProviderFingerprints: map[string]string{f.profile.Name: f.profile.Fingerprint},
	}
}

func (f *workerFixture) newWorker(
	t *testing.T,
	factories map[string]personenrichment.ProviderFactory,
	configs map[string]personenrichment.ProviderConfig,
	credential func(string) (string, bool),
) *personenrichment.Worker {
	t.Helper()
	worker, err := personenrichment.NewWorker(f.repo, f.store, f.gate(t, credential), factories, f.options(configs))
	require.NoError(t, err)
	return worker
}

type functionProvider struct {
	start func(context.Context, personenrichment.Request) (personenrichment.Attempt, error)
	poll  func(context.Context, personenrichment.Attempt) (personenrichment.Result, error)
}

func (p *functionProvider) Start(ctx context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
	return p.start(ctx, request)
}

func (p *functionProvider) Poll(ctx context.Context, attempt personenrichment.Attempt) (personenrichment.Result, error) {
	return p.poll(ctx, attempt)
}

type guaranteedFunctionProvider struct {
	*functionProvider

	bound func(context.Context, personenrichment.Request) (personenrichment.Cost, error)
}

func (p *guaranteedFunctionProvider) GuaranteedMaxCharge(
	ctx context.Context, request personenrichment.Request,
) (personenrichment.Cost, error) {
	return p.bound(ctx, request)
}

func workerProgramFingerprint(t *testing.T, generated bool, generatedHash string) string {
	t.Helper()
	fingerprint, err := personenrichment.ProgramFingerprint(personenrichment.ProgramDescriptor{
		HostMappingVersion: personenrichment.HostClaimMappingVersion,
		AdapterVersion:     "test-adapter-v1", WireSchemaVersion: "test-wire-v1",
		GeneratedSchema: generated, GeneratedSchemaHash: generatedHash,
	})
	require.NoError(t, err)
	return fingerprint
}

func workerResult(
	t *testing.T, request personenrichment.Request, target personfacts.TargetDescriptor,
	requestID, jobID string, generated bool, generatedHash string, cost personenrichment.Cost,
) personenrichment.Result {
	t.Helper()
	return personenrichment.Result{
		State: personenrichment.ResultComplete, RequestID: requestID, JobID: jobID,
		AdapterVersion: "test-adapter-v1", SchemaVersion: "test-wire-v1",
		GeneratedSchema: generated, GeneratedSchemaHash: generatedHash,
		ProviderVersion: "test-provider-v1", FreshAsOf: time.Now().UTC(), Cost: cost,
		IdentityMatches: []personenrichment.IdentityMatch{{
			Class: personenrichment.IdentifierPublicProfileURL,
			Value: request.Identity.PublicProfileURLs[0], Confidence: 1000,
		}},
		Claims: []personfacts.ProposedClaim{{
			Target: target, Relation: personfacts.RelationSupport,
			SubmittedValue: json.RawMessage(`"Synthetic biography"`),
			Origin:         personenrichmentClaimOrigin(),
			Confidence:     personfacts.ConfidenceInputs{ReportedScore: 900},
			Evidence: []personfacts.EvidenceInput{{
				SourceClass: personfacts.EvidenceProviderAssertion,
				Directness:  personfacts.Indirect, Authority: personfacts.AuthorityAggregator,
				Excerpt: "Synthetic provider assertion.",
			}},
		}},
	}
}

func personenrichmentClaimOrigin() personfacts.ClaimOrigin {
	return personfacts.OriginEnrichment
}

func TestWorkerResumesExactBoundAsyncAttemptAfterRestart(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "async-restart", nil)
	f.enqueue(t)
	var starts, polls atomic.Int64
	var polledJob atomic.Value
	const schemaHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	factory := func(_ personenrichment.ProviderConfig, _ string) (personenrichment.Provider, error) {
		return &functionProvider{
			start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
				starts.Add(1)
				return personenrichment.Attempt{
					State: personenrichment.AttemptPending, JobID: "opaque-job-42",
					PollAfter: time.Nanosecond, StartedAt: time.Now().UTC(),
					AdapterVersion: "test-adapter-v1", SchemaVersion: "test-wire-v1",
					GeneratedSchema: true, GeneratedSchemaHash: schemaHash,
					ProgramFingerprint: workerProgramFingerprint(t, true, schemaHash),
					Targets:            request.Targets,
				}, nil
			},
			poll: func(_ context.Context, attempt personenrichment.Attempt) (personenrichment.Result, error) {
				polls.Add(1)
				polledJob.Store(attempt.JobID)
				requestInput, err := f.store.LoadRequestInput(t.Context(), personenrichment.WorkLease{
					PersonID: f.person.ID, Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "revision:1"},
				})
				require.NoError(t, err)
				request, _, err := personenrichment.BuildRequest(requestInput, f.profile)
				require.NoError(t, err)
				return workerResult(t, request, f.target, "", attempt.JobID, true, schemaHash, personenrichment.Cost{}), nil
			},
		}, nil
	}
	providers := map[string]personenrichment.ProviderFactory{f.config.Name: factory}
	configs := map[string]personenrichment.ProviderConfig{f.config.Name: f.config}
	credential := func(string) (string, bool) { return "test-key", true }

	first := f.newWorker(t, providers, configs, credential)
	processed, err := first.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	work, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
		PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(work, 1)
	requirements.NotNil(work[0].ActiveAttemptID)
	boundID := *work[0].ActiveAttemptID
	attempt, err := f.repo.GetPersonEnrichmentAttemptContext(t.Context(), boundID)
	requirements.NoError(err)
	requirements.NotNil(attempt.ProviderJobID)
	checks.Equal("opaque-job-42", *attempt.ProviderJobID)

	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`
		INSERT INTO person_enrichment_attempts
			(run_id, person_id, profile_fingerprint, trigger_kind, trigger_generation,
			 person_revision, payload_hash, request_hash, state, lease_fence,
			 hard_cost_cap_enforced, reserved_cost_usd_micros, failure_class, completed_at)
		VALUES (?, ?, ?, 'tracked', 'diagnostic', ?, ?, ?, 'terminal', 0, FALSE, 0, 'credential_rejected', ?)`),
		f.run.ID, f.person.ID, f.profile.Fingerprint, f.person.Revision,
		strings.Repeat("b", 64), strings.Repeat("c", 64), time.Now().UTC())
	requirements.NoError(err)

	options := f.options(configs)
	options.Clock = func() time.Time { return work[0].DueAt.Add(time.Second) }
	second, err := personenrichment.NewWorker(
		f.repo, f.store, f.gate(t, credential), providers, options)
	requirements.NoError(err)
	processed, err = second.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	checks.Equal(int64(1), starts.Load())
	checks.Equal(int64(1), polls.Load())
	checks.Equal("opaque-job-42", polledJob.Load())
	attempt, err = f.repo.GetPersonEnrichmentAttemptContext(t.Context(), boundID)
	requirements.NoError(err)
	checks.Equal("succeeded", attempt.State)
	work, err = f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
		PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(work, 1)
	checks.Nil(work[0].ActiveAttemptID)
	checks.Nil(work[0].RunID)
}

func TestWorkerCompletesSynchronousResultAndIsolatesProviderFailure(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	failed := newWorkerFixture(t, "a-failing-provider", nil)
	goodConfig := failed.config
	goodConfig.Name = "b-working-provider"
	goodConfig.Endpoint = "https://working.example.test/search"
	goodProfile, err := goodConfig.Profile(personfacts.Catalog{Targets: failed.profile.Targets})
	requirements.NoError(err)
	_, err = failed.repo.EnsurePersonEnrichmentProfile(t.Context(), goodProfile)
	requirements.NoError(err)
	_, _, err = failed.repo.GrantPersonEnrichmentConsent(t.Context(), goodProfile.Fingerprint, "test")
	requirements.NoError(err)
	requirements.NoError(failed.repo.PutPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkInput{
		PersonID: failed.person.ID, ProfileFingerprint: failed.profile.Fingerprint,
		Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "revision:1"}, DueAt: failed.now,
	}))
	requirements.NoError(failed.repo.PutPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkInput{
		PersonID: failed.person.ID, ProfileFingerprint: goodProfile.Fingerprint,
		Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "revision:1"}, DueAt: failed.now,
	}))
	var goodStarts atomic.Int64
	factories := map[string]personenrichment.ProviderFactory{
		failed.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return &functionProvider{
				start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
					return personenrichment.Attempt{}, &personenrichment.ProviderError{Class: personenrichment.FailureTerminal}
				},
				poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
					return personenrichment.Result{}, errors.New("unexpected poll")
				},
			}, nil
		},
		goodConfig.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return &functionProvider{
				start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
					goodStarts.Add(1)
					result := workerResult(t, request, failed.target, "opaque-request-good", "", false, "", personenrichment.Cost{})
					return personenrichment.Attempt{
						State: personenrichment.AttemptComplete, RequestID: result.RequestID,
						AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
						ProgramFingerprint: workerProgramFingerprint(t, false, ""), Result: &result,
					}, nil
				},
				poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
					return personenrichment.Result{}, errors.New("unexpected poll")
				},
			}, nil
		},
	}
	configs := map[string]personenrichment.ProviderConfig{
		failed.config.Name: failed.config, goodConfig.Name: goodConfig,
	}
	options := failed.options(configs)
	options.ProviderFingerprints[goodConfig.Name] = goodProfile.Fingerprint
	worker, err := personenrichment.NewWorker(failed.repo, failed.store,
		failed.gate(t, func(string) (string, bool) { return "test-key", true }), factories, options)
	requirements.NoError(err)

	processed, err := worker.RunOnce(t.Context(), failed.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	processed, err = worker.RunOnce(t.Context(), failed.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	checks.Equal(int64(1), goodStarts.Load())
	attempts, err := failed.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: failed.person.ID, RunID: failed.run.ID, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(attempts, 2)
	states := []string{attempts[0].State, attempts[1].State}
	checks.ElementsMatch([]string{"succeeded", "terminal"}, states)
}

func TestWorkerPreservesQueuedWorkForUnavailableProfile(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newWorkerFixture(t, "profile-selection", nil)
	f.enqueue(t)
	replacementConfig := f.config
	replacementConfig.Endpoint = "https://replacement.example.test/search"
	replacement, err := replacementConfig.Profile(personfacts.Catalog{Targets: f.profile.Targets})
	require.NoError(err)
	_, err = f.repo.EnsurePersonEnrichmentProfile(t.Context(), replacement)
	require.NoError(err)
	require.NoError(f.repo.CancelPersonEnrichmentWorkOutsideProfilesContext(t.Context(), []string{replacement.Fingerprint}))
	var starts atomic.Int64
	factories := map[string]personenrichment.ProviderFactory{
		f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return &functionProvider{start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
				starts.Add(1)
				return personenrichment.Attempt{}, &personenrichment.ProviderError{Class: personenrichment.FailureInvalidOutput}
			}}, nil
		},
	}
	options := f.options(map[string]personenrichment.ProviderConfig{replacement.Name: replacementConfig})
	options.ProviderFingerprints[replacement.Name] = replacement.Fingerprint
	worker, err := personenrichment.NewWorker(f.repo, f.store,
		f.gate(t, func(string) (string, bool) { return "test-key", true }), factories, options)
	require.NoError(err)
	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	require.NoError(err)
	assert.False(processed, "a replacement with the same name must leave the old profile's work queued")
	assert.Zero(starts.Load())

	require.NoError(f.repo.CancelPersonEnrichmentWorkOutsideProfilesContext(t.Context(), []string{f.profile.Fingerprint}))
	worker = f.newWorker(t, factories, map[string]personenrichment.ProviderConfig{f.config.Name: f.config},
		func(string) (string, bool) { return "test-key", true })
	processed, err = worker.RunOnce(t.Context(), f.run.ID)
	require.NoError(err)
	assert.True(processed, "re-enabling must resume the queued operation")
	assert.Equal(int64(1), starts.Load())
	processed, err = worker.RunOnce(t.Context(), f.run.ID)
	require.NoError(err)
	assert.False(processed, "a terminal failure must not be retried")
	assert.Equal(int64(1), starts.Load())
}

func TestWorkerConcurrentRunOnceStartsProviderOnlyOnce(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "concurrent-single-start", nil)
	f.enqueue(t)
	startEntered := make(chan struct{})
	releaseStart := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseStart) }) }
	t.Cleanup(release)
	var starts atomic.Int64
	fingerprint := workerProgramFingerprint(t, false, "")
	provider := &functionProvider{
		start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
			if starts.Add(1) > 1 {
				return personenrichment.Attempt{}, errors.New("duplicate provider start")
			}
			close(startEntered)
			select {
			case <-releaseStart:
			case <-time.After(10 * time.Second):
				return personenrichment.Attempt{}, errors.New("provider start was never released")
			}
			// workerResult is pure construction; fatal-capable helpers stay on
			// the test goroutine because this closure runs on a worker goroutine.
			result := workerResult(t, request, f.target, "single-start-request", "", false, "", personenrichment.Cost{})
			return personenrichment.Attempt{
				State: personenrichment.AttemptComplete, RequestID: result.RequestID,
				AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
				ProgramFingerprint: fingerprint, Result: &result,
			}, nil
		},
		poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
			return personenrichment.Result{}, errors.New("unexpected poll")
		},
	}
	factories := map[string]personenrichment.ProviderFactory{
		f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return provider, nil
		},
	}
	configs := map[string]personenrichment.ProviderConfig{f.config.Name: f.config}
	newWorker := func(owner string) *personenrichment.Worker {
		t.Helper()
		options := f.options(configs)
		options.Owner = owner
		worker, err := personenrichment.NewWorker(
			f.repo, f.store,
			f.gate(t, func(string) (string, bool) { return "test-key", true }),
			factories, options,
		)
		requirements.NoError(err)
		return worker
	}
	first := newWorker("concurrent-worker-a")
	second := newWorker("concurrent-worker-b")
	type runResult struct {
		processed bool
		err       error
	}
	firstDone := make(chan runResult, 1)
	go func() {
		processed, err := first.RunOnce(t.Context(), f.run.ID)
		firstDone <- runResult{processed: processed, err: err}
	}()
	select {
	case <-startEntered:
	case <-time.After(10 * time.Second):
		t.Fatalf("first worker never entered provider start")
	}

	processed, err := second.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.False(processed, "the leased work must not be started by a second worker")
	release()
	var result runResult
	select {
	case result = <-firstDone:
	case <-time.After(10 * time.Second):
		t.Fatalf("first worker never finished after release")
	}
	requirements.NoError(result.err)
	checks.True(result.processed)
	checks.Equal(int64(1), starts.Load())

	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, RunID: f.run.ID, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(attempts, 1)
	checks.Equal("succeeded", attempts[0].State)
}

func TestWorkerSuppressesBeforeCredentialLookupOrProviderConstruction(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "suppressed-provider", nil)
	f.enqueue(t)
	normalized, err := personenrichment.NormalizeSuppressionIdentifier(
		personenrichment.SuppressionPublicProfileURL, []string{"https://profiles.example.test/worker-person"})
	requirements.NoError(err)
	digest := f.hasher.Digest(f.profile.ProviderNamespace, normalized.Class, normalized.NormalizationVersion, normalized.Value)
	requirements.NoError(f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(t.Context(), digest.KeyID, []ledger.SuppressionInput{{
		ProviderNamespace: digest.ProviderNamespace, IdentifierClass: digest.IdentifierClass,
		NormalizationVersion: digest.NormalizationVersion, KeyID: digest.KeyID, Digest: digest.Digest,
		Reason: ledger.SuppressionOptOut, Actor: "test",
	}}))
	var credentials, factories, starts atomic.Int64
	worker := f.newWorker(t,
		map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			factories.Add(1)
			return &functionProvider{start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
				starts.Add(1)
				return personenrichment.Attempt{}, nil
			}, poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
				return personenrichment.Result{}, nil
			}}, nil
		}},
		map[string]personenrichment.ProviderConfig{f.config.Name: f.config},
		func(string) (string, bool) { credentials.Add(1); return "test-key", true },
	)
	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	checks.Zero(credentials.Load())
	checks.Zero(factories.Load())
	checks.Zero(starts.Load())
	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(attempts, 1)
	checks.Equal("suppressed", attempts[0].State)
}

type consentFailureChecker struct {
	personenrichment.ConsentChecker

	err error
}

func (c consentFailureChecker) HasActivePersonEnrichmentConsent(context.Context, string) (bool, error) {
	return false, c.err
}

type suppressionFailureChecker struct {
	personenrichment.SuppressionChecker

	keyIDsErr error
	lookupErr error
}

func (s suppressionFailureChecker) ListPersonEnrichmentSuppressionKeyIDsContext(
	ctx context.Context,
) ([]string, error) {
	if s.keyIDsErr != nil {
		return nil, s.keyIDsErr
	}
	return s.SuppressionChecker.ListPersonEnrichmentSuppressionKeyIDsContext(ctx)
}

func (s suppressionFailureChecker) HasPersonEnrichmentSuppressionContext(
	ctx context.Context, lookup personenrichment.SuppressionLookup,
) (bool, error) {
	if s.lookupErr != nil {
		return false, s.lookupErr
	}
	return s.SuppressionChecker.HasPersonEnrichmentSuppressionContext(ctx, lookup)
}

func TestWorkerRetriesWrappedConsentAndSuppressionInfrastructureFailures(t *testing.T) {
	tests := []struct {
		name string
		gate func(*workerFixture, error) *personenrichment.EgressGate
	}{
		{
			name: "consent lookup failure",
			gate: func(f *workerFixture, injected error) *personenrichment.EgressGate {
				gate, err := personenrichment.NewEgressGate(
					consentFailureChecker{ConsentChecker: f.repo, err: injected}, f.repo, f.hasher,
					func(string) (string, bool) { return "unexpected-credential", true })
				require.NoError(t, err)
				return gate
			},
		},
		{
			name: "suppression key lookup failure",
			gate: func(f *workerFixture, injected error) *personenrichment.EgressGate {
				gate, err := personenrichment.NewEgressGate(
					f.repo, suppressionFailureChecker{SuppressionChecker: f.repo, keyIDsErr: injected},
					f.hasher, func(string) (string, bool) { return "unexpected-credential", true })
				require.NoError(t, err)
				return gate
			},
		},
		{
			name: "suppression digest lookup failure",
			gate: func(f *workerFixture, injected error) *personenrichment.EgressGate {
				gate, err := personenrichment.NewEgressGate(
					f.repo, suppressionFailureChecker{SuppressionChecker: f.repo, lookupErr: injected},
					f.hasher, func(string) (string, bool) { return "unexpected-credential", true })
				require.NoError(t, err)
				return gate
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checks := assert.New(t)
			requirements := require.New(t)
			f := newWorkerFixture(t, "gate-infrastructure", nil)
			f.enqueue(t)
			injected := errors.New("synthetic policy store unavailable")
			var factory atomic.Int64
			worker, err := personenrichment.NewWorker(
				f.repo, f.store, *tt.gate(f, injected),
				map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					factory.Add(1)
					return nil, errors.New("provider must not be constructed")
				}}, f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}))
			requirements.NoError(err)

			processed, err := worker.RunOnce(t.Context(), f.run.ID)
			requirements.NoError(err)
			checks.True(processed)
			checks.Zero(factory.Load())
			workRows, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
				PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
			})
			requirements.NoError(err)
			requirements.Len(workRows, 1)
			checks.Nil(workRows[0].ActiveAttemptID)
			attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
				PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
			})
			requirements.NoError(err)
			checks.Empty(attempts)
		})
	}
}

type requestInputOverrideStore struct {
	personenrichment.Archive

	mutate  func(*personenrichment.RequestInput)
	loadErr error
}

type beginAttemptErrorStore struct {
	personenrichment.WorkStore

	err      error
	releases atomic.Int64
}

type workerHookStore struct {
	personenrichment.WorkStore

	afterBegin     func() error
	afterAuthorize func() error
}

func (s *workerHookStore) AuthorizeAttemptDispatch(
	ctx context.Context, token personenrichment.LeaseToken, legacyDeletionDigests ...personenrichment.SuppressionDigest,
) error {
	if err := s.WorkStore.AuthorizeAttemptDispatch(ctx, token, legacyDeletionDigests...); err != nil {
		return err
	}
	if s.afterAuthorize != nil {
		return s.afterAuthorize()
	}
	return nil
}

func (s *workerHookStore) BeginAttempt(
	ctx context.Context, token personenrichment.LeaseToken, start personenrichment.AttemptStart,
) (*personenrichment.DurableAttempt, bool, error) {
	attempt, created, err := s.WorkStore.BeginAttempt(ctx, token, start)
	if err != nil {
		return attempt, created, err
	}
	if s.afterBegin != nil {
		if err := s.afterBegin(); err != nil {
			return nil, false, err
		}
	}
	return attempt, created, nil
}

func TestWorkerDoesNotStartProviderAfterAuthorityRemovalCommits(t *testing.T) {
	for _, removal := range []string{"tracking", "suppression", "provider-id-suppression"} {
		t.Run(removal, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := newWorkerFixture(t, "authority-removal-"+removal, nil)
			providerPersonID := "known-provider-person-id"
			if removal == "provider-id-suppression" {
				_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`
					INSERT INTO person_enrichment_provider_identities
						(person_id, provider_namespace, provider_person_id, confidence, verified_at)
					VALUES (?, ?, ?, ?, ?)`), f.person.ID, f.profile.ProviderNamespace,
					providerPersonID, 1000, f.now)
				require.NoError(err)
			}
			f.enqueue(t)
			remove := func() error {
				_, err := f.store.SetPersonTrackingContext(t.Context(), f.person.ID, false)
				return err
			}
			if removal == "suppression" {
				normalized, err := personenrichment.NormalizeSuppressionIdentifier(
					personenrichment.SuppressionPublicProfileURL,
					[]string{"https://profiles.example.test/worker-person"})
				require.NoError(err)
				digest := f.hasher.Digest(f.profile.ProviderNamespace, normalized.Class,
					normalized.NormalizationVersion, normalized.Value)
				remove = func() error {
					return f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(t.Context(), digest.KeyID,
						[]ledger.SuppressionInput{{
							ProviderNamespace:    digest.ProviderNamespace,
							IdentifierClass:      digest.IdentifierClass,
							NormalizationVersion: digest.NormalizationVersion,
							KeyID:                digest.KeyID, Digest: digest.Digest,
							Reason: ledger.SuppressionOptOut, Actor: "privacy-test",
						}})
				}
			}
			if removal == "provider-id-suppression" {
				normalized, err := personenrichment.NormalizeSuppressionIdentifier(
					personenrichment.SuppressionProviderPersonID, []string{providerPersonID})
				require.NoError(err)
				digest := f.hasher.Digest(f.profile.ProviderNamespace, normalized.Class,
					normalized.NormalizationVersion, normalized.Value)
				remove = func() error {
					return f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(t.Context(), digest.KeyID,
						[]ledger.SuppressionInput{{
							ProviderNamespace:    digest.ProviderNamespace,
							IdentifierClass:      digest.IdentifierClass,
							NormalizationVersion: digest.NormalizationVersion,
							KeyID:                digest.KeyID, Digest: digest.Digest,
							Reason: ledger.SuppressionOptOut, Actor: "privacy-test",
						}})
				}
			}
			work := &workerHookStore{WorkStore: f.repo, afterBegin: remove}
			var starts atomic.Int64
			factory := func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
				return &functionProvider{
					start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
						starts.Add(1)
						return personenrichment.Attempt{}, errors.New("provider must not start")
					},
					poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
						return personenrichment.Result{}, errors.New("unexpected poll")
					},
				}, nil
			}
			worker, err := personenrichment.NewWorker(
				work, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
				map[string]personenrichment.ProviderFactory{f.config.Name: factory},
				f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
			)
			require.NoError(err)

			processed, err := worker.RunOnce(t.Context(), f.run.ID)
			assert.True(processed)
			require.ErrorIs(err, ledger.ErrStaleLease)
			assert.Zero(starts.Load())
		})
	}
}

func TestWorkerAuthorizedDispatchPreventsConcurrentPersonDeletion(t *testing.T) {
	requirements := require.New(t)
	checks := assert.New(t)
	f := newWorkerFixture(t, "dispatch-delete-race", nil)
	f.enqueue(t)
	authorized := make(chan struct{})
	resume := make(chan struct{})
	work := &workerHookStore{
		WorkStore: f.repo,
		afterAuthorize: func() error {
			close(authorized)
			<-resume
			return nil
		},
	}
	var starts atomic.Int64
	provider := &functionProvider{
		start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
			starts.Add(1)
			return personenrichment.Attempt{}, errors.New("synthetic uncertain provider start")
		},
		poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
			return personenrichment.Result{}, errors.New("unexpected poll")
		},
	}
	worker, err := personenrichment.NewWorker(
		work, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
		map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return provider, nil
		}}, f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
	)
	requirements.NoError(err)
	done := make(chan error, 1)
	go func() {
		_, runErr := worker.RunOnce(t.Context(), f.run.ID)
		done <- runErr
	}()
	<-authorized
	deleteErr := f.store.DeletePersonContext(t.Context(), f.person.ID, f.person.Revision)
	close(resume)
	runErr := <-done
	requirements.ErrorIs(deleteErr, ledger.ErrDispatchInProgress)
	requirements.NoError(runErr)
	checks.Equal(int64(1), starts.Load())
	person, err := f.store.GetPersonContext(t.Context(), f.person.ID)
	requirements.NoError(err)
	requirements.NoError(f.store.DeletePersonContext(t.Context(), person.ID, person.Revision))
}

func TestWorkerAuthorizedDispatchPreventsConcurrentAuthorityMutation(t *testing.T) {
	for _, mutation := range []string{"tracking", "suppression", "identity", "employment"} {
		t.Run(mutation, func(t *testing.T) {
			requirements := require.New(t)
			checks := assert.New(t)
			f := newWorkerFixture(t, "dispatch-authority-"+mutation, nil)
			f.enqueue(t)
			mutate := func() error {
				_, err := f.store.SetPersonTrackingContext(t.Context(), f.person.ID, false)
				return err
			}
			switch mutation {
			case "suppression":
				normalized, err := personenrichment.NormalizeSuppressionIdentifier(
					personenrichment.SuppressionPublicProfileURL,
					[]string{"https://profiles.example.test/worker-person"})
				requirements.NoError(err)
				digest := f.hasher.Digest(f.profile.ProviderNamespace, normalized.Class,
					normalized.NormalizationVersion, normalized.Value)
				mutate = func() error {
					return f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(t.Context(), digest.KeyID,
						[]ledger.SuppressionInput{{
							ProviderNamespace: digest.ProviderNamespace, IdentifierClass: digest.IdentifierClass,
							NormalizationVersion: digest.NormalizationVersion, KeyID: digest.KeyID,
							Digest: digest.Digest, Reason: ledger.SuppressionOptOut,
							Actor: "privacy-test",
						}})
				}
			case "identity":
				mutate = func() error {
					_, err := f.store.ApplyPersonProfilePatchContext(
						t.Context(), f.person.ID, f.person.Revision, store.PersonProfilePatch{
							Names: &store.PersonNamePatch{Add: []store.PersonNameInput{{
								NameKind: store.PersonNameNickname, Formatted: new("Dispatch Nickname"),
								Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
							}}},
						})
					return err
				}
			case "employment":
				organization, err := f.store.CreateOrganizationContext(t.Context(), store.OrganizationInput{
					Name: "Dispatch Employer", Kind: store.OrganizationKindCompany,
				})
				requirements.NoError(err)
				mutate = func() error {
					_, err := f.store.AddEmploymentContext(t.Context(), store.EmploymentInput{
						PersonID: f.person.ID, OrganizationID: organization.ID,
						Title: new("Dispatch Engineer"), Source: store.ProvenanceUser,
					})
					return err
				}
			}

			authorized := make(chan struct{})
			resume := make(chan struct{})
			work := &workerHookStore{
				WorkStore: f.repo,
				afterAuthorize: func() error {
					close(authorized)
					<-resume
					return nil
				},
			}
			var starts atomic.Int64
			provider := &functionProvider{
				start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
					starts.Add(1)
					return personenrichment.Attempt{}, errors.New("synthetic uncertain provider start")
				},
				poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
					return personenrichment.Result{}, errors.New("unexpected poll")
				},
			}
			worker, err := personenrichment.NewWorker(
				work, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
				map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return provider, nil
				}}, f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
			)
			requirements.NoError(err)
			done := make(chan error, 1)
			go func() {
				_, runErr := worker.RunOnce(t.Context(), f.run.ID)
				done <- runErr
			}()
			<-authorized
			mutationErr := mutate()
			close(resume)
			runErr := <-done
			requirements.ErrorIs(mutationErr, ledger.ErrDispatchInProgress)
			requirements.NoError(runErr)
			checks.Equal(int64(1), starts.Load())
			requirements.NoError(mutate(), "authority mutation should succeed after provider startup settles")
		})
	}
}

func (s *beginAttemptErrorStore) BeginAttempt(
	ctx context.Context, token personenrichment.LeaseToken, start personenrichment.AttemptStart,
) (*personenrichment.DurableAttempt, bool, error) {
	if s.err != nil {
		return nil, false, s.err
	}
	return s.WorkStore.BeginAttempt(ctx, token, start)
}

func (s *beginAttemptErrorStore) ReleaseWork(
	ctx context.Context, token personenrichment.LeaseToken, release personenrichment.WorkRelease,
) error {
	s.releases.Add(1)
	return s.WorkStore.ReleaseWork(ctx, token, release)
}

func TestWorkerRetriesSameRevisionInLaterRunAfterBudgetExhaustion(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "budget-next-run", func(cfg *personenrichment.ProviderConfig) {
		cfg.MaxRequestsPerRun = 1
	})
	second := addTrackedWorkerPerson(t, f.db, "budget-second-person", "Budget Second Person")
	f.enqueuePerson(t, f.person.ID, f.now.Add(-time.Second))
	f.enqueuePerson(t, second.ID, f.now)
	var starts atomic.Int64
	provider := &functionProvider{
		start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
			requestID := fmt.Sprintf("budget-next-run-request-%d", starts.Add(1))
			result := workerResult(t, request, f.target, requestID, "", false, "", personenrichment.Cost{})
			return personenrichment.Attempt{
				State: personenrichment.AttemptComplete, RequestID: result.RequestID,
				StartedAt: time.Now().UTC(), AdapterVersion: result.AdapterVersion,
				SchemaVersion: result.SchemaVersion, ProgramFingerprint: workerProgramFingerprint(t, false, ""),
				Result: &result,
			}, nil
		},
		poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
			return personenrichment.Result{}, errors.New("unexpected poll")
		},
	}
	// The worker reads its clock just before UTC midnight and the store reads
	// its clock just after. The store decides the budget day, so the deferred
	// work must wait for the day after the store's day.
	midnight := f.now.Truncate(24*time.Hour).AddDate(0, 0, 2)
	workerNow := midnight.Add(-time.Millisecond)
	storeNow := midnight.Add(time.Millisecond)
	options := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
	options.Clock = func() time.Time { return workerNow }
	store.SetPersonEnrichmentClockForTest(f.store, func() time.Time { return storeNow })
	worker, err := personenrichment.NewWorker(
		f.repo, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
		map[string]personenrichment.ProviderFactory{f.config.Name: func(
			personenrichment.ProviderConfig, string,
		) (personenrichment.Provider, error) {
			return provider, nil
		}}, options,
	)
	requirements.NoError(err)

	// The first person uses the run's only request; the second exhausts it.
	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	requirements.Equal(int64(1), starts.Load())
	processed, err = worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	checks.Equal(int64(1), starts.Load())
	firstRunAttempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: second.ID, RunID: f.run.ID, Limit: 10,
	})
	requirements.NoError(err)
	checks.Empty(firstRunAttempts)
	requirements.NoError(f.repo.CompleteRun(t.Context(), f.run.ID, personenrichment.RunCompletion{
		State: "succeeded", CompletedAt: storeNow,
	}))
	workRows, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
		PersonID: second.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(workRows, 1)
	requirements.Nil(workRows[0].RunID)
	checks.Equal(midnight.AddDate(0, 0, 1), workRows[0].DueAt.UTC())

	workerNow = workRows[0].DueAt.Add(time.Second)
	storeNow = workerNow
	nextRun, created, err := f.repo.StartRun(t.Context(), personenrichment.RunStart{
		Kind: "scheduled", RequestedBy: "worker:budget-next-run:retry", RequestedAt: workerNow,
	})
	requirements.NoError(err)
	requirements.True(created)
	processed, err = worker.RunOnce(t.Context(), nextRun.ID)
	requirements.NoError(err)
	checks.True(processed)
	checks.Equal(int64(2), starts.Load())
	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: second.ID, RunID: nextRun.ID, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(attempts, 1)
	checks.Equal("succeeded", attempts[0].State)
	checks.Equal(second.Revision, attempts[0].PersonRevision)
}

func TestWorkerDoesNotConsumeWorkOnBeginAttemptInfrastructureFailure(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "begin-attempt-error", nil)
	f.enqueue(t)
	injected := errors.New("synthetic database failure")
	work := &beginAttemptErrorStore{WorkStore: f.repo, err: injected}
	var starts atomic.Int64
	worker, err := personenrichment.NewWorker(
		work, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
		map[string]personenrichment.ProviderFactory{f.config.Name: func(
			personenrichment.ProviderConfig, string,
		) (personenrichment.Provider, error) {
			return &functionProvider{
				start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
					starts.Add(1)
					return personenrichment.Attempt{}, errors.New("unexpected provider start")
				},
				poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
					return personenrichment.Result{}, errors.New("unexpected provider poll")
				},
			}, nil
		}},
		f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
	)
	requirements.NoError(err)

	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	checks.True(processed)
	requirements.ErrorIs(err, injected)
	checks.Zero(work.releases.Load())
	checks.Zero(starts.Load())
	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(
		t.Context(), enrichment.PersonEnrichmentAttemptFilter{PersonID: f.person.ID, RunID: f.run.ID, Limit: 10},
	)
	requirements.NoError(err)
	checks.Empty(attempts)
}

func (s requestInputOverrideStore) LoadRequestInput(
	ctx context.Context, lease personenrichment.WorkLease,
) (personenrichment.RequestInput, error) {
	if s.loadErr != nil {
		return personenrichment.RequestInput{}, s.loadErr
	}
	input, err := s.Archive.LoadRequestInput(ctx, lease)
	if err == nil && s.mutate != nil {
		s.mutate(&input)
	}
	return input, err
}

func TestWorkerRejectsRuntimeProfileAndCatalogDriftBeforeEgress(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*workerFixture, *personenrichment.WorkerOptions) personenrichment.Archive
	}{
		{
			name: "missing runtime config",
			configure: func(f *workerFixture, options *personenrichment.WorkerOptions) personenrichment.Archive {
				options.ProviderConfigs = map[string]personenrichment.ProviderConfig{}
				return f.store
			},
		},
		{
			name: "mismatched runtime profile",
			configure: func(f *workerFixture, options *personenrichment.WorkerOptions) personenrichment.Archive {
				mismatched := f.config
				mismatched.Endpoint = "https://different.example.test/search"
				options.ProviderConfigs = map[string]personenrichment.ProviderConfig{f.config.Name: mismatched}
				return f.store
			},
		},
		{
			name: "current catalog drift",
			configure: func(f *workerFixture, options *personenrichment.WorkerOptions) personenrichment.Archive {
				return requestInputOverrideStore{Archive: f.store, mutate: func(input *personenrichment.RequestInput) {
					for i := range input.Catalog.Targets {
						if input.Catalog.Targets[i].Key == f.target.Key {
							input.Catalog.Targets[i].Description += " changed"
							input.Catalog.Targets[i].Revision = "changed-revision"
						}
					}
				}}
			},
		},
		{
			name: "eligible identity disappeared",
			configure: func(f *workerFixture, _ *personenrichment.WorkerOptions) personenrichment.Archive {
				return requestInputOverrideStore{Archive: f.store, mutate: func(input *personenrichment.RequestInput) {
					input.Names = nil
					input.Emails = nil
					input.Phones = nil
					input.CurrentCompanies = nil
					input.PublicProfileURLs = nil
				}}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checks := assert.New(t)
			requirements := require.New(t)
			f := newWorkerFixture(t, "drift-provider", nil)
			f.enqueue(t)
			var credential, factory, network atomic.Int64
			factories := map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
				factory.Add(1)
				return &functionProvider{start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
					network.Add(1)
					return personenrichment.Attempt{}, nil
				}, poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
					network.Add(1)
					return personenrichment.Result{}, nil
				}}, nil
			}}
			options := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
			archive := tt.configure(f, &options)
			worker, err := personenrichment.NewWorker(f.repo, archive, f.gate(t, func(string) (string, bool) {
				credential.Add(1)
				return "test-key", true
			}), factories, options)
			requirements.NoError(err)
			processed, err := worker.RunOnce(t.Context(), f.run.ID)
			requirements.NoError(err)
			checks.True(processed)
			checks.Zero(credential.Load())
			checks.Zero(factory.Load())
			checks.Zero(network.Load())
			workRows, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
				PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
			})
			requirements.NoError(err)
			checks.Empty(workRows)
			requirements.NoError(f.repo.CompleteRun(t.Context(), f.run.ID, personenrichment.RunCompletion{
				State: "succeeded", CompletedAt: time.Now().UTC(),
			}))
		})
	}
}

func TestWorkerTerminalizesActiveAttemptWhenRuntimeProfileDrifts(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "active-profile-drift", nil)
	f.enqueue(t)
	workerNow := f.now
	const schemaHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var polls atomic.Int64
	factory := personenrichment.ProviderFactory(func(
		personenrichment.ProviderConfig, string,
	) (personenrichment.Provider, error) {
		return &functionProvider{
			start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
				return personenrichment.Attempt{
					State: personenrichment.AttemptPending, JobID: "profile-drift-job",
					PollAfter: time.Nanosecond, StartedAt: workerNow,
					AdapterVersion: "test-adapter-v1", SchemaVersion: "test-wire-v1",
					GeneratedSchema: true, GeneratedSchemaHash: schemaHash,
					ProgramFingerprint: workerProgramFingerprint(t, true, schemaHash), Targets: request.Targets,
				}, nil
			},
			poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
				polls.Add(1)
				return personenrichment.Result{}, errors.New("drifted attempt must not be polled")
			},
		}, nil
	})

	options := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
	options.Clock = func() time.Time { return workerNow }
	first, err := personenrichment.NewWorker(
		f.repo, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
		map[string]personenrichment.ProviderFactory{f.config.Name: factory}, options,
	)
	requirements.NoError(err)
	processed, err := first.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	requirements.True(processed)

	scheduledWork, err := f.repo.ListPersonEnrichmentWorkContext(
		t.Context(), enrichment.PersonEnrichmentWorkFilter{
			PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
		})
	requirements.NoError(err)
	requirements.Len(scheduledWork, 1)
	workerNow = scheduledWork[0].DueAt.Add(time.Second)
	options = f.options(map[string]personenrichment.ProviderConfig{})
	options.Clock = func() time.Time { return workerNow }
	second, err := personenrichment.NewWorker(
		f.repo, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
		map[string]personenrichment.ProviderFactory{f.config.Name: factory}, options,
	)
	requirements.NoError(err)
	processed, err = second.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	checks.Zero(polls.Load())

	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(attempts, 1)
	checks.Equal("terminal", attempts[0].State)
	checks.Equal(string(personenrichment.FailurePolicy), *attempts[0].FailureClass)
	work, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
		PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
	})
	requirements.NoError(err)
	checks.Empty(work)
}

func TestWorkerRejectsModeIncompatibleIdentityBeforeEgress(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "incompatible-identity", func(config *personenrichment.ProviderConfig) {
		config.AllowedIdentifiers = []personenrichment.IdentifierClass{personenrichment.IdentifierEmail}
	})
	f.enqueue(t)
	var credential, factory, network atomic.Int64
	worker := f.newWorker(t,
		map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			factory.Add(1)
			return &functionProvider{start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
				network.Add(1)
				return personenrichment.Attempt{}, nil
			}}, nil
		}},
		map[string]personenrichment.ProviderConfig{f.config.Name: f.config},
		func(string) (string, bool) { credential.Add(1); return "test-key", true },
	)

	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	checks.Zero(credential.Load())
	checks.Zero(factory.Load())
	checks.Zero(network.Load())
	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(attempts, 1)
	requirements.NotNil(attempts[0].FailureClass)
	checks.Equal("missing_identity", *attempts[0].FailureClass)
	count, err := f.repo.EnqueueDuePersonEnrichmentContext(t.Context(), time.Now().Add(48*time.Hour), 10, []string{f.profile.Fingerprint})
	requirements.NoError(err)
	checks.Zero(count)
	requirements.NoError(f.repo.CompleteRun(t.Context(), f.run.ID, personenrichment.RunCompletion{CompletedAt: time.Now().UTC()}))
	run, err := f.repo.GetPersonEnrichmentRunContext(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.Zero(run.FailedCount)
}

func TestWorkerRetainsWorkForTransientRequestLoadFailure(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "transient-request-load", nil)
	f.enqueue(t)
	transientErr := errors.New("synthetic request store unavailable")
	archive := requestInputOverrideStore{Archive: f.store, loadErr: transientErr}
	var credential, factory atomic.Int64
	worker, err := personenrichment.NewWorker(
		f.repo, archive, f.gate(t, func(string) (string, bool) {
			credential.Add(1)
			return "test-key", true
		}), map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			factory.Add(1)
			return nil, errors.New("provider must not be constructed")
		}}, f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}))
	requirements.NoError(err)

	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	checks.Zero(credential.Load())
	checks.Zero(factory.Load())
	workRows, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
		PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(workRows, 1)
	checks.Nil(workRows[0].ActiveAttemptID)
	checks.True(workRows[0].DueAt.After(time.Now().UTC().Add(-time.Second)))
	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
	})
	requirements.NoError(err)
	checks.Empty(attempts)
}

type renewFailStore struct {
	personenrichment.WorkStore

	providerStarted <-chan struct{}
	renewed         chan struct{}
	once            sync.Once
}

func (s *renewFailStore) RenewLease(ctx context.Context, _ personenrichment.LeaseToken, _ time.Time) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.providerStarted:
	}
	s.once.Do(func() { close(s.renewed) })
	return errors.New("synthetic lease loss")
}

func TestWorkerLeaseLossCancelsInFlightProvider(t *testing.T) {
	requirements := require.New(t)
	f := newWorkerFixture(t, "lease-loss", nil)
	f.enqueue(t)
	providerStarted := make(chan struct{})
	wrapped := &renewFailStore{
		WorkStore: f.repo, providerStarted: providerStarted, renewed: make(chan struct{}),
	}
	cancelled := make(chan struct{})
	provider := &functionProvider{
		start: func(ctx context.Context, _ personenrichment.Request) (personenrichment.Attempt, error) {
			close(providerStarted)
			<-ctx.Done()
			close(cancelled)
			return personenrichment.Attempt{}, ctx.Err()
		},
		poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
			return personenrichment.Result{}, errors.New("unexpected poll")
		},
	}
	options := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
	options.LeaseDuration = 60 * time.Millisecond
	options.RenewEvery = 10 * time.Millisecond
	worker, err := personenrichment.NewWorker(
		wrapped, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
		map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return provider, nil
		}}, options)
	requirements.NoError(err)
	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	assert.True(t, processed)
	requirements.ErrorContains(err, "lease")
	select {
	case <-wrapped.renewed:
	case <-time.After(time.Second):
		requirements.Fail("lease was not renewed")
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		requirements.Fail("provider context was not cancelled")
	}
}

type renewalTrackingStore struct {
	personenrichment.WorkStore

	renewed chan personenrichment.LeaseToken
}

type bindingRenewalRaceStore struct {
	personenrichment.WorkStore

	renewStarted   chan struct{}
	bound          chan struct{}
	renewedCurrent chan personenrichment.LeaseToken
	renewOnce      sync.Once
	boundOnce      sync.Once
}

func (s *bindingRenewalRaceStore) LoadProviderProfile(
	ctx context.Context, fingerprint string,
) (personenrichment.ProviderProfile, error) {
	profile, err := s.WorkStore.LoadProviderProfile(ctx, fingerprint)
	if err != nil {
		return personenrichment.ProviderProfile{}, err
	}
	select {
	case <-s.renewStarted:
		return profile, nil
	case <-ctx.Done():
		return personenrichment.ProviderProfile{}, ctx.Err()
	}
}

func (s *bindingRenewalRaceStore) RenewLease(
	ctx context.Context, token personenrichment.LeaseToken, until time.Time,
) error {
	if token.AttemptID == 0 {
		s.renewOnce.Do(func() { close(s.renewStarted) })
		select {
		case <-s.bound:
			return errors.New("synthetic stale pre-attempt renewal")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := s.WorkStore.RenewLease(ctx, token, until); err != nil {
		return err
	}
	select {
	case s.renewedCurrent <- token:
	default:
	}
	return nil
}

func (s *bindingRenewalRaceStore) BeginAttempt(
	ctx context.Context, token personenrichment.LeaseToken, start personenrichment.AttemptStart,
) (*personenrichment.DurableAttempt, bool, error) {
	attempt, created, err := s.WorkStore.BeginAttempt(ctx, token, start)
	if err == nil {
		s.boundOnce.Do(func() { close(s.bound) })
	}
	return attempt, created, err
}

func TestWorkerRetriesOldTokenRenewalAfterAttemptBinding(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "renew-binding-race", func(cfg *personenrichment.ProviderConfig) {
		cfg.RequestTimeout = 30 * time.Second // the provider waits on a real renewal
	})
	f.enqueue(t)
	wrapped := &bindingRenewalRaceStore{
		WorkStore: f.repo, renewStarted: make(chan struct{}), bound: make(chan struct{}),
		renewedCurrent: make(chan personenrichment.LeaseToken, 1),
	}
	provider := &functionProvider{
		start: func(ctx context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
			select {
			case token := <-wrapped.renewedCurrent:
				assert.Positive(t, token.AttemptID)
			case <-ctx.Done():
				return personenrichment.Attempt{}, ctx.Err()
			}
			result := workerResult(t, request, f.target, "binding-race-request", "", false, "", personenrichment.Cost{})
			return personenrichment.Attempt{
				State: personenrichment.AttemptComplete, RequestID: result.RequestID,
				AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
				ProgramFingerprint: workerProgramFingerprint(t, false, ""), Result: &result,
			}, nil
		},
		poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
			return personenrichment.Result{}, errors.New("unexpected poll")
		},
	}
	options := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
	options.RenewEvery = 250 * time.Millisecond
	worker, err := personenrichment.NewWorker(
		wrapped, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
		map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return provider, nil
		}}, options)
	requirements.NoError(err)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	processed, err := worker.RunOnce(ctx, f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(attempts, 1)
	checks.Equal("succeeded", attempts[0].State)
}

func (s *renewalTrackingStore) RenewLease(
	ctx context.Context, token personenrichment.LeaseToken, until time.Time,
) error {
	if err := s.WorkStore.RenewLease(ctx, token, until); err != nil {
		return err
	}
	if token.AttemptID > 0 {
		select {
		case s.renewed <- token:
		default:
		}
	}
	return nil
}

func TestWorkerPublishesAttemptTokenToLeaseRenewalLoop(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "renew-after-begin", nil)
	f.enqueue(t)
	wrapped := &renewalTrackingStore{
		WorkStore: f.repo, renewed: make(chan personenrichment.LeaseToken, 8),
	}
	provider := &functionProvider{
		start: func(ctx context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
			for range 3 {
				select {
				case token := <-wrapped.renewed:
					assert.Positive(t, token.AttemptID)
				case <-ctx.Done():
					return personenrichment.Attempt{}, ctx.Err()
				}
			}
			result := workerResult(t, request, f.target, "renewed-request", "", false, "", personenrichment.Cost{})
			return personenrichment.Attempt{
				State: personenrichment.AttemptComplete, RequestID: result.RequestID,
				AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
				ProgramFingerprint: workerProgramFingerprint(t, false, ""), Result: &result,
			}, nil
		},
		poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
			return personenrichment.Result{}, errors.New("unexpected poll")
		},
	}
	options := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
	options.LeaseDuration = 5 * time.Second
	options.RenewEvery = 250 * time.Millisecond
	worker, err := personenrichment.NewWorker(
		wrapped, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
		map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return provider, nil
		}}, options)
	requirements.NoError(err)

	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(attempts, 1)
	checks.Equal("succeeded", attempts[0].State)
}

// renewAfterSave holds back a write that releases the lease until a renewal has
// found the lease released and canceled, as when a slow database has yet to
// acknowledge the write.
type renewAfterSave struct {
	personenrichment.WorkStore
	personenrichment.Archive

	releasing atomic.Bool
	stale     chan struct{}
	staleOnce sync.Once
}

func (s *renewAfterSave) RenewLease(
	ctx context.Context, token personenrichment.LeaseToken, until time.Time,
) error {
	err := s.WorkStore.RenewLease(ctx, token, until)
	// An earlier stale renewal overlaps BeginAttempt and is retried.
	if errors.Is(err, ledger.ErrStaleLease) && s.releasing.Load() {
		// Retrying with a newly bound token can observe another stale lease.
		s.staleOnce.Do(func() {
			context.AfterFunc(ctx, func() { close(s.stale) })
		})
	}
	return err
}

func (s *renewAfterSave) hold(ctx context.Context, write func() error) error {
	s.releasing.Store(true)
	err := write()
	select {
	case <-s.stale:
		return errors.Join(err, ctx.Err())
	case <-time.After(30 * time.Second):
		return errors.New("no renewal found the lease released")
	}
}

func (s *renewAfterSave) CommitEnrichmentClaims(
	ctx context.Context, commit personenrichment.ClaimCommit,
) (outcome *personenrichment.ClaimOutcome, err error) {
	err = s.hold(ctx, func() error {
		outcome, err = s.Archive.CommitEnrichmentClaims(ctx, commit)
		return err
	})
	return outcome, err
}

func (s *renewAfterSave) SchedulePoll(
	ctx context.Context, token personenrichment.LeaseToken, result personenrichment.Result,
) error {
	return s.hold(ctx, func() error { return s.WorkStore.SchedulePoll(ctx, token, result) })
}

func (s *renewAfterSave) ScheduleRetry(
	ctx context.Context, token personenrichment.LeaseToken, retry personenrichment.RetryUpdate,
) error {
	return s.hold(ctx, func() error { return s.WorkStore.ScheduleRetry(ctx, token, retry) })
}

func (s *renewAfterSave) MarkTerminal(
	ctx context.Context, token personenrichment.LeaseToken, failure personenrichment.SafeFailure,
) error {
	return s.hold(ctx, func() error { return s.WorkStore.MarkTerminal(ctx, token, failure) })
}

func (s *renewAfterSave) MarkUncertainStart(
	ctx context.Context, token personenrichment.LeaseToken, failure personenrichment.SafeFailure,
) error {
	return s.hold(ctx, func() error { return s.WorkStore.MarkUncertainStart(ctx, token, failure) })
}

func (s *renewAfterSave) ReleaseWork(
	ctx context.Context, token personenrichment.LeaseToken, release personenrichment.WorkRelease,
) error {
	return s.hold(ctx, func() error { return s.WorkStore.ReleaseWork(ctx, token, release) })
}

func TestWorkerReportsSaveOutcomeWhenRenewalFollows(t *testing.T) {
	for _, test := range []struct {
		name         string
		cost         int64
		pending      bool
		startErr     error
		noCredential bool
		want         error
	}{
		{name: "saved", cost: 900},
		{name: "cost above quoted maximum", cost: 901, want: ledger.ErrProviderCostBoundExceeded},
		{name: "check later", pending: true},
		{name: "retry", startErr: &personenrichment.ProviderError{Class: personenrichment.FailureRateLimited}},
		{name: "failed", startErr: &personenrichment.ProviderError{Class: personenrichment.FailureTerminal}},
		{name: "start outcome unknown", startErr: errors.New("connection reset")},
		{name: "released without an attempt", noCredential: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			requirements := require.New(t)
			f := newWorkerFixture(t, "renew-after-save", func(cfg *personenrichment.ProviderConfig) {
				cfg.MaxCostUSDMicrosPerRun = 1_000
			})
			f.enqueue(t)
			wrapped := &renewAfterSave{WorkStore: f.repo, Archive: f.store, stale: make(chan struct{})}
			provider := &guaranteedFunctionProvider{
				functionProvider: &functionProvider{
					start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
						if test.startErr != nil {
							return personenrichment.Attempt{}, test.startErr
						}
						if test.pending {
							return personenrichment.Attempt{
								State: personenrichment.AttemptPending, JobID: "renew-after-save-job",
								RequestID: "renew-after-save-request", PollAfter: time.Minute, StartedAt: time.Now().UTC(),
								AdapterVersion: "test-adapter-v1", SchemaVersion: "test-wire-v1",
								ProgramFingerprint: workerProgramFingerprint(t, false, ""),
							}, nil
						}
						result := workerResult(t, request, f.target, "renew-after-save-request", "", false, "", personenrichment.Cost{
							Currency: "USD", AmountMicros: test.cost,
						})
						return personenrichment.Attempt{
							State: personenrichment.AttemptComplete, RequestID: result.RequestID,
							AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
							ProgramFingerprint: workerProgramFingerprint(t, false, ""), Result: &result,
						}, nil
					},
					poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
						return personenrichment.Result{}, errors.New("unexpected poll")
					},
				},
				bound: func(context.Context, personenrichment.Request) (personenrichment.Cost, error) {
					return personenrichment.Cost{Currency: "USD", AmountMicros: 900}, nil
				},
			}
			options := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
			options.RenewEvery = 50 * time.Millisecond
			worker, err := personenrichment.NewWorker(
				wrapped, wrapped, f.gate(t, func(string) (string, bool) { return "test-key", !test.noCredential }),
				map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return provider, nil
				}}, options)
			requirements.NoError(err)

			processed, err := worker.RunOnce(t.Context(), f.run.ID)
			requirements.ErrorIs(err, test.want)
			assert.True(t, processed)
		})
	}
}

func TestWorkerGuaranteedCostReservesBeforeStartAndReconcilesDownward(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "bounded-provider", func(cfg *personenrichment.ProviderConfig) {
		cfg.MaxCostUSDMicrosPerPersonPerDay = 1_000
		cfg.MaxCostUSDMicrosPerRun = 1_000
		cfg.MaxCostUSDMicrosPerDay = 1_000
	})
	f.enqueue(t)
	var reservedAtStart atomic.Int64
	provider := &guaranteedFunctionProvider{
		functionProvider: &functionProvider{
			start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
				counters, err := f.repo.GetPersonEnrichmentRunCountersContext(t.Context(), f.run.ID)
				require.NoError(t, err)
				reservedAtStart.Store(counters.CostReservedUSDMicros)
				result := workerResult(t, request, f.target, "bounded-request", "", false, "", personenrichment.Cost{
					Currency: "USD", AmountMicros: 600,
				})
				return personenrichment.Attempt{
					State: personenrichment.AttemptComplete, RequestID: result.RequestID,
					AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
					ProgramFingerprint: workerProgramFingerprint(t, false, ""), Result: &result,
				}, nil
			},
			poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
				return personenrichment.Result{}, errors.New("unexpected poll")
			},
		},
		bound: func(context.Context, personenrichment.Request) (personenrichment.Cost, error) {
			return personenrichment.Cost{Currency: "USD", AmountMicros: 900}, nil
		},
	}
	worker := f.newWorker(t,
		map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return provider, nil
		}},
		map[string]personenrichment.ProviderConfig{f.config.Name: f.config},
		func(string) (string, bool) { return "test-key", true },
	)
	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	checks.Equal(int64(900), reservedAtStart.Load())
	counters, err := f.repo.GetPersonEnrichmentRunCountersContext(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.Equal(int64(0), counters.CostReservedUSDMicros)
	checks.Equal(int64(600), counters.CostChargedUSDMicros)
}

func TestWorkerRejectsInvalidGuaranteedCostBeforeStart(t *testing.T) {
	tests := []struct {
		name  string
		bound personenrichment.Cost
	}{
		{name: "missing", bound: personenrichment.Cost{}},
		{name: "estimated", bound: personenrichment.Cost{Currency: "USD", AmountMicros: 900, Estimated: true}},
		{name: "non USD", bound: personenrichment.Cost{Currency: "EUR", AmountMicros: 900}},
		{name: "negative", bound: personenrichment.Cost{Currency: "USD", AmountMicros: -1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checks := assert.New(t)
			requirements := require.New(t)
			f := newWorkerFixture(t, "invalid-bound", func(cfg *personenrichment.ProviderConfig) {
				cfg.MaxCostUSDMicrosPerRun = 1_000
			})
			f.enqueue(t)
			var starts atomic.Int64
			provider := &guaranteedFunctionProvider{
				functionProvider: &functionProvider{
					start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
						starts.Add(1)
						return personenrichment.Attempt{}, nil
					},
					poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
						return personenrichment.Result{}, nil
					},
				},
				bound: func(context.Context, personenrichment.Request) (personenrichment.Cost, error) { return tt.bound, nil },
			}
			worker := f.newWorker(t,
				map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return provider, nil
				}},
				map[string]personenrichment.ProviderConfig{f.config.Name: f.config},
				func(string) (string, bool) { return "test-key", true },
			)
			processed, err := worker.RunOnce(t.Context(), f.run.ID)
			requirements.NoError(err)
			checks.True(processed)
			checks.Zero(starts.Load())
			attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
				PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
			})
			requirements.NoError(err)
			requirements.Len(attempts, 1)
			checks.Equal("terminal", attempts[0].State)
		})
	}
}

func TestWorkerRejectsProviderWithoutGuaranteedBoundUnderHardCost(t *testing.T) {
	f := newWorkerFixture(t, "missing-guarantee", func(cfg *personenrichment.ProviderConfig) {
		cfg.MaxCostUSDMicrosPerRun = 1_000
	})
	f.enqueue(t)
	var starts atomic.Int64
	provider := &functionProvider{
		start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
			starts.Add(1)
			return personenrichment.Attempt{}, nil
		},
		poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
			return personenrichment.Result{}, nil
		},
	}
	worker := f.newWorker(t,
		map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return provider, nil
		}},
		map[string]personenrichment.ProviderConfig{f.config.Name: f.config},
		func(string) (string, bool) { return "test-key", true },
	)
	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Zero(t, starts.Load())
}

func TestWorkerMissingCredentialSchedulesRetryWithoutBudgetReservation(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "missing-credential", nil)
	f.enqueue(t)
	var factories atomic.Int64
	worker := f.newWorker(t,
		map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			factories.Add(1)
			return nil, errors.New("must not construct")
		}},
		map[string]personenrichment.ProviderConfig{f.config.Name: f.config},
		func(string) (string, bool) { return "", false },
	)
	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	checks.Zero(factories.Load())
	work, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
		PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(work, 1)
	checks.True(work[0].DueAt.After(time.Now().UTC().Add(-time.Second)))
	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
	})
	requirements.NoError(err)
	checks.Empty(attempts)
}

func TestWorkerStopsRetryingActiveAttemptAtLimit(t *testing.T) {
	requirements := require.New(t)
	checks := assert.New(t)
	f := newWorkerFixture(t, "active-retry-limit", func(config *personenrichment.ProviderConfig) {
		config.MaxRetries = 1
	})
	f.enqueue(t)
	provider := &functionProvider{
		start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
			return personenrichment.Attempt{
				State: personenrichment.AttemptPending, JobID: "active-retry-job",
				PollAfter: time.Hour, StartedAt: time.Now().UTC(),
				AdapterVersion: "test-adapter-v1", SchemaVersion: "test-wire-v1",
				ProgramFingerprint: workerProgramFingerprint(t, false, ""),
			}, nil
		},
		poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
			return personenrichment.Result{}, &personenrichment.ProviderError{
				Class: personenrichment.FailureTransient,
			}
		},
	}
	factory := map[string]personenrichment.ProviderFactory{
		f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return provider, nil
		},
	}
	configs := map[string]personenrichment.ProviderConfig{f.config.Name: f.config}
	worker := f.newWorker(t, factory, configs, func(string) (string, bool) { return "test-key", true })

	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	work, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
		PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(work, 1)
	options := f.options(configs)
	options.Clock = func() time.Time { return work[0].DueAt.Add(time.Second) }
	worker, err = personenrichment.NewWorker(
		f.repo, f.store, f.gate(t, func(string) (string, bool) { return "", false }),
		factory, options,
	)
	requirements.NoError(err)
	processed, err = worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)

	work, err = f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
		PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(work, 1)
	options = f.options(configs)
	options.Clock = func() time.Time { return work[0].DueAt.Add(time.Second) }
	worker, err = personenrichment.NewWorker(
		f.repo, f.store, f.gate(t, func(string) (string, bool) { return "", false }),
		factory, options,
	)
	requirements.NoError(err)
	processed, err = worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)

	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(attempts, 1)
	checks.Equal("terminal", attempts[0].State)
	checks.Equal(int64(2), attempts[0].AttemptCount)
}

func TestWorkerExaPeopleResults(t *testing.T) {
	for _, test := range []struct {
		name    string
		state   string
		failure string
		claims  int
	}{
		{"duplicate employment", "succeeded", "", 2},
		{"identity mismatch", "identity_rejected", "identity_rejected", 0},
		{"empty work history", "succeeded", "", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			var wire map[string]any
			require.NoError(json.Unmarshal(exaFixture(t, "exa_people_success.json"), &wire))
			results, ok := wire["results"].([]any)
			require.True(ok)
			require.NotEmpty(results)
			row, ok := results[0].(map[string]any)
			require.True(ok)
			row["url"] = "https://profiles.example.test/worker-person"
			entities, ok := row["entities"].([]any)
			require.True(ok)
			require.NotEmpty(entities)
			entity, ok := entities[0].(map[string]any)
			require.True(ok)
			properties, ok := entity["properties"].(map[string]any)
			require.True(ok)
			switch test.name {
			case "duplicate employment":
				history, ok := properties["workHistory"].([]any)
				require.True(ok)
				require.NotEmpty(history)
				work, ok := history[0].(map[string]any)
				require.True(ok)
				properties["workHistory"] = []any{work, work, map[string]any{
					"title": " Engineer ", "location": "Test City", "dates": work["dates"],
					"company": map[string]any{"name": " Example Labs "},
				}, map[string]any{
					"title": "Senior Engineer", "location": "Test City", "dates": work["dates"],
					"company": work["company"],
				}}
			case "identity mismatch":
				row["url"] = "https://profiles.example.test/different-person"
			case "empty work history":
				properties["workHistory"] = nil
			}
			body, err := json.Marshal(wire)
			require.NoError(err)
			var calls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(body)
			}))
			t.Cleanup(server.Close)
			f := newWorkerFixture(t, "exa-people", func(cfg *personenrichment.ProviderConfig) {
				cfg.Mode = "people"
				cfg.Endpoint = server.URL
				cfg.TargetKeys = []string{"system:employment"}
			})
			worker := f.newWorker(t,
				map[string]personenrichment.ProviderFactory{f.config.Name: func(cfg personenrichment.ProviderConfig, key string) (personenrichment.Provider, error) {
					return personenrichment.NewExaProvider(cfg, key, server.Client())
				}}, map[string]personenrichment.ProviderConfig{f.config.Name: f.config},
				func(string) (string, bool) { return "test-key", true },
			)
			processed, err := worker.RunOnce(t.Context(), f.run.ID)
			require.NoError(err)
			require.True(processed)
			attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
				PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
			})
			require.NoError(err)
			require.Len(attempts, 1)
			assert.Equal(test.state, attempts[0].State)
			if test.failure == "" {
				assert.Nil(attempts[0].FailureClass)
			} else {
				require.NotNil(attempts[0].FailureClass)
				assert.Equal(test.failure, *attempts[0].FailureClass)
			}
			var claims int
			require.NoError(f.store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM person_fact_claims").Scan(&claims))
			assert.Equal(test.claims, claims)
			for range 2 {
				queued, err := f.repo.EnqueueDuePersonEnrichmentContext(t.Context(), time.Now().UTC(), 200, []string{f.profile.Fingerprint})
				require.NoError(err)
				assert.Zero(queued)
				processed, err = worker.RunOnce(t.Context(), f.run.ID)
				require.NoError(err)
				assert.False(processed)
			}
			assert.Equal(int32(1), calls.Load())
			require.NoError(f.repo.CompleteRun(t.Context(), f.run.ID, personenrichment.RunCompletion{}))
			run, err := f.repo.GetPersonEnrichmentRunContext(t.Context(), f.run.ID)
			require.NoError(err)
			switch test.state {
			case "identity_rejected":
				assert.Equal(int64(1), run.IdentityRejectedCount)
				assert.Zero(run.FailedCount)
			default:
				assert.Equal(int64(1), run.SucceededCount)
			}
		})
	}
}

func TestWorkerInvalidOutputWritesNoResultState(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "invalid-output", nil)
	f.enqueue(t)
	provider := &functionProvider{
		start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
			result := workerResult(t, request, f.target, "invalid-request", "", false, "", personenrichment.Cost{})
			result.IdentityConfidence = 1001
			return personenrichment.Attempt{
				State: personenrichment.AttemptComplete, RequestID: result.RequestID,
				AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
				ProgramFingerprint: workerProgramFingerprint(t, false, ""), Result: &result,
			}, nil
		},
		poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
			return personenrichment.Result{}, errors.New("unexpected poll")
		},
	}
	worker := f.newWorker(t,
		map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return provider, nil
		}},
		map[string]personenrichment.ProviderConfig{f.config.Name: f.config},
		func(string) (string, bool) { return "test-key", true },
	)
	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(attempts, 1)
	checks.Equal("terminal", attempts[0].State)
	var generations int64
	requirements.NoError(f.store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM person_fact_generations").Scan(&generations))
	checks.Zero(generations)
}

func TestWorkerUncertainStartIsNeverReplayed(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "uncertain-start", nil)
	f.enqueue(t)
	var starts atomic.Int64
	provider := &functionProvider{
		start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
			starts.Add(1)
			return personenrichment.Attempt{}, errors.New("synthetic transport ambiguity")
		},
		poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
			return personenrichment.Result{}, errors.New("unexpected poll")
		},
	}
	worker := f.newWorker(t,
		map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return provider, nil
		}},
		map[string]personenrichment.ProviderConfig{f.config.Name: f.config},
		func(string) (string, bool) { return "test-key", true },
	)
	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	processed, err = worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.False(processed)
	checks.Equal(int64(1), starts.Load())
	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(attempts, 1)
	checks.Equal("uncertain_start", attempts[0].State)
	work, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
		PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
	})
	requirements.NoError(err)
	checks.Empty(work)
	requirements.NoError(f.repo.CompleteRun(t.Context(), f.run.ID, personenrichment.RunCompletion{
		CompletedAt: f.now.Add(time.Minute),
	}))
	run, err := f.repo.GetPersonEnrichmentRunContext(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.Equal("failed", run.State)
}

type noOpRenewStore struct{ personenrichment.WorkStore }

func (s noOpRenewStore) RenewLease(context.Context, personenrichment.LeaseToken, time.Time) error {
	return nil
}

func TestWorkerRejectsStaleCommitAfterLeaseReclaim(t *testing.T) {
	requirements := require.New(t)
	f := newWorkerFixture(t, "stale-commit", nil)
	f.enqueue(t)
	claimTime := time.Now().UTC()
	started := make(chan struct{})
	release := make(chan struct{})
	requestReady := make(chan personenrichment.Request, 1)
	attemptReady := make(chan personenrichment.Attempt, 1)
	provider := &functionProvider{
		start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
			close(started)
			requestReady <- request
			<-release
			return <-attemptReady, nil
		},
		poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
			return personenrichment.Result{}, errors.New("unexpected poll")
		},
	}
	options := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
	options.LeaseDuration = 60 * time.Millisecond
	options.RenewEvery = 10 * time.Millisecond
	options.Clock = func() time.Time { return claimTime }
	worker, err := personenrichment.NewWorker(
		noOpRenewStore{WorkStore: f.repo}, f.store,
		f.gate(t, func(string) (string, bool) { return "test-key", true }),
		map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return provider, nil
		}}, options)
	requirements.NoError(err)
	done := make(chan error, 1)
	go func() {
		_, runErr := worker.RunOnce(t.Context(), f.run.ID)
		done <- runErr
	}()
	<-started
	request := <-requestReady
	result := workerResult(t, request, f.target, "stale-request", "", false, "", personenrichment.Cost{})
	attemptReady <- personenrichment.Attempt{
		State: personenrichment.AttemptComplete, RequestID: result.RequestID,
		AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
		ProgramFingerprint: workerProgramFingerprint(t, false, ""), Result: &result,
	}
	reclaimed, err := f.repo.ClaimWork(t.Context(), personenrichment.ClaimOptions{
		RunID: f.run.ID, Owner: "replacement-worker", ProviderName: f.config.Name, ProfileFingerprint: f.profile.Fingerprint,
		Now: claimTime.Add(80 * time.Millisecond), LeaseDuration: time.Minute,
	})
	requirements.NoError(err)
	requirements.NotNil(reclaimed)
	close(release)
	requirements.ErrorIs(<-done, ledger.ErrStaleLease)
	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(attempts, 1)
	assert.Equal(t, "uncertain_start", attempts[0].State)
}

func TestWorkerGuaranteedCostRejectsConcurrentCapBeforeNetwork(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "concurrent-cost", func(cfg *personenrichment.ProviderConfig) {
		cfg.MaxCostUSDMicrosPerRun = 1_000
	})
	f.enqueue(t)
	participantID, err := f.store.EnsureParticipant("second-worker@example.test", "Second Worker", "example.test")
	requirements.NoError(err)
	secondPerson, _, err := f.store.CreatePersonFromParticipantContext(t.Context(), participantID)
	requirements.NoError(err)
	_, err = f.store.SetPersonTrackingContext(t.Context(), secondPerson.ID, true)
	requirements.NoError(err)
	requirements.NoError(f.repo.PutPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkInput{
		PersonID: secondPerson.ID, ProfileFingerprint: f.profile.Fingerprint,
		Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "revision:1"}, DueAt: f.now,
	}))
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var starts atomic.Int64
	provider := &guaranteedFunctionProvider{
		functionProvider: &functionProvider{
			start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
				if starts.Add(1) == 1 {
					close(firstStarted)
					<-releaseFirst
				}
				result := workerResult(t, request, f.target, "concurrent-request", "", false, "", personenrichment.Cost{
					Currency: "USD", AmountMicros: 600,
				})
				return personenrichment.Attempt{
					State: personenrichment.AttemptComplete, RequestID: result.RequestID,
					AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
					ProgramFingerprint: workerProgramFingerprint(t, false, ""), Result: &result,
				}, nil
			},
			poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
				return personenrichment.Result{}, errors.New("unexpected poll")
			},
		},
		bound: func(context.Context, personenrichment.Request) (personenrichment.Cost, error) {
			return personenrichment.Cost{Currency: "USD", AmountMicros: 900}, nil
		},
	}
	factory := func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) { return provider, nil }
	configs := map[string]personenrichment.ProviderConfig{f.config.Name: f.config}
	firstOptions := f.options(configs)
	firstOptions.Owner = "cost-worker-a"
	first, err := personenrichment.NewWorker(f.repo, f.store,
		f.gate(t, func(string) (string, bool) { return "test-key", true }),
		map[string]personenrichment.ProviderFactory{f.config.Name: factory}, firstOptions)
	requirements.NoError(err)
	secondOptions := f.options(configs)
	secondOptions.Owner = "cost-worker-b"
	second, err := personenrichment.NewWorker(f.repo, f.store,
		f.gate(t, func(string) (string, bool) { return "test-key", true }),
		map[string]personenrichment.ProviderFactory{f.config.Name: factory}, secondOptions)
	requirements.NoError(err)
	firstDone := make(chan error, 1)
	go func() {
		_, runErr := first.RunOnce(t.Context(), f.run.ID)
		firstDone <- runErr
	}()
	<-firstStarted
	processed, err := second.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	checks.Equal(int64(1), starts.Load())
	close(releaseFirst)
	requirements.NoError(<-firstDone)
	counters, err := f.repo.GetPersonEnrichmentRunCountersContext(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.Equal(int64(1), counters.RequestsStarted)
	checks.Equal(int64(600), counters.CostChargedUSDMicros)
}

func TestWorkerActualCostAboveGuaranteedBoundFailsClosed(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "above-bound", func(cfg *personenrichment.ProviderConfig) {
		cfg.MaxCostUSDMicrosPerRun = 1_000
	})
	f.enqueue(t)
	provider := &guaranteedFunctionProvider{
		functionProvider: &functionProvider{
			start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
				result := workerResult(t, request, f.target, "above-bound-request", "", false, "", personenrichment.Cost{
					Currency: "USD", AmountMicros: 901,
				})
				result.ProviderPersonIDs = []personenrichment.ProviderPersonID{{ID: "opaque-overrun-person", Confidence: 1000}}
				result.CanonicalPublicURLs = []string{"https://profiles.example.test/overrun-person"}
				result.Citations = []personenrichment.Citation{{
					Key: "overrun-citation", URL: "https://sources.example.test/overrun-person",
					Title: "Synthetic overrun source", Publisher: "Example Publisher",
					Excerpt: "Synthetic public evidence.", RetrievedAt: time.Now().UTC(),
				}}
				result.SourceAttempts = []personenrichment.SourceAttempt{{
					URL: "https://sources.example.test/overrun-person", Outcome: "cited", ObservedAt: time.Now().UTC(),
				}}
				return personenrichment.Attempt{
					State: personenrichment.AttemptComplete, RequestID: result.RequestID,
					AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
					ProgramFingerprint: workerProgramFingerprint(t, false, ""), Result: &result,
				}, nil
			},
			poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
				return personenrichment.Result{}, errors.New("unexpected poll")
			},
		},
		bound: func(context.Context, personenrichment.Request) (personenrichment.Cost, error) {
			return personenrichment.Cost{Currency: "USD", AmountMicros: 900}, nil
		},
	}
	worker := f.newWorker(t,
		map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return provider, nil
		}},
		map[string]personenrichment.ProviderConfig{f.config.Name: f.config},
		func(string) (string, bool) { return "test-key", true },
	)
	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	checks.True(processed)
	requirements.ErrorIs(err, ledger.ErrProviderCostBoundExceeded)
	attempts, listErr := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
	})
	requirements.NoError(listErr)
	requirements.Len(attempts, 1)
	checks.Equal("terminal", attempts[0].State)
	checks.Nil(attempts[0].FactGenerationKey)
	checks.Nil(attempts[0].LeaseOwner)
	checks.Equal(int64(0), attempts[0].ReservedCostUSDMicros)
	requirements.NotNil(attempts[0].ActualCostUSDMicros)
	checks.Equal(int64(901), *attempts[0].ActualCostUSDMicros)
	counters, counterErr := f.repo.GetPersonEnrichmentRunCountersContext(t.Context(), f.run.ID)
	requirements.NoError(counterErr)
	checks.Equal(int64(901), counters.CostChargedUSDMicros)
	for _, table := range []string{
		"person_enrichment_provider_identities", "person_enrichment_citations",
		"person_enrichment_attempt_citations", "person_enrichment_attempt_sources",
		"person_fact_generations", "person_fact_evidence", "person_fact_claims",
		"person_fact_decisions", "person_attribute_values",
	} {
		var count int64
		requirements.NoError(f.store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&count))
		checks.Zero(count, table)
	}
	work, workErr := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
		PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
	})
	requirements.NoError(workErr)
	checks.Empty(work)
	var startsDisabled bool
	var safeError string
	requirements.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		SELECT starts_disabled, safe_error FROM person_enrichment_profile_accounting
		WHERE profile_fingerprint = ?`), f.profile.Fingerprint).Scan(&startsDisabled, &safeError))
	checks.True(startsDisabled)
	checks.Equal("provider actual charge exceeded guaranteed maximum", safeError)
	requirements.NoError(f.repo.CompleteRun(t.Context(), f.run.ID, personenrichment.RunCompletion{
		State: "failed", CompletedAt: time.Now().UTC(), Failure: &personenrichment.SafeFailure{
			Class: personenrichment.FailureTerminal, Message: "provider cost bound exceeded",
		},
	}))
}

func TestWorkerRateLimitedStartRetriesSameReservedAttempt(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "rate-limit-retry", func(cfg *personenrichment.ProviderConfig) {
		cfg.MaxCostUSDMicrosPerRun = 1_000
	})
	f.enqueue(t)
	// Keep retry deadlines independent of runner pauses between the worker and store.
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	store.SetPersonEnrichmentClockForTest(f.store, clock)
	options := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
	options.Clock = clock
	var starts, bounds atomic.Int64
	provider := &guaranteedFunctionProvider{
		functionProvider: &functionProvider{
			start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
				if starts.Add(1) == 1 {
					return personenrichment.Attempt{}, &personenrichment.ProviderError{
						Class: personenrichment.FailureRateLimited, Status: 429, RetryAfter: "0",
					}
				}
				result := workerResult(t, request, f.target, "retry-request", "", false, "", personenrichment.Cost{
					Currency: "USD", AmountMicros: 600,
				})
				return personenrichment.Attempt{
					State: personenrichment.AttemptComplete, RequestID: result.RequestID,
					AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
					ProgramFingerprint: workerProgramFingerprint(t, false, ""), Result: &result,
				}, nil
			},
			poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
				return personenrichment.Result{}, errors.New("unexpected poll")
			},
		},
		bound: func(context.Context, personenrichment.Request) (personenrichment.Cost, error) {
			bounds.Add(1)
			return personenrichment.Cost{Currency: "USD", AmountMicros: 900}, nil
		},
	}
	worker, workerErr := personenrichment.NewWorker(
		f.repo, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
		map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return provider, nil
		}},
		options,
	)
	requirements.NoError(workerErr)
	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	requirements.True(processed)
	work, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
		PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(work, 1)
	requirements.True(work[0].DueAt.After(now))
	// Advance both clocks to the persisted deadline so the worker can claim the retry.
	now = work[0].DueAt
	processed, err = worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	checks.Equal(int64(2), starts.Load())
	checks.Equal(int64(1), bounds.Load())
	counters, err := f.repo.GetPersonEnrichmentRunCountersContext(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.Equal(int64(1), counters.RequestsStarted)
	checks.Equal(int64(600), counters.CostChargedUSDMicros)
}

type recordingSink struct {
	personenrichment.Archive

	mu       sync.Mutex
	statuses []personenrichment.ClaimOutcomeStatus
}

func (s *recordingSink) CommitEnrichmentClaims(
	ctx context.Context, commit personenrichment.ClaimCommit,
) (*personenrichment.ClaimOutcome, error) {
	outcome, err := s.Archive.CommitEnrichmentClaims(ctx, commit)
	if outcome != nil {
		s.mu.Lock()
		s.statuses = append(s.statuses, outcome.Status)
		s.mu.Unlock()
	}
	return outcome, err
}

func TestWorkerAsyncPollFencesConsentAndRechecksReturnedSuppression(t *testing.T) {
	disclosed, err := personenrichment.NormalizeSuppressionIdentifier(
		personenrichment.SuppressionPublicProfileURL,
		[]string{"https://profiles.example.test/worker-person"})
	require.NoError(t, err)
	insertDisclosedSuppression := func(f *workerFixture) error {
		digest := f.hasher.Digest(f.profile.ProviderNamespace, disclosed.Class,
			disclosed.NormalizationVersion, disclosed.Value)
		return f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(t.Context(), digest.KeyID,
			[]ledger.SuppressionInput{{
				ProviderNamespace: digest.ProviderNamespace, IdentifierClass: digest.IdentifierClass,
				NormalizationVersion: digest.NormalizationVersion, KeyID: digest.KeyID, Digest: digest.Digest,
				Reason: ledger.SuppressionOptOut, Actor: "test",
			}})
	}
	tests := []struct {
		name           string
		want           personenrichment.ClaimOutcomeStatus
		wantState      string
		assertNoWrites bool
		invalidateErr  error
		invalidate     func(*workerFixture, personenrichment.Result) error
		after          func(*workerFixture) error
		wantWork       bool
	}{
		{
			name: "consent revocation", want: personenrichment.ClaimPolicyRejected, wantState: "terminal",
			assertNoWrites: true,
			invalidate: func(f *workerFixture, _ personenrichment.Result) error {
				changed, err := f.repo.RevokePersonEnrichmentConsent(t.Context(), f.profile.Fingerprint, "test")
				if err != nil {
					return err
				}
				if !changed {
					return errors.New("consent revocation did not commit during poll")
				}
				return nil
			},
		},
		{
			name: "disclosed identifier suppression", want: personenrichment.ClaimApplied,
			wantState: "succeeded", invalidateErr: ledger.ErrDispatchInProgress,
			invalidate: func(f *workerFixture, _ personenrichment.Result) error {
				return insertDisclosedSuppression(f)
			},
			after: func(f *workerFixture) error {
				return insertDisclosedSuppression(f)
			},
			wantWork: true,
		},
		{
			name: "returned identity suppressed", want: personenrichment.ClaimSuppressed,
			wantState: "suppressed", assertNoWrites: true,
			invalidate: func(f *workerFixture, result personenrichment.Result) error {
				normalized, err := personenrichment.NormalizeSuppressionIdentifier(
					personenrichment.SuppressionPublicProfileURL, []string{result.CanonicalPublicURLs[0]})
				if err != nil {
					return err
				}
				digest := f.hasher.Digest(f.profile.ProviderNamespace, normalized.Class, normalized.NormalizationVersion, normalized.Value)
				return f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(t.Context(), digest.KeyID, []ledger.SuppressionInput{{
					ProviderNamespace: digest.ProviderNamespace, IdentifierClass: digest.IdentifierClass,
					NormalizationVersion: digest.NormalizationVersion, KeyID: digest.KeyID, Digest: digest.Digest,
					Reason: ledger.SuppressionOptOut, Actor: "test",
				}})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checks := assert.New(t)
			requirements := require.New(t)
			f := newWorkerFixture(t, "async-commit-recheck", func(cfg *personenrichment.ProviderConfig) {
				cfg.MaxCostUSDMicrosPerRun = 1_000
			})
			f.enqueue(t)
			requestReady := make(chan personenrichment.Request, 1)
			pollBlocked := make(chan personenrichment.Result, 1)
			releasePoll := make(chan struct{})
			const schemaHash = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
			provider := &guaranteedFunctionProvider{
				functionProvider: &functionProvider{
					start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
						requestReady <- request
						return personenrichment.Attempt{
							State: personenrichment.AttemptPending, JobID: "async-policy-job",
							PollAfter: time.Nanosecond, StartedAt: time.Now().UTC(),
							AdapterVersion: "test-adapter-v1", SchemaVersion: "test-wire-v1",
							GeneratedSchema: true, GeneratedSchemaHash: schemaHash,
							ProgramFingerprint: workerProgramFingerprint(t, true, schemaHash),
							Targets:            request.Targets,
						}, nil
					},
					poll: func(_ context.Context, attempt personenrichment.Attempt) (personenrichment.Result, error) {
						request := <-requestReady
						result := workerResult(t, request, f.target, "", attempt.JobID, true, schemaHash, personenrichment.Cost{
							Currency: "USD", AmountMicros: 600,
						})
						result.CanonicalPublicURLs = []string{"https://profiles.example.test/synthetic-async-person"}
						pollBlocked <- result
						<-releasePoll
						return result, nil
					},
				},
				bound: func(context.Context, personenrichment.Request) (personenrichment.Cost, error) {
					return personenrichment.Cost{Currency: "USD", AmountMicros: 900}, nil
				},
			}
			sink := &recordingSink{Archive: f.store}
			workerNow := time.Now().UTC()
			options := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
			options.Clock = func() time.Time { return workerNow }
			worker, err := personenrichment.NewWorker(
				f.repo, sink, f.gate(t, func(string) (string, bool) { return "test-key", true }),
				map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return provider, nil
				}}, options)
			requirements.NoError(err)
			processed, err := worker.RunOnce(t.Context(), f.run.ID)
			requirements.NoError(err)
			requirements.True(processed)
			workerNow = time.Now().UTC().Add(time.Minute)
			done := make(chan error, 1)
			go func() {
				processed, runErr := worker.RunOnce(t.Context(), f.run.ID)
				if !processed && runErr == nil {
					runErr = errors.New("worker did not process blocked poll")
				}
				done <- runErr
			}()
			result := <-pollBlocked
			requirements.ErrorIs(tt.invalidate(f, result), tt.invalidateErr)
			close(releasePoll)
			requirements.NoError(<-done)
			if tt.after != nil {
				requirements.NoError(tt.after(f))
			}
			sink.mu.Lock()
			checks.Equal([]personenrichment.ClaimOutcomeStatus{tt.want}, sink.statuses)
			sink.mu.Unlock()
			attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
				PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
			})
			requirements.NoError(err)
			requirements.Len(attempts, 1)
			requirements.NotNil(attempts[0].ProviderJobID)
			checks.Equal("async-policy-job", *attempts[0].ProviderJobID)
			requirements.NotNil(attempts[0].ActualCostUSDMicros)
			checks.Equal(int64(600), *attempts[0].ActualCostUSDMicros)
			checks.Nil(attempts[0].LeaseOwner)
			checks.Equal(tt.wantState, attempts[0].State)
			if tt.assertNoWrites {
				checks.Nil(attempts[0].FactGenerationKey)
				for _, table := range []string{
					"person_enrichment_provider_identities", "person_enrichment_citations",
					"person_fact_generations", "person_fact_claims", "person_fact_decisions",
				} {
					var count int64
					requirements.NoError(f.store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&count))
					checks.Zero(count, table)
				}
			} else {
				requirements.NotNil(attempts[0].FactGenerationKey)
			}
			work, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
				PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
			})
			requirements.NoError(err)
			if tt.wantWork {
				checks.Len(work, 1)
			} else {
				checks.Empty(work)
			}
		})
	}
}

func TestWorkerSixtyfourDuplicateValues(t *testing.T) {
	for _, test := range []struct {
		name   string
		values []string
	}{
		{"unique", []string{"Example value", "Different value"}},
		{"duplicate", []string{"Example value", "Different value", "Example value", " Example value "}},
	} {
		t.Run(test.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := newWorkerFixture(t, "sixtyfour-values", nil)
			organization, err := f.store.CreateOrganizationContext(t.Context(), store.OrganizationInput{Name: "Example Labs"})
			require.NoError(err)
			_, err = f.store.AddEmploymentContext(t.Context(), store.EmploymentInput{
				PersonID: f.person.ID, OrganizationID: organization.ID,
				IsCurrent: new(true), Source: store.ProvenanceUser,
			})
			require.NoError(err)
			catalog, err := f.store.BuildPersonFactCatalogContext(t.Context(), true)
			require.NoError(err)
			var target personfacts.TargetDescriptor
			for _, candidate := range catalog.Targets {
				if candidate.Kind == personfacts.TargetAttribute && candidate.ValueType == personfacts.ValueText && candidate.Cardinality == personfacts.CardinalityMulti && !candidate.Sensitive {
					target = candidate
					break
				}
			}
			require.NotEmpty(target.Key)
			startBody := sixtyfourFixture(t, "sixtyfour_start.json")
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					_, _ = w.Write(startBody)
					return
				}
				assert.NoError(json.NewEncoder(w).Encode(map[string]any{
					"task_id": "opaque-job-42", "status": "completed", "charge_amount": 12,
					"result": map[string]any{
						"structured_data":  map[string]any{target.Key: test.values, "name": "Worker Person", "company": "Example Labs"},
						"confidence_score": 9, "findings": []any{},
					},
				}))
			}))
			defer server.Close()
			f.config = sixtyfourConfig(server.URL+"/start", server.URL+"/job-status")
			f.config.TargetKeys = []string{target.Key}
			f.config.RequestTimeout = 30 * time.Second
			f.profile, err = f.config.Profile(catalog)
			require.NoError(err)
			_, err = f.repo.EnsurePersonEnrichmentProfile(t.Context(), f.profile)
			require.NoError(err)
			_, _, err = f.repo.GrantPersonEnrichmentConsent(t.Context(), f.profile.Fingerprint, "test")
			require.NoError(err)
			options := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
			now := time.Now().UTC()
			options.Clock = func() time.Time { return now }
			worker, err := personenrichment.NewWorker(f.repo, f.store,
				f.gate(t, func(string) (string, bool) { return "test-key", true }),
				map[string]personenrichment.ProviderFactory{f.config.Name: func(cfg personenrichment.ProviderConfig, key string) (personenrichment.Provider, error) {
					return personenrichment.NewSixtyfourProvider(cfg, key, server.Client())
				}}, options)
			require.NoError(err)
			processed, err := worker.RunOnce(t.Context(), f.run.ID)
			require.NoError(err)
			require.True(processed)
			work, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
				PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
			})
			require.NoError(err)
			require.Len(work, 1)
			now = work[0].DueAt.Add(time.Second)
			processed, err = worker.RunOnce(t.Context(), f.run.ID)
			assert.True(processed)
			require.NoError(err)
			attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
				PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
			})
			require.NoError(err)
			require.Len(attempts, 1)
			assert.Equal("succeeded", attempts[0].State)
			require.NotNil(attempts[0].FactGenerationKey)
			var claims int
			require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
				SELECT COUNT(*) FROM person_fact_claims
				WHERE generation_id = (SELECT id FROM person_fact_generations WHERE generation_key = ?)`), *attempts[0].FactGenerationKey).Scan(&claims))
			assert.Equal(2, claims)
			processed, err = worker.RunOnce(t.Context(), f.run.ID)
			require.NoError(err)
			assert.False(processed, "the completed result must not be polled again")
		})
	}
}

func TestWorkerPausesRejectedCredential(t *testing.T) {
	for _, status := range []int{401, 402} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			f := newWorkerFixture(t, "paused", nil)
			f.enqueue(t)
			for i := range 9 {
				addTrackedWorkerPerson(t, f.db, fmt.Sprintf("other-%d", i), "Other Person")
			}
			calls := 0
			now := time.Now().UTC().Add(time.Minute)
			opts := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
			store.SetPersonEnrichmentClockForTest(f.store, func() time.Time { return now })
			opts.Clock = func() time.Time { return now }
			var factory personenrichment.ProviderFactory = func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
				return &functionProvider{start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
					calls++
					if calls <= 2 {
						return personenrichment.Attempt{}, &personenrichment.ProviderError{Class: map[int]personenrichment.FailureClass{401: personenrichment.FailureCredentialRejected, 402: personenrichment.FailurePaymentRequired}[status], Status: status}
					}
					return personenrichment.Attempt{}, &personenrichment.ProviderError{Class: personenrichment.FailureIdentityRejected}
				}}, nil
			}
			newWorker := func() *personenrichment.Worker {
				worker, err := personenrichment.NewWorker(f.repo, f.store, f.gate(t, func(string) (string, bool) { return "original", true }), map[string]personenrichment.ProviderFactory{f.config.Name: factory}, opts)
				require.NoError(t, err)
				return worker
			}
			worker := newWorker()
			drain := func(id int64) {
				for range 12 {
					ok, err := worker.RunOnce(t.Context(), id)
					require.NoError(t, err)
					if !ok {
						return
					}
				}
				require.Fail(t, "queue not drained")
			}
			drain(f.run.ID)
			require.Equal(t, 1, calls)
			lease, err := f.repo.ClaimWork(t.Context(), personenrichment.ClaimOptions{RunID: f.run.ID, Owner: "unsent", ProviderName: f.config.Name, ProfileFingerprint: f.profile.Fingerprint, Now: now, LeaseDuration: time.Minute})
			require.NoError(t, err)
			require.NotNil(t, lease)
			require.NoError(t, f.repo.ReleaseWork(t.Context(), lease.Token, personenrichment.WorkRelease{Outcome: "missing_identity", PersonRevision: 1, PayloadHash: strings.Repeat("a", 64), RequestHash: strings.Repeat("b", 64)}))
			drain(f.run.ID)
			require.Equal(t, 1, calls)
			f.enqueuePerson(t, lease.PersonID, now)
			worker = newWorker()
			drain(f.run.ID)
			require.Equal(t, 1, calls)
			now = now.Add(time.Minute)
			opts.PauseSince = now
			worker = newWorker()
			drain(f.run.ID)
			require.Equal(t, 2, calls)
			now = now.Add(time.Minute)
			if status == 401 {
				opts.PauseSince = now
			} else {
				opts.PauseSince = time.Time{}
				now = now.Add(time.Hour)
			}
			worker = newWorker()
			drain(f.run.ID)
			state, err := f.repo.PersonEnrichmentProviderStateContext(t.Context(), f.profile)
			require.NoError(t, err)
			assert.False(t, state.Paused)
			assert.Equal(t, 10, calls)
		})
	}
}

func TestWorkerManualRetryClearsCredentialPause(t *testing.T) {
	f := newWorkerFixture(t, "manual-retry", nil)
	other := addTrackedWorkerPerson(t, f.db, "other", "Other Person")
	now := time.Now().UTC()
	opts := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
	opts.Clock = func() time.Time { return now }
	store.SetPersonEnrichmentClockForTest(f.store, opts.Clock)
	calls := 0
	provider := &functionProvider{start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
		calls++
		switch calls {
		case 1:
			return personenrichment.Attempt{}, &personenrichment.ProviderError{Class: personenrichment.FailureRateLimited, Status: 429, RetryAfter: "30"}
		case 2:
			return personenrichment.Attempt{}, &personenrichment.ProviderError{Class: personenrichment.FailureCredentialRejected, Status: 401}
		}
		result := workerResult(t, request, f.target, "retry-request", "", false, "", personenrichment.Cost{})
		return personenrichment.Attempt{
			State: personenrichment.AttemptComplete, RequestID: result.RequestID,
			AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
			ProgramFingerprint: workerProgramFingerprint(t, false, ""), Result: &result,
		}, nil
	}}
	var factory personenrichment.ProviderFactory = func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) { return provider, nil }
	lookup := func(personID int64, key string) personenrichment.FailureClass {
		run, _, err := f.repo.StartManualPersonEnrichmentRunContext(t.Context(), personID, f.profile.Fingerprint, key, now)
		require.NoError(t, err)
		worker, err := personenrichment.NewWorker(f.repo, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
			map[string]personenrichment.ProviderFactory{f.config.Name: factory}, opts)
		require.NoError(t, err)
		processed, err := worker.RunOnce(t.Context(), run.ID)
		require.NoError(t, err)
		require.True(t, processed)
		class, err := f.repo.EnrichmentPauseReason(t.Context(), f.profile.Fingerprint, now.Add(-time.Hour))
		require.NoError(t, err)
		return class
	}
	require.Empty(t, lookup(f.person.ID, "first"))
	now = now.Add(time.Second)
	require.Equal(t, personenrichment.FailureCredentialRejected, lookup(other.ID, "second"))
	now = now.Add(time.Minute)
	opts.PauseSince = now
	assert.Empty(t, lookup(f.person.ID, "first"))
}

func TestWorkerReclaimedUncertainStartReadErrorIsNotReplayed(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "uncertain-read-error", nil)
	f.enqueue(t)
	f.dispatch(t, f.person, f.now)

	reclaimAt := f.now.Add(time.Hour + time.Second)
	archive := requestInputOverrideStore{Archive: f.store, loadErr: errors.New("temporary request read error")}
	opts := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
	opts.Owner = "reclaim-worker"
	opts.Clock = func() time.Time { return reclaimAt }
	worker, err := personenrichment.NewWorker(
		f.repo, archive,
		f.gate(t, func(string) (string, bool) { return "test-key", true }),
		map[string]personenrichment.ProviderFactory{
			f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
				checks.Fail("provider must not be constructed for reclaimed uncertain start")
				return nil, errors.New("provider must not be constructed")
			},
		}, opts)
	requirements.NoError(err)

	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)

	attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(attempts, 1)
	checks.Equal("uncertain_start", attempts[0].State)

	queued, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
		PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
	})
	requirements.NoError(err)
	checks.Empty(queued)
}

func TestWorkerRevokingConsentMidBatchStopsRemainingLookupsAndDiscardsInFlightResult(t *testing.T) {
	for _, asyncStart := range []bool{false, true} {
		name := "sync_complete"
		if asyncStart {
			name = "async_pending"
		}
		t.Run(name, func(t *testing.T) {
			checks := assert.New(t)
			requirements := require.New(t)
			f := newWorkerFixture(t, "revoke-mid-batch-"+name, func(cfg *personenrichment.ProviderConfig) {
				cfg.MaxRequestsPerRun = 10
				cfg.MaxRequestsPerDay = 10
			})
			otherPeople := []*store.Person{
				addTrackedWorkerPerson(t, f.db, "batch-2-"+name, "Batch Person Two"),
				addTrackedWorkerPerson(t, f.db, "batch-3-"+name, "Batch Person Three"),
				addTrackedWorkerPerson(t, f.db, "batch-4-"+name, "Batch Person Four"),
			}
			f.enqueue(t)
			for i, person := range otherPeople {
				f.enqueuePerson(t, person.ID, f.now.Add(time.Duration(i+1)*time.Millisecond))
			}

			started := make(chan struct{})
			release := make(chan struct{})
			var starts, polls atomic.Int64
			const schemaHash = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
			provider := &functionProvider{
				start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
					if starts.Add(1) == 1 {
						close(started)
						<-release
					}
					if asyncStart {
						return personenrichment.Attempt{
							State: personenrichment.AttemptPending, RequestID: "async-req", JobID: "async-job",
							PollAfter: time.Second, StartedAt: f.now,
							AdapterVersion: "test-adapter-v1", SchemaVersion: "test-wire-v1",
							GeneratedSchema: true, GeneratedSchemaHash: schemaHash,
							ProgramFingerprint: workerProgramFingerprint(t, true, schemaHash),
							Targets:            request.Targets,
						}, nil
					}
					result := workerResult(t, request, f.target, "sync-req", "", false, "", personenrichment.Cost{})
					return personenrichment.Attempt{
						State: personenrichment.AttemptComplete, RequestID: "sync-req",
						AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
						ProgramFingerprint: workerProgramFingerprint(t, false, ""),
						Result:             &result,
					}, nil
				},
				poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
					polls.Add(1)
					return personenrichment.Result{}, errors.New("unexpected poll after consent revocation")
				},
			}
			sink := &recordingSink{Archive: f.store}
			worker, err := personenrichment.NewWorker(
				f.repo, sink,
				f.gate(t, func(string) (string, bool) { return "test-key", true }),
				map[string]personenrichment.ProviderFactory{
					f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
						return provider, nil
					},
				},
				f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
			)
			requirements.NoError(err)

			done := make(chan error, 1)
			go func() {
				for {
					processed, runErr := worker.RunOnce(t.Context(), f.run.ID)
					if runErr != nil {
						done <- runErr
						return
					}
					if !processed {
						done <- nil
						return
					}
				}
			}()

			<-started
			changed, err := f.repo.RevokePersonEnrichmentConsent(t.Context(), f.profile.Fingerprint, "privacy-test")
			requirements.NoError(err)
			checks.True(changed)
			close(release)
			requirements.NoError(<-done)

			checks.Equal(int64(1), starts.Load(), "remaining batch members must not be sent after revocation")
			checks.Zero(polls.Load(), "revoked async start must not be polled")
			if !asyncStart {
				sink.mu.Lock()
				checks.Equal([]personenrichment.ClaimOutcomeStatus{personenrichment.ClaimPolicyRejected}, sink.statuses)
				sink.mu.Unlock()
			}

			remainingWork, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
				ProfileFingerprint: f.profile.Fingerprint, Limit: 20,
			})
			requirements.NoError(err)
			checks.Empty(remainingWork)

			attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
				PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
			})
			requirements.NoError(err)
			requirements.Len(attempts, 1)
			checks.Equal("terminal", attempts[0].State)
			requirements.NotNil(attempts[0].FailureClass)
			checks.Equal(string(personenrichment.FailurePolicy), *attempts[0].FailureClass)

			var factClaims int64
			requirements.NoError(f.store.DB().QueryRowContext(t.Context(),
				`SELECT COUNT(*) FROM person_fact_claims`).Scan(&factClaims))
			checks.Zero(factClaims, "in-flight result must be discarded without writing claims")
		})
	}
}

func TestWorkerRevokeAndImmediateRegrantStillDiscardsRevokedInFlightAttempt(t *testing.T) {
	for _, mode := range []string{"sync_complete", "async_pending", "rate_limited_retry"} {
		t.Run(mode, func(t *testing.T) {
			checks := assert.New(t)
			requirements := require.New(t)
			f := newWorkerFixture(t, "revoke-regrant-"+mode, nil)
			f.enqueue(t)

			started := make(chan struct{})
			release := make(chan struct{})
			const schemaHash = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
			provider := &functionProvider{
				start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
					close(started)
					<-release
					switch mode {
					case "async_pending":
						return personenrichment.Attempt{
							State: personenrichment.AttemptPending, RequestID: "regrant-async-req", JobID: "regrant-async-job",
							PollAfter: time.Second, StartedAt: f.now,
							AdapterVersion: "test-adapter-v1", SchemaVersion: "test-wire-v1",
							GeneratedSchema: true, GeneratedSchemaHash: schemaHash,
							ProgramFingerprint: workerProgramFingerprint(t, true, schemaHash),
							Targets:            request.Targets,
						}, nil
					case "rate_limited_retry":
						return personenrichment.Attempt{}, &personenrichment.ProviderError{
							Provider: f.config.Name, Status: 429, Class: personenrichment.FailureRateLimited,
						}
					default:
						result := workerResult(t, request, f.target, "regrant-sync-req", "", false, "", personenrichment.Cost{})
						return personenrichment.Attempt{
							State: personenrichment.AttemptComplete, RequestID: "regrant-sync-req",
							AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
							ProgramFingerprint: workerProgramFingerprint(t, false, ""),
							Result:             &result,
						}, nil
					}
				},
				poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
					return personenrichment.Result{}, errors.New("unexpected poll")
				},
			}
			sink := &recordingSink{Archive: f.store}
			worker, err := personenrichment.NewWorker(
				f.repo, sink,
				f.gate(t, func(string) (string, bool) { return "test-key", true }),
				map[string]personenrichment.ProviderFactory{
					f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
						return provider, nil
					},
				},
				f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
			)
			requirements.NoError(err)

			done := make(chan error, 1)
			go func() {
				_, runErr := worker.RunOnce(t.Context(), f.run.ID)
				done <- runErr
			}()

			<-started
			changed, err := f.repo.RevokePersonEnrichmentConsent(t.Context(), f.profile.Fingerprint, "privacy-test")
			requirements.NoError(err)
			requirements.True(changed)
			// Re-grant the exact same fingerprint before the revoked call finishes.
			_, created, err := f.repo.GrantPersonEnrichmentConsent(t.Context(), f.profile.Fingerprint, "privacy-test")
			requirements.NoError(err)
			requirements.True(created)
			close(release)
			requirements.NoError(<-done)

			if mode == "sync_complete" {
				sink.mu.Lock()
				checks.Equal([]personenrichment.ClaimOutcomeStatus{personenrichment.ClaimPolicyRejected}, sink.statuses)
				sink.mu.Unlock()
			}
			attempts, err := f.repo.ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
				PersonID: f.person.ID, RunID: f.run.ID, Limit: 10,
			})
			requirements.NoError(err)
			requirements.Len(attempts, 1)
			checks.Equal("terminal", attempts[0].State, "revoked attempt must never schedule follow-up or succeed after re-grant")
			requirements.NotNil(attempts[0].FailureClass)
			checks.Equal(string(personenrichment.FailurePolicy), *attempts[0].FailureClass)

			var factClaims int64
			requirements.NoError(f.store.DB().QueryRowContext(t.Context(),
				`SELECT COUNT(*) FROM person_fact_claims`).Scan(&factClaims))
			checks.Zero(factClaims)
		})
	}
}

func TestWorkerRevocationBeforeBeginAttemptReleasesCleanlyWithoutStaleLease(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "revoke-before-begin", nil)
	f.enqueue(t)

	var starts atomic.Int64
	provider := &functionProvider{
		start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
			starts.Add(1)
			return personenrichment.Attempt{}, errors.New("provider must not start after revocation")
		},
	}
	// Revoke consent after ClaimWork and EgressGate consent check, right before
	// BeginAttempt, by revoking inside the late credential lookup.
	gate := f.gate(t, func(string) (string, bool) {
		changed, revokeErr := f.repo.RevokePersonEnrichmentConsent(t.Context(), f.profile.Fingerprint, "privacy-test")
		requirements.NoError(revokeErr)
		requirements.True(changed)
		return "test-key", true
	})
	worker, err := personenrichment.NewWorker(
		f.repo, f.store, gate,
		map[string]personenrichment.ProviderFactory{
			f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
				return provider, nil
			},
		},
		f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
	)
	requirements.NoError(err)

	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err, "revocation before BeginAttempt must not fail the run with ErrStaleLease")
	checks.True(processed)
	checks.Zero(starts.Load())

	var remainingWork int64
	requirements.NoError(f.store.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM person_enrichment_work`).Scan(&remainingWork))
	checks.Zero(remainingWork)
}

func TestWorkerLegacyDeletionNamespaceBlocksReturnedURLWithoutLeakingProviderOptOut(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newWorkerFixture(t, "legacy-returned-url", nil)

	legacyNamespace := "exa:" + strings.Repeat("9", 64)
	deletedURL := "https://profiles.example.test/legacy-deleted-person"
	optOutURL := "https://profiles.example.test/provider-a-only-optout"
	// Insert BOTH a legacy deletion suppression (for deletedURL) AND an
	// unrelated provider-specific opt-out (for f.person's email and optOutURL)
	// under legacyNamespace.
	normDeletedURL, err := personenrichment.NormalizeSuppressionIdentifier(
		personenrichment.SuppressionPublicProfileURL, []string{deletedURL})
	requirements.NoError(err)
	normOptOutURL, err := personenrichment.NormalizeSuppressionIdentifier(
		personenrichment.SuppressionPublicProfileURL, []string{optOutURL})
	requirements.NoError(err)
	normPersonEmail, err := personenrichment.NormalizeSuppressionIdentifier(
		personenrichment.SuppressionEmail, []string{"worker-person@example.test"})
	requirements.NoError(err)

	delDigest := f.hasher.Digest(legacyNamespace, normDeletedURL.Class, normDeletedURL.NormalizationVersion, normDeletedURL.Value)
	optOutURLDigest := f.hasher.Digest(legacyNamespace, normOptOutURL.Class, normOptOutURL.NormalizationVersion, normOptOutURL.Value)
	optOutEmailDigest := f.hasher.Digest(legacyNamespace, normPersonEmail.Class, normPersonEmail.NormalizationVersion, normPersonEmail.Value)
	requirements.NoError(f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(t.Context(), delDigest.KeyID, []ledger.SuppressionInput{
		{
			ProviderNamespace: delDigest.ProviderNamespace, IdentifierClass: delDigest.IdentifierClass,
			NormalizationVersion: delDigest.NormalizationVersion, KeyID: delDigest.KeyID, Digest: delDigest.Digest,
			Reason: ledger.SuppressionDeletion, Actor: "legacy-delete",
		},
		{
			ProviderNamespace: optOutURLDigest.ProviderNamespace, IdentifierClass: optOutURLDigest.IdentifierClass,
			NormalizationVersion: optOutURLDigest.NormalizationVersion, KeyID: optOutURLDigest.KeyID, Digest: optOutURLDigest.Digest,
			Reason: ledger.SuppressionOptOut, Actor: "legacy-provider-optout",
		},
		{
			ProviderNamespace: optOutEmailDigest.ProviderNamespace, IdentifierClass: optOutEmailDigest.IdentifierClass,
			NormalizationVersion: optOutEmailDigest.NormalizationVersion, KeyID: optOutEmailDigest.KeyID, Digest: optOutEmailDigest.Digest,
			Reason: ledger.SuppressionOptOut, Actor: "legacy-provider-optout",
		},
	}))

	// 1. A different provider returning the legacy-deleted URL must be
	// suppressed, even though the person's email has a provider-specific
	// opt-out in that same legacy namespace (which must NOT block egress here).
	f.enqueue(t)
	var starts atomic.Int64
	sink := &recordingSink{Archive: f.store}
	returnedURL := deletedURL
	provider := &functionProvider{
		start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
			starts.Add(1)
			result := workerResult(t, request, f.target, "legacy-url-req-"+strconv.FormatInt(starts.Load(), 10), "", false, "", personenrichment.Cost{})
			result.CanonicalPublicURLs = []string{returnedURL}
			return personenrichment.Attempt{
				State: personenrichment.AttemptComplete, RequestID: result.RequestID,
				AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
				ProgramFingerprint: workerProgramFingerprint(t, false, ""),
				Result:             &result,
			}, nil
		},
	}
	worker, err := personenrichment.NewWorker(
		f.repo, sink,
		f.gate(t, func(string) (string, bool) { return "test-key", true }),
		map[string]personenrichment.ProviderFactory{
			f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
				return provider, nil
			},
		},
		f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
	)
	requirements.NoError(err)

	processed, err := worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	checks.Equal(int64(1), starts.Load(), "provider-scoped opt-out in legacy namespace must not block a different provider")
	sink.mu.Lock()
	checks.Equal([]personenrichment.ClaimOutcomeStatus{personenrichment.ClaimSuppressed}, sink.statuses,
		"returned URL matching legacy deletion suppression must be suppressed")
	sink.mu.Unlock()

	var claims int64
	requirements.NoError(f.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM person_fact_claims`).Scan(&claims))
	checks.Zero(claims)

	// 2. Returning the URL that was only opted out for legacyNamespace (not
	// deleted) must be allowed on this different provider.
	returnedURL = optOutURL
	requirements.NoError(f.repo.PutPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkInput{
		PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint,
		Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerManual, Generation: "manual:legacy-optout-url"},
		DueAt:   f.now,
	}))
	processed, err = worker.RunOnce(t.Context(), f.run.ID)
	requirements.NoError(err)
	checks.True(processed)
	checks.Equal(int64(2), starts.Load())
	sink.mu.Lock()
	checks.Equal([]personenrichment.ClaimOutcomeStatus{
		personenrichment.ClaimSuppressed,
		personenrichment.ClaimApplied,
	}, sink.statuses, "provider-scoped opt-out URL in legacy namespace must stay scoped to that provider")
	sink.mu.Unlock()
}

type hookArchive struct {
	personenrichment.Archive

	beforeCommit func() error
}

func (a *hookArchive) CommitEnrichmentClaims(
	ctx context.Context, commit personenrichment.ClaimCommit,
) (*personenrichment.ClaimOutcome, error) {
	if a.beforeCommit != nil {
		if err := a.beforeCommit(); err != nil {
			return nil, err
		}
	}
	return a.Archive.CommitEnrichmentClaims(ctx, commit)
}

func TestWorkerLateLegacyDeletionBlocksDispatchAndCommit(t *testing.T) {
	t.Run("late legacy deletion during credential lookup blocks dispatch", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := newWorkerFixture(t, "late-legacy-dispatch", nil)

		// Persist a second (historical) provider profile with NO deletion
		// suppression rows yet.
		legacyCfg := f.config
		legacyCfg.Name = "exa-legacy"
		legacyCfg.Endpoint = "https://legacy.exa.example.test/search"
		legacyProfile, err := legacyCfg.Profile(personfacts.Catalog{Targets: []personfacts.TargetDescriptor{f.target}})
		requirements.NoError(err)
		_, err = f.repo.EnsurePersonEnrichmentProfile(t.Context(), legacyProfile)
		requirements.NoError(err)
		legacyNamespace := legacyProfile.ProviderNamespace

		f.enqueue(t)
		var starts atomic.Int64
		normEmail, err := personenrichment.NormalizeSuppressionIdentifier(
			personenrichment.SuppressionEmail, []string{"worker-person@example.test"})
		requirements.NoError(err)
		delDigest := f.hasher.Digest(legacyNamespace, normEmail.Class, normEmail.NormalizationVersion, normEmail.Value)

		// Insert the historical provider's FIRST deletion suppression AFTER
		// EgressGate's pre-check, during late credential lookup.
		gate := f.gate(t, func(string) (string, bool) {
			requirements.NoError(f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
				t.Context(), delDigest.KeyID, []ledger.SuppressionInput{{
					ProviderNamespace:    delDigest.ProviderNamespace,
					IdentifierClass:      delDigest.IdentifierClass,
					NormalizationVersion: delDigest.NormalizationVersion,
					KeyID:                delDigest.KeyID,
					Digest:               delDigest.Digest,
					Reason:               ledger.SuppressionDeletion,
					Actor:                "late-legacy-delete",
				}},
			))
			return "test-key", true
		})
		provider := &functionProvider{
			start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
				starts.Add(1)
				return personenrichment.Attempt{}, errors.New("provider must not start after late legacy deletion")
			},
		}
		worker, err := personenrichment.NewWorker(
			f.repo, f.store, gate,
			map[string]personenrichment.ProviderFactory{
				f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return provider, nil
				},
			},
			f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
		)
		requirements.NoError(err)

		processed, err := worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err)
		checks.True(processed)
		checks.Zero(starts.Load(), "late legacy deletion must block BeginAttempt before provider dispatch")
	})

	t.Run("first historical deletion arriving before commit suppresses returned URL", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := newWorkerFixture(t, "late-legacy-commit", nil)

		legacyCfg := f.config
		legacyCfg.Name = "exa-legacy-commit"
		legacyCfg.Endpoint = "https://legacy-commit.exa.example.test/search"
		legacyProfile, err := legacyCfg.Profile(personfacts.Catalog{Targets: []personfacts.TargetDescriptor{f.target}})
		requirements.NoError(err)
		_, err = f.repo.EnsurePersonEnrichmentProfile(t.Context(), legacyProfile)
		requirements.NoError(err)
		legacyNamespace := legacyProfile.ProviderNamespace

		deletedURL := "https://profiles.example.test/first-concurrent-deletion"
		normURL, err := personenrichment.NormalizeSuppressionIdentifier(
			personenrichment.SuppressionPublicProfileURL, []string{deletedURL})
		requirements.NoError(err)
		delDigest := f.hasher.Digest(legacyNamespace, normURL.Class, normURL.NormalizationVersion, normURL.Value)

		f.enqueue(t)
		sink := &recordingSink{Archive: f.store}
		hooked := &hookArchive{
			Archive: sink,
			beforeCommit: func() error {
				return f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
					t.Context(), delDigest.KeyID, []ledger.SuppressionInput{{
						ProviderNamespace:    delDigest.ProviderNamespace,
						IdentifierClass:      delDigest.IdentifierClass,
						NormalizationVersion: delDigest.NormalizationVersion,
						KeyID:                delDigest.KeyID,
						Digest:               delDigest.Digest,
						Reason:               ledger.SuppressionDeletion,
						Actor:                "first-concurrent-delete",
					}},
				)
			},
		}
		provider := &functionProvider{
			start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
				result := workerResult(t, request, f.target, "late-commit-req", "", false, "", personenrichment.Cost{})
				result.CanonicalPublicURLs = []string{deletedURL}
				return personenrichment.Attempt{
					State: personenrichment.AttemptComplete, RequestID: result.RequestID,
					AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
					ProgramFingerprint: workerProgramFingerprint(t, false, ""),
					Result:             &result,
				}, nil
			},
		}
		worker, err := personenrichment.NewWorker(
			f.repo, hooked,
			f.gate(t, func(string) (string, bool) { return "test-key", true }),
			map[string]personenrichment.ProviderFactory{
				f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return provider, nil
				},
			},
			f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
		)
		requirements.NoError(err)

		processed, err := worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err)
		checks.True(processed)
		sink.mu.Lock()
		checks.Equal([]personenrichment.ClaimOutcomeStatus{personenrichment.ClaimSuppressed}, sink.statuses)
		sink.mu.Unlock()
		var claims int64
		requirements.NoError(f.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM person_fact_claims`).Scan(&claims))
		checks.Zero(claims)
	})

	t.Run("legacy deletion after BeginAttempt blocks provider Start", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := newWorkerFixture(t, "late-legacy-after-begin", nil)

		legacyCfg := f.config
		legacyCfg.Name = "exa-legacy-after-begin"
		legacyCfg.Endpoint = "https://legacy-after-begin.exa.example.test/search"
		legacyProfile, err := legacyCfg.Profile(personfacts.Catalog{Targets: []personfacts.TargetDescriptor{f.target}})
		requirements.NoError(err)
		_, err = f.repo.EnsurePersonEnrichmentProfile(t.Context(), legacyProfile)
		requirements.NoError(err)
		legacyNamespace := legacyProfile.ProviderNamespace

		normEmail, err := personenrichment.NormalizeSuppressionIdentifier(
			personenrichment.SuppressionEmail, []string{"worker-person@example.test"})
		requirements.NoError(err)
		delDigest := f.hasher.Digest(legacyNamespace, normEmail.Class, normEmail.NormalizationVersion, normEmail.Value)

		f.enqueue(t)
		var starts atomic.Int64
		work := &workerHookStore{
			WorkStore: f.repo,
			afterBegin: func() error {
				return f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
					t.Context(), delDigest.KeyID, []ledger.SuppressionInput{{
						ProviderNamespace:    delDigest.ProviderNamespace,
						IdentifierClass:      delDigest.IdentifierClass,
						NormalizationVersion: delDigest.NormalizationVersion,
						KeyID:                delDigest.KeyID,
						Digest:               delDigest.Digest,
						Reason:               ledger.SuppressionDeletion,
						Actor:                "post-begin-legacy-delete",
					}},
				)
			},
		}
		provider := &functionProvider{
			start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
				starts.Add(1)
				return personenrichment.Attempt{}, errors.New("provider must not start after post-BeginAttempt legacy deletion")
			},
		}
		worker, err := personenrichment.NewWorker(
			work, f.store,
			f.gate(t, func(string) (string, bool) { return "test-key", true }),
			map[string]personenrichment.ProviderFactory{
				f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return provider, nil
				},
			},
			f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
		)
		requirements.NoError(err)

		processed, err := worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err)
		checks.True(processed)
		checks.Zero(starts.Load(), "legacy deletion after BeginAttempt must block AuthorizeAttemptDispatch before provider.Start")
	})

	t.Run("legacy deletion during poll credential lookup blocks provider Poll", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := newWorkerFixture(t, "late-legacy-before-poll", nil)

		legacyCfg := f.config
		legacyCfg.Name = "exa-legacy-before-poll"
		legacyCfg.Endpoint = "https://legacy-before-poll.exa.example.test/search"
		legacyProfile, err := legacyCfg.Profile(personfacts.Catalog{Targets: []personfacts.TargetDescriptor{f.target}})
		requirements.NoError(err)
		_, err = f.repo.EnsurePersonEnrichmentProfile(t.Context(), legacyProfile)
		requirements.NoError(err)
		legacyNamespace := legacyProfile.ProviderNamespace

		normEmail, err := personenrichment.NormalizeSuppressionIdentifier(
			personenrichment.SuppressionEmail, []string{"worker-person@example.test"})
		requirements.NoError(err)
		delDigest := f.hasher.Digest(legacyNamespace, normEmail.Class, normEmail.NormalizationVersion, normEmail.Value)

		f.enqueue(t)
		var credCalls atomic.Int64
		var polls atomic.Int64
		clockNow := time.Now().UTC()
		gate := f.gate(t, func(string) (string, bool) {
			if credCalls.Add(1) == 2 {
				requirements.NoError(f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
					t.Context(), delDigest.KeyID, []ledger.SuppressionInput{{
						ProviderNamespace:    delDigest.ProviderNamespace,
						IdentifierClass:      delDigest.IdentifierClass,
						NormalizationVersion: delDigest.NormalizationVersion,
						KeyID:                delDigest.KeyID,
						Digest:               delDigest.Digest,
						Reason:               ledger.SuppressionDeletion,
						Actor:                "poll-cred-legacy-delete",
					}},
				))
			}
			return "test-key", true
		})
		provider := &functionProvider{
			start: func(_ context.Context, _ personenrichment.Request) (personenrichment.Attempt, error) {
				return personenrichment.Attempt{
					State: personenrichment.AttemptPending, RequestID: "poll-req-1", JobID: "poll-job-1",
					PollAfter: time.Millisecond, StartedAt: f.now,
					AdapterVersion: "test-adapter-v1", SchemaVersion: "test-wire-v1",
					ProgramFingerprint: workerProgramFingerprint(t, false, ""),
				}, nil
			},
			poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
				polls.Add(1)
				return personenrichment.Result{}, errors.New("provider must not poll after legacy deletion")
			},
		}
		opts := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
		opts.Clock = func() time.Time { return clockNow }
		worker, err := personenrichment.NewWorker(
			f.repo, f.store, gate,
			map[string]personenrichment.ProviderFactory{
				f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return provider, nil
				},
			},
			opts,
		)
		requirements.NoError(err)

		// First RunOnce starts pending job.
		processed, err := worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err)
		checks.True(processed)

		// Advance clock past PollAfter so the second RunOnce claims the pending
		// job, triggers legacy deletion during poll credential lookup, and blocks
		// AuthorizeAttemptPoll before calling provider.Poll.
		clockNow = clockNow.Add(time.Minute)
		processed, err = worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err)
		checks.True(processed)
		checks.Equal(int64(2), credCalls.Load())
		checks.Zero(polls.Load(), "legacy deletion during poll credential lookup must block provider.Poll")
	})
}

func TestWorkerPreAttemptRevocationEdges(t *testing.T) {
	t.Run("revoke and immediate re-grant before BeginAttempt detaches cleanly without ErrStaleLease", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := newWorkerFixture(t, "revoke-regrant-pre-begin", nil)
		f.enqueue(t)

		var credCalls atomic.Int64
		var starts atomic.Int64
		gate := f.gate(t, func(string) (string, bool) {
			if credCalls.Add(1) == 1 {
				changed, revokeErr := f.repo.RevokePersonEnrichmentConsent(t.Context(), f.profile.Fingerprint, "privacy-test")
				requirements.NoError(revokeErr)
				requirements.True(changed)
				_, created, grantErr := f.repo.GrantPersonEnrichmentConsent(t.Context(), f.profile.Fingerprint, "privacy-test")
				requirements.NoError(grantErr)
				requirements.True(created)
			}
			return "test-key", true
		})
		provider := &functionProvider{
			start: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
				starts.Add(1)
				result := workerResult(t, request, f.target, "regrant-req", "", false, "", personenrichment.Cost{})
				return personenrichment.Attempt{
					State: personenrichment.AttemptComplete, RequestID: result.RequestID,
					AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
					ProgramFingerprint: workerProgramFingerprint(t, false, ""),
					Result:             &result,
				}, nil
			},
		}
		worker, err := personenrichment.NewWorker(
			f.repo, f.store, gate,
			map[string]personenrichment.ProviderFactory{
				f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return provider, nil
				},
			},
			f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
		)
		requirements.NoError(err)

		// First RunOnce detaches the stale pre-revocation work item cleanly.
		processed, err := worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err, "revoke+re-grant before BeginAttempt must not abort with ErrStaleLease")
		checks.True(processed)
		checks.Zero(starts.Load(), "revoked pre-attempt lease must not start a provider call")

		var startedRequests int64
		requirements.NoError(f.store.DB().QueryRowContext(t.Context(),
			`SELECT COALESCE(SUM(requests_started), 0) FROM person_enrichment_run_counters`).Scan(&startedRequests))
		checks.Zero(startedRequests, "detached pre-attempt work must not consume request budget")

		// Next RunOnce claims the freshly re-granted work item and completes cleanly.
		processed, err = worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err)
		checks.True(processed)
		checks.Equal(int64(1), starts.Load())
	})

	t.Run("revocation during unsuccessful credential lookup settles work so run completes", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := newWorkerFixture(t, "revoke-missing-cred", nil)
		f.enqueue(t)

		gate := f.gate(t, func(string) (string, bool) {
			changed, revokeErr := f.repo.RevokePersonEnrichmentConsent(t.Context(), f.profile.Fingerprint, "privacy-test")
			requirements.NoError(revokeErr)
			requirements.True(changed)
			return "", false
		})
		worker, err := personenrichment.NewWorker(
			f.repo, f.store, gate,
			map[string]personenrichment.ProviderFactory{
				f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return nil, errors.New("provider must not be built")
				},
			},
			f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
		)
		requirements.NoError(err)

		processed, err := worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err)
		checks.True(processed)

		var remainingWork int64
		requirements.NoError(f.store.DB().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM person_enrichment_work`).Scan(&remainingWork))
		checks.Zero(remainingWork)
		requirements.NoError(f.repo.CompleteRun(t.Context(), f.run.ID, personenrichment.RunCompletion{
			CompletedAt: f.now.Add(time.Second),
		}), "run must complete cleanly after revocation during credential resolution")
	})

	t.Run("revocation right before BeginAttempt consumes zero request allowance", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := newWorkerFixture(t, "revoke-no-budget", nil)
		f.enqueue(t)

		var starts atomic.Int64
		gate := f.gate(t, func(string) (string, bool) {
			changed, revokeErr := f.repo.RevokePersonEnrichmentConsent(t.Context(), f.profile.Fingerprint, "privacy-test")
			requirements.NoError(revokeErr)
			requirements.True(changed)
			return "test-key", true
		})
		worker, err := personenrichment.NewWorker(
			f.repo, f.store, gate,
			map[string]personenrichment.ProviderFactory{
				f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return &functionProvider{
						start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
							starts.Add(1)
							return personenrichment.Attempt{}, errors.New("unexpected start")
						},
					}, nil
				},
			},
			f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
		)
		requirements.NoError(err)

		processed, err := worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err)
		checks.True(processed)
		checks.Zero(starts.Load())

		var startedRequests int64
		requirements.NoError(f.store.DB().QueryRowContext(t.Context(),
			`SELECT COALESCE(SUM(requests_started), 0) FROM person_enrichment_run_counters`).Scan(&startedRequests))
		checks.Zero(startedRequests, "revocation before BeginAttempt must not consume request budget")
	})

	t.Run("revoke re-grant revoke during active attempt settles cleanly without sticking", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := newWorkerFixture(t, "revoke-regrant-revoke", nil)
		f.enqueue(t)

		var starts atomic.Int64
		hooked := &workerHookStore{
			WorkStore: f.repo,
			afterBegin: func() error {
				changed, err := f.repo.RevokePersonEnrichmentConsent(t.Context(), f.profile.Fingerprint, "privacy-test")
				requirements.NoError(err)
				requirements.True(changed)
				_, created, err := f.repo.GrantPersonEnrichmentConsent(t.Context(), f.profile.Fingerprint, "privacy-test")
				requirements.NoError(err)
				requirements.True(created)
				changed, err = f.repo.RevokePersonEnrichmentConsent(t.Context(), f.profile.Fingerprint, "privacy-test")
				requirements.NoError(err)
				requirements.True(changed)
				return nil
			},
		}
		worker, err := personenrichment.NewWorker(
			hooked, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
			map[string]personenrichment.ProviderFactory{
				f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return &functionProvider{
						start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
							starts.Add(1)
							return personenrichment.Attempt{}, errors.New("unexpected provider start after revoke-regrant-revoke")
						},
					}, nil
				},
			},
			f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
		)
		requirements.NoError(err)

		processed, err := worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err, "revoke -> re-grant -> revoke must not stick with work-changed error")
		checks.True(processed)
		checks.Zero(starts.Load())

		var remainingWork int64
		requirements.NoError(f.store.DB().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM person_enrichment_work`).Scan(&remainingWork))
		checks.Zero(remainingWork)
		requirements.NoError(f.repo.CompleteRun(t.Context(), f.run.ID, personenrichment.RunCompletion{
			CompletedAt: f.now.Add(time.Second),
		}), "run must complete cleanly after revoke -> re-grant -> revoke")
	})

	t.Run("deletion upgrades existing provider opt-out so other providers are blocked", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := newWorkerFixture(t, "optout-upgrade-deletion", nil)

		legacyCfg := f.config
		legacyCfg.Name = "exa-legacy-optout"
		legacyCfg.Endpoint = "https://legacy-optout.exa.example.test/search"
		legacyProfile, err := legacyCfg.Profile(personfacts.Catalog{Targets: []personfacts.TargetDescriptor{f.target}})
		requirements.NoError(err)
		_, err = f.repo.EnsurePersonEnrichmentProfile(t.Context(), legacyProfile)
		requirements.NoError(err)

		normEmail, err := personenrichment.NormalizeSuppressionIdentifier(
			personenrichment.SuppressionEmail, []string{"worker-person@example.test"})
		requirements.NoError(err)
		digest := f.hasher.Digest(legacyProfile.ProviderNamespace, normEmail.Class, normEmail.NormalizationVersion, normEmail.Value)

		// Seed a legacy provider-scoped opt-out for a different namespace, then
		// record a deletion for the exact same tuple. On conflict, the deletion
		// must upgrade reason from opt_out to deletion so our current provider's
		// legacy deletion check blocks dispatch.
		requirements.NoError(f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
			t.Context(), digest.KeyID, []ledger.SuppressionInput{{
				ProviderNamespace:    digest.ProviderNamespace,
				IdentifierClass:      digest.IdentifierClass,
				NormalizationVersion: digest.NormalizationVersion,
				KeyID:                digest.KeyID,
				Digest:               digest.Digest,
				Reason:               ledger.SuppressionOptOut,
				Actor:                "opt-out-actor",
			}},
		))
		requirements.NoError(f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
			t.Context(), digest.KeyID, []ledger.SuppressionInput{{
				ProviderNamespace:    digest.ProviderNamespace,
				IdentifierClass:      digest.IdentifierClass,
				NormalizationVersion: digest.NormalizationVersion,
				KeyID:                digest.KeyID,
				Digest:               digest.Digest,
				Reason:               ledger.SuppressionDeletion,
				Actor:                "deletion-actor",
			}},
		))

		f.enqueue(t)
		var starts atomic.Int64
		worker, err := personenrichment.NewWorker(
			f.repo, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
			map[string]personenrichment.ProviderFactory{
				f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return &functionProvider{
						start: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
							starts.Add(1)
							return personenrichment.Attempt{}, errors.New("provider must not be called after opt-out upgraded to deletion")
						},
					}, nil
				},
			},
			f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config}),
		)
		requirements.NoError(err)

		processed, err := worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err)
		checks.True(processed)
		checks.Zero(starts.Load(), "upgraded deletion suppression must block dispatch on a different provider")
	})
}

func TestWorkerPreUpgradePendingPollGlobalOptOut(t *testing.T) {
	t.Run("global opt-out during poll credential lookup blocks pre-upgrade pending attempt", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := newWorkerFixture(t, "pre-upgrade-poll-cred-global-optout", nil)

		normEmail, err := personenrichment.NormalizeSuppressionIdentifier(
			personenrichment.SuppressionEmail, []string{"worker-person@example.test"})
		requirements.NoError(err)
		globalDigest := f.hasher.Digest(
			personenrichment.GlobalSuppressionNamespace,
			normEmail.Class, normEmail.NormalizationVersion, normEmail.Value,
		)

		f.enqueue(t)
		var credCalls atomic.Int64
		var polls atomic.Int64
		clockNow := time.Now().UTC()
		gate := f.gate(t, func(string) (string, bool) {
			if credCalls.Add(1) == 2 {
				requirements.NoError(f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
					t.Context(), globalDigest.KeyID, []ledger.SuppressionInput{{
						ProviderNamespace:    globalDigest.ProviderNamespace,
						IdentifierClass:      globalDigest.IdentifierClass,
						NormalizationVersion: globalDigest.NormalizationVersion,
						KeyID:                globalDigest.KeyID,
						Digest:               globalDigest.Digest,
						Reason:               ledger.SuppressionOptOut,
						Actor:                "poll-cred-global-optout",
					}},
				))
			}
			return "test-key", true
		})
		provider := &functionProvider{
			start: func(_ context.Context, _ personenrichment.Request) (personenrichment.Attempt, error) {
				return personenrichment.Attempt{
					State: personenrichment.AttemptPending, RequestID: "preup-req-1", JobID: "preup-job-1",
					PollAfter: time.Millisecond, StartedAt: f.now,
					AdapterVersion: "test-adapter-v1", SchemaVersion: "test-wire-v1",
					ProgramFingerprint: workerProgramFingerprint(t, false, ""),
				}, nil
			},
			poll: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
				polls.Add(1)
				return personenrichment.Result{}, errors.New("provider must not poll after global opt-out")
			},
		}
		opts := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
		opts.Clock = func() time.Time { return clockNow }
		worker, err := personenrichment.NewWorker(
			f.repo, f.store, gate,
			map[string]personenrichment.ProviderFactory{
				f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return provider, nil
				},
			},
			opts,
		)
		requirements.NoError(err)

		processed, err := worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err)
		checks.True(processed)

		// Simulate a pre-upgrade pending attempt that only bound provider-scoped
		// identifiers and has no global ("all") rows in person_enrichment_attempt_identifiers.
		delRes, err := f.store.DB().ExecContext(t.Context(),
			f.store.Rebind(`DELETE FROM person_enrichment_attempt_identifiers WHERE provider_namespace = ?`),
			personenrichment.GlobalSuppressionNamespace)
		requirements.NoError(err)
		deletedRows, err := delRes.RowsAffected()
		requirements.NoError(err)
		requirements.Positive(deletedRows)

		clockNow = clockNow.Add(time.Minute)
		processed, err = worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err)
		checks.True(processed)
		checks.Equal(int64(2), credCalls.Load())
		checks.Zero(polls.Load(), "global opt-out during poll credential lookup must block provider.Poll for pre-upgrade pending attempts")

		var state, failureClass string
		requirements.NoError(f.store.DB().QueryRowContext(t.Context(),
			`SELECT state, COALESCE(failure_class, '') FROM person_enrichment_attempts ORDER BY id DESC LIMIT 1`).Scan(&state, &failureClass))
		checks.Equal("suppressed", state)
		checks.Equal(string(personenrichment.FailureSuppressed), failureClass)
	})

	t.Run("AuthorizeAttemptPoll persists global digests for pre-upgrade pending attempt", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := newWorkerFixture(t, "pre-upgrade-during-poll-global-optout", nil)

		normEmail, err := personenrichment.NormalizeSuppressionIdentifier(
			personenrichment.SuppressionEmail, []string{"worker-person@example.test"})
		requirements.NoError(err)
		globalDigest := f.hasher.Digest(
			personenrichment.GlobalSuppressionNamespace,
			normEmail.Class, normEmail.NormalizationVersion, normEmail.Value,
		)
		insertGlobalOptOut := func() error {
			return f.repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
				t.Context(), globalDigest.KeyID, []ledger.SuppressionInput{{
					ProviderNamespace:    globalDigest.ProviderNamespace,
					IdentifierClass:      globalDigest.IdentifierClass,
					NormalizationVersion: globalDigest.NormalizationVersion,
					KeyID:                globalDigest.KeyID,
					Digest:               globalDigest.Digest,
					Reason:               ledger.SuppressionOptOut,
					Actor:                "during-poll-global-optout",
				}},
			)
		}

		f.enqueue(t)
		var polls atomic.Int64
		var duringPollErr error
		clockNow := time.Now().UTC()
		provider := &functionProvider{
			start: func(_ context.Context, _ personenrichment.Request) (personenrichment.Attempt, error) {
				return personenrichment.Attempt{
					State: personenrichment.AttemptPending, RequestID: "preup-req-2", JobID: "preup-job-2",
					PollAfter: time.Millisecond, StartedAt: f.now,
					AdapterVersion: "test-adapter-v1", SchemaVersion: "test-wire-v1",
					ProgramFingerprint: workerProgramFingerprint(t, false, ""),
				}, nil
			},
			poll: func(_ context.Context, _ personenrichment.Attempt) (personenrichment.Result, error) {
				polls.Add(1)
				// Because AuthorizeAttemptPoll persisted the global ("all")
				// digests onto this pre-upgrade attempt, an opt-out while poll
				// is in flight must see the active dispatch fence.
				duringPollErr = insertGlobalOptOut()
				return personenrichment.Result{
					State: personenrichment.ResultPending, RequestID: "preup-req-2", JobID: "preup-job-2",
					PollAfter: time.Millisecond, AdapterVersion: "test-adapter-v1", SchemaVersion: "test-wire-v1",
				}, nil
			},
		}
		opts := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
		opts.Clock = func() time.Time { return clockNow }
		worker, err := personenrichment.NewWorker(
			f.repo, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
			map[string]personenrichment.ProviderFactory{
				f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
					return provider, nil
				},
			},
			opts,
		)
		requirements.NoError(err)

		processed, err := worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err)
		checks.True(processed)

		// Simulate a pre-upgrade pending attempt lacking global ("all") rows.
		delRes, err := f.store.DB().ExecContext(t.Context(),
			f.store.Rebind(`DELETE FROM person_enrichment_attempt_identifiers WHERE provider_namespace = ?`),
			personenrichment.GlobalSuppressionNamespace)
		requirements.NoError(err)
		deletedRows, err := delRes.RowsAffected()
		requirements.NoError(err)
		requirements.Positive(deletedRows)

		clockNow = clockNow.Add(time.Minute)
		processed, err = worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err)
		checks.True(processed)
		checks.Equal(int64(1), polls.Load())
		requirements.ErrorIs(duringPollErr, ledger.ErrDispatchInProgress,
			"persisted global digests must fence an in-flight poll on pre-upgrade pending attempts")

		// Once SchedulePoll releases the in-flight dispatch fence, inserting
		// the global opt-out succeeds and invalidates the pre-upgrade attempt
		// immediately via the newly bound global rows.
		requirements.NoError(insertGlobalOptOut())

		clockNow = clockNow.Add(time.Minute)
		processed, err = worker.RunOnce(t.Context(), f.run.ID)
		requirements.NoError(err)
		checks.False(processed, "invalidated pre-upgrade pending attempt must have no remaining work")
		checks.Equal(int64(1), polls.Load(), "suppressed pre-upgrade pending attempt must not poll again")

		var boundGlobalRows int64
		requirements.NoError(f.store.DB().QueryRowContext(t.Context(),
			f.store.Rebind(`SELECT COUNT(*) FROM person_enrichment_attempt_identifiers WHERE provider_namespace = ?`),
			personenrichment.GlobalSuppressionNamespace).Scan(&boundGlobalRows))
		checks.Positive(boundGlobalRows, "AuthorizeAttemptPoll must persist global suppression identifiers onto pre-upgrade pending attempts")

		var remainingWork int64
		requirements.NoError(f.store.DB().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM person_enrichment_work`).Scan(&remainingWork))
		checks.Zero(remainingWork)
	})
}
