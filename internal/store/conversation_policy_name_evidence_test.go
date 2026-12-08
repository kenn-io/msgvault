package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// Name authority comes from the captured message envelope, not room membership.
func policyNameEnvelope(t *testing.T, s *store.Store, source, room int64, key string, participants []int64, names []string) {
	t.Helper()
	message, err := s.UpsertMessage(&store.Message{SourceID: source, ConversationID: room, SourceMessageID: key, MessageType: "chat"})
	require.NoError(t, err)
	require.NoError(t, s.ReplaceMessageRecipients(message, "to", participants, names))
}

func TestConversationPolicyNameEvidencePreservesExactValueAndUnicode(t *testing.T) {
	for _, drift := range []bool{false, true} {
		name := "unicode-case-fold"
		if drift {
			name = "persisted-detail-drift"
		}
		t.Run(name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			ctx := t.Context()
			s := testutil.NewTestStore(t)
			s.DB().SetMaxOpenConns(1)
			source, err := s.GetOrCreateSource("beeper", "name-value-authority")
			requirements.NoError(err)
			original, err := s.EnsureConversation(t.Context(), source.ID, "original", "Original names")
			requirements.NoError(err)
			alternate, err := s.EnsureConversation(t.Context(), source.ID, "alternate", "Alternate support")
			requirements.NoError(err)
			requirements.NoError(s.SetConversationPolicyOverride(ctx, source.ID, "original", conversationpolicy.Full))
			requirements.NoError(s.SetConversationPolicyOverride(ctx, source.ID, "alternate", conversationpolicy.Full))
			left, err := s.EnsureParticipantByIdentifier("beeper", "value-left", "Åda Example")
			requirements.NoError(err)
			right, err := s.EnsureParticipantByIdentifier("beeper", "value-right", "åDA EXAMPLE")
			requirements.NoError(err)
			ids := []int64{left, right}
			policyNameEnvelope(t, s, source.ID, original, "original-name", ids, []string{"Åda Example", "åDA EXAMPLE"})
			alternateNames := []string{"Åda Example", "åDA EXAMPLE"}
			if drift {
				alternateNames = []string{"New Example", "New Example"}
			}
			policyNameEnvelope(t, s, source.ID, alternate, "alternate-name", ids, alternateNames)
			var origin int64
			for _, id := range ids {
				observation, err := s.RecordContactObservationContext(ctx, id, store.ParticipantContactObservationInput{SourceID: &source.ID, ConversationID: &alternate, AddressKind: store.ContactAddressEmail, OriginalValue: "shared@example.test", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation}})
				requirements.NoError(err)
				origin = observation.Observation.Envelope.ID
			}
			candidate, _, err := s.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{LeftKind: store.IdentityMatchParticipant, LeftID: left, RightKind: store.IdentityMatchParticipant, RightID: right, Basis: store.IdentityMatchDisplayName, State: store.IdentityMatchStateCandidate, Source: store.ProvenanceUser})
			requirements.NoError(err)
			revision, err := s.ConversationPolicyRevision(ctx)
			requirements.NoError(err)
			automatic, err := s.AddIdentityMatchEvidenceContext(ctx, candidate.ID, store.IdentityMatchEvidenceInput{EvidenceKind: "display_name", Detail: new("Åda Example"), Source: store.ProvenanceArchiveObservation, SourceID: &source.ID, Admission: &store.IdentityMatchEvidenceAdmission{PolicyRevision: revision, ObservationID: origin}})
			requirements.NoError(err)
			manual, err := s.AddIdentityMatchEvidenceContext(ctx, candidate.ID, store.IdentityMatchEvidenceInput{EvidenceKind: "display_name", Detail: new("Åda Example"), Source: store.ProvenanceUser})
			requirements.NoError(err)
			if drift {
				_, err := s.DB().ExecContext(ctx, s.Rebind(`UPDATE participants SET display_name=? WHERE id IN (?,?)`), "New Example", left, right)
				requirements.NoError(err)
			}
			requirements.NoError(s.SetConversationPolicyOverride(ctx, source.ID, "original", conversationpolicy.Cold))
			kept, err := s.GetIdentityMatchCandidateContext(ctx, candidate.ID)
			requirements.NoError(err)
			byID := map[int64]store.IdentityMatchEvidence{}
			for _, evidence := range kept.Evidence {
				byID[evidence.ID] = evidence
			}
			_, automaticKept := byID[automatic.ID]
			assertions.Equal(!drift, automaticKept)
			requirements.Contains(byID, manual.ID)
			requirements.NotNil(byID[manual.ID].Detail)
			assertions.Equal("Åda Example", *byID[manual.ID].Detail)
		})
	}
}

// Withdrawing the only envelope behind generated name evidence must keep the
// review page readable and must retire tokens issued while the name was shown.
func TestConversationPolicyNameWithdrawalRetiresReviewToken(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	ctx := t.Context()
	s := testutil.NewTestStore(t)
	source, err := s.GetOrCreateSource("beeper", "name-withdrawal-token")
	requirements.NoError(err)
	room, err := s.EnsureConversation(t.Context(), source.ID, "room", "Only name support")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(ctx, source.ID, "room", conversationpolicy.Full))
	left, err := s.EnsureParticipantByIdentifier("beeper", "withdraw-left", "Rae Example")
	requirements.NoError(err)
	right, err := s.EnsureParticipantByIdentifier("beeper", "withdraw-right", "Rae Example")
	requirements.NoError(err)
	ids := []int64{left, right}
	policyNameEnvelope(t, s, source.ID, room, "name", ids, []string{"Rae Example", "Rae Example"})
	var origin int64
	for _, id := range ids {
		observation, err := s.RecordContactObservationContext(ctx, id, store.ParticipantContactObservationInput{SourceID: &source.ID, ConversationID: &room, AddressKind: store.ContactAddressEmail, OriginalValue: "rae@example.test", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation}})
		requirements.NoError(err)
		origin = observation.Observation.Envelope.ID
	}
	candidate, _, err := s.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{LeftKind: store.IdentityMatchParticipant, LeftID: left, RightKind: store.IdentityMatchParticipant, RightID: right, Basis: store.IdentityMatchDisplayName, State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation})
	requirements.NoError(err)
	revision, err := s.ConversationPolicyRevision(ctx)
	requirements.NoError(err)
	_, err = s.AddIdentityMatchEvidenceContext(ctx, candidate.ID, store.IdentityMatchEvidenceInput{EvidenceKind: "display_name", Detail: new("Rae Example"), Source: store.ProvenanceArchiveObservation, SourceID: &source.ID, Admission: &store.IdentityMatchEvidenceAdmission{PolicyRevision: revision, ObservationID: origin}})
	requirements.NoError(err)

	reviewToken := func() string {
		t.Helper()
		listed, err := s.ListIdentityMatchReviewsContext(ctx, nil, 10, 0)
		requirements.NoError(err)
		for _, item := range listed {
			if item.ID == candidate.ID {
				return item.ReviewToken
			}
		}
		requirements.FailNow("candidate missing from review page")
		return ""
	}
	shown := reviewToken()
	requirements.NotEmpty(shown)

	policyNameEnvelope(t, s, source.ID, room, "name", ids, []string{"Other Example", "Other Example"})
	withdrawn := reviewToken()
	assertions.NotEqual(shown, withdrawn)
	single, err := s.GetIdentityMatchCandidateContext(ctx, candidate.ID)
	requirements.NoError(err)
	assertions.Empty(single.Evidence)

	_, _, err = s.DecideIdentityMatchReviewedContext(ctx, candidate.ID, shown, store.IdentityMatchStateAccepted, nil)
	requirements.ErrorIs(err, store.ErrIdentityMatchReviewStale)
}

// A new observation re-checks only the matches that involve its participant.
// Unrelated stale rows wait for an archive-wide pass such as a policy change.
func TestConversationPolicyObservationRechecksOnlyAffectedNameEvidence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	ctx := t.Context()
	s := testutil.NewTestStore(t)
	source, err := s.GetOrCreateSource("beeper", "scoped-name-check")
	requirements.NoError(err)
	room, err := s.EnsureConversation(ctx, source.ID, "room", "Names")
	requirements.NoError(err)
	other, err := s.EnsureConversation(ctx, source.ID, "other", "Later sighting")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(ctx, source.ID, "room", conversationpolicy.Full))
	requirements.NoError(s.SetConversationPolicyOverride(ctx, source.ID, "other", conversationpolicy.Full))

	type pair struct {
		ids      []int64
		evidence int64
	}
	makePair := func(prefix, name string) pair {
		t.Helper()
		var ids []int64
		var origin int64
		for _, side := range []string{"left", "right"} {
			id, err := s.EnsureParticipantByIdentifier("beeper", prefix+"-"+side, name)
			requirements.NoError(err)
			ids = append(ids, id)
		}
		policyNameEnvelope(t, s, source.ID, room, prefix+"-names", ids, []string{name, name})
		for _, id := range ids {
			observation, err := s.RecordContactObservationContext(ctx, id, store.ParticipantContactObservationInput{SourceID: &source.ID, ConversationID: &room, AddressKind: store.ContactAddressEmail, OriginalValue: prefix + "@example.test", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation}})
			requirements.NoError(err)
			origin = observation.Observation.Envelope.ID
		}
		candidate, _, err := s.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{LeftKind: store.IdentityMatchParticipant, LeftID: ids[0], RightKind: store.IdentityMatchParticipant, RightID: ids[1], Basis: store.IdentityMatchDisplayName, State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation})
		requirements.NoError(err)
		revision, err := s.ConversationPolicyRevision(ctx)
		requirements.NoError(err)
		evidence, err := s.AddIdentityMatchEvidenceContext(ctx, candidate.ID, store.IdentityMatchEvidenceInput{EvidenceKind: "display_name", Detail: new(name), Source: store.ProvenanceArchiveObservation, SourceID: &source.ID, Admission: &store.IdentityMatchEvidenceAdmission{PolicyRevision: revision, ObservationID: origin}})
		requirements.NoError(err)
		return pair{ids: ids, evidence: evidence.ID}
	}
	affected := makePair("ann", "Ann Example")
	unrelated := makePair("bo", "Bo Example")
	exists := func(id int64) bool {
		t.Helper()
		var found bool
		requirements.NoError(s.DB().QueryRowContext(ctx, s.Rebind(`SELECT EXISTS(SELECT 1 FROM identity_match_evidence WHERE id=?)`), id).Scan(&found))
		return found
	}
	requirements.True(exists(affected.evidence))
	requirements.True(exists(unrelated.evidence))

	// Rename every participant without the store's own reconciliation, so all
	// generated name evidence is stale.
	_, err = s.DB().ExecContext(ctx, `UPDATE participants SET display_name='Renamed Example'`)
	requirements.NoError(err)

	_, err = s.RecordContactObservationContext(ctx, affected.ids[0], store.ParticipantContactObservationInput{SourceID: &source.ID, ConversationID: &other, AddressKind: store.ContactAddressEmail, OriginalValue: "ann-later@example.test", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation}})
	requirements.NoError(err)
	assertions.False(exists(affected.evidence), "the observed participant's stale name evidence is withdrawn")
	assertions.True(exists(unrelated.evidence), "other participants' matches are not re-checked")

	requirements.NoError(s.SetConversationPolicyOverride(ctx, source.ID, "other", conversationpolicy.Cold))
	assertions.False(exists(unrelated.evidence), "a policy change re-checks the whole archive")
}
