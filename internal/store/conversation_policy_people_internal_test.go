package store

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
)

func policyFactFixture(t *testing.T) (*Store, int64, int64, int64, personfacts.ProposedClaim) {
	t.Helper()
	return policyFactFixtureFor(t, AttributeSlugPrimaryChannel, `"chat"`, nil)
}

// policyFactFixtureFor projects one fact for the target from a Full room's
// message. A non-nil policy replaces the default generation policy.
func policyFactFixtureFor(t *testing.T, slug, value string, policy *personfacts.PolicyContext) (*Store, int64, int64, int64, personfacts.ProposedClaim) {
	t.Helper()
	s, person, _ := newPersonFactProjectionStore(t)
	pid, err := s.EnsureParticipant("policy@example.test", "Policy Person", "example.test")
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO person_participants(person_id,participant_id) VALUES(?,?)`, person, pid)
	require.NoError(t, err)
	source, err := s.GetOrCreateSource("slack", "policy-facts")
	require.NoError(t, err)
	room, err := s.EnsureConversation(t.Context(), source.ID, "policy-room", "Policy Room")
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "policy-room", conversationpolicy.Full))
	id, err := s.UpsertMessage(&Message{SourceID: source.ID, SourceMessageID: "fact-message", ConversationID: room, MessageType: "chat", SenderID: sql.NullInt64{Int64: pid, Valid: true}, SentAt: sql.NullTime{Time: time.Now().UTC().Truncate(time.Second), Valid: true}})
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO message_bodies(message_id,body_text) VALUES(?,?)`, id, "I prefer chat for project discussions.")
	require.NoError(t, err)
	seeds, _, err := s.hydratePersonSweepMessageSet(t.Context(), person, peoplesweep.SourceConversationText, []int64{id}, 0)
	require.NoError(t, err)
	require.Len(t, seeds, 1)
	evidence, err := peoplesweep.PersonFactEvidenceInput(seeds[0])
	require.NoError(t, err)
	alignment, err := (PersonSweepEvidenceAligner{Store: s}).Align(t.Context(), evidence)
	require.NoError(t, err)
	require.True(t, alignment.Accepted, "%+v", alignment.Failure)
	claim := personFactProjectionClaim(person, projectionTargetBySlug(t, s, slug), value, "policy")
	claim.Evidence = []personfacts.EvidenceInput{evidence}
	input := personFactProjectionInput(person, "policy-initial", []personfacts.ProposedClaim{claim}, nil)
	input.ResolvedAt = time.Now().UTC()
	if policy != nil {
		input.Policy = *policy
	}
	result, err := s.ApplyPersonFactGenerationContext(t.Context(), input, PersonSweepEvidenceAligner{Store: s})
	require.NoError(t, err)
	require.NotEmpty(t, result.Projections)
	return s, person, source.ID, id, claim
}
func policyFactValues(t *testing.T, s *Store, person int64) []PersonAttributeValue {
	t.Helper()
	values, err := s.ListPersonAttributeValuesContext(t.Context(), person, PersonAttributeQuery{DefinitionSlug: AttributeSlugPrimaryChannel})
	require.NoError(t, err)
	return values
}
func TestConversationPolicyPeopleMixedEvidenceRetraction(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, person, source, _, _ := policyFactFixture(t)
	requirements.NotEmpty(policyFactValues(t, s, person))
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assertions.Empty(policyFactValues(t, s, person))
}
func TestConversationPolicyPeoplePromotionReplaysEvidence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, person, source, _, _ := policyFactFixture(t)
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assertions.Empty(policyFactValues(t, s, person))
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Full))
	assertions.Len(policyFactValues(t, s, person), 1)
}
func TestConversationPolicyPromotionDoesNotResurrectDeletedEvidence(t *testing.T) {
	for _, reason := range []personfacts.EvidenceStatusReason{personfacts.EvidenceStatusSourceDeleted, personfacts.EvidenceStatusSourceEdited, personfacts.EvidenceStatusScopeUnlinked, personfacts.EvidenceStatusIdentityReassigned} {
		t.Run(string(reason), func(t *testing.T) {
			requirements := require.New(t)

			s, person, source, _, _ := policyFactFixture(t)
			requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
			evidence, err := s.ListPersonFactEvidenceContext(t.Context(), person, personfacts.EvidenceFilter{})
			requirements.NoError(err)
			requirements.Len(evidence, 1)
			input := personFactProjectionInput(person, "withdrawal", nil, []personfacts.EvidenceStatusChange{{EvidenceKey: evidence[0].Key, SourceVersion: evidence[0].Input.SourceVersion, Reason: reason, Supported: false}})
			input.ResolvedAt = time.Now().UTC()
			_, err = s.ApplyPersonFactGenerationContext(t.Context(), input, nil)
			requirements.NoError(err)
			requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Full))
			assert.Empty(t, policyFactValues(t, s, person))
		})
	}
}
func TestConversationPolicyReimportCannotReactivateColdEvidence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, person, source, _, _ := policyFactFixture(t)
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	evidence, err := s.ListPersonFactEvidenceContext(t.Context(), person, personfacts.EvidenceFilter{})
	requirements.NoError(err)
	requirements.Len(evidence, 1)
	before, err := s.LoadPersonSemanticDocumentContext(t.Context(), person)
	requirements.NoError(err)
	input := personFactProjectionInput(person, "reimport", nil, []personfacts.EvidenceStatusChange{{EvidenceKey: evidence[0].Key, SourceVersion: evidence[0].Input.SourceVersion, Reason: personfacts.EvidenceStatusSourceReimported, Supported: true}})
	input.ResolvedAt = time.Now().UTC()
	_, err = s.ApplyPersonFactGenerationContext(t.Context(), input, nil)
	requirements.NoError(err)
	assertions.Empty(policyFactValues(t, s, person))
	after, err := s.LoadPersonSemanticDocumentContext(t.Context(), person)
	requirements.NoError(err)
	assertions.Equal(before.Revision, after.Revision, "ineligible reimport does not change eligible person inputs")
	counts := personFactProjectionCounts(t, s)
	_, err = s.ApplyPersonFactGenerationContext(t.Context(), input, nil)
	requirements.NoError(err)
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assertions.Equal(counts, personFactProjectionCounts(t, s), "replayed generation and unchanged tier append no events")
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Full))
	assertions.Len(policyFactValues(t, s, person), 1)
}

func TestConversationPolicyPeopleEmploymentFollowsTier(t *testing.T) {
	s, person, source, _, _ := policyFactFixtureFor(t, "employment", `{"organization":{"name":"Policy Company","domain":"policy.example"},"title":"Engineer"}`, nil)
	jobs := func() []Employment {
		t.Helper()
		rows, err := s.ListEmploymentsContext(t.Context(), EmploymentFilter{PersonID: person})
		require.NoError(t, err)
		return rows
	}
	require.Len(t, jobs(), 1)
	require.NoError(t, setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assert.Empty(t, jobs())
	require.NoError(t, setPolicyTier(t, s, source, "policy-room", conversationpolicy.Full))
	current := jobs()
	require.Len(t, current, 1)
	assert.True(t, current[0].IsCurrent)
}

func TestConversationPolicyPeoplePreservesContactsAndManualDecisions(t *testing.T) {
	s, person, source, _, claim := policyFactFixture(t)
	independent := personFactProjectionClaim(person, claim.Target, `"chat"`, "independent-public-contact")
	input := personFactProjectionInput(person, "independent", []personfacts.ProposedClaim{independent}, nil)
	input.ResolvedAt = time.Now().UTC()
	_, err := s.ApplyPersonFactGenerationContext(t.Context(), input, nil)
	require.NoError(t, err)
	require.NoError(t, setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assert.Len(t, policyFactValues(t, s, person), 1)
}

func TestConversationPolicyPeoplePreservesPinnedDecision(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, person, source, _, claim := policyFactFixture(t)
	_, err := s.SetPersonFactPinContext(t.Context(), person, personfacts.TargetRef{Kind: claim.Target.Kind, Key: claim.Target.Key, Revision: claim.Target.Revision}, true, "synthetic-user")
	requirements.NoError(err)
	before, err := s.ListPersonFactPinsContext(t.Context(), person)
	requirements.NoError(err)
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assertions.Len(policyFactValues(t, s, person), 1)
	after, err := s.ListPersonFactPinsContext(t.Context(), person)
	requirements.NoError(err)
	assertions.Equal(before, after)
}

func TestConversationPolicyPeopleUntrackedProjectionRetracts(t *testing.T) {
	s, person, source, _, _ := policyFactFixture(t)
	_, err := s.SetPersonTrackingContext(t.Context(), person, false)
	require.NoError(t, err)
	require.NoError(t, setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assert.Empty(t, policyFactValues(t, s, person))
}

func TestConversationPolicyPeoplePreservesIndependentFullEvidence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, person, source, message, claim := policyFactFixture(t)
	room, err := s.EnsureConversation(t.Context(), source, "independent-full", "Independent Full")
	requirements.NoError(err)
	requirements.NoError(setPolicyTier(t, s, source, "independent-full", conversationpolicy.Full))
	var sender int64
	requirements.NoError(s.db.QueryRow(`SELECT sender_id FROM messages WHERE id=?`, message).Scan(&sender))
	id, err := s.UpsertMessage(&Message{SourceID: source, SourceMessageID: "independent-message", ConversationID: room, MessageType: "chat", SenderID: sql.NullInt64{Int64: sender, Valid: true}, SentAt: sql.NullTime{Time: time.Now().UTC().Truncate(time.Second), Valid: true}})
	requirements.NoError(err)
	_, err = s.db.Exec(`INSERT INTO message_bodies(message_id,body_text) VALUES(?,?)`, id, "I prefer chat independently.")
	requirements.NoError(err)
	seeds, _, err := s.hydratePersonSweepMessageSet(t.Context(), person, peoplesweep.SourceConversationText, []int64{id}, 0)
	requirements.NoError(err)
	requirements.Len(seeds, 1)
	evidence, err := peoplesweep.PersonFactEvidenceInput(seeds[0])
	requirements.NoError(err)
	claim.Evidence = []personfacts.EvidenceInput{evidence}
	input := personFactProjectionInput(person, "independent-full", []personfacts.ProposedClaim{claim}, nil)
	input.ResolvedAt = time.Now().UTC()
	_, err = s.ApplyPersonFactGenerationContext(t.Context(), input, PersonSweepEvidenceAligner{Store: s})
	requirements.NoError(err)
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assertions.Len(policyFactValues(t, s, person), 1)
	requirements.NoError(setPolicyTier(t, s, source, "independent-full", conversationpolicy.Cold))
	assertions.Empty(policyFactValues(t, s, person))
}

func TestConversationPolicyPeopleEmploymentPreservesIndependentFullEvidence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, person, source, message, claim := policyFactFixtureFor(t, "employment", `{"organization":{"name":"Independent Company","domain":"independent.example"},"title":"Engineer"}`, nil)
	room, err := s.EnsureConversation(t.Context(), source, "independent-full", "Independent Full")
	requirements.NoError(err)
	requirements.NoError(setPolicyTier(t, s, source, "independent-full", conversationpolicy.Full))
	var sender int64
	requirements.NoError(s.db.QueryRow(`SELECT sender_id FROM messages WHERE id=?`, message).Scan(&sender))
	id, err := s.UpsertMessage(&Message{SourceID: source, SourceMessageID: "independent-message", ConversationID: room, MessageType: "chat", SenderID: sql.NullInt64{Int64: sender, Valid: true}, SentAt: sql.NullTime{Time: time.Now().UTC().Truncate(time.Second), Valid: true}})
	requirements.NoError(err)
	_, err = s.db.Exec(`INSERT INTO message_bodies(message_id,body_text) VALUES(?,?)`, id, "I work independently.")
	requirements.NoError(err)
	seeds, _, err := s.hydratePersonSweepMessageSet(t.Context(), person, peoplesweep.SourceConversationText, []int64{id}, 0)
	requirements.NoError(err)
	requirements.Len(seeds, 1)
	evidence, err := peoplesweep.PersonFactEvidenceInput(seeds[0])
	requirements.NoError(err)
	claim.Evidence = []personfacts.EvidenceInput{evidence}
	input := personFactProjectionInput(person, "independent-full", []personfacts.ProposedClaim{claim}, nil)
	input.ResolvedAt = time.Now().UTC()
	_, err = s.ApplyPersonFactGenerationContext(t.Context(), input, PersonSweepEvidenceAligner{Store: s})
	requirements.NoError(err)
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	jobs, err := s.ListEmploymentsContext(t.Context(), EmploymentFilter{PersonID: person})
	requirements.NoError(err)
	assertions.Len(jobs, 1)
	requirements.NoError(setPolicyTier(t, s, source, "independent-full", conversationpolicy.Cold))
	jobs, err = s.ListEmploymentsContext(t.Context(), EmploymentFilter{PersonID: person})
	requirements.NoError(err)
	assertions.Empty(jobs)
}

// A sensitive fact keeps its run's permission when its room changes tier.
// The ledger does not store that permission, so the rebuild recovers it from
// the sweep profile; without it the Cold room's value would stay projected.
func TestConversationPolicyPeopleSensitiveFactFollowsTier(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	fingerprint := strings.Repeat("c", 64)
	s, person, source, _, _ := policyFactFixtureFor(t, AttributeSlugReligion, `"Buddhist"`,
		&personfacts.PolicyContext{AllowSensitive: true, ProviderPolicyFingerprint: fingerprint})
	_, err := s.db.Exec(`INSERT INTO person_inference_profiles (fingerprint, provider_kind, endpoint, model, api_key_env,
		retention_posture, training_posture, allowed_sources, source_since, allow_sensitive, policy_json)
		VALUES (?, 'openai_chat', 'https://api.example.test/v1', 'model', 'TEST_KEY', 'zero_retention', 'no_training', '[]', '2025-01-01', TRUE, '{}')`, fingerprint)
	requirements.NoError(err)
	values := func() []PersonAttributeValue {
		t.Helper()
		current, err := s.ListPersonAttributeValuesContext(t.Context(), person, PersonAttributeQuery{DefinitionSlug: AttributeSlugReligion})
		requirements.NoError(err)
		return current
	}
	requirements.NotEmpty(values())
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Cold))
	assertions.Empty(values(), "the Cold room's sensitive value is withdrawn")
	requirements.NoError(setPolicyTier(t, s, source, "policy-room", conversationpolicy.Full))
	assertions.NotEmpty(values(), "promotion restores the permitted value")
}

// setPolicyTier changes a room's tier and runs the people rebuild that the
// post-commit policy cleanup runs after a tier change.
func setPolicyTier(t *testing.T, s *Store, source int64, key string, tier conversationpolicy.Tier) error {
	t.Helper()
	if err := s.SetConversationPolicyOverride(t.Context(), source, key, tier); err != nil {
		return err
	}
	return s.RefreshConversationPolicyPeopleContext(t.Context())
}

func TestConversationPolicyPeopleEmploymentLockOrderPostgres(t *testing.T) {
	if !IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		t.Skip("PostgreSQL locks are required")
	}
	s, person, source, _, _ := policyFactFixtureFor(t, "employment", `{"organization":{"name":"Lock Company","domain":"lock.example"},"title":"Engineer"}`, nil)
	evidence, err := s.ListPersonFactEvidenceContext(t.Context(), person, personfacts.EvidenceFilter{})
	require.NoError(t, err)
	require.Len(t, evidence, 1)
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source, "policy-room", conversationpolicy.Cold))
	var before int64
	require.NoError(t, s.DB().QueryRowContext(t.Context(), `SELECT deadlocks FROM pg_stat_database WHERE datname=current_database()`).Scan(&before))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	start := make(chan struct{})
	done := make(chan error, 2)
	go func() {
		<-start
		done <- s.RefreshConversationPolicyPeopleContext(ctx)
	}()
	go func() {
		<-start
		input := personFactProjectionInput(person, "concurrent-status", nil, []personfacts.EvidenceStatusChange{{EvidenceKey: evidence[0].Key, SourceVersion: evidence[0].Input.SourceVersion, Supported: false, Reason: personfacts.EvidenceStatusSourceDeleted}})
		input.ResolvedAt = time.Now().UTC()
		_, err := s.ApplyPersonFactGenerationContext(ctx, input, nil)
		done <- err
	}()
	close(start)
	for range 2 {
		require.NoError(t, waitPersonFactEmploymentLockResult(t, done, "concurrent fact refresh"))
	}
	var after int64
	require.NoError(t, s.DB().QueryRowContext(t.Context(), `SELECT deadlocks FROM pg_stat_database WHERE datname=current_database()`).Scan(&after))
	assert.Equal(t, before, after)
}

func TestPersonFactEmploymentSourceRemovalRefresh(t *testing.T) {
	for _, serialized := range []bool{false, true} {
		name := "ordinary"
		if serialized {
			name = "serialized"
		}
		t.Run(name, func(t *testing.T) {
			s, person, source, _, _ := policyFactFixtureFor(t, "employment", `{"organization":{"name":"Source Company","domain":"source.example"},"title":"Engineer"}`, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if serialized {
				_, _, err := s.RemoveSourceSerialized(ctx, source)
				require.NoError(t, err)
			} else {
				require.NoError(t, s.RemoveSource(source))
			}
			jobs, err := s.ListEmploymentsContext(ctx, EmploymentFilter{PersonID: person})
			require.NoError(t, err)
			assert.Empty(t, jobs)
		})
	}
}

func TestConversationPolicyPeopleAttributeSourceRemoval(t *testing.T) {
	s, person, source, _, _ := policyFactFixture(t)
	require.NotEmpty(t, policyFactValues(t, s, person))
	require.NoError(t, s.RemoveSource(source))
	assert.Empty(t, policyFactValues(t, s, person))
}

func TestPersonFactEmploymentSourceRemovalPreservesIndependentEvidence(t *testing.T) {
	for _, serialized := range []bool{false, true} {
		name := "ordinary"
		if serialized {
			name = "serialized"
		}
		t.Run(name, func(t *testing.T) {
			s, person, first, message, claim := policyFactFixtureFor(t, "employment", `{"organization":{"name":"Shared Company","domain":"shared.example"},"title":"Engineer"}`, nil)
			second, err := s.GetOrCreateSource("slack", "second-source")
			require.NoError(t, err)
			room, err := s.EnsureConversation(t.Context(), second.ID, "second-room", "Second Room")
			require.NoError(t, err)
			require.NoError(t, s.SetConversationPolicyOverride(t.Context(), second.ID, "second-room", conversationpolicy.Full))
			var sender int64
			require.NoError(t, s.db.QueryRow(`SELECT sender_id FROM messages WHERE id=?`, message).Scan(&sender))
			id, err := s.UpsertMessage(&Message{SourceID: second.ID, SourceMessageID: "second-message", ConversationID: room, MessageType: "chat", SenderID: sql.NullInt64{Int64: sender, Valid: true}, SentAt: sql.NullTime{Time: time.Now().UTC().Truncate(time.Second), Valid: true}})
			require.NoError(t, err)
			_, err = s.db.Exec(`INSERT INTO message_bodies(message_id,body_text) VALUES(?,?)`, id, "I work at Shared Company.")
			require.NoError(t, err)
			seeds, _, err := s.hydratePersonSweepMessageSet(t.Context(), person, peoplesweep.SourceConversationText, []int64{id}, 0)
			require.NoError(t, err)
			require.Len(t, seeds, 1)
			evidence, err := peoplesweep.PersonFactEvidenceInput(seeds[0])
			require.NoError(t, err)
			claim.Evidence = []personfacts.EvidenceInput{evidence}
			input := personFactProjectionInput(person, "second-source", []personfacts.ProposedClaim{claim}, nil)
			input.ResolvedAt = time.Now().UTC()
			_, err = s.ApplyPersonFactGenerationContext(t.Context(), input, PersonSweepEvidenceAligner{Store: s})
			require.NoError(t, err)
			remove := func(id int64) {
				t.Helper()
				if serialized {
					_, _, err := s.RemoveSourceSerialized(t.Context(), id)
					require.NoError(t, err)
				} else {
					require.NoError(t, s.RemoveSource(id))
				}
			}
			remove(first)
			jobs, err := s.ListEmploymentsContext(t.Context(), EmploymentFilter{PersonID: person})
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			remove(second.ID)
			jobs, err = s.ListEmploymentsContext(t.Context(), EmploymentFilter{PersonID: person})
			require.NoError(t, err)
			assert.Empty(t, jobs)
		})
	}
}

func TestConversationPolicyPeopleAttributeSourceRemovalPreservesIndependentEvidence(t *testing.T) {
	for _, serialized := range []bool{false, true} {
		name := "ordinary"
		if serialized {
			name = "serialized"
		}
		t.Run(name, func(t *testing.T) {
			s, person, first, message, claim := policyFactFixture(t)
			second, err := s.GetOrCreateSource("slack", "second-source")
			require.NoError(t, err)
			room, err := s.EnsureConversation(t.Context(), second.ID, "second-room", "Second Room")
			require.NoError(t, err)
			require.NoError(t, s.SetConversationPolicyOverride(t.Context(), second.ID, "second-room", conversationpolicy.Full))
			var sender int64
			require.NoError(t, s.db.QueryRow(`SELECT sender_id FROM messages WHERE id=?`, message).Scan(&sender))
			id, err := s.UpsertMessage(&Message{SourceID: second.ID, SourceMessageID: "second-message", ConversationID: room, MessageType: "chat", SenderID: sql.NullInt64{Int64: sender, Valid: true}, SentAt: sql.NullTime{Time: time.Now().UTC().Truncate(time.Second), Valid: true}})
			require.NoError(t, err)
			_, err = s.db.Exec(`INSERT INTO message_bodies(message_id,body_text) VALUES(?,?)`, id, "I work at Shared Company.")
			require.NoError(t, err)
			seeds, _, err := s.hydratePersonSweepMessageSet(t.Context(), person, peoplesweep.SourceConversationText, []int64{id}, 0)
			require.NoError(t, err)
			require.Len(t, seeds, 1)
			evidence, err := peoplesweep.PersonFactEvidenceInput(seeds[0])
			require.NoError(t, err)
			claim.Evidence = []personfacts.EvidenceInput{evidence}
			input := personFactProjectionInput(person, "second-source", []personfacts.ProposedClaim{claim}, nil)
			input.ResolvedAt = time.Now().UTC()
			_, err = s.ApplyPersonFactGenerationContext(t.Context(), input, PersonSweepEvidenceAligner{Store: s})
			require.NoError(t, err)
			remove := func(id int64) {
				t.Helper()
				if serialized {
					_, _, err := s.RemoveSourceSerialized(t.Context(), id)
					require.NoError(t, err)
				} else {
					require.NoError(t, s.RemoveSource(id))
				}
			}
			remove(first)
			require.Len(t, policyFactValues(t, s, person), 1)
			remove(second.ID)
			assert.Empty(t, policyFactValues(t, s, person))
		})
	}
}

func TestPersonFactEmploymentSourceRemovalRefreshesAlreadyErasedEvidence(t *testing.T) {
	s, person, _, message, _ := policyFactFixtureFor(t, "employment", `{"organization":{"name":"Erased Company","domain":"erased.example"},"title":"Engineer"}`, nil)
	_, err := s.db.Exec(`DELETE FROM messages WHERE id=?`, message)
	require.NoError(t, err)
	require.NoError(t, s.withTxContext(t.Context(), func(tx *loggedTx) error {
		return s.eraseDeletedMessageEvidence(t.Context(), tx.callerTransaction())
	}))
	other, err := s.GetOrCreateSource("slack", "unrelated-source")
	require.NoError(t, err)
	require.NoError(t, s.RemoveSource(other.ID))
	jobs, err := s.ListEmploymentsContext(t.Context(), EmploymentFilter{PersonID: person})
	require.NoError(t, err)
	assert.Empty(t, jobs)
}

func TestConversationPolicyPeopleMergedSourceEvidenceEligibility(t *testing.T) {
	s, _, from, message, claim := policyFactFixture(t)
	into, err := s.GetOrCreateSource("slack", "policy-merged")
	require.NoError(t, err)
	_, err = s.EnsureConversation(t.Context(), into.ID, "policy-room", "Policy Room")
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), into.ID, "policy-room", conversationpolicy.Full))
	_, err = s.MergeSourcesContext(t.Context(), MergeSourcesRequest{FromSourceID: from, IntoSourceID: into.ID})
	require.NoError(t, err)
	var roomKey string
	require.NoError(t, s.db.QueryRow(`SELECT c.source_conversation_id FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE m.id=?`, message).Scan(&roomKey))
	for _, tc := range []struct {
		tier conversationpolicy.Tier
		want bool
	}{{conversationpolicy.Cold, false}, {conversationpolicy.Full, true}} {
		require.NoError(t, s.SetConversationPolicyOverride(t.Context(), into.ID, roomKey, tc.tier))
		require.NoError(t, s.withTxContext(t.Context(), func(tx *loggedTx) error {
			eligible, err := s.personFactConversationEligibleTx(t.Context(), tx, claim.Evidence[0])
			require.NoError(t, err)
			assert.Equal(t, tc.want, eligible)
			return nil
		}))
	}
}

func TestPersonFactEmploymentSourceRemovalPreservesPinnedAndFailed(t *testing.T) {
	for _, mode := range []string{"pinned", "failed"} {
		t.Run(mode, func(t *testing.T) {
			s, person, source, _, claim := policyFactFixtureFor(t, "employment", `{"organization":{"name":"Protected Company","domain":"protected.example"},"title":"Engineer"}`, nil)
			if mode == "pinned" {
				_, err := s.SetPersonFactPinContext(t.Context(), person, personfacts.TargetRef{Kind: claim.Target.Kind, Key: claim.Target.Key, Revision: claim.Target.Revision}, true, "test")
				require.NoError(t, err)
				require.NoError(t, s.RemoveSource(source))
			} else {
				require.Error(t, s.RemoveSource(-1))
			}
			jobs, err := s.ListEmploymentsContext(t.Context(), EmploymentFilter{PersonID: person})
			require.NoError(t, err)
			require.Len(t, jobs, 1)
		})
	}
}

func TestPersonFactEmploymentSourceRemovalReusedMessageID(t *testing.T) {
	if IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		t.Skip("SQLite row ID reuse")
	}
	s, person, source, message, _ := policyFactFixtureFor(t, "employment", `{"organization":{"name":"Reused Company","domain":"reused.example"},"title":"Engineer"}`, nil)
	_, err := s.db.Exec(`DELETE FROM messages WHERE id=?`, message)
	require.NoError(t, err)
	other, err := s.GetOrCreateSource("slack", "reused-source")
	require.NoError(t, err)
	room, err := s.EnsureConversation(t.Context(), other.ID, "reused-room", "Reused Room")
	require.NoError(t, err)
	replacement, err := s.UpsertMessage(&Message{SourceID: other.ID, SourceMessageID: "replacement", ConversationID: room, MessageType: "chat"})
	require.NoError(t, err)
	require.Equal(t, message, replacement)
	require.NoError(t, s.RemoveSource(source))
	jobs, err := s.ListEmploymentsContext(t.Context(), EmploymentFilter{PersonID: person})
	require.NoError(t, err)
	assert.Empty(t, jobs)
}

func TestPersonFactEmploymentSourceRemovalKeepsDeclaredJob(t *testing.T) {
	s, person, source, _, _ := policyFactFixtureFor(t, "employment", `{"organization":{"name":"Inferred Company","domain":"inferred.example"},"title":"Engineer"}`, nil)
	org := createPersonFactOrganization(t, s, "Declared Company", "declared.example")
	job, err := s.AddEmploymentContext(t.Context(), EmploymentInput{PersonID: person, OrganizationID: org.ID, Title: new("Advisor"), Source: ProvenanceUser})
	require.NoError(t, err)
	require.NoError(t, s.RemoveSource(source))
	_, err = s.GetEmploymentContext(t.Context(), job.ID)
	require.NoError(t, err)
}
