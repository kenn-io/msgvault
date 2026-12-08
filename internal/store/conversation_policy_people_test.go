package store_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/personmatch"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestConversationPolicySweepEvidenceAndBriefInvalidation(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newPersonSweepJournalFixture(t, true, false)
	requirements.NoError(f.store.SetConversationPolicyOverride(t.Context(), f.sourceID, "person-sweep-chat", conversationpolicy.Full))
	id := f.insertMessage(t, "policy-sweep", "chat", f.aliceID, time.Now().UTC())
	addSweepBody(t, f, id, "Synthetic full room evidence")
	before := loadSweepWindow(t, f, peoplesweep.SourceConversationText, 0)
	requirements.NotEmpty(before.Seeds)
	requirements.NoError(f.store.SetConversationPolicyOverride(t.Context(), f.sourceID, "person-sweep-chat", conversationpolicy.Cold))
	after := loadSweepWindow(t, f, peoplesweep.SourceConversationText, 0)
	assertions.Empty(after.Seeds)
	candidates, err := f.store.ListPersonSweepHistoricalCandidates(t.Context(), peoplesweep.HistoricalCandidateRequest{PersonID: f.alicePersonID, Limit: 100})
	requirements.NoError(err)
	assertions.Empty(candidates)
}

func TestConversationPolicyIdentitySuggestionsAndScoring(t *testing.T) {
	for _, provider := range []string{"beeper", "slack", "slackdump", "discord", "teams"} {
		t.Run(provider, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			f := newPersonSweepJournalFixture(t, true, false)
			_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE sources SET source_type=? WHERE id=?`), provider, f.sourceID)
			requirements.NoError(err)
			message := f.insertMessage(t, "policy-identity", "chat", f.aliceID, time.Now().UTC())
			// This Full-name expectation requires the exact envelope value,
			// not merely the participant's presence in a Full room.
			_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`INSERT INTO message_recipients(message_id,participant_id,recipient_type,display_name) VALUES(?,?,'from','Alice')`), message, f.aliceID)
			requirements.NoError(err)
			requirements.NoError(f.store.SetConversationPolicyOverride(t.Context(), f.sourceID, "person-sweep-chat", conversationpolicy.Cold))
			count, err := f.store.CountIdentityDiscoveryMessagesContext(t.Context(), f.sourceID)
			requirements.NoError(err)
			assertions.Zero(count)
			_, err = f.store.RecordContactObservationContext(t.Context(), f.aliceID, store.ParticipantContactObservationInput{SourceID: &f.sourceID, ConversationID: &f.conversationID, AddressKind: store.ContactAddressEmail, OriginalValue: "alice@example.test", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation}})
			requirements.NoError(err)
			packet, err := f.store.PersonMatchPairSummariesContext(t.Context(), f.aliceID, f.bobID)
			requirements.NoError(err)
			assertions.Empty(packet.Left.Email)
			assertions.Empty(packet.Left.DisplayName)
			page, err := f.store.ScanIdentityDiscoveryPageContext(t.Context(), f.sourceID, 0, 100)
			requirements.NoError(err)
			assertions.Empty(page.Observations)
			requirements.NoError(f.store.SetConversationPolicyOverride(t.Context(), f.sourceID, "person-sweep-chat", conversationpolicy.Full))
			count, err = f.store.CountIdentityDiscoveryMessagesContext(t.Context(), f.sourceID)
			requirements.NoError(err)
			assertions.Equal(int64(1), count)
			packet, err = f.store.PersonMatchPairSummariesContext(t.Context(), f.aliceID, f.bobID)
			requirements.NoError(err)
			assertions.Equal("alice@example.test", packet.Left.Email)
			assertions.Equal("Alice", packet.Left.DisplayName)
		})
	}
}

func fullParticipantIdentifiers(t *testing.T, s *store.Store, participantID int64) []personmatch.PairIdentifier {
	t.Helper()
	identifierWhere := store.FullParticipantIdentifierWhereSQLite("pi")
	if s.IsPostgreSQL() {
		identifierWhere = store.FullParticipantIdentifierWherePostgres("pi")
	}
	rows, err := s.DB().QueryContext(t.Context(), s.Rebind(`SELECT pi.identifier_type,pi.identifier_value,
		COALESCE(cs.slug,''),COALESCE(pi.scope_kind,''),COALESCE(pi.scope_value,'')
		FROM participant_identifiers pi LEFT JOIN communication_services cs ON cs.id=pi.service_id
		WHERE pi.participant_id=? AND `+identifierWhere+` ORDER BY pi.id`), participantID)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var identifiers []personmatch.PairIdentifier
	for rows.Next() {
		var identifier personmatch.PairIdentifier
		require.NoError(t, rows.Scan(&identifier.Type, &identifier.Value, &identifier.ServiceSlug, &identifier.ScopeKind, &identifier.ScopeValue))
		identifiers = append(identifiers, identifier)
	}
	require.NoError(t, rows.Err())
	return identifiers
}

func TestConversationParticipantResolutionSupportsEmailOnlyInFullRoom(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, source, full, _, _ := policyObservationFixture(t)
	_, err := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE sources SET source_type='slack' WHERE id=?`), source)
	requirements.NoError(err)
	peer, err := s.EnsureParticipant("peer@example.test", "Synthetic Peer", "example.test")
	requirements.NoError(err)
	resolution, err := s.ResolveConversationParticipantContext(t.Context(), full, store.ConversationParticipantIdentity{
		IdentifierType: "slack", IdentifierValue: "WORKSPACE:USER", DisplayName: "Synthetic Provider User",
		Email: "provider-user@example.test",
	})
	requirements.NoError(err)
	person, _, err := s.CreatePersonFromParticipantWithDisplayNameContext(t.Context(), resolution.ParticipantID, nil)
	requirements.NoError(err)
	lease := personenrichment.WorkLease{PersonID: person.ID}
	input, err := s.LoadRequestInput(t.Context(), lease)
	requirements.NoError(err)
	requirements.Len(input.Emails, 1)
	assertions.Equal("provider-user@example.test", input.Emails[0].Value)
	packet, err := s.PersonMatchPairSummariesContext(t.Context(), resolution.ParticipantID, peer)
	requirements.NoError(err)
	assertions.Equal("provider-user@example.test", packet.Left.Email)
	assertions.Equal("Synthetic Provider User", packet.Left.DisplayName)
	identifier := personmatch.PairIdentifier{
		Type: "slack", Value: "WORKSPACE:USER", ServiceSlug: "slack",
		ScopeKind: "workspace", ScopeValue: "WORKSPACE",
	}
	assertions.Contains(fullParticipantIdentifiers(t, s, resolution.ParticipantID), identifier,
		"the admitted provider identifier retains its namespace and room support")

	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source, "full", conversationpolicy.Cold))
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source, "cold", conversationpolicy.Full))
	input, err = s.LoadRequestInput(t.Context(), lease)
	requirements.NoError(err)
	assertions.Empty(input.Emails, "support from another Full room is not borrowed")
	packet, err = s.PersonMatchPairSummariesContext(t.Context(), resolution.ParticipantID, peer)
	requirements.NoError(err)
	assertions.Empty(packet.Left.Email)
	assertions.Empty(packet.Left.DisplayName)
	assertions.NotContains(fullParticipantIdentifiers(t, s, resolution.ParticipantID), identifier,
		"a different Full room does not borrow identifier support")
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source, "full", conversationpolicy.Full))
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source, "cold", conversationpolicy.Cold))
	input, err = s.LoadRequestInput(t.Context(), lease)
	requirements.NoError(err)
	requirements.Len(input.Emails, 1)
	assertions.Equal("provider-user@example.test", input.Emails[0].Value)
	packet, err = s.PersonMatchPairSummariesContext(t.Context(), resolution.ParticipantID, peer)
	requirements.NoError(err)
	assertions.Equal("Synthetic Provider User", packet.Left.DisplayName)
	assertions.Contains(fullParticipantIdentifiers(t, s, resolution.ParticipantID), identifier)
}

func TestConversationParticipantResolutionExportsProviderIdentityAndNameByRoom(t *testing.T) {
	cases := []struct {
		name           string
		sourceType     string
		identifierType string
		identifier     string
		serviceSlug    string
		scopeKind      string
		scopeValue     string
	}{
		{name: "slack", sourceType: "slack", identifierType: "slack", identifier: "WORKSPACE:USER", serviceSlug: "slack", scopeKind: "workspace", scopeValue: "WORKSPACE"},
		{name: "slackdump", sourceType: "slackdump", identifierType: "slack", identifier: "WORKSPACE:USER", serviceSlug: "slack", scopeKind: "workspace", scopeValue: "WORKSPACE"},
		{name: "discord", sourceType: "discord", identifierType: "discord_user_id", identifier: "synthetic-discord-user", serviceSlug: "discord"},
		{name: "teams", sourceType: "teams", identifierType: "teams", identifier: "synthetic-teams-user"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			s, source, full, _, _ := policyObservationFixture(t)
			_, err := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE sources SET source_type=? WHERE id=?`), test.sourceType, source)
			requirements.NoError(err)
			peer, err := s.EnsureParticipant("peer@example.test", "Synthetic Peer", "example.test")
			requirements.NoError(err)
			resolved, err := s.ResolveConversationParticipantContext(t.Context(), full, store.ConversationParticipantIdentity{
				IdentifierType: test.identifierType, IdentifierValue: test.identifier,
				DisplayName: "Synthetic Roster User",
			})
			requirements.NoError(err)
			packet, err := s.PersonMatchPairSummariesContext(t.Context(), resolved.ParticipantID, peer)
			requirements.NoError(err)
			assertions.Equal("Synthetic Roster User", packet.Left.DisplayName)
			identifier := personmatch.PairIdentifier{
				Type: test.identifierType, Value: test.identifier, ServiceSlug: test.serviceSlug,
				ScopeKind: test.scopeKind, ScopeValue: test.scopeValue,
			}
			assertions.Contains(fullParticipantIdentifiers(t, s, resolved.ParticipantID), identifier,
				"exact provider identifiers retain their namespace and Full-room support")

			requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source, "full", conversationpolicy.Cold))
			requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source, "cold", conversationpolicy.Full))
			packet, err = s.PersonMatchPairSummariesContext(t.Context(), resolved.ParticipantID, peer)
			requirements.NoError(err)
			assertions.Empty(packet.Left.DisplayName, "roster-only names from a Cold room are excluded")
			assertions.NotContains(fullParticipantIdentifiers(t, s, resolved.ParticipantID), identifier)
		})
	}
}

func TestConversationPolicyBootstrapRetractsLegacyUnprovenance(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, source, full, _, pid := policyObservationFixture(t)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source, "cold", conversationpolicy.Full))
	settings := conversationpolicy.RecommendedSettings()
	settings.MaxParticipants["beeper"] = 0
	_, err := s.ConfigureConversationPolicy(t.Context(), settings, time.Now().UTC())
	requirements.NoError(err)
	// Simulate policy configured before people bootstrap was introduced.
	_, err = s.DB().ExecContext(t.Context(), `DELETE FROM archive_metadata WHERE key='conversation_policy_people_bootstrapped'`)
	requirements.NoError(err)
	legacy := policyObservationInput(source, nil)
	observation, err := s.RecordContactObservationContext(t.Context(), pid, legacy)
	requirements.NoError(err)
	person, _, err := s.CreatePersonFromParticipant(pid)
	requirements.NoError(err)
	before, err := s.LoadPersonSemanticDocumentContext(t.Context(), person.ID)
	requirements.NoError(err)
	refreshed, err := s.ConfigureConversationPolicy(t.Context(), settings, time.Now().UTC())
	requirements.NoError(err)
	assertions.Empty(refreshed.ChangedConversationIDs)
	after, err := s.LoadPersonSemanticDocumentContext(t.Context(), person.ID)
	requirements.NoError(err)
	assertions.Equal(before.Text, after.Text)
	assertions.NotEqual(before.Revision, after.Revision)
	eligible, err := s.ObservationFullEligibleContext(t.Context(), observation.Observation.Envelope.ID)
	requirements.NoError(err)
	assertions.False(eligible)
	legacy.ConversationID = &full
	_, err = s.RecordContactObservationContext(t.Context(), pid, legacy)
	requirements.NoError(err)
	restored, err := s.LoadPersonSemanticDocumentContext(t.Context(), person.ID)
	requirements.NoError(err)
	assertions.Equal(after.Text, restored.Text)
	assertions.NotEqual(after.Revision, restored.Revision)
	_, err = s.RecordContactObservationContext(t.Context(), pid, legacy)
	requirements.NoError(err)
	duplicate, err := s.LoadPersonSemanticDocumentContext(t.Context(), person.ID)
	requirements.NoError(err)
	assertions.Equal(restored.Revision, duplicate.Revision)
	steady, err := s.ConfigureConversationPolicy(t.Context(), settings, time.Now().UTC())
	requirements.NoError(err)
	assertions.Empty(steady.ChangedConversationIDs)
	assertions.Equal(refreshed.Revision, steady.Revision, "unchanged settings use the steady-state path")
	stable, err := s.LoadPersonSemanticDocumentContext(t.Context(), person.ID)
	requirements.NoError(err)
	assertions.Equal(duplicate.Revision, stable.Revision)
}

func TestConversationPolicyIdentityPacketKeepsValueSpecificSupport(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, source, full, cold, weak := policyObservationFixture(t)
	rich, err := s.EnsureParticipant("shared@example.org", "Synthetic Directory Person", "example.org")
	requirements.NoError(err)
	peer, err := s.EnsureParticipant("peer@example.org", "Synthetic Peer", "example.org")
	requirements.NoError(err)
	// The real weak-to-rich merge preserves archival identifiers, but does not
	// give a newly introduced chat identifier the contact email's support.
	requirements.NoError(s.SetParticipantIdentifierContext(t.Context(), weak, "beeper", "beeper:19:observation-account:11:opaque:user"))
	requirements.NoError(s.MergeParticipantsContext(t.Context(), weak, rich))
	input := policyObservationInput(source, &cold)
	input.Envelope.SourceRef = new("beeper:observation-account:opaque:user")
	input.ProviderUserID = new("beeper:19:observation-account:11:opaque:user")
	_, err = s.RecordContactObservationContext(t.Context(), rich, input)
	requirements.NoError(err)
	independent := input
	independent.SourceID = nil
	independent.ConversationID = nil
	independent.ProviderUserID = nil
	independent.Envelope.Source = "user"
	_, err = s.RecordContactObservationContext(t.Context(), rich, independent)
	requirements.NoError(err)
	packet, err := s.PersonMatchPairSummariesContext(t.Context(), rich, peer)
	requirements.NoError(err)
	assertions.Equal("shared@example.org", packet.Left.Email)
	for _, identifier := range packet.Left.Identifiers {
		assertions.NotEqual("beeper:19:observation-account:11:opaque:user", identifier.Value)
	}
	input.ConversationID = &full
	_, err = s.RecordContactObservationContext(t.Context(), rich, input)
	requirements.NoError(err)
	packet, err = s.PersonMatchPairSummariesContext(t.Context(), rich, peer)
	requirements.NoError(err)
	found := false
	for _, identifier := range packet.Left.Identifiers {
		if identifier.Value == "beeper:19:observation-account:11:opaque:user" {
			found = true
		}
	}
	assertions.True(found)
}

func TestConversationPolicyIdentityPacketRequiresExactRecipientValue(t *testing.T) {
	f := newPersonSweepJournalFixture(t, true, false)
	id := f.insertMessage(t, "old-full-value", "chat", f.bobID, time.Now().UTC())
	_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`INSERT INTO message_recipients(message_id,participant_id,recipient_type,email_address) VALUES(?,?,'to',?)`), id, f.aliceID, "previous@example.test")
	require.NoError(t, err)
	packet, err := f.store.PersonMatchPairSummariesContext(t.Context(), f.aliceID, f.bobID)
	require.NoError(t, err)
	assert.Empty(t, packet.Left.Email, "Full evidence for another email must not support the current raw value")
}

func TestConversationPolicyIdentityPacketRequiresCanonicalNamespace(t *testing.T) {
	for _, mismatch := range []string{"provider", "service", "scope-kind", "scope-value", "source-account", "opaque-utf8"} {
		t.Run(mismatch, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			s, source, full, cold, weak := policyObservationFixture(t)
			account, user, anchor := "observation-account", "opaque:user", "beeper:19:observation-account:11:opaque:user"
			if mismatch == "opaque-utf8" {
				account, user, anchor = "accé:one", "usér:一", "beeper:9:accé:one:9:usér:一"
				src, err := s.GetOrCreateSource("beeper", account)
				requirements.NoError(err)
				source = src.ID
				full, err = s.EnsureConversation(t.Context(), source, "full", "Full")
				requirements.NoError(err)
				cold, err = s.EnsureConversation(t.Context(), source, "cold", "Cold")
				requirements.NoError(err)
				requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source, "full", conversationpolicy.Full))
			}
			requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source, "cold", conversationpolicy.Cold))
			rich, err := s.EnsureParticipant("namespace@example.test", "Namespace Owner", "example.test")
			requirements.NoError(err)
			peer, err := s.EnsureParticipant("peer@example.test", "Peer", "example.test")
			requirements.NoError(err)
			requirements.NoError(s.SetParticipantIdentifierContext(t.Context(), weak, "beeper", anchor))
			service, err := s.ResolveCommunicationServiceContext(t.Context(), "slack")
			requirements.NoError(err)
			requirements.NoError(s.ClassifyParticipantIdentifierServiceContext(t.Context(), "beeper", anchor, &service.ID, new("account"), &account))
			requirements.NoError(s.MergeParticipantsContext(t.Context(), weak, rich))
			own := store.ParticipantContactObservationInput{SourceID: &source, ConversationID: &cold, AddressKind: store.ContactAddressEmail, OriginalValue: "namespace@example.test", ServiceSlug: new("slack"), ScopeKind: new("account"), ScopeValue: &account, ProviderUserID: new("provider:5:slack:7:account:4:test:6:native"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: new("beeper:" + account + ":" + user)}}
			_, err = s.RecordContactObservationContext(t.Context(), rich, own)
			requirements.NoError(err)
			other := own
			other.ConversationID = &full
			other.ProviderUserID = &anchor // Same opaque bytes are not sufficient support.
			other.OriginalValue = "different@example.test"
			switch mismatch {
			case "provider", "source-account", "opaque-utf8":
				provider := "beeper"
				if mismatch == "provider" {
					provider = "slack"
				}
				src, err := s.GetOrCreateSource(provider, "other-account")
				requirements.NoError(err)
				room, err := s.EnsureConversation(t.Context(), src.ID, "other-full", "Other Full")
				requirements.NoError(err)
				requirements.NoError(s.SetConversationPolicyOverride(t.Context(), src.ID, "other-full", conversationpolicy.Full))
				other.SourceID, other.ConversationID = &src.ID, &room
				other.Envelope.SourceRef = new(provider + ":other-account:" + user)
			case "service":
				other.ServiceSlug = new("irc")
			case "scope-kind":
				other.ScopeKind = new("workspace")
			case "scope-value":
				other.ScopeValue = new("other-account")
			}
			_, err = s.RecordContactObservationContext(t.Context(), rich, other)
			requirements.NoError(err)
			packet, err := s.PersonMatchPairSummariesContext(t.Context(), rich, peer)
			requirements.NoError(err)
			for _, id := range packet.Left.Identifiers {
				assertions.NotEqual(anchor, id.Value)
			}
			own.ConversationID = &full
			_, err = s.RecordContactObservationContext(t.Context(), rich, own)
			requirements.NoError(err)
			packet, err = s.PersonMatchPairSummariesContext(t.Context(), rich, peer)
			requirements.NoError(err)
			values := make([]string, 0, len(packet.Left.Identifiers))
			for _, id := range packet.Left.Identifiers {
				values = append(values, id.Value)
			}
			assertions.Contains(values, anchor, "its own Full edge supports the canonical anchor even when the native provider key differs")
		})
	}
}

// A room that was already cold before people features honored policy never
// changes tier again, so only bootstrap can reach its members.
func TestConversationPolicyBootstrapCoversMembersOfRestrictedRooms(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	ctx := t.Context()
	_, err := s.ConfigureConversationPolicy(ctx, conversationpolicy.RecommendedSettings(), time.Now().UTC())
	requirements.NoError(err)
	source, err := s.GetOrCreateSource("slack", "T0SYNTHETIC")
	requirements.NoError(err)
	room, err := s.EnsureConversation(t.Context(), source.ID, "restricted-room", "Restricted room")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(ctx, source.ID, "restricted-room", conversationpolicy.Cold))
	member, err := s.EnsureParticipant("member@example.org", "Synthetic Member", "example.org")
	requirements.NoError(err)
	_, err = s.DB().ExecContext(ctx, s.Rebind(`INSERT INTO conversation_participants(conversation_id, participant_id, role) VALUES (?, ?, 'member')`), room, member)
	requirements.NoError(err)
	person, _, err := s.CreatePersonFromParticipant(member)
	requirements.NoError(err)
	outsider, err := s.EnsureParticipant("outsider@example.org", "Synthetic Outsider", "example.org")
	requirements.NoError(err)
	unrelated, _, err := s.CreatePersonFromParticipant(outsider)
	requirements.NoError(err)
	// A fact cited from a live email keeps its support through bootstrap.
	mail, err := s.GetOrCreateSource("gmail", "outsider-mail@example.org")
	requirements.NoError(err)
	thread, err := s.EnsureConversation(ctx, mail.ID, "outsider-thread", "Outsider thread")
	requirements.NoError(err)
	cited, err := s.UpsertMessage(&store.Message{
		SourceID: mail.ID, ConversationID: thread, SourceMessageID: "outsider-cited", MessageType: "email",
		SenderID: sql.NullInt64{Int64: outsider, Valid: true},
	})
	requirements.NoError(err)
	ref, err := peoplesweep.EncodePersonSweepEvidenceRef(peoplesweep.EvidenceRef{
		SourceLane: peoplesweep.SourceConversationText, SourceID: mail.ID, MessageID: cited, SourceMessageID: "outsider-cited",
	})
	requirements.NoError(err)
	_, err = s.DB().ExecContext(ctx, s.Rebind(`INSERT INTO person_fact_evidence
		(person_id, evidence_key, source_class, directness, authority, source_ref, event_time, recorded_time, identity_score)
		VALUES (?, 'outsider-cited', 'archive', 'direct-self', 'ordinary', ?, ?, ?, 1000)`),
		unrelated.ID, ref, time.Now().UTC(), time.Now().UTC())
	requirements.NoError(err)
	// Simulate an archive whose rooms were classified before people bootstrap.
	_, err = s.DB().ExecContext(ctx, `DELETE FROM archive_metadata WHERE key='conversation_policy_people_bootstrapped'`)
	requirements.NoError(err)

	_, err = s.ConfigureConversationPolicy(ctx, conversationpolicy.RecommendedSettings(), time.Now().UTC())
	requirements.NoError(err)
	after, err := s.GetPersonContext(ctx, person.ID)
	requirements.NoError(err)
	assertions.Greater(after.Revision, person.Revision, "bootstrap invalidates people derived from restricted rooms")
	untouched, err := s.GetPersonContext(ctx, unrelated.ID)
	requirements.NoError(err)
	assertions.Equal(unrelated.Revision, untouched.Revision, "bootstrap leaves people outside restricted rooms alone, archived facts included")
}

func TestConversationPolicyIdentityDiscoveryRequiresFullEmailSupport(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s, source, full, cold, _ := policyObservationFixture(t)
	_, err := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE sources SET source_type='slack' WHERE id=?`), source)
	requirements.NoError(err)
	// The provider email is recorded only in the room named "full".
	resolution, err := s.ResolveConversationParticipantContext(t.Context(), full, store.ConversationParticipantIdentity{
		IdentifierType: "slack", IdentifierValue: "WORKSPACE:USER", DisplayName: "Synthetic Provider User",
		Email: "provider-user@example.test",
	})
	requirements.NoError(err)
	peer, err := s.EnsureParticipant("peer@example.test", "Synthetic Peer", "example.test")
	requirements.NoError(err)
	// A message in the other room names the sender without an envelope
	// address and the peer with one.
	message, err := s.UpsertMessage(&store.Message{
		SourceID: source, ConversationID: cold, SourceMessageID: "discovery-message", MessageType: "slack",
		SenderID: sql.NullInt64{Int64: resolution.ParticipantID, Valid: true},
	})
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO message_recipients(message_id,participant_id,recipient_type) VALUES(?,?,'from')`), message, resolution.ParticipantID)
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO message_recipients(message_id,participant_id,recipient_type,email_address) VALUES(?,?,'to','peer@example.test')`), message, peer)
	requirements.NoError(err)
	discovered := func() []string {
		page, err := s.ScanIdentityDiscoveryPageContext(t.Context(), source, 0, 100)
		requirements.NoError(err)
		batch, err := s.ScanIdentityObservationsForSourceMessageIDsContext(t.Context(), source, []string{"discovery-message"})
		requirements.NoError(err)
		assertions.Equal(page.Observations, batch)
		var identifiers []string
		for _, observation := range page.Observations {
			if observation.Withheld {
				identifiers = append(identifiers, observation.RecipientType+":withheld")
				continue
			}
			identifiers = append(identifiers, observation.RecipientType+":"+observation.Identifier)
		}
		return identifiers
	}

	// Only the Cold room supports the sender's email.
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source, "full", conversationpolicy.Cold))
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source, "cold", conversationpolicy.Full))
	assertions.Equal([]string{"from:withheld", "to:peer@example.test"}, discovered(),
		"an exact envelope address stays; the sender's Cold-only email does not")

	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source, "full", conversationpolicy.Full))
	assertions.Equal([]string{"from:provider-user@example.test", "to:peer@example.test"}, discovered())
}
