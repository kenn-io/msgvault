package enrichment_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPersonEnrichmentBackendParityMatrix(t *testing.T) {
	t.Run("exact consent and suppression survives deletion", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		st := testutil.NewTestStore(t)
		profile := enrichmentTestProfile(t)
		repo := enrichment.New(st)
		_, err := repo.EnsurePersonEnrichmentProfile(t.Context(), profile)
		requirements.NoError(err)
		consent, created, err := repo.GrantPersonEnrichmentConsent(
			t.Context(), profile.Fingerprint, "parity-test")
		requirements.NoError(err)
		requirements.True(created)
		checks.Equal(profile.Fingerprint, consent.ProfileFingerprint)

		hasher, err := personenrichment.NewSuppressionHasher(bytes.Repeat([]byte{0x5a}, 32))
		requirements.NoError(err)
		digest := hasher.Digest(profile.ProviderNamespace,
			personenrichment.SuppressionEmail, personenrichment.EmailNormalizationV1,
			"parity-person@example.test")
		input := ledger.SuppressionInput{
			ProviderNamespace: digest.ProviderNamespace,
			IdentifierClass:   digest.IdentifierClass, NormalizationVersion: digest.NormalizationVersion,
			KeyID: digest.KeyID, Digest: digest.Digest,
			Reason: ledger.SuppressionDeletion, Actor: "parity-test",
		}
		requirements.NoError(repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(t.Context(), input.KeyID, []ledger.SuppressionInput{input}))
		requirements.NoError(repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(t.Context(), input.KeyID, []ledger.SuppressionInput{input}),
			"the exact tuple and immutable audit metadata are idempotent")

		participantID, err := st.EnsureParticipant(
			"parity-person@example.test", "Parity Person", "example.test")
		requirements.NoError(err)
		person, _, err := st.CreatePersonFromParticipantContext(t.Context(), participantID)
		requirements.NoError(err)
		keyID, err := hasher.KeyID()
		requirements.NoError(err)
		requirements.NoError(st.DeletePersonWithEnrichmentSuppressionsContext(
			t.Context(), store.DeletePersonEnrichmentInput{
				PersonID: person.ID, ExpectedRevision: person.Revision,
				ConfiguredKeyID: keyID, Actor: "parity-test",
				Reason:             ledger.SuppressionDeletion,
				CurrentIdentifiers: []ledger.SuppressionInput{input},
			}))
		found, err := repo.HasPersonEnrichmentSuppressionContext(t.Context(), personenrichment.SuppressionLookup{
			ProviderNamespace: input.ProviderNamespace,
			IdentifierClass:   input.IdentifierClass, NormalizationVersion: input.NormalizationVersion,
			KeyID: input.KeyID, Digest: input.Digest,
		})
		requirements.NoError(err)
		checks.True(found)
	})

	t.Run("manual run is immutably target bound", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := newEnrichmentTriggerFixture(t, 1)
		f.grant(t, 0)
		_, err := f.store.SetPersonTrackingContext(t.Context(), f.person.ID, true)
		requirements.NoError(err)
		first, created, err := f.repo.StartManualPersonEnrichmentRunContext(
			t.Context(), f.person.ID, f.profiles[0].Fingerprint, "parity-manual", f.now)
		requirements.NoError(err)
		requirements.True(created)
		again, created, err := f.repo.StartManualPersonEnrichmentRunContext(
			t.Context(), f.person.ID, f.profiles[0].Fingerprint, "parity-manual", f.now.Add(time.Minute))
		requirements.NoError(err)
		checks.False(created)
		checks.Equal(first.ID, again.ID)
		work := f.work(t, 0)
		requirements.Len(work, 1)
		requirements.NotNil(work[0].RunID)
		checks.Equal(first.ID, *work[0].RunID)
		checks.Equal("manual:parity-manual", work[0].TriggerGeneration)
	})

	t.Run("scheduled attempt resumes exact binding and fences stale lease", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := newEnrichmentWorkFixture(t)
		run := f.startRun(t, "parity-scheduled")
		again, created, err := f.repo.StartRun(t.Context(), personenrichment.RunStart{
			Kind: "scheduled", RequestedBy: "parity-scheduled", RequestedAt: f.now.Add(time.Minute),
		})
		requirements.NoError(err)
		checks.False(created)
		checks.Equal(run.ID, again.ID)

		f.enqueue(t)
		lease := f.claim(t, run.ID, "parity-worker-a")
		checks.Equal(run.ID, lease.RunID)
		start := testAttemptStart(&f, run.ID, "e")
		attempt, created, err := f.repo.BeginAttempt(t.Context(), lease.Token, start)
		requirements.NoError(err)
		requirements.True(created)
		replayed, created, err := f.repo.BeginAttempt(t.Context(), lease.Token, start)
		requirements.NoError(err)
		checks.False(created)
		checks.Equal(attempt.ID, replayed.ID)

		requirements.NoError(f.repo.AuthorizeAttemptDispatch(t.Context(), attempt.Token))
		requirements.NoError(f.repo.RecordProviderStarted(t.Context(), attempt.Token, personenrichment.Attempt{
			State: personenrichment.AttemptPending, RequestID: "parity-request", JobID: "parity-job",
			StartedAt: f.now, AdapterVersion: "parity-adapter-v1", SchemaVersion: "parity-wire-v1",
			ProgramFingerprint: strings.Repeat("f", 64),
		}))
		requirements.NoError(f.repo.SchedulePoll(t.Context(), attempt.Token, personenrichment.Result{
			State: personenrichment.ResultPending, RequestID: "parity-request", JobID: "parity-job",
			PollAfter: time.Minute, AdapterVersion: "parity-adapter-v1", SchemaVersion: "parity-wire-v1",
		}))
		err = f.repo.CompleteRun(t.Context(), run.ID, personenrichment.RunCompletion{
			State: "succeeded", CompletedAt: f.now,
		})
		requirements.ErrorIs(err, enrichment.ErrRunNotTerminal)
		running, err := f.repo.ListRunningRuns(t.Context(), personenrichment.RunningRunFilter{Limit: 10})
		requirements.NoError(err)
		requirements.Len(running, 1)
		checks.Equal(run.ID, running[0].ID)

		f.setNow(f.now.Add(time.Minute + time.Nanosecond))
		reclaimed := f.claim(t, run.ID, "parity-worker-b")
		requirements.NotNil(reclaimed.ActiveAttempt)
		checks.Equal(attempt.ID, reclaimed.ActiveAttempt.ID)
		checks.Equal("parity-job", reclaimed.ActiveAttempt.JobID)
		checks.Equal(attempt.ID, reclaimed.Token.AttemptID)
		err = f.repo.MarkTerminal(t.Context(), lease.Token, personenrichment.SafeFailure{
			Class: personenrichment.FailureTerminal, Message: "stale parity worker",
		})
		requirements.ErrorIs(err, ledger.ErrStaleLease)
		requirements.NoError(f.repo.MarkTerminal(t.Context(), reclaimed.Token, personenrichment.SafeFailure{
			Class: personenrichment.FailureTerminal, Message: "synthetic terminal result",
		}))
		requirements.NoError(f.repo.CompleteRun(t.Context(), run.ID, personenrichment.RunCompletion{
			State: "failed", CompletedAt: f.now,
		}))
	})
}
