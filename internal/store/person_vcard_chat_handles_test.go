package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

func TestChatHandleEvidence(t *testing.T) {
	ctx := t.Context()
	st, source, full, cold, _ := policyObservationFixture(t)
	anchor := beeperidentity.Fallback("signal-account", "@alice:bridge.example")
	pid, err := st.EnsureParticipantByIdentifierContext(ctx, "beeper", anchor, "Alice Example")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
	require.NoError(t, err)
	_, books, err := st.ReplaceCardDAVDiscoveryContext(ctx, cardDAVRoleDiscovery())
	require.NoError(t, err)
	snapshot := func() *store.PersonVCardSnapshot {
		t.Helper()
		snap, err := st.LoadPersonVCardSnapshotContext(ctx, person.ID)
		require.NoError(t, err)
		return snap
	}
	before := snapshot()
	record := func(room int64, provider, value string, kind store.ContactAddressKind, service *string) int64 {
		t.Helper()
		result, err := st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
			SourceID: &source, ConversationID: &room, AddressKind: kind, ServiceSlug: service,
			ProviderUserID: &provider, OriginalValue: value,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: new("user:" + provider)},
		})
		require.NoError(t, err)
		return result.Observation.Envelope.ID
	}
	id := record(full, anchor, "alice.01", store.ContactAddressUsername, nil)
	off := snapshot()
	assert.Equal(t, before.Fingerprint, off.Fingerprint)
	assert.Equal(t, before.ProjectionRevision, off.ProjectionRevision)
	roles := store.CardDAVBookRoles{IsWriteTarget: true, IsSubscribed: true, IsLookupSource: true, ChatHandles: new(true)}
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, books[0].ID, roles, nil))
	unclassified := snapshot()
	assert.Empty(t, unclassified.ChatHandles)
	assert.Greater(t, unclassified.ProjectionRevision, off.ProjectionRevision)
	signal, err := st.ResolveCommunicationServiceContext(ctx, "signal")
	require.NoError(t, err)
	classify := func(key string) {
		t.Helper()
		require.NoError(t, st.ClassifyParticipantIdentifierServiceContext(ctx, "beeper", key, &signal.ID, nil, nil))
	}
	classify(anchor)
	classified := snapshot()
	assert.Greater(t, classified.ProjectionRevision, unclassified.ProjectionRevision)
	want := []store.PersonVCardChatHandle{{ObservationID: id, Service: "signal", Value: "alice.01"}}
	assert.Equal(t, want, classified.ChatHandles)
	other := beeperidentity.Fallback("signal-account", "@other:bridge.example")
	_, err = st.EnsureParticipantByIdentifierContext(ctx, "beeper", other, "Other Example")
	require.NoError(t, err)
	classify(other)
	record(full, other, "wrong.02", store.ContactAddressUsername, nil)
	record(full, store.ProviderIdentityKey("signal", "service", "", "123"), "native.03", store.ContactAddressUsername, nil)
	record(cold, anchor, "cold.04", store.ContactAddressUsername, nil)
	record(full, anchor, "opaque", store.ContactAddressProviderIdentity, new("signal"))
	for _, value := range []string{"8aeb54ce-5654-410d-a318-ed95dd866f32", "!room:bridge.example", "@alice:bridge.example", "two words"} {
		record(full, anchor, value, store.ContactAddressUsername, nil)
	}
	_, err = st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
		SourceID: &source, ConversationID: &full, AddressKind: store.ContactAddressUsername,
		ServiceSlug: new("slack"), ScopeKind: new("workspace"), ScopeValue: new("team"),
		OriginalValue: "scoped", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	record(full, anchor, "https://profiles.example/alice", store.ContactAddressURL, nil)
	for _, value := range []string{"mailto:alice@example.test", "https://user@profiles.example/alice", "http:///missing", "https://profiles.example/a b"} {
		record(full, anchor, value, store.ContactAddressURL, new("linkedin"))
	}
	assert.Equal(t, want, snapshot().ChatHandles)
	urlID := record(full, anchor, "https://profiles.example/alice", store.ContactAddressURL, new("linkedin"))
	withURL := snapshot()
	assert.Equal(t, append(want, store.PersonVCardChatHandle{ObservationID: urlID, Service: "linkedin", Value: "https://profiles.example/alice"}), withURL.ChatHandles)
	require.NoError(t, st.SupersedeParticipantObservationContext(ctx, pid, urlID, nil))
	superseded := snapshot()
	assert.Greater(t, superseded.ProjectionRevision, withURL.ProjectionRevision)
	assert.Equal(t, want, superseded.ChatHandles)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, source, "full", conversationpolicy.Cold))
	demoted := snapshot()
	assert.Greater(t, demoted.ProjectionRevision, superseded.ProjectionRevision)
	assert.Empty(t, demoted.ChatHandles)
	roles.ChatHandles = new(false)
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, books[0].ID, roles, nil))
	assert.Equal(t, before.Fingerprint, snapshot().Fingerprint)
}
