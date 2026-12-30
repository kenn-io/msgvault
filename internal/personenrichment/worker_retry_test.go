package personenrichment_test

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment"
)

// dispatch claims the person's queued work and authorizes an attempt for it.
func (f *workerFixture) dispatch(t *testing.T, person *store.Person, now time.Time) personenrichment.DurableAttempt {
	t.Helper()
	lease, err := f.repo.ClaimWork(t.Context(), personenrichment.ClaimOptions{
		RunID: f.run.ID, Owner: "dispatch", ProviderName: f.profile.Name, ProfileFingerprint: f.profile.Fingerprint,
		Now: now, LeaseDuration: time.Hour,
	})
	require.NoError(t, err)
	require.NotNil(t, lease)
	require.Equal(t, person.ID, lease.PersonID)
	attempt, _, err := f.repo.BeginAttempt(t.Context(), lease.Token, personenrichment.AttemptStart{
		RunID: f.run.ID, PersonID: person.ID, ProfileFingerprint: f.profile.Fingerprint,
		PersonRevision: person.Revision, Trigger: lease.Trigger,
		PayloadHash: strings.Repeat("a", 64), RequestHash: strings.Repeat("a", 64),
	})
	require.NoError(t, err)
	require.NoError(t, f.repo.AuthorizeAttemptDispatch(t.Context(), attempt.Token))
	return *attempt
}

func TestPersonEnrichmentRetriesLatestFailure(t *testing.T) {
	for _, class := range []personenrichment.FailureClass{personenrichment.FailureUncertainStart, personenrichment.FailureInvalidOutput, personenrichment.FailureIdentityRejected} {
		t.Run(string(class), func(t *testing.T) {
			f := newWorkerFixture(t, "retry", nil)
			f.enqueue(t)
			attempt := f.dispatch(t, f.person, f.now)
			failure := personenrichment.SafeFailure{Class: class, Message: "failure"}
			var err error
			if class == personenrichment.FailureUncertainStart {
				failure.HTTPStatus = 503
				err = f.repo.MarkUncertainStart(t.Context(), attempt.Token, failure)
			} else {
				err = f.repo.MarkTerminal(t.Context(), attempt.Token, failure)
			}
			require.NoError(t, err)
			// The attempt completed just after the fixture's run started.
			due := time.Now().UTC().Add(f.profile.RefreshInterval)
			count, err := f.repo.EnqueueDuePersonEnrichmentContext(t.Context(), f.now.Add(f.profile.RefreshInterval-time.Second), 10, []string{f.profile.Fingerprint})
			require.NoError(t, err)
			require.Zero(t, count)
			count, err = f.repo.EnqueueDuePersonEnrichmentContext(t.Context(), due, 10, []string{f.profile.Fingerprint})
			require.NoError(t, err)
			require.Equal(t, 1, count)
			work, err := f.repo.ListPersonEnrichmentWorkContext(t.Context(), enrichment.PersonEnrichmentWorkFilter{
				PersonID: f.person.ID, ProfileFingerprint: f.profile.Fingerprint, Limit: 10,
			})
			require.NoError(t, err)
			require.Len(t, work, 1)
			assert.Equal(t, "retry:"+strconv.FormatInt(attempt.ID, 10), work[0].TriggerGeneration)
		})
	}
}

func TestOlderEnrichmentJobFinishingDoesNotClearPaymentPause(t *testing.T) {
	f := newWorkerFixture(t, "payment-pause", nil)
	_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`
		INSERT INTO person_enrichment_attempts
			(run_id, person_id, profile_fingerprint, trigger_kind, trigger_generation,
			 person_revision, payload_hash, request_hash, state, failure_class, lease_fence,
			 hard_cost_cap_enforced, reserved_cost_usd_micros, created_at, completed_at)
		VALUES (?, ?, ?, 'tracked', 'older', ?, ?, ?, 'succeeded', NULL, 0, FALSE, 0, ?, ?),
		       (?, ?, ?, 'tracked', 'newer', ?, ?, ?, 'terminal', 'payment_required', 0, FALSE, 0, ?, ?)`),
		f.run.ID, f.person.ID, f.profile.Fingerprint, f.person.Revision,
		strings.Repeat("a", 64), strings.Repeat("b", 64), f.now.Add(-3*time.Minute), f.now,
		f.run.ID, f.person.ID, f.profile.Fingerprint, f.person.Revision,
		strings.Repeat("c", 64), strings.Repeat("d", 64), f.now.Add(-2*time.Minute), f.now.Add(-time.Minute))
	require.NoError(t, err)

	class, err := f.repo.EnrichmentPauseReason(t.Context(), f.profile.Fingerprint, f.now.Add(-time.Hour))
	require.NoError(t, err)
	assert.Equal(t, personenrichment.FailurePaymentRequired, class)

	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`
		UPDATE person_enrichment_attempts SET state = CASE WHEN trigger_generation = 'older' THEN 'terminal' ELSE 'succeeded' END,
		failure_class = CASE WHEN trigger_generation = 'older' THEN 'credential_rejected' ELSE NULL END WHERE run_id = ?`), f.run.ID)
	require.NoError(t, err)
	class, err = f.repo.EnrichmentPauseReason(t.Context(), f.profile.Fingerprint, f.now.Add(-time.Hour))
	require.NoError(t, err)
	assert.Equal(t, personenrichment.FailureCredentialRejected, class)
}

func TestEnrichmentPauseAfterSuccessfulPoll(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failure   personenrichment.FailureClass
		pollFirst bool
		want      personenrichment.FailureClass
	}{
		{"corrected key", personenrichment.FailureCredentialRejected, false, ""},
		{"poll already authorized", personenrichment.FailureCredentialRejected, true, personenrichment.FailureCredentialRejected},
		{"payment still required", personenrichment.FailurePaymentRequired, false, personenrichment.FailurePaymentRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			f := newWorkerFixture(t, "poll-recovery", func(cfg *personenrichment.ProviderConfig) { cfg.PollInterval = time.Minute })
			f.enqueue(t)
			now := time.Now().UTC()
			clock := func() time.Time { return now }
			store.SetPersonEnrichmentClockForTest(f.store, clock)
			var rejected personenrichment.DurableAttempt
			reject := func() {
				now = now.Add(time.Second)
				require.NoError(f.repo.MarkTerminal(t.Context(), rejected.Token, personenrichment.SafeFailure{Class: tc.failure}))
				now = now.Add(time.Second)
			}
			var request personenrichment.Request
			provider := &functionProvider{
				start: func(_ context.Context, started personenrichment.Request) (personenrichment.Attempt, error) {
					request = started
					return personenrichment.Attempt{
						State: personenrichment.AttemptPending, JobID: "opaque-job-42", PollAfter: time.Minute, StartedAt: now,
						AdapterVersion: "test-adapter-v1", SchemaVersion: "test-wire-v1",
						ProgramFingerprint: workerProgramFingerprint(t, false, ""),
					}, nil
				},
				poll: func(_ context.Context, attempt personenrichment.Attempt) (personenrichment.Result, error) {
					if tc.pollFirst {
						reject()
					}
					return workerResult(t, request, f.target, "", attempt.JobID, false, "", personenrichment.Cost{}), nil
				},
			}
			opts := f.options(map[string]personenrichment.ProviderConfig{f.config.Name: f.config})
			opts.Clock = clock
			worker, err := personenrichment.NewWorker(f.repo, f.store, f.gate(t, func(string) (string, bool) { return "test-key", true }),
				map[string]personenrichment.ProviderFactory{f.config.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) { return provider, nil }}, opts)
			require.NoError(err)
			run := func() {
				processed, err := worker.RunOnce(t.Context(), f.run.ID)
				require.NoError(err)
				require.True(processed)
			}
			run()

			other := addTrackedWorkerPerson(t, f.db, "other", "Other Person")
			f.enqueuePerson(t, other.ID, now)
			rejected = f.dispatch(t, other, now)
			now = now.Add(time.Minute)
			if !tc.pollFirst {
				reject()
			}
			run()

			class, err := f.repo.EnrichmentPauseReason(t.Context(), f.profile.Fingerprint, now.Add(-time.Hour))
			require.NoError(err)
			assert.Equal(t, tc.want, class)
		})
	}
}
