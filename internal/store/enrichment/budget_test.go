package enrichment_test

import (
	"errors"
	"math"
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

func enrichmentBudgetProfile(t *testing.T, requestsPerRun, personCost, runCost, dayCost int64) personenrichment.ProviderProfile {
	t.Helper()
	profile, err := (personenrichment.ProviderConfig{
		Name: "exa-budget", Kind: personenrichment.ProviderExa, Enabled: true,
		Endpoint: "https://api.example.test/search", APIKeyEnv: "PROVIDER_API_KEY",
		Mode: "deep", NumResults: 1,
		AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierEmail},
		TargetKeys:         []string{"attribute:bio"}, RetentionPosture: "zero_retention",
		TrainingPosture: "no_training", RefreshInterval: 24 * time.Hour,
		RequestTimeout: time.Minute, PollInterval: 30 * time.Second, MaxJobAge: 15 * time.Minute,
		MaxRetries: 5, MaxRequestsPerRun: requestsPerRun, MaxRequestsPerDay: 10,
		MaxCostUSDMicrosPerPersonPerDay: personCost, MaxCostUSDMicrosPerRun: runCost,
		MaxCostUSDMicrosPerDay: dayCost,
	}).Profile(personfacts.Catalog{Version: "1", Targets: []personfacts.TargetDescriptor{{
		Kind: personfacts.TargetAttribute, Key: "attribute:bio", Revision: "revision-1",
		UniversalID: "attribute:bio", Slug: "bio", Description: "Fixture biography",
		ValueType: personfacts.ValueText, Cardinality: personfacts.CardinalitySingle,
		Choices: []personfacts.ChoiceDescriptor{}, Fields: []personfacts.FieldDescriptor{},
	}}})
	require.NoError(t, err)
	return profile
}

type budgetClaim struct {
	token personenrichment.LeaseToken
	start personenrichment.AttemptStart
}

func newBudgetClaims(t *testing.T, profile personenrichment.ProviderProfile) (*store.Store, []budgetClaim) {
	t.Helper()
	fixture := storetest.New(t)
	repo := enrichment.New(fixture.Store)
	_, err := repo.EnsurePersonEnrichmentProfile(t.Context(), profile)
	require.NoError(t, err)
	_, _, err = repo.GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	require.NoError(t, err)
	now := time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC)
	store.SetPersonEnrichmentClockForTest(fixture.Store, func() time.Time { return now })
	run, _, err := repo.StartRun(t.Context(), personenrichment.RunStart{
		Kind: "scheduled", RequestedBy: "budget-run", RequestedAt: now,
	})
	require.NoError(t, err)
	claims := make([]budgetClaim, 0, 2)
	for i, email := range []string{"budget-a@example.com", "budget-b@example.com"} {
		participantID := fixture.EnsureParticipant(email, "Budget Person", "example.com")
		person, _, createErr := fixture.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
		require.NoError(t, createErr)
		generation := "budget:" + string(rune('a'+i))
		require.NoError(t, repo.PutPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkInput{
			PersonID: person.ID, ProfileFingerprint: profile.Fingerprint,
			Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerManual, Generation: generation}, DueAt: now,
		}))
		lease, claimErr := repo.ClaimWork(t.Context(), personenrichment.ClaimOptions{
			RunID: run.ID, Owner: "worker-" + generation, ProviderName: profile.Name, ProfileFingerprint: profile.Fingerprint,
			Now: now, LeaseDuration: time.Minute,
		})
		require.NoError(t, claimErr)
		require.NotNil(t, lease)
		claims = append(claims, budgetClaim{token: lease.Token, start: personenrichment.AttemptStart{
			RunID: run.ID, PersonID: person.ID, ProfileFingerprint: profile.Fingerprint,
			PayloadHash: hashForTest(byte('a' + i)), RequestHash: hashForTest(byte('c' + i)),
			PersonRevision: person.Revision, Trigger: lease.Trigger,
		}})
	}
	return fixture.Store, claims
}

func hashForTest(value byte) string {
	result := make([]byte, 64)
	for i := range result {
		result[i] = value
	}
	return string(result)
}

func TestPersonRemovalReconcilesEnrichmentReservation(t *testing.T) {
	for _, mutation := range []string{"delete", "merge"} {
		t.Run(mutation, func(t *testing.T) {
			requirements := require.New(t)
			checks := assert.New(t)
			profile := enrichmentBudgetProfile(t, 10, 1000, 1000, 1000)
			st, claims := newBudgetClaims(t, profile)
			start := claims[0].start
			start.HardCostCap = true
			start.GuaranteedMaxCost = personenrichment.Cost{Currency: "USD", AmountMicros: 600}
			repo := enrichment.New(st)
			attempt, created, err := repo.BeginAttempt(t.Context(), claims[0].token, start)
			requirements.NoError(err)
			requirements.True(created)
			person, err := st.GetPersonContext(t.Context(), start.PersonID)
			requirements.NoError(err)

			switch mutation {
			case "delete":
				err = st.DeletePersonContext(t.Context(), person.ID, person.Revision)
			case "merge":
				participantID, participantErr := st.EnsureParticipantContext(
					t.Context(), "budget-survivor@example.test", "Budget Survivor", "example.test")
				requirements.NoError(participantErr)
				survivor, _, survivorErr := st.CreatePersonFromParticipantContext(t.Context(), participantID)
				requirements.NoError(survivorErr)
				_, err = st.MergePersonsContext(t.Context(), store.PersonMergeRequest{
					SurvivorID: survivor.ID, AbsorbedID: person.ID,
					ExpectedSurvivorRevision: survivor.Revision,
					ExpectedAbsorbedRevision: person.Revision,
					IdempotencyKey:           "budget-absorbed-enrichment", Actor: "test",
				})
			}
			requirements.NoError(err)
			_, err = st.GetPersonContext(t.Context(), person.ID)
			requirements.ErrorIs(err, store.ErrPersonNotFound)
			counters, err := repo.GetPersonEnrichmentRunCountersContext(t.Context(), attempt.RunID)
			requirements.NoError(err)
			checks.Equal(int64(1), counters.RequestsStarted)
			checks.Zero(counters.CostReservedUSDMicros)
			checks.Equal(int64(600), counters.CostChargedUSDMicros)
		})
	}
}

func TestPersonEnrichmentRequestBudgetContention(t *testing.T) {
	profile := enrichmentBudgetProfile(t, 1, 0, 0, 0)
	st, claims := newBudgetClaims(t, profile)
	assertExactlyOneBudgetReservation(t, st, claims, false)
}

func TestPersonEnrichmentGuaranteedCostBudgetContention(t *testing.T) {
	profile := enrichmentBudgetProfile(t, 10, 1000, 1000, 1000)
	st, claims := newBudgetClaims(t, profile)
	for i := range claims {
		claims[i].start.HardCostCap = true
		claims[i].start.GuaranteedMaxCost = personenrichment.Cost{Currency: "USD", AmountMicros: 600}
	}
	assertExactlyOneBudgetReservation(t, st, claims, true)
}

func TestPersonEnrichmentGuaranteedCostChecksOnlyConfiguredCaps(t *testing.T) {
	tests := []struct {
		name                         string
		personCost, runCost, dayCost int64
	}{
		{name: "person-day only", personCost: 1000},
		{name: "run only", runCost: 1000},
		{name: "provider-day only", dayCost: 1000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requirements := require.New(t)
			profile := enrichmentBudgetProfile(t, 10, tt.personCost, tt.runCost, tt.dayCost)
			st, claims := newBudgetClaims(t, profile)
			for i := range claims {
				claims[i].start.HardCostCap = true
				claims[i].start.GuaranteedMaxCost = personenrichment.Cost{Currency: "USD", AmountMicros: 600}
			}
			repo := enrichment.New(st)
			_, created, err := repo.BeginAttempt(t.Context(), claims[0].token, claims[0].start)
			requirements.NoError(err)
			assert.True(t, created)
			if tt.personCost > 0 {
				run, _, runErr := repo.StartRun(t.Context(), personenrichment.RunStart{
					Kind: "scheduled", RequestedBy: "single-person-cap", RequestedAt: time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC),
				})
				requirements.NoError(runErr)
				second := claims[0].start
				second.RunID = run.ID
				err = enrichment.ReservePersonEnrichmentBudgetForTest(t.Context(), st, second)
			} else {
				_, _, err = repo.BeginAttempt(t.Context(), claims[1].token, claims[1].start)
			}
			requirements.ErrorIs(err, personenrichment.ErrCostBudgetExceeded)
		})
	}
}

func TestPersonEnrichmentPersonDayBudgetContentionUsesProductionReservation(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	fixture := storetest.New(t)
	if !fixture.Store.IsPostgreSQL() {
		t.Skip("PostgreSQL row-lock interleaving requires MSGVAULT_TEST_DB")
	}
	profile := enrichmentBudgetProfile(t, 10, 1000, 0, 0)
	repo := enrichment.New(fixture.Store)
	_, err := repo.EnsurePersonEnrichmentProfile(t.Context(), profile)
	requirements.NoError(err)
	now := time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC)
	store.SetPersonEnrichmentClockForTest(fixture.Store, func() time.Time { return now })
	participantID := fixture.EnsureParticipant("same-budget-person@example.com", "Same Budget Person", "example.com")
	person, _, err := fixture.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
	requirements.NoError(err)

	starts := make([]personenrichment.AttemptStart, 0, 2)
	for i := range 2 {
		run, _, startErr := repo.StartRun(t.Context(), personenrichment.RunStart{
			Kind: "scheduled", RequestedBy: "person-day-contention-" + string(rune('a'+i)), RequestedAt: now,
		})
		requirements.NoError(startErr)
		starts = append(starts, personenrichment.AttemptStart{
			RunID: run.ID, PersonID: person.ID, ProfileFingerprint: profile.Fingerprint,
			HardCostCap:       true,
			GuaranteedMaxCost: personenrichment.Cost{Currency: "USD", AmountMicros: 600},
		})
	}

	for _, start := range starts {
		requirements.NoError(enrichment.EnsurePersonEnrichmentBudgetCountersForTest(t.Context(), fixture.Store, start))
	}
	installTwoPartyPersonEnrichmentBudgetBarrier(fixture.Store)
	errs := make(chan error, len(starts))
	var wg sync.WaitGroup
	for _, start := range starts {
		wg.Go(func() {
			errs <- enrichment.ReservePersonEnrichmentBudgetForTest(t.Context(), fixture.Store, start)
		})
	}
	wg.Wait()
	close(errs)
	var success, exceeded int
	for reserveErr := range errs {
		switch {
		case reserveErr == nil:
			success++
		case errors.Is(reserveErr, personenrichment.ErrCostBudgetExceeded):
			exceeded++
		default:
			requirements.NoError(reserveErr)
		}
	}
	checks.Equal(1, success)
	checks.Equal(1, exceeded)
}

func assertExactlyOneBudgetReservation(t *testing.T, st *store.Store, claims []budgetClaim, cost bool) {
	t.Helper()
	if st.IsPostgreSQL() {
		for _, claim := range claims {
			require.NoError(t, enrichment.EnsurePersonEnrichmentBudgetCountersForTest(t.Context(), st, claim.start))
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(claims))
	created := make(chan bool, len(claims))
	for _, claim := range claims {
		wg.Go(func() {
			_, wasCreated, err := enrichment.New(st).BeginAttempt(t.Context(), claim.token, claim.start)
			created <- wasCreated
			errs <- err
		})
	}
	wg.Wait()
	close(created)
	close(errs)
	var successes int
	for wasCreated := range created {
		if wasCreated {
			successes++
		}
	}
	assert.Equal(t, 1, successes)
	var budgetFailures int
	for err := range errs {
		if err != nil {
			if cost {
				require.ErrorIs(t, err, personenrichment.ErrCostBudgetExceeded)
			} else {
				require.ErrorIs(t, err, personenrichment.ErrRequestBudgetExceeded)
			}
			budgetFailures++
		}
	}
	assert.Equal(t, 1, budgetFailures)
}

func installTwoPartyPersonEnrichmentBudgetBarrier(st *store.Store) {
	var arrived atomic.Int32
	release := make(chan struct{})
	enrichment.SetPersonEnrichmentBudgetBarrierForTest(st, func() {
		if arrived.Add(1) == 2 {
			close(release)
		}
		<-release
	})
}

func TestPersonEnrichmentUncappedEstimatedCost(t *testing.T) {
	ctx := t.Context()
	st, claims := newBudgetClaims(t, enrichmentBudgetProfile(t, 10, 0, 0, 0))
	repo := enrichment.New(st)
	attempt, _, err := repo.BeginAttempt(ctx, claims[0].token, claims[0].start)
	require.NoError(t, err)
	require.NoError(t, enrichment.CompletePersonEnrichmentAttemptForTest(ctx, st, attempt.Token, ledger.AttemptCompletion{
		State: "succeeded", ActualCost: personenrichment.Cost{Currency: "USD", AmountMicros: 400, Estimated: true},
	}))

	diagnostic, err := repo.GetPersonEnrichmentAttemptContext(ctx, attempt.ID)
	require.NoError(t, err)
	require.NotNil(t, diagnostic.ActualCostUSDMicros)
	assert.Equal(t, int64(400), *diagnostic.ActualCostUSDMicros)
	counters, err := repo.GetPersonEnrichmentRunCountersContext(ctx, attempt.RunID)
	require.NoError(t, err)
	assert.Equal(t, int64(400), counters.CostChargedUSDMicros)
}

func TestPersonEnrichmentBudgetRejectsUnsafeGuaranteesAndOnlyReconcilesDown(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	profile := enrichmentBudgetProfile(t, 10, 1000, 1000, 1000)
	st, claims := newBudgetClaims(t, profile)
	unsafe := claims[0].start
	unsafe.HardCostCap = true
	unsafe.GuaranteedMaxCost = personenrichment.Cost{Currency: "USD", AmountMicros: 600, Estimated: true}
	repo := enrichment.New(st)
	_, _, err := repo.BeginAttempt(t.Context(), claims[0].token, unsafe)
	require.Error(err)

	valid := claims[0].start
	valid.HardCostCap = true
	valid.GuaranteedMaxCost = personenrichment.Cost{Currency: "USD", AmountMicros: 600}
	attempt, created, err := repo.BeginAttempt(t.Context(), claims[0].token, valid)
	require.NoError(err)
	assert.True(created)
	require.NoError(enrichment.CompletePersonEnrichmentAttemptForTest(t.Context(), st, attempt.Token, ledger.AttemptCompletion{
		State: "succeeded", ActualCost: personenrichment.Cost{Currency: "USD", AmountMicros: 400},
	}))

	diagnostic, err := repo.GetPersonEnrichmentAttemptContext(t.Context(), attempt.ID)
	require.NoError(err)
	require.NotNil(diagnostic.ActualCostUSDMicros)
	assert.Equal(int64(400), *diagnostic.ActualCostUSDMicros)
	counters, err := repo.GetPersonEnrichmentRunCountersContext(t.Context(), attempt.RunID)
	require.NoError(err)
	assert.Equal(int64(0), counters.CostReservedUSDMicros)
	assert.Equal(int64(400), counters.CostChargedUSDMicros)
}

func TestPersonEnrichmentBudgetDisablesStartsWhenActualExceedsGuarantee(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	profile := enrichmentBudgetProfile(t, 10, 1000, 1000, 1000)
	st, claims := newBudgetClaims(t, profile)
	first := claims[0].start
	first.HardCostCap = true
	first.GuaranteedMaxCost = personenrichment.Cost{Currency: "USD", AmountMicros: 600}
	repo := enrichment.New(st)
	attempt, _, err := repo.BeginAttempt(t.Context(), claims[0].token, first)
	require.NoError(err)

	err = enrichment.CompletePersonEnrichmentAttemptForTest(t.Context(), st, attempt.Token, ledger.AttemptCompletion{
		State: "succeeded", ActualCost: personenrichment.Cost{Currency: "USD", AmountMicros: 700},
	})
	require.ErrorIs(err, ledger.ErrProviderCostBoundExceeded)
	diagnostic, err := repo.GetPersonEnrichmentAttemptContext(t.Context(), attempt.ID)
	require.NoError(err)
	assert.Equal("terminal", diagnostic.State)
	require.NotNil(diagnostic.FailureClass)
	assert.Equal("terminal", *diagnostic.FailureClass)

	second := claims[1].start
	second.HardCostCap = true
	second.GuaranteedMaxCost = personenrichment.Cost{Currency: "USD", AmountMicros: 100}
	_, _, err = repo.BeginAttempt(t.Context(), claims[1].token, second)
	require.ErrorIs(err, personenrichment.ErrAccountingDisabled)
}

func TestPersonEnrichmentAttemptRejectsRequestHashCollisionAcrossPeople(t *testing.T) {
	require := require.New(t)
	profile := enrichmentBudgetProfile(t, 10, 0, 0, 0)
	st, claims := newBudgetClaims(t, profile)
	repo := enrichment.New(st)
	first, _, err := repo.BeginAttempt(t.Context(), claims[0].token, claims[0].start)
	require.NoError(err)

	colliding := claims[1].start
	colliding.RequestHash = claims[0].start.RequestHash
	got, created, err := repo.BeginAttempt(t.Context(), claims[1].token, colliding)
	require.ErrorIs(err, enrichment.ErrRequestHashConflict)
	assert.Nil(t, got)
	assert.False(t, created)
	assert.Equal(t, claims[0].start.PersonID, first.Token.WorkPersonID)
}

func TestPersonEnrichmentCountersSurviveHugeProviderCharges(t *testing.T) {
	require := require.New(t)
	st, claims := newBudgetClaims(t, enrichmentBudgetProfile(t, 10, 0, 0, 0))
	for _, claim := range claims[:2] {
		attempt, _, err := enrichment.New(st).BeginAttempt(t.Context(), claim.token, claim.start)
		require.NoError(err)
		require.NoError(enrichment.CompletePersonEnrichmentAttemptForTest(t.Context(), st, attempt.Token, ledger.AttemptCompletion{
			State: "succeeded", ActualCost: personenrichment.Cost{Currency: "USD", AmountMicros: math.MaxInt64},
		}))
	}
	var charged int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT cost_charged_usd_micros FROM person_enrichment_day_counters`).Scan(&charged))
	assert.Equal(t, int64(2_000_000_000_000), charged)
}
