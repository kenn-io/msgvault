package store_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vcardmap"
)

func chatHandleCreatePlan(t *testing.T, st *store.Store, personID int64) store.CardDAVPublicationPlan {
	t.Helper()
	source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), personID)
	require.NoError(t, err)
	uid := source.Person.VCardUID
	href := source.Book.CanonicalURL + uid + ".vcf"
	raw := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + uid + "\r\nEND:VCARD\r\n")
	envelope := parseStoreEnvelope(t, raw, fmt.Sprintf("carddav:%d", source.Book.ID), href)
	projected, err := vcardmap.ProjectPersonEnvelope(*source.Snapshot, envelope)
	require.NoError(t, err)
	return store.CardDAVPublicationPlan{
		PersonID: personID, Desired: true, AddressBookID: source.Book.ID, Href: href,
		OutgoingBody: projected.StoredBody, OutgoingSemanticHash: "published", LocalHash: source.Snapshot.Fingerprint,
	}
}

func commitChatHandleCreate(t *testing.T, st *store.Store, pending *store.CardDAVPublication, uid string) {
	t.Helper()
	require.NoError(t, st.CommitCardDAVPublicationContext(t.Context(), store.CardDAVCanonicalMutation{
		Publication: *pending, Remote: store.CardDAVRemoteResource{
			Href: pending.Href, RemoteUID: uid, RemoteETag: `"published"`,
			RemoteBody: pending.OutgoingBody, SemanticHash: pending.OutgoingSemanticHash,
		},
	}))
}

func observedChatUsername(t *testing.T, st *store.Store, pid int64, service, username string) int64 {
	t.Helper()
	result, err := st.RecordContactObservationContext(t.Context(), pid, store.ParticipantContactObservationInput{
		AddressKind: store.ContactAddressUsername, ServiceSlug: &service, OriginalValue: username,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	return result.Observation.Envelope.ID
}

func chatObservationRef(provider string) string {
	for _, user := range []string{"@alice:bridge.example", "@other:bridge.example"} {
		if provider == beeperidentity.Fallback("observation-account", user) {
			return "beeper:observation-account:" + user
		}
	}
	return "beeper:observation-account:@unclassified:bridge.example"
}

func TestChatHandleEvidence(t *testing.T) {
	ctx := t.Context()
	st, source, full, cold, second := policyObservationFixture(t)
	const legacy = "@alice:bridge.example"
	anchor := beeperidentity.Fallback("observation-account", legacy)
	pid, err := st.EnsureParticipantByIdentifierContext(ctx, "beeper", legacy, "Alice Example")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
	require.NoError(t, err)
	_, books, err := st.ReplaceCardDAVDiscoveryContext(ctx, cardDAVRoleDiscovery())
	require.NoError(t, err)
	snapshot := func() *store.PersonVCardSnapshot {
		t.Helper()
		snap, err := st.LoadCardDAVPersonSnapshotContext(ctx, person.ID, books[0].ID, "")
		require.NoError(t, err)
		return snap
	}
	before := snapshot()
	record := func(room int64, provider, value string, kind store.ContactAddressKind, service *string) int64 {
		t.Helper()
		result, err := st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
			SourceID: &source, ConversationID: &room, AddressKind: kind, ServiceSlug: service,
			ProviderUserID: &provider, OriginalValue: value,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: new(chatObservationRef(provider))},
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
	assert.Nil(t, unclassified.ChatHandles)
	assert.Equal(t, before.Fingerprint, unclassified.Fingerprint)
	assert.Equal(t, off.ProjectionRevision, unclassified.ProjectionRevision)
	signal, err := st.ResolveCommunicationServiceContext(ctx, "signal")
	require.NoError(t, err)
	classify := func(key string) {
		t.Helper()
		require.NoError(t, st.ClassifyParticipantIdentifierServiceContext(ctx, "beeper", key, &signal.ID, nil, nil))
	}
	classify(legacy)
	classified := snapshot()
	assert.Greater(t, classified.ProjectionRevision, unclassified.ProjectionRevision)
	assert.Nil(t, classified.ChatHandles)
	adoptedID, err := st.AdoptLegacyParticipantIdentifier(ctx, "beeper", legacy, anchor, beeperidentity.Prefix+":")
	require.NoError(t, err)
	require.Equal(t, pid, adoptedID)
	adopted := snapshot()
	assert.Greater(t, adopted.ProjectionRevision, classified.ProjectionRevision)
	want := []store.PersonVCardChatHandle{{ObservationID: id, Service: "signal", Value: "alice.01", NormalizedValue: "alice.01"}}
	assert.Equal(t, want, adopted.ChatHandles)
	classify(anchor)
	assert.Equal(t, id, record(full, anchor, "alice.01", store.ContactAddressUsername, nil))
	assert.Equal(t, adopted.ProjectionRevision, snapshot().ProjectionRevision)
	generic, err := st.LoadPersonVCardSnapshotContext(ctx, person.ID)
	require.NoError(t, err)
	assert.Nil(t, generic.ChatHandles)
	assert.Equal(t, before.Fingerprint, generic.Fingerprint)
	// A generic vCard commit must recheck the same handle-free fingerprint.
	created, _, prepared := renderVCardEnvelope(t, st, person.ID,
		[]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nEND:VCARD\r\n"), "local", "Alice Example")
	_, err = st.CommitVCardResourceEnvelopeContext(ctx, "book", "local", created.Revision, generic.Fingerprint, prepared)
	require.NoError(t, err)
	other := beeperidentity.Fallback("observation-account", "@other:bridge.example")
	otherID, err := st.EnsureParticipantByIdentifierContext(ctx, "beeper", other, "Other Example")
	require.NoError(t, err)
	require.NoError(t, st.SetParticipantIdentifierContext(ctx, otherID, "beeper", anchor))
	moved := snapshot()
	assert.Greater(t, moved.ProjectionRevision, adopted.ProjectionRevision)
	assert.Empty(t, moved.ChatHandles)
	require.NoError(t, st.SetParticipantIdentifierContext(ctx, pid, "beeper", anchor))
	assert.Equal(t, want, snapshot().ChatHandles)
	classify(other)
	record(full, other, "wrong.02", store.ContactAddressUsername, nil)
	record(full, store.ProviderIdentityKey("signal", "service", "", "123"), "native.03", store.ContactAddressUsername, nil)
	beforeCold := snapshot()
	record(cold, anchor, "cold.04", store.ContactAddressUsername, nil)
	assert.Equal(t, beforeCold.ProjectionRevision, snapshot().ProjectionRevision)
	record(full, store.ProviderIdentityKey("telegram", "service", "", "123456789"), "123456789", store.ContactAddressUsername, new("telegram"))
	record(full, anchor, "opaque", store.ContactAddressProviderIdentity, new("signal"))
	for _, value := range []string{"8aeb54ce-5654-410d-a318-ed95dd866f32", "@8aeb54ce-5654-410d-a318-ed95dd866f32", "!room:bridge.example", "@alice:bridge.example", "two words", "+15550100123"} {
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
	assert.Equal(t, append(want, store.PersonVCardChatHandle{ObservationID: urlID, Service: "linkedin", Value: "https://profiles.example/alice", NormalizedValue: "https://profiles.example/alice"}), withURL.ChatHandles)
	require.NoError(t, st.SupersedeParticipantObservationContext(ctx, pid, urlID, nil))
	superseded := snapshot()
	assert.Greater(t, superseded.ProjectionRevision, withURL.ProjectionRevision)
	assert.Equal(t, want, superseded.ChatHandles)
	const value = "8aeb54ce5654410da318ed95dd866f32"
	hexID := record(full, anchor, value, store.ContactAddressUsername, nil)
	assert.Contains(t, snapshot().ChatHandles, store.PersonVCardChatHandle{ObservationID: hexID, Service: "signal", Value: value, NormalizedValue: value})
	require.NoError(t, st.SetConversationPolicyOverride(ctx, source, "full", conversationpolicy.Cold))
	demoted := snapshot()
	assert.Greater(t, demoted.ProjectionRevision, superseded.ProjectionRevision)
	assert.Empty(t, demoted.ChatHandles)
	roles.ChatHandles = new(false)
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, books[0].ID, roles, nil))
	assert.Equal(t, before.Fingerprint, snapshot().Fingerprint)

	// A curated social profile hides the matching handle only on cards that render it.
	telegramID := observedChatUsername(t, st, pid, "telegram", "alice")
	_, err = st.LinkParticipants(pid, second)
	require.NoError(t, err)
	observedChatUsername(t, st, second, "telegram", "@ALICE")
	for _, kind := range []store.ContactAddressKind{store.ContactAddressUsername, store.ContactAddressSocial} {
		_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
			AddressKind: kind, ServiceSlug: new("telegram"), OriginalValue: "Alice",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(t, err)
	}
	roles.ChatHandles = new(true)
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, books[0].ID, roles, nil))
	v3 := snapshot()
	require.Len(t, v3.ChatHandles, 1)
	assert.Equal(t, telegramID, v3.ChatHandles[0].ObservationID)

	// A stored v4 card keeps its version when discovery goes back to the v3 default.
	discovery := cardDAVRoleDiscovery()
	discovery.Books[0].SupportedVCardVersions = []string{"4.0"}
	_, _, err = st.ReplaceCardDAVDiscoveryContext(ctx, discovery)
	require.NoError(t, err)
	roles.ChatHandles = new(false)
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, books[0].ID, roles, nil))
	plan := chatHandleCreatePlan(t, st, person.ID)
	pending, err := st.PrepareCardDAVPublicationContext(ctx, plan)
	require.NoError(t, err)
	commitChatHandleCreate(t, st, pending, person.VCardUID)
	_, _, err = st.ReplaceCardDAVDiscoveryContext(ctx, cardDAVRoleDiscovery())
	require.NoError(t, err)
	off = snapshot()
	roles.ChatHandles = new(true)
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, books[0].ID, roles, nil))
	assert.Equal(t, off.Fingerprint, snapshot().Fingerprint)

	// Different usernames can normalize to the same digits on phone-first services.
	// Replacing the first observation with its duplicate only changes the order.
	var first, observation int64
	for i, name := range []string{"_12345.67", "__12345.67", "_12345.67"} {
		peer, err := st.EnsureParticipantByIdentifierContext(ctx, "beeper", fmt.Sprintf("user%d", i), "Alice Example")
		require.NoError(t, err)
		_, err = st.LinkParticipants(pid, peer)
		require.NoError(t, err)
		observed := observedChatUsername(t, st, peer, "signal", name)
		if i == 0 {
			first, observation = peer, observed
		}
	}
	original := snapshot()
	require.Len(t, original.ChatHandles, 2)
	assert.Equal(t, "_12345.67", original.ChatHandles[0].Value)
	assert.Equal(t, "__12345.67", original.ChatHandles[1].Value)
	require.NoError(t, st.SupersedeParticipantObservationContext(ctx, first, observation, nil))
	after := snapshot()
	assert.Equal(t, original.Fingerprint, after.Fingerprint)
	assert.NotEqual(t, original.ChatHandles, after.ChatHandles)
}

// A saved link is what the card carries, so only that link can hide a handle.
func TestChatHandleHiddenOnlyByPublishedLink(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	discovery := cardDAVRoleDiscovery()
	discovery.Books[0].SupportedVCardVersions = []string{"4.0"}
	_, books, err := st.ReplaceCardDAVDiscoveryContext(ctx, discovery)
	require.NoError(t, err)
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, books[0].ID, store.CardDAVBookRoles{
		IsWriteTarget: true, IsSubscribed: true, IsLookupSource: true, ChatHandles: new(true),
	}, nil))
	pid, err := st.EnsureParticipantByIdentifierContext(ctx, "telegram", "user1", "Alice Example")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
	require.NoError(t, err)
	observedChatUsername(t, st, pid, "telegram", "alice")
	handles := func() []string {
		t.Helper()
		snapshot, err := st.LoadCardDAVPersonSnapshotContext(ctx, person.ID, books[0].ID, "")
		require.NoError(t, err)
		values := []string{}
		for _, handle := range snapshot.ChatHandles {
			values = append(values, handle.Value)
		}
		return values
	}
	save := func(uri *string) {
		t.Helper()
		_, err := st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
			AddressKind: store.ContactAddressSocial, ServiceSlug: new("telegram"), OriginalValue: "Alice", URI: uri,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(t, err)
	}
	save(new("https://profiles.example/bob"))
	assert.Equal(t, []string{"alice"}, handles())
	save(nil)
	assert.Empty(t, handles())
}

func TestChatHandleConsentFollowsWriteTarget(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	discovery := cardDAVRoleDiscovery()
	discovery.Books[0].SupportedVCardVersions = []string{"4.0"}
	_, books, err := st.ReplaceCardDAVDiscoveryContext(ctx, discovery)
	require.NoError(t, err)
	target := store.CardDAVBookRoles{IsWriteTarget: true, IsSubscribed: true}
	optIn := target
	optIn.ChatHandles = new(true)
	optOut := target
	optOut.ChatHandles = new(false)
	require.ErrorIs(t, st.SetCardDAVBookRolesContext(ctx, books[0].ID, store.CardDAVBookRoles{
		ChatHandles: new(true),
	}, nil), store.ErrCardDAVChatHandlesTarget)
	for _, tc := range []struct {
		book  int
		roles store.CardDAVBookRoles
		want  [2]bool
	}{
		{0, optIn, [2]bool{true, false}},
		{0, target, [2]bool{true, false}},
		{0, optOut, [2]bool{}},
		{0, target, [2]bool{}},
		{0, optIn, [2]bool{true, false}},
		{0, store.CardDAVBookRoles{IsSubscribed: true}, [2]bool{}},
		{0, target, [2]bool{}},
		{0, optIn, [2]bool{true, false}},
		{1, target, [2]bool{}},
		{0, target, [2]bool{}},
	} {
		require.NoError(t, st.SetCardDAVBookRolesContext(ctx, books[tc.book].ID, tc.roles, nil))
		saved, err := st.ListCardDAVAddressBooksContext(ctx, store.AllCardDAVAccounts)
		require.NoError(t, err)
		require.Len(t, saved, 2)
		assert.Equal(t, tc.want, [2]bool{saved[0].IsChatHandles, saved[1].IsChatHandles})
	}

	bookID := books[0].ID
	pid, err := st.EnsureParticipantByIdentifierContext(ctx, "telegram", "user12345", "Alice Example")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
	require.NoError(t, err)
	observedChatUsername(t, st, pid, "telegram", "alice")
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, bookID, optIn, nil))
	plan := chatHandleCreatePlan(t, st, person.ID)
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, bookID, optOut, nil))
	_, err = st.PrepareCardDAVPublicationContext(ctx, plan)
	require.ErrorIs(t, err, store.ErrCardDAVStalePlan)
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, bookID, optIn, nil))
	pending, err := st.PrepareCardDAVPublicationContext(ctx, chatHandleCreatePlan(t, st, person.ID))
	require.NoError(t, err)
	require.ErrorIs(t, st.SetCardDAVBookRolesContext(ctx, bookID, optOut, nil), store.ErrCardDAVRoleChangePending)

	// After the create settles, permission loss must still allow withdrawal.
	commitChatHandleCreate(t, st, pending, person.VCardUID)
	discovery.Books[0].CanDelete = new(false)
	_, _, err = st.ReplaceCardDAVDiscoveryContext(ctx, discovery)
	require.NoError(t, err)
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, bookID, optOut, nil))
	require.ErrorIs(t, st.SetCardDAVBookRolesContext(ctx, bookID, optIn, nil), store.ErrCardDAVReadOnlyAddressBook)
}

func TestChatHandleMergeAndPurge(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	survivor, err := st.EnsureParticipantByIdentifierContext(ctx, "beeper", "synthetic-user", "Alice Example")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, survivor)
	require.NoError(t, err)
	_, books, err := st.ReplaceCardDAVDiscoveryContext(ctx, cardDAVRoleDiscovery())
	require.NoError(t, err)
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, books[0].ID, store.CardDAVBookRoles{
		IsWriteTarget: true, IsSubscribed: true, ChatHandles: new(true),
	}, nil))
	snapshot := func() *store.PersonVCardSnapshot {
		t.Helper()
		snap, err := st.LoadCardDAVPersonSnapshotContext(ctx, person.ID, books[0].ID, "")
		require.NoError(t, err)
		return snap
	}
	source, err := st.GetOrCreateSourceContext(ctx, "discord", "synthetic-server")
	require.NoError(t, err)
	absorbed, err := st.EnsureParticipantByIdentifierContext(ctx, "discord", "synthetic-user", "Alice Example")
	require.NoError(t, err)
	for _, item := range []struct {
		name string
		pid  int64
		tier conversationpolicy.Tier
	}{{"first", survivor, conversationpolicy.Cold}, {"second", absorbed, conversationpolicy.Full}} {
		room, err := st.EnsureConversation(ctx, source.ID, item.name, item.name)
		require.NoError(t, err)
		require.NoError(t, st.SetConversationPolicyOverride(ctx, source.ID, item.name, item.tier))
		_, err = st.RecordContactObservationContext(ctx, item.pid, store.ParticipantContactObservationInput{
			SourceID: &source.ID, ConversationID: &room, AddressKind: store.ContactAddressUsername,
			ServiceSlug: new("discord"), OriginalValue: "alice", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
		})
		require.NoError(t, err)
	}
	before := snapshot()
	require.Empty(t, before.ChatHandles)
	require.NoError(t, st.MergeParticipantsContext(ctx, absorbed, survivor))
	merged := snapshot()
	assert.Greater(t, merged.ProjectionRevision, before.ProjectionRevision)
	require.Len(t, merged.ChatHandles, 1)
	require.NoError(t, st.PurgeChannelContext(ctx, source.ID, "second"))
	purged := snapshot()
	assert.Greater(t, purged.ProjectionRevision, merged.ProjectionRevision)
	assert.Empty(t, purged.ChatHandles)
}
