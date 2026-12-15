package carddav

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

func linkTelegramHandle(t *testing.T, st *store.Store, personID int64) (int64, int64) {
	t.Helper()
	ctx := t.Context()
	pid, err := st.EnsureParticipantByIdentifierContext(ctx, "telegram", "user12345", "Alice Example")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind("INSERT INTO person_participants (person_id, participant_id) VALUES (?, ?)"), personID, pid)
	require.NoError(t, err)
	source, err := st.GetOrCreateSourceContext(ctx, "telegram", "telegram-fixture")
	require.NoError(t, err)
	observation, err := st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
		SourceID: &source.ID, AddressKind: store.ContactAddressUsername, ServiceSlug: new("telegram"),
		ProviderUserID: new(store.ProviderIdentityKey("telegram", "service", "", "12345")),
		OriginalValue:  "alice", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: new("user12345")},
	})
	require.NoError(t, err)
	return pid, observation.Observation.Envelope.ID
}

func TestPublishChatHandles(t *testing.T) {
	ctx := t.Context()
	fixture := &mutationFixture{exactGet: true}
	service, st, personID, book := seededMutationService(t, fixture)
	pid, id := linkTelegramHandle(t, st, personID)
	roles := BookRoles{WriteTarget: true, Subscribed: true, LookupSource: true, ChatHandles: new(true)}
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	require.NoError(t, service.PublishPerson(ctx, personID))
	const line = "x-socialprofile;type=telegram:alice"
	require.Contains(t, strings.ToLower(string(fixture.body)), line)
	syncCard := func() {
		t.Helper()
		_, err := service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		conflicts, err := st.ListCardDAVConflictsContext(ctx, true, store.AllCardDAVAccounts)
		require.NoError(t, err)
		assert.Empty(t, conflicts)
		points, err := st.ListPersonContactPointsContext(ctx, personID, false)
		require.NoError(t, err)
		assert.Empty(t, points)
	}
	syncCard()
	original := string(fixture.body)
	start := strings.Index(strings.ToLower(original), line)
	require.NotEqual(t, -1, start)
	property := original[start : start+len(line)+2]
	removed := strings.Replace(original, property, "", 1)
	fixture.body = []byte(strings.Replace(removed, "UID:person", property+"UID:person", 1))
	require.NotEqual(t, original, string(fixture.body))
	require.Contains(t, string(fixture.body), property)
	fixture.etag = `"reordered"`
	syncCard()
	assert.Equal(t, 1, fixture.puts)
	fixture.body = []byte(removed)
	fixture.etag = `"deleted"`
	syncCard()
	require.NoError(t, service.PublishPerson(ctx, personID))
	assert.Contains(t, strings.ToLower(string(fixture.body)), line)
	require.NoError(t, st.SupersedeParticipantObservationContext(ctx, pid, id, nil))
	_, err := st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
		AddressKind: store.ContactAddressUsername, ServiceSlug: new("telegram"), OriginalValue: "renamed",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	require.NoError(t, service.ReconcilePublications(ctx))
	assert.Equal(t, 1, strings.Count(string(fixture.body), "X-SOCIALPROFILE"))
	assert.Contains(t, string(fixture.body), ":renamed")
	roles.ChatHandles = new(false)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	require.NoError(t, service.ReconcilePublications(ctx))
	assert.NotContains(t, string(fixture.body), "SOCIALPROFILE")
}

func TestChatHandlesSignalAndVersion(t *testing.T) {
	ctx := t.Context()
	fixture := &mutationFixture{exactGet: true}
	service, st, personID, book := seededMutationService(t, fixture)
	pid, _ := linkTelegramHandle(t, st, personID)
	anchor := beeperidentity.Fallback("fixture", "@alice:bridge.example")
	signalPID, err := st.EnsureParticipantByIdentifierContext(ctx, "beeper", anchor, "Alice Example")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind("INSERT INTO person_participants (person_id, participant_id) VALUES (?, ?)"), personID, signalPID)
	require.NoError(t, err)
	source, err := st.GetOrCreateSourceContext(ctx, "beeper", "fixture")
	require.NoError(t, err)
	room, err := st.EnsureConversation(ctx, source.ID, "chat", "Example chat")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, source.ID, "chat", conversationpolicy.Full))
	signal, err := st.ResolveCommunicationServiceContext(ctx, "signal")
	require.NoError(t, err)
	require.NoError(t, st.ClassifyParticipantIdentifierServiceContext(ctx, "beeper", anchor, &signal.ID, nil, nil))
	_, err = st.RecordContactObservationContext(ctx, signalPID, store.ParticipantContactObservationInput{
		SourceID: &source.ID, ConversationID: &room, AddressKind: store.ContactAddressUsername, ProviderUserID: &anchor,
		OriginalValue: "alice.01", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: &anchor},
	})
	require.NoError(t, err)
	_, err = st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
		AddressKind: store.ContactAddressURL, ServiceSlug: new("linkedin"),
		OriginalValue: "https://profiles.example/alice",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	_, err = st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
		AddressKind: store.ContactAddressUsername, ServiceSlug: new("telegram"), OriginalValue: "@ALICE",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	addPoint := func(kind store.ContactAddressKind, slug, value string) {
		t.Helper()
		_, err := st.AddPersonContactPointContext(ctx, personID, store.PersonContactPointInput{AddressKind: kind, ServiceSlug: &slug, OriginalValue: value, Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
		require.NoError(t, err)
	}
	addPoint(store.ContactAddressUsername, "telegram", "alice")
	addPoint(store.ContactAddressSocial, "instagram", "alice")
	off, err := service.PreviewPublication(ctx, personID)
	require.NoError(t, err)
	assert.NotContains(t, off.VCard, "SOCIALPROFILE")
	roles := BookRoles{WriteTarget: true, Subscribed: true, ChatHandles: new(true)}
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	preview, err := service.PreviewPublication(ctx, personID)
	require.NoError(t, err)
	body := strings.ToLower(preview.VCard)
	assert.Contains(t, body, "x-socialprofile;type=signal:alice.01")
	assert.Contains(t, body, "x-socialprofile;type=instagram:alice")
	assert.Equal(t, 1, strings.Count(body, "x-socialprofile;type=telegram:alice"))
	assert.NotContains(t, body, anchor)
	src, err := st.LoadCardDAVPublicationReviewSourceContext(ctx, personID)
	require.NoError(t, err)
	src.Book.SupportedVCardVersions = []string{"4.0"}
	card, err := service.preparePublicationEnvelope(src)
	require.NoError(t, err)
	assert.Contains(t, string(card.StoredBody), "SOCIALPROFILE;SERVICE-TYPE=signal;VALUE=text:alice.01")
	assert.Contains(t, string(card.StoredBody), "SOCIALPROFILE;SERVICE-TYPE=linkedin:https://profiles.example/alice")
	assert.NotContains(t, string(card.StoredBody), "X-SOCIALPROFILE")
	addPoint(store.ContactAddressSocial, "telegram", "Alice")
	preview, err = service.PreviewPublication(ctx, personID)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(strings.ToLower(preview.VCard), "type=telegram:"))
	assert.Contains(t, preview.VCard, ":Alice\r\n")
	require.NoError(t, service.PublishPerson(ctx, personID))
	roles.ChatHandles = new(false)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	require.NoError(t, service.ReconcilePublications(ctx))
	assert.NotContains(t, string(fixture.body), "SOCIALPROFILE")
	points, err := st.ListPersonContactPointsContext(ctx, personID, false)
	require.NoError(t, err)
	assert.Len(t, points, 3, "disabling handles must leave curated points intact")
}

func TestChatHandlesCannotDisableDuringCreate(t *testing.T) {
	ctx := t.Context()
	service, st, personID, book := seededMutationService(t, &mutationFixture{})
	linkTelegramHandle(t, st, personID)
	roles := BookRoles{WriteTarget: true, Subscribed: true, ChatHandles: new(true)}
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	_, plan, err := service.currentPublicationPlan(ctx, personID)
	require.NoError(t, err)
	roles.ChatHandles = new(false)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	_, err = st.PrepareCardDAVPublicationContext(ctx, plan)
	require.ErrorIs(t, err, store.ErrCardDAVStalePlan)
	roles.ChatHandles = new(true)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	_, plan, err = service.currentPublicationPlan(ctx, personID)
	require.NoError(t, err)
	_, err = st.PrepareCardDAVPublicationContext(ctx, plan)
	require.NoError(t, err)
	roles.ChatHandles = new(false)
	require.ErrorIs(t, service.SetBookRoles(ctx, book.ID, roles), store.ErrCardDAVRoleChangePending)
}
