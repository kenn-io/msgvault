package enrichmentjob

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment"
	"go.kenn.io/msgvault/internal/testutil/enrichmenttest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type scheduleEnrichmentWorkerFunc func(context.Context, int64) (bool, error)

func (f scheduleEnrichmentWorkerFunc) RunOnce(ctx context.Context, runID int64) (bool, error) {
	return f(ctx, runID)
}

func TestPersonEnrichmentScheduleResumesRunningRunsAcrossSecondPage(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	occurrence := time.Date(2026, 8, 23, 15, 42, 37, 0, time.FixedZone("offset", 2*60*60))
	var oldIDs []int64
	for i := range 3 {
		run, created, err := enrichment.New(f.Store).StartRun(t.Context(), personenrichment.RunStart{
			Kind: "manual", RequestedBy: "old-" + strconv.Itoa(i),
			RequestedAt: occurrence.Add(-time.Duration(i+1) * time.Minute),
		})
		require.NoError(err)
		require.True(created)
		oldIDs = append(oldIDs, run.ID)
	}
	slices.Reverse(oldIDs)
	var calls []int64
	runner := &schedule{
		Store:           enrichment.New(f.Store),
		runningPageSize: 2,
		Worker: scheduleEnrichmentWorkerFunc(func(_ context.Context, runID int64) (bool, error) {
			calls = append(calls, runID)
			return false, nil
		}),
		CatchUpLimit: 200,
	}

	require.NoError(runner.Wake(t.Context(), occurrence))
	require.Len(calls, 4)
	assert.Equal(oldIDs, calls[:3], "all captured old runs must resume oldest-first")
	current, err := enrichment.New(f.Store).ListRunningRuns(t.Context(), personenrichment.RunningRunFilter{Limit: 200})
	require.NoError(err)
	assert.Empty(current)

	require.NoError(runner.Wake(t.Context(), occurrence))
	assert.Len(calls, 4, "the same canonical occurrence must not create another spend scope")
	var scheduled int
	var scheduledID int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT COUNT(*), MIN(id) FROM person_enrichment_runs
		WHERE kind = 'scheduled' AND requested_by = ?`),
		canonicalOccurrence(occurrence)).Scan(&scheduled, &scheduledID))
	assert.Equal(1, scheduled)
	assert.Equal(scheduledID, calls[3])
}

func TestPersonEnrichmentScheduleClaimsQueuedRunsBeforeNewOccurrence(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	occurrence := time.Date(2026, 8, 30, 19, 0, 0, 0, time.UTC)
	var oldestID, newerID int64
	for _, seed := range []struct {
		key     string
		started time.Time
		id      *int64
	}{
		{"newer", occurrence.Add(-time.Hour), &newerID},
		{"oldest", occurrence.Add(-2 * time.Hour), &oldestID},
	} {
		require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
			INSERT INTO person_enrichment_runs
				(kind, requested_by, requested_at, started_at, state)
			VALUES ('scheduled', ?, ?, ?, 'queued') RETURNING id`),
			seed.key, seed.started, seed.started).Scan(seed.id))
	}
	calls := make([]int64, 0, 3)
	runner := &schedule{
		Store: enrichment.New(f.Store), CatchUpLimit: 200,
		Worker: scheduleEnrichmentWorkerFunc(func(_ context.Context, runID int64) (bool, error) {
			calls = append(calls, runID)
			return false, nil
		}),
	}

	require.NoError(runner.Wake(t.Context(), occurrence))
	require.Len(calls, 3)
	assert.Equal([]int64{oldestID, newerID}, calls[:2])
	var scheduledID int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT id FROM person_enrichment_runs WHERE kind = 'scheduled' AND requested_by = ?`),
		canonicalOccurrence(occurrence)).Scan(&scheduledID))
	assert.Equal(scheduledID, calls[2])
}

func TestPersonEnrichmentScheduleResumesRunningRunAfterCrash(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	profile := enrichmenttest.Profile(t)
	repo := enrichment.New(f.Store)
	_, err := repo.EnsurePersonEnrichmentProfile(t.Context(), profile)
	require.NoError(err)
	_, _, err = repo.GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	require.NoError(err)

	first := enrichmenttest.Person(t, f, "pending-person@example.test")
	second := enrichmenttest.Person(t, f, "retry-person@example.test")
	for _, person := range []*store.Person{first, second} {
		_, err = f.Store.SetPersonTrackingContext(t.Context(), person.ID, true)
		require.NoError(err)
	}
	base := time.Now().UTC().Truncate(time.Second)
	now := base.Add(time.Second)
	oldRun, _, err := repo.StartRun(t.Context(), personenrichment.RunStart{
		Kind: "scheduled", RequestedBy: "crashed-run", RequestedAt: base.Add(-time.Hour),
	})
	require.NoError(err)

	pending := enrichmenttest.Attempt(t, f.Store, profile, oldRun.ID, first, now, "pending-owner", "a")
	require.NoError(repo.AuthorizeAttemptDispatch(t.Context(), pending.Token))
	require.NoError(repo.RecordProviderStarted(t.Context(), pending.Token, personenrichment.Attempt{
		State: personenrichment.AttemptPending, JobID: "pending-job", StartedAt: now,
		AdapterVersion: "adapter-v1", SchemaVersion: "schema-v1",
		ProgramFingerprint: strings.Repeat("c", 64),
	}))
	require.NoError(repo.SchedulePoll(t.Context(), pending.Token, personenrichment.Result{
		State: personenrichment.ResultPending, JobID: "pending-job", PollAfter: time.Minute,
		AdapterVersion: "adapter-v1", SchemaVersion: "schema-v1",
	}))

	retry := enrichmenttest.Attempt(t, f.Store, profile, oldRun.ID, second, now, "retry-owner", "d")
	futureRetry := base.Add(30 * time.Minute)
	require.NoError(repo.ScheduleRetry(t.Context(), retry.Token, personenrichment.RetryUpdate{
		Failure:      personenrichment.SafeFailure{Class: personenrichment.FailureTransient, Message: "safe retry"},
		NextActionAt: futureRetry,
	}))

	calls := make([]int64, 0)
	worker := scheduleEnrichmentWorkerFunc(func(ctx context.Context, runID int64) (bool, error) {
		calls = append(calls, runID)
		lease, claimErr := repo.ClaimWork(ctx, personenrichment.ClaimOptions{
			RunID: runID, Owner: "recovery-worker", ProviderName: profile.Name, ProfileFingerprint: profile.Fingerprint,
			Now: now, LeaseDuration: time.Minute,
		})
		if claimErr != nil || lease == nil {
			return false, claimErr
		}
		if lease.ActiveAttempt != nil {
			return true, repo.MarkTerminal(ctx, lease.Token, personenrichment.SafeFailure{
				Class: personenrichment.FailureTerminal, Message: "synthetic terminal recovery",
			})
		}
		return true, repo.ReleaseWork(ctx, lease.Token, personenrichment.WorkRelease{Outcome: "complete"})
	})
	runner := &schedule{Store: repo, Worker: worker, CatchUpLimit: 200}

	now = base.Add(2 * time.Minute)
	require.NoError(runner.Wake(t.Context(), now))
	old, err := repo.GetPersonEnrichmentRunContext(t.Context(), oldRun.ID)
	require.NoError(err)
	assert.Equal("running", old.State, "future retry keeps the crashed run durable")
	storedRetry, err := repo.GetPersonEnrichmentAttemptContext(t.Context(), retry.ID)
	require.NoError(err)
	require.NotNil(storedRetry.NextActionAt)
	assert.Equal(futureRetry, storedRetry.NextActionAt.UTC())
	assert.Equal(oldRun.ID, calls[0], "old run resumes before the current occurrence")

	now = futureRetry.Add(time.Second)
	require.NoError(runner.Wake(t.Context(), now))
	old, err = repo.GetPersonEnrichmentRunContext(t.Context(), oldRun.ID)
	require.NoError(err)
	assert.Equal("failed", old.State,
		"a recovered run whose every attempt ended terminal-failed derives failed")
}

func TestPersonEnrichmentScheduleRegistersWithoutResolvingProviderCredentials(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	catalog, err := f.Store.BuildPersonFactCatalogContext(t.Context(), false)
	require.NoError(err)
	require.NotEmpty(catalog.Targets)
	targetKey := catalog.Targets[0].Key
	t.Setenv("TEST_PERSON_ENRICHMENT_SUPPRESSION_KEY", strings.Repeat("s", 32))
	t.Setenv("TEST_EXA_CREDENTIAL", "")
	t.Setenv("TEST_SIXTYFOUR_CREDENTIAL", "")
	config := personenrichment.Config{
		Enabled: true, Schedule: "*/15 * * * *", BatchSize: 25,
		LeaseDuration: time.Minute, SuppressionKeyEnv: "TEST_PERSON_ENRICHMENT_SUPPRESSION_KEY",
		Providers: []personenrichment.ProviderConfig{
			{
				Name: "exa-scheduled", Kind: personenrichment.ProviderExa, Enabled: true,
				Endpoint: "https://exa.example.test/search", APIKeyEnv: "TEST_EXA_CREDENTIAL",
				Mode: "deep", NumResults: 1,
				AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierEmail},
				TargetKeys:         []string{targetKey}, RetentionPosture: "zero_retention", TrainingPosture: "no_training",
				RefreshInterval: time.Hour, RequestTimeout: time.Minute, PollInterval: time.Minute,
				MaxJobAge: time.Hour, MaxRetries: 2, MaxRequestsPerRun: 10, MaxRequestsPerDay: 100,
			},
			{
				Name: "sixtyfour-scheduled", Kind: personenrichment.ProviderSixtyfour, Enabled: true,
				Endpoint: "https://sixtyfour.example.test/start", PollEndpoint: "https://sixtyfour.example.test/poll",
				APIKeyEnv: "TEST_SIXTYFOUR_CREDENTIAL", Tier: "medium",
				AllowedIdentifiers: []personenrichment.IdentifierClass{
					personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany,
				},
				TargetKeys: []string{targetKey}, RetentionPosture: "zero_retention", TrainingPosture: "no_training",
				RefreshInterval: time.Hour, RequestTimeout: time.Minute, PollInterval: time.Minute,
				MaxJobAge: time.Hour, MaxRetries: 2, MaxRequestsPerRun: 10, MaxRequestsPerDay: 100,
			},
		},
	}
	sched := scheduler.New(nil)
	require.NoError(Register(t.Context(), sched, f.Store, config,
		CredentialsForConfig(enrichmenttest.Config(t))))
	assert.True(sched.IsJobScheduled(Name))

	var profiles int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM person_enrichment_profiles`).Scan(&profiles))
	assert.Equal(2, profiles)
}

func TestPersonEnrichmentScheduleRealWorkerPollsAndRetriesAcrossRestart(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	now := time.Now().UTC().Add(time.Minute).Truncate(time.Second)
	config, profile, target := enrichmenttest.WorkerProfile(t, f, "a-restart", "RESTART_PROVIDER_KEY")
	repo := enrichment.New(f.Store)
	_, _, err := repo.GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	require.NoError(err)
	for _, email := range []string{"pending-person@example.test", "retry-person@example.test"} {
		person := enrichmenttest.Person(t, f, email)
		_, err = f.Store.SetPersonTrackingContext(t.Context(), person.ID, true)
		require.NoError(err)
	}
	oldRun, _, err := repo.StartRun(t.Context(), personenrichment.RunStart{
		Kind: "scheduled", RequestedBy: "real-worker-crash", RequestedAt: now.Add(-time.Hour),
	})
	require.NoError(err)

	requests := make(map[string]personenrichment.Request)
	polls := make(map[string]int)
	retryRequestID := ""
	provider := &enrichmenttest.Provider{
		StartFunc: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
			jobID := "job:" + request.RequestHash[:16]
			requestID := "request:" + request.RequestHash[:16]
			requests[jobID] = request
			if strings.Contains(request.Identity.Email, "retry-person") {
				retryRequestID = requestID
			}
			return personenrichment.Attempt{
				State: personenrichment.AttemptPending, RequestID: requestID,
				JobID: jobID, PollAfter: time.Minute, StartedAt: now,
				AdapterVersion: "schedule-adapter-v1", SchemaVersion: "schedule-wire-v1",
				ProgramFingerprint: enrichmenttest.ProgramFingerprint(t),
			}, nil
		},
		PollFunc: func(_ context.Context, attempt personenrichment.Attempt) (personenrichment.Result, error) {
			polls[attempt.JobID]++
			if attempt.RequestID == retryRequestID && polls[attempt.JobID] == 1 {
				return personenrichment.Result{}, &personenrichment.ProviderError{
					Provider: config.Name, RequestID: attempt.RequestID,
					Class: personenrichment.FailureTransient, RetryAfter: "1800",
				}
			}
			return enrichmenttest.Result(t, requests[attempt.JobID], target,
				attempt.RequestID, attempt.JobID), nil
		},
	}
	factory := personenrichment.ProviderFactory(func(
		personenrichment.ProviderConfig, string,
	) (personenrichment.Provider, error) {
		return provider, nil
	})
	first := enrichmenttest.Worker(t, f.Store, now, map[string]personenrichment.ProviderFactory{
		config.Name: factory,
	}, map[string]personenrichment.ProviderConfig{config.Name: config}, func(string) (string, bool) {
		return "restart-secret", true
	})
	for range 2 {
		processed, runErr := first.RunOnce(t.Context(), oldRun.ID)
		require.NoError(runErr)
		require.True(processed)
	}

	now = now.Add(2 * time.Minute)
	restarted := enrichmenttest.Worker(t, f.Store, now, map[string]personenrichment.ProviderFactory{
		config.Name: factory,
	}, map[string]personenrichment.ProviderConfig{config.Name: config}, func(string) (string, bool) {
		return "restart-secret", true
	})
	runner := &schedule{Store: repo, Worker: restarted, CatchUpLimit: 200}
	require.NoError(runner.Wake(t.Context(), now))
	old, err := repo.GetPersonEnrichmentRunContext(t.Context(), oldRun.ID)
	require.NoError(err)
	assert.Equal("running", old.State)
	retryAttempt := scheduleAttemptByProviderRequestID(t, f.Store, retryRequestID)
	require.NotNil(retryAttempt.NextActionAt)
	futureRetry := *retryAttempt.NextActionAt
	assert.True(futureRetry.After(now))
	state, err := repo.PersonEnrichmentProviderStateContext(t.Context(), profile)
	require.NoError(err)
	assert.Equal(int64(1), state.Waiting)
	for _, count := range polls {
		assert.Equal(1, count)
	}

	now = futureRetry.Add(time.Second)
	restarted = enrichmenttest.Worker(t, f.Store, now, map[string]personenrichment.ProviderFactory{
		config.Name: factory,
	}, map[string]personenrichment.ProviderConfig{config.Name: config}, func(string) (string, bool) {
		return "restart-secret", true
	})
	runner = &schedule{Store: repo, Worker: restarted, CatchUpLimit: 200}
	require.NoError(runner.Wake(t.Context(), now))
	old, err = repo.GetPersonEnrichmentRunContext(t.Context(), oldRun.ID)
	require.NoError(err)
	assert.Equal("succeeded", old.State)
	var retryPolls int
	for jobID, request := range requests {
		if strings.Contains(request.Identity.Email, "retry-person") {
			retryPolls = polls[jobID]
		}
	}
	assert.Equal(2, retryPolls)
}

func TestPersonEnrichmentScheduleRealWorkerIsolatesProviderCredentialsAndFailure(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	now := time.Now().UTC().Add(time.Minute).Truncate(time.Second)
	missingConfig, missingProfile, _ := enrichmenttest.WorkerProfile(t, f, "a-missing", "MISSING_PROVIDER_KEY")
	failingConfig, failingProfile, _ := enrichmenttest.WorkerProfile(t, f, "b-failing", "FAILING_PROVIDER_KEY")
	goodConfig, goodProfile, goodTarget := enrichmenttest.WorkerProfile(t, f, "c-good", "GOOD_PROVIDER_KEY")
	for _, profile := range []personenrichment.ProviderProfile{missingProfile, failingProfile, goodProfile} {
		_, _, err := enrichment.New(f.Store).GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
		require.NoError(err)
	}
	person := enrichmenttest.Person(t, f, "provider-isolation@example.test")
	_, err := f.Store.SetPersonTrackingContext(t.Context(), person.ID, true)
	require.NoError(err)
	t.Setenv("UNRELATED_CHILD_SECRET", "must-not-forward")
	lookups := make([]string, 0, 2)
	missingFactories, failingFactories, goodFactories, goodStarts := 0, 0, 0, 0
	worker := enrichmenttest.Worker(t, f.Store, now, map[string]personenrichment.ProviderFactory{
		missingConfig.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			missingFactories++
			return nil, errors.New("missing-credential provider factory must not run")
		},
		failingConfig.Name: func(_ personenrichment.ProviderConfig, credential string) (personenrichment.Provider, error) {
			failingFactories++
			assert.Equal("failing-provider-secret", credential)
			return nil, errors.New("synthetic provider construction failure")
		},
		goodConfig.Name: func(_ personenrichment.ProviderConfig, credential string) (personenrichment.Provider, error) {
			goodFactories++
			assert.Equal("good-provider-secret", credential)
			assert.NotContains(credential, "must-not-forward")
			return &enrichmenttest.Provider{
				StartFunc: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
					goodStarts++
					result := enrichmenttest.Result(t, request, goodTarget, "good-request", "")
					return personenrichment.Attempt{
						State: personenrichment.AttemptComplete, RequestID: result.RequestID,
						AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion,
						ProgramFingerprint: enrichmenttest.ProgramFingerprint(t), Result: &result,
					}, nil
				},
				PollFunc: func(context.Context, personenrichment.Attempt) (personenrichment.Result, error) {
					return personenrichment.Result{}, nil
				},
			}, nil
		},
	}, map[string]personenrichment.ProviderConfig{
		missingConfig.Name: missingConfig, failingConfig.Name: failingConfig,
		goodConfig.Name: goodConfig,
	}, func(name string) (string, bool) {
		lookups = append(lookups, name)
		if name == failingConfig.APIKeyEnv {
			return "failing-provider-secret", true
		}
		if name == goodConfig.APIKeyEnv {
			return "good-provider-secret", true
		}
		return "", false
	})
	runner := &schedule{Store: enrichment.New(f.Store), Worker: worker, CatchUpLimit: 200}
	require.NoError(runner.Wake(t.Context(), now))
	assert.Zero(missingFactories)
	assert.Equal(1, failingFactories)
	assert.Equal(1, goodFactories)
	assert.Equal(1, goodStarts)
	assert.ElementsMatch([]string{
		missingConfig.APIKeyEnv, failingConfig.APIKeyEnv, goodConfig.APIKeyEnv,
	}, lookups)
	assert.NotContains(lookups, "UNRELATED_CHILD_SECRET")
}

func TestRegisterPersonEnrichmentJobCancelsWorkForUnavailableProfiles(t *testing.T) {
	for _, test := range []struct {
		name               string
		includeStale       bool
		enrichmentDisabled bool
	}{
		{name: "removed provider"},
		{name: "disabled provider", includeStale: true},
		{name: "enrichment disabled", enrichmentDisabled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			checks := assert.New(t)
			requirements := require.New(t)
			f := storetest.New(t)
			now := time.Now().UTC().Truncate(time.Second).Add(time.Second)
			staleConfig, staleProfile, _ := enrichmenttest.WorkerProfile(t, f, "stale-provider", "STALE_PROVIDER_KEY")
			currentConfig, _, _ := enrichmenttest.WorkerProfile(t, f, "current-provider", "CURRENT_PROVIDER_KEY")
			person := enrichmenttest.Person(t, f, "unavailable-profile@example.test")
			_, err := f.Store.SetPersonTrackingContext(t.Context(), person.ID, true)
			requirements.NoError(err)
			person, err = f.Store.GetPersonContext(t.Context(), person.ID)
			requirements.NoError(err)
			requirements.NoError(enrichment.New(f.Store).PutPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkInput{
				PersonID: person.ID, ProfileFingerprint: staleProfile.Fingerprint,
				Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerTracked, Generation: "revision:stale"},
				DueAt:   now,
			}))
			run, _, err := enrichment.New(f.Store).StartRun(t.Context(), personenrichment.RunStart{
				Kind: "scheduled", RequestedBy: "unavailable-profile-" + test.name, RequestedAt: now,
			})
			requirements.NoError(err)
			attempt := enrichmenttest.Attempt(t, f.Store, staleProfile, run.ID, person, now, "stale-owner", "e")

			providers := []personenrichment.ProviderConfig{currentConfig}
			if test.includeStale {
				staleConfig.Enabled = false
				providers = append(providers, staleConfig)
			}
			enrichmentEnabled := !test.enrichmentDisabled
			if enrichmentEnabled {
				t.Setenv("UNAVAILABLE_PROFILE_SUPPRESSION_KEY", strings.Repeat("s", 32))
			}
			sched := scheduler.New(nil)
			requirements.NoError(Register(t.Context(), sched, f.Store, personenrichment.Config{
				Enabled: enrichmentEnabled, Schedule: "*/15 * * * *", BatchSize: 25, LeaseDuration: time.Minute,
				SuppressionKeyEnv: "UNAVAILABLE_PROFILE_SUPPRESSION_KEY", Providers: providers,
			}, CredentialsForConfig(enrichmenttest.Config(t))))

			stored, err := enrichment.New(f.Store).GetPersonEnrichmentAttemptContext(t.Context(), attempt.ID)
			requirements.NoError(err)
			checks.Equal("terminal", stored.State)
			requirements.NotNil(stored.FailureClass)
			checks.Equal(string(personenrichment.FailureProfileUnavailable), *stored.FailureClass)
			work, err := enrichment.New(f.Store).ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
				PersonID: person.ID, ProfileFingerprint: staleProfile.Fingerprint, Limit: 10,
			})
			requirements.NoError(err)
			requirements.Len(work, 1)
			checks.Nil(work[0].RunID)
			checks.Nil(work[0].ActiveAttemptID)
			checks.Nil(work[0].LeaseOwner)
			requirements.NoError(enrichment.New(f.Store).CompleteRun(t.Context(), run.ID, personenrichment.RunCompletion{
				CompletedAt: now.Add(time.Second),
			}))
			completed, err := enrichment.New(f.Store).GetPersonEnrichmentRunContext(t.Context(), run.ID)
			requirements.NoError(err)
			checks.Equal("succeeded", completed.State)
			checks.Zero(completed.FailedCount)
		})
	}
}

func scheduleAttemptByProviderRequestID(
	t *testing.T, st *store.Store, requestID string,
) enrichment.PersonEnrichmentAttempt {
	t.Helper()
	attempts, err := enrichment.New(st).ListPersonEnrichmentAttemptsContext(t.Context(), enrichment.PersonEnrichmentAttemptFilter{
		Limit: 200,
	})
	require.NoError(t, err)
	for _, attempt := range attempts {
		if attempt.ProviderRequestID != nil && *attempt.ProviderRequestID == requestID {
			return attempt
		}
	}
	require.FailNow(t, "provider request attempt not found", requestID)
	return enrichment.PersonEnrichmentAttempt{}
}

func TestScheduledEnrichmentCountsPersonWaitingImmediatelyAfterKeyRejection(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	now := time.Now().UTC().Add(time.Minute).Truncate(time.Second)
	config, profile, _ := enrichmenttest.WorkerProfile(t, f, "rejected", "REJECTED_PROVIDER_KEY")
	repo := enrichment.New(f.Store)
	_, _, err := repo.GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	require.NoError(err)
	person := enrichmenttest.Person(t, f, "waiting@example.test")
	_, err = f.Store.SetPersonTrackingContext(t.Context(), person.ID, true)
	require.NoError(err)

	worker := enrichmenttest.Worker(t, f.Store, now, map[string]personenrichment.ProviderFactory{
		config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return &enrichmenttest.Provider{
				StartFunc: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
					return personenrichment.Attempt{}, &personenrichment.ProviderError{Class: personenrichment.FailureCredentialRejected, Status: 401}
				},
			}, nil
		},
	}, map[string]personenrichment.ProviderConfig{config.Name: config}, func(string) (string, bool) {
		return "rejected-key", true
	})
	runner := &schedule{
		Store: repo, Worker: worker, CatchUpLimit: 200,
		ActiveProfileFingerprints: []string{profile.Fingerprint},
	}
	// A real schedule tick is never ahead of the store clock, which decides who is waiting.
	require.NoError(runner.Wake(t.Context(), now.Add(-time.Minute)))
	state, err := repo.PersonEnrichmentProviderStateContext(t.Context(), profile)
	require.NoError(err)
	require.True(state.Paused)
	require.Equal(int64(1), state.Waiting)
}

func TestRegisterAllowsRenamedProviderAndPreservesConsentAndWork(t *testing.T) {
	requirements := require.New(t)
	checks := assert.New(t)
	f := storetest.New(t)
	repo := enrichment.New(f.Store)

	providerCfg, profile, target := enrichmenttest.WorkerProfile(t, f, "exa-initial", "EXA_KEY")
	_, _, err := repo.GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	requirements.NoError(err)
	person := enrichmenttest.Person(t, f, "renamed-provider@example.test")
	_, err = f.Store.SetPersonTrackingContext(t.Context(), person.ID, true)
	requirements.NoError(err)

	// Edit the target field description before renaming the Exa people provider;
	// consent and queued work must still carry over across the rename.
	def, err := f.Store.GetAttributeDefinitionBySlugContext(t.Context(), store.AttributeObjectPerson, target.Slug)
	requirements.NoError(err)
	editedDesc := "Updated description after consent"
	descPtr := &editedDesc
	_, err = f.Store.UpdateAttributeDefinitionContext(t.Context(), def.ID, def.Revision, store.AttributeDefinitionUpdate{
		Description: &descPtr,
	})
	requirements.NoError(err)

	// Record accumulated spend on the original profile so we can also verify
	// that reusing the old name for a new provider does not combine their costs.
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		INSERT INTO person_enrichment_day_counters
			(profile_fingerprint, utc_day, requests_started, cost_reserved_usd_micros, cost_charged_usd_micros)
		VALUES (?, ?, 1, 0, 250)`), profile.Fingerprint, time.Now().UTC().Format(time.DateOnly))
	requirements.NoError(err)

	t.Setenv("RENAME_SUPPRESSION_KEY", strings.Repeat("s", 32))
	creds := CredentialsForConfig(enrichmenttest.Config(t))
	baseCfg := personenrichment.Config{
		Enabled:           true,
		Schedule:          "*/15 * * * *",
		BatchSize:         25,
		LeaseDuration:     5 * time.Minute,
		SuppressionKeyEnv: "RENAME_SUPPRESSION_KEY",
	}

	renamedCfg := providerCfg
	renamedCfg.Name = "exa-renamed"
	reusedNameCfg := providerCfg
	reusedNameCfg.Name = "exa-initial"
	reusedNameCfg.MaxRequestsPerDay = providerCfg.MaxRequestsPerDay + 10
	cfg := baseCfg
	// Place the brand-new provider reusing the old name first to ensure
	// startup renames existing profiles before inserting new ones.
	cfg.Providers = []personenrichment.ProviderConfig{reusedNameCfg, renamedCfg}

	sched := scheduler.New(nil)
	requirements.NoError(Register(t.Context(), sched, f.Store, cfg, creds))

	loaded, err := repo.LoadProviderProfile(t.Context(), profile.Fingerprint)
	requirements.NoError(err)
	checks.Equal("exa-renamed", loaded.Name)

	active, err := repo.HasActivePersonEnrichmentConsent(t.Context(), profile.Fingerprint)
	requirements.NoError(err)
	checks.True(active)

	renamedState, err := repo.PersonEnrichmentProviderStateContext(t.Context(), loaded)
	requirements.NoError(err)
	checks.Equal(int64(250), renamedState.CostUSDMicros)
	checks.True(renamedState.CostEstimated)

	catalog, err := f.Store.BuildPersonFactCatalogContext(t.Context(), true)
	requirements.NoError(err)
	reusedProfile, err := repo.ResolveSavedPersonEnrichmentProfile(t.Context(), reusedNameCfg, catalog)
	requirements.NoError(err)
	reusedState, err := repo.PersonEnrichmentProviderStateContext(t.Context(), reusedProfile)
	requirements.NoError(err)
	checks.Zero(reusedState.CostUSDMicros, "new provider reusing the old name must not inherit prior spend")
	checks.False(reusedState.CostEstimated)

	now := time.Now().UTC().Add(time.Minute)
	run, _, err := repo.StartRun(t.Context(), personenrichment.RunStart{
		Kind: "scheduled", RequestedBy: "after-rename", RequestedAt: now,
	})
	requirements.NoError(err)
	lease, err := repo.ClaimWork(t.Context(), personenrichment.ClaimOptions{
		RunID: run.ID, Owner: "renamed-worker", ProviderName: "exa-renamed",
		ProfileFingerprint: profile.Fingerprint, Now: now, LeaseDuration: time.Minute,
	})
	requirements.NoError(err)
	requirements.NotNil(lease)
	checks.Equal(person.ID, lease.PersonID)

	// Two enabled providers with identical settings must still be rejected.
	dupCfg := baseCfg
	dupCfg.Providers = []personenrichment.ProviderConfig{providerCfg, renamedCfg}
	err = Register(t.Context(), scheduler.New(nil), f.Store, dupCfg, creds)
	requirements.ErrorContains(err, "same settings")
}
