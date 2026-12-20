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
		t.Skip("PostgreSQL table and row locks are required")
	}
	gate := newPersonFactEmploymentLockOrderGate(personFactEmploymentStageOrganization)
	t.Cleanup(gate.release)
	s := newPersonFactEmploymentPostgresGateStore(t, gate)
	person, target, org := newPersonFactEmploymentLockOrderFixture(t, s, "policy-lock")
	participant, err := s.EnsureParticipant("employment-lock-order-policy-lock@example.invalid", "Lock Order Person", "example.invalid")
	require.NoError(t, err)
	source, err := s.GetOrCreateSource("slack", "policy-lock")
	require.NoError(t, err)
	room, err := s.EnsureConversation(t.Context(), source.ID, "policy-lock", "Policy Lock")
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "policy-lock", conversationpolicy.Full))
	message, err := s.UpsertMessage(&Message{SourceID: source.ID, SourceMessageID: "policy-lock", ConversationID: room, MessageType: "chat", SenderID: sql.NullInt64{Int64: participant, Valid: true}, SentAt: sql.NullTime{Time: time.Now().UTC().Truncate(time.Second), Valid: true}})
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO message_bodies(message_id,body_text) VALUES(?,?)`, message, "I worked at the company.")
	require.NoError(t, err)
	seeds, _, err := s.hydratePersonSweepMessageSet(t.Context(), person, peoplesweep.SourceConversationText, []int64{message}, 0)
	require.NoError(t, err)
	require.Len(t, seeds, 1)
	evidence, err := peoplesweep.PersonFactEvidenceInput(seeds[0])
	require.NoError(t, err)
	claim := personFactProjectionClaim(person, target, `{"organization":{"name":"Lock Order Company","domain":"lock-order.example"},"title":"Engineer"}`, "policy-lock")
	claim.Evidence = []personfacts.EvidenceInput{evidence}
	until := time.Now().UTC().Add(-time.Hour)
	claim.ValidUntil = &until
	input := personFactProjectionInput(person, "policy-lock", []personfacts.ProposedClaim{claim}, nil)
	input.ResolvedAt = time.Now().UTC()
	result, err := s.ApplyPersonFactGenerationContext(t.Context(), input, PersonSweepEvidenceAligner{Store: s})
	require.NoError(t, err)
	require.Empty(t, result.Projections)
	require.NoError(t, s.withTxContext(t.Context(), func(tx *loggedTx) error {
		refs, err := s.loadPersonFactEmploymentOrganizationReferencesTx(t.Context(), tx, person, map[string]struct{}{target.Key: {}})
		require.NoError(t, err)
		require.Len(t, refs, 1)
		assert.Nil(t, refs[0].ID)
		return nil
	}))
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "policy-lock", conversationpolicy.Cold))
	var before int64
	require.NoError(t, s.DB().QueryRowContext(t.Context(), `SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()`).Scan(&before))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	declaredCtx := context.WithValue(ctx, personFactEmploymentLockActorKey{}, personFactEmploymentActorDeclared)
	automaticCtx := context.WithValue(ctx, personFactEmploymentLockActorKey{}, personFactEmploymentActorAutomatic)
	declared := make(chan error, 1)
	go func() {
		_, err := s.AddEmploymentContext(declaredCtx, EmploymentInput{PersonID: person, OrganizationID: org.ID, Title: new("Advisor"), Source: ProvenanceUser, IsPrimary: new(false)})
		declared <- err
	}()
	waitPersonFactEmploymentLockSignal(t, gate.declaredPaused, "declared mutation did not reach organization")
	automatic := make(chan error, 1)
	go func() { automatic <- s.RefreshConversationPolicyPeopleContext(automaticCtx) }()
	waitPersonFactEmploymentLockSignal(t, gate.automaticTable, "policy refresh did not reach the organization table lock")
	require.Eventually(t, func() bool {
		var waiting bool
		return s.DB().QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE relation = 'organizations'::regclass AND mode = 'ExclusiveLock' AND NOT granted)`).Scan(&waiting) == nil && waiting
	}, 5*time.Second, 10*time.Millisecond)
	gate.release()
	first := waitPersonFactEmploymentLockStage(t, gate.automaticFirst)
	require.NoError(t, waitPersonFactEmploymentLockResult(t, declared, "declared mutation"))
	require.NoError(t, waitPersonFactEmploymentLockResult(t, automatic, "policy refresh"))
	assert.Equal(t, personFactEmploymentStagePerson, first)
	var after int64
	require.NoError(t, s.DB().QueryRowContext(t.Context(), `SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()`).Scan(&after))
	assert.Equal(t, before, after)
}
