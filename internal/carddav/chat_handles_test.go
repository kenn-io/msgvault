package carddav

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegram"
)

func linkChatParticipant(t *testing.T, st *store.Store, personID int64, kind, id string) int64 {
	t.Helper()
	ctx := t.Context()
	pid, err := st.EnsureParticipantByIdentifierContext(ctx, kind, id, "Alice Example")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind("INSERT INTO person_participants (person_id, participant_id) VALUES (?, ?)"), personID, pid)
	require.NoError(t, err)
	return pid
}

func linkTelegramHandle(t *testing.T, st *store.Store, personID int64) (int64, int64) {
	t.Helper()
	ctx := t.Context()
	pid := linkChatParticipant(t, st, personID, "telegram", "user12345")
	source, err := st.GetOrCreateSourceContext(ctx, "telegram", "telegram-fixture")
	require.NoError(t, err)
	require.NoError(t, telegram.RecordUsername(ctx, st, source.ID, "user12345", "alice"))
	return pid, source.ID
}

func rediscoverChatBook(t *testing.T, st *store.Store, book store.CardDAVAddressBook, discovered store.CardDAVDiscoveredBook) {
	t.Helper()
	ctx := t.Context()
	account, err := st.GetCardDAVAccountByIDContext(ctx, book.AccountID)
	require.NoError(t, err)
	discovered.CanonicalURL, discovered.CanCreate = book.CanonicalURL, new(true)
	_, _, err = st.ReplaceCardDAVDiscoveryContext(ctx, store.CardDAVDiscoveryInput{
		BaseURL: account.BaseURL, Username: account.Username, PrincipalURL: account.PrincipalURL, HomeURL: account.HomeURL,
		Books: []store.CardDAVDiscoveredBook{discovered},
	})
	require.NoError(t, err)
}

func TestPublishChatHandles(t *testing.T) {
	ctx := t.Context()
	fixture := &mutationFixture{exactGet: true}
	service, st, personID, book := seededMutationService(t, fixture)
	_, sourceID := linkTelegramHandle(t, st, personID)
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
	fixture.setRemote([]byte(strings.Replace(original, property, "item1."+property, 1)), `"grouped"`)
	syncCard()
	assert.Equal(t, 1, fixture.puts)
	assert.Equal(t, 1, strings.Count(string(fixture.body), "X-SOCIALPROFILE"))
	fixture.body = []byte(removed)
	fixture.etag = `"deleted"`
	syncCard()
	require.NoError(t, service.PublishPerson(ctx, personID))
	assert.Contains(t, strings.ToLower(string(fixture.body)), line)
	require.NoError(t, telegram.RecordUsername(ctx, st, sourceID, "user12345", "renamed"))
	require.NoError(t, service.ReconcilePublications(ctx))
	assert.Equal(t, 1, strings.Count(string(fixture.body), "X-SOCIALPROFILE"))
	assert.Contains(t, string(fixture.body), ":renamed")
	rediscoverChatBook(t, st, book, store.CardDAVDiscoveredBook{CanUpdate: new(true), CanDelete: new(false)})
	roles.ChatHandles = new(false)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	require.NoError(t, service.ReconcilePublications(ctx))
	assert.NotContains(t, string(fixture.body), "SOCIALPROFILE")
	roles.ChatHandles = new(true)
	require.ErrorIs(t, service.SetBookRoles(ctx, book.ID, roles), store.ErrCardDAVReadOnlyAddressBook)
}

func linkSignalHandle(t *testing.T, st *store.Store, personID int64) int64 {
	t.Helper()
	ctx := t.Context()
	anchor := beeperidentity.Fallback("fixture", "@alice:bridge.example")
	signalPID := linkChatParticipant(t, st, personID, "beeper", anchor)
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
	return source.ID
}

func TestChatHandlesSignalAndVersion(t *testing.T) {
	ctx := t.Context()
	fixture := &mutationFixture{exactGet: true}
	service, st, personID, book := seededMutationService(t, fixture)
	pid, _ := linkTelegramHandle(t, st, personID)
	linkSignalHandle(t, st, personID)
	_, err := st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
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
	_, err = st.AddPersonContactPointContext(ctx, personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressSocial, ServiceSlug: new("slack"), OriginalValue: "workspace-only",
		ScopeKind: new("workspace"), ScopeValue: new("team"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	off, err := service.PreviewPublication(ctx, personID)
	require.NoError(t, err)
	assert.NotContains(t, off.VCard, "SOCIALPROFILE")
	roles := BookRoles{WriteTarget: true, Subscribed: true, ChatHandles: new(true)}
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	preview, err := service.PreviewPublication(ctx, personID)
	require.NoError(t, err)
	body := strings.ToLower(preview.VCard)
	assert.Contains(t, body, "x-socialprofile;type=signal:alice.01")
	assert.NotContains(t, body, "instagram")
	assert.NotContains(t, body, "workspace-only")
	assert.Equal(t, 1, strings.Count(body, "x-socialprofile;type=telegram:alice"))
	assert.NotContains(t, body, "bridge.example")
	addPoint(store.ContactAddressSocial, "telegram", "Alice")
	preview, err = service.PreviewPublication(ctx, personID)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(strings.ToLower(preview.VCard), "type=telegram:"))
	assert.Contains(t, preview.VCard, "type=telegram:alice\r\n")
	rediscoverChatBook(t, st, book, store.CardDAVDiscoveredBook{SupportedVCardVersions: []string{"4.0"}})
	preview, err = service.PreviewPublication(ctx, personID)
	require.NoError(t, err)
	assert.Contains(t, preview.VCard, "SOCIALPROFILE;SERVICE-TYPE=signal;VALUE=text:alice.01")
	assert.Contains(t, preview.VCard, "SOCIALPROFILE;SERVICE-TYPE=linkedin:https://profiles.example/alice")
	assert.NotContains(t, preview.VCard, "X-SOCIALPROFILE")
	assert.Equal(t, 1, strings.Count(preview.VCard, "SERVICE-TYPE=telegram"))
	assert.Contains(t, preview.VCard, "SERVICE-TYPE=telegram;VALUE=text:Alice")
	rediscoverChatBook(t, st, book, store.CardDAVDiscoveredBook{})
	require.NoError(t, service.PublishPerson(ctx, personID))
	roles.ChatHandles = new(false)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	require.NoError(t, service.ReconcilePublications(ctx))
	assert.NotContains(t, string(fixture.body), "SOCIALPROFILE")
	points, err := st.ListPersonContactPointsContext(ctx, personID, false)
	require.NoError(t, err)
	assert.Len(t, points, 4, "disabling handles must leave curated points intact")
}

func TestChatHandleFingerprintTracksRenderedValues(t *testing.T) {
	ctx := t.Context()
	service, st, personID, book := seededMutationService(t, &mutationFixture{exactGet: true})
	rediscoverChatBook(t, st, book, store.CardDAVDiscoveredBook{SupportedVCardVersions: []string{"4.0"}})
	_, err := st.AddPersonContactPointContext(ctx, personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressSocial, ServiceSlug: new("telegram"), OriginalValue: "Alice",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	linkTelegramHandle(t, st, personID)
	require.NoError(t, service.PublishPerson(ctx, personID))
	// Existing cards keep their stored version even when discovery changes.
	rediscoverChatBook(t, st, book, store.CardDAVDiscoveredBook{})
	snapshot := func() *store.PersonVCardSnapshot {
		t.Helper()
		src, err := st.LoadCardDAVPublicationReviewSourceContext(ctx, personID)
		require.NoError(t, err)
		return src.Snapshot
	}
	off := snapshot()
	require.NoError(t, service.SetBookRoles(ctx, book.ID, BookRoles{WriteTarget: true, Subscribed: true, ChatHandles: new(true)}))
	assert.Equal(t, off.Fingerprint, snapshot().Fingerprint)

	var first, observation int64
	for i, name := range []string{"alice12345.67", "bobby12345.67", "alice12345.67"} {
		pid := linkChatParticipant(t, st, personID, "beeper", fmt.Sprintf("user%d", i))
		result, err := st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
			AddressKind: store.ContactAddressUsername, ServiceSlug: new("signal"), OriginalValue: name,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
		})
		require.NoError(t, err)
		if i == 0 {
			first, observation = pid, result.Observation.Envelope.ID
		}
	}
	before := snapshot()
	require.Len(t, before.ChatHandles, 2)
	assert.Equal(t, "alice12345.67", before.ChatHandles[0].Value)
	assert.Equal(t, "bobby12345.67", before.ChatHandles[1].Value)
	require.NoError(t, st.SupersedeParticipantObservationContext(ctx, first, observation, nil))
	after := snapshot()
	assert.Equal(t, before.Fingerprint, after.Fingerprint)
	assert.NotEqual(t, before.ChatHandles, after.ChatHandles)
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

func TestChatHandlePendingCreateRetry(t *testing.T) {
	for _, change := range []string{"demote", "reclassify", "unrelated"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			fixture := &mutationFixture{putFailures: 1, exactGet: true}
			service, st, personID, book := seededMutationService(t, fixture)
			source := linkSignalHandle(t, st, personID)
			linkTelegramHandle(t, st, personID)
			require.NoError(t, service.SetBookRoles(ctx, book.ID, BookRoles{
				WriteTarget: true, Subscribed: true, ChatHandles: new(true),
			}))
			require.Error(t, service.PublishPerson(ctx, personID))
			pending, err := st.GetCardDAVPublicationContext(ctx, personID)
			require.NoError(t, err)
			require.Contains(t, string(pending.OutgoingBody), "type=signal:alice.01")
			addProjectedEmail(t, st, personID)
			if change == "unrelated" {
				require.NoError(t, service.ReconcilePublications(ctx))
				assert.Equal(t, pending.OutgoingBody, fixture.body)
				return
			}
			if change == "demote" {
				require.NoError(t, st.SetConversationPolicyOverride(ctx, source, "chat", conversationpolicy.Cold))
			} else {
				anchor := beeperidentity.Fallback("fixture", "@alice:bridge.example")
				discord, err := st.ResolveCommunicationServiceContext(ctx, "discord")
				require.NoError(t, err)
				require.NoError(t, st.ClassifyParticipantIdentifierServiceContext(ctx, "beeper", anchor, &discord.ID, nil, nil))
			}
			result, err := service.Sync(ctx, SyncOptions{Full: true})
			require.NoError(t, err)
			assert.Equal(t, 1, result.Books)
			assert.Equal(t, 1, fixture.puts)
			current, err := st.GetCardDAVPublicationContext(ctx, personID)
			require.NoError(t, err)
			assert.Empty(t, current.PendingOperation)
			assert.Empty(t, current.OutgoingBody)
			require.NoError(t, service.ReconcilePublications(ctx))
			assert.Equal(t, 2, fixture.puts)
			assert.NotContains(t, string(fixture.body), "type=signal:alice.01")
			if change == "demote" {
				assert.NotContains(t, string(fixture.body), "alice.01")
			} else {
				assert.Contains(t, string(fixture.body), "type=discord:alice.01")
			}
			assert.Contains(t, string(fixture.body), "type=telegram:alice")
		})
	}
}

func TestChatHandlePublishedConflictCreateRetry(t *testing.T) {
	ctx := t.Context()
	fixture := &mutationFixture{exactGet: true}
	service, st, personID, book := seededMutationService(t, fixture)
	pid, _ := linkTelegramHandle(t, st, personID)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, BookRoles{
		WriteTarget: true, Subscribed: true, ChatHandles: new(true),
	}))
	require.NoError(t, service.PublishPerson(ctx, personID))
	addProjectedEmail(t, st, personID)
	fixture.setRemote(nil, "")
	_, err := service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(t, err)
	conflicts, err := service.ListConflicts(ctx)
	require.NoError(t, err)
	require.Len(t, conflicts, 1)
	fixture.putFailures = 1
	require.Error(t, service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepLocal))
	pending, err := st.GetCardDAVPublicationContext(ctx, personID)
	require.NoError(t, err)
	require.Equal(t, store.CardDAVMutationCreate, pending.PendingOperation)
	require.Contains(t, string(pending.OutgoingBody), "type=telegram:alice")

	observations, err := st.ListFullParticipantObservationsContext(ctx, pid)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	require.NoError(t, st.SupersedeParticipantObservationContext(ctx, pid, observations[0].Envelope.ID, nil))
	require.ErrorIs(t, service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepLocal), store.ErrCardDAVReviewStale)
	assert.Equal(t, 2, fixture.puts)
	current, err := st.GetCardDAVPublicationContext(ctx, personID)
	require.NoError(t, err)
	assert.Empty(t, current.PendingOperation)
	assert.True(t, current.Desired)
}

func TestChatHandlesDoNotConflictWithSubscribedBookRename(t *testing.T) {
	ctx := t.Context()
	other := &mutationFixture{href: "/books/other/alice.vcf", body: conflictCard("alice", "Alice Example"), etag: `"base"`}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/books/other/") {
			other.handler(t)(w, r)
			return
		}
		writeDAVXML(t, w, syncResponse("", ""))
	}))
	t.Cleanup(server.Close)
	service, st, target := newPullService(t, server, false)
	_, books, err := st.ReplaceCardDAVDiscoveryContext(ctx, store.CardDAVDiscoveryInput{
		BaseURL: server.URL, Username: "alice", PrincipalURL: server.URL + "/principal/", HomeURL: server.URL + "/books/",
		Books: []store.CardDAVDiscoveredBook{
			{CanonicalURL: target.CanonicalURL, CanCreate: new(true)},
			{CanonicalURL: server.URL + "/books/other/", SupportsMultiget: true},
		},
	})
	require.NoError(t, err)
	require.NoError(t, service.SetBookRoles(ctx, books[1].ID, BookRoles{Subscribed: true}))
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(t, err)
	resource, err := st.GetCardDAVResourceContext(ctx, books[1].ID, server.URL+other.href)
	require.NoError(t, err)
	require.NotNil(t, resource.PersonID)
	linkTelegramHandle(t, st, *resource.PersonID)
	require.NoError(t, service.SetBookRoles(ctx, target.ID, BookRoles{
		WriteTarget: true, Subscribed: true, ChatHandles: new(true),
	}))
	preview, err := service.PreviewPublication(ctx, *resource.PersonID)
	require.NoError(t, err)
	require.Contains(t, preview.VCard, "type=telegram:alice")
	other.setRemote(conflictCard("alice", "Alice Renamed"), `"rename"`)
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(t, err)
	conflicts, err := service.ListConflicts(ctx)
	require.NoError(t, err)
	assert.Empty(t, conflicts)
	// An explicit participant binding protects the local display label.
	// The subscribed book must still accept the remote rename.
	renamed, err := st.GetCardDAVResourceContext(ctx, books[1].ID, resource.Href)
	require.NoError(t, err)
	assert.Equal(t, other.body, renamed.RemoteBody)
	assert.Equal(t, resource.LocalHash, renamed.LocalHash)
	assert.Zero(t, other.puts)
}

func TestChatHandlesRequirePublicationInTarget(t *testing.T) {
	ctx := t.Context()
	fixture := &mutationFixture{body: conflictCard("alice", "Alice Example"), etag: `"base"`, exactGet: true}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, false)
	_, err := service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(t, err)
	mapping, err := st.GetCardDAVResourceContext(ctx, book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(t, err)
	require.NotNil(t, mapping.PersonID)
	personID := *mapping.PersonID
	pid, _ := linkTelegramHandle(t, st, personID)
	_, err = st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
		AddressKind: store.ContactAddressURL, ServiceSlug: new("linkedin"), OriginalValue: "https://profiles.example/alice",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	roles := BookRoles{WriteTarget: true, Subscribed: true, ChatHandles: new(true)}
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))

	fixture.setRemote(conflictCard("alice", "Alice Renamed"), `"renamed"`)
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(t, err)
	conflicts, err := service.ListConflicts(ctx)
	require.NoError(t, err)
	assert.Empty(t, conflicts)
	renamed, err := st.GetCardDAVResourceContext(ctx, book.ID, mapping.Href)
	require.NoError(t, err)
	assert.Equal(t, mapping.LocalHash, renamed.LocalHash)
	assert.Equal(t, fixture.body, renamed.RemoteBody)

	addProjectedEmail(t, st, personID)
	fixture.setRemote(conflictCard("alice", "Alice Changed"), `"changed"`)
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(t, err)
	conflicts, err = service.ListConflicts(ctx)
	require.NoError(t, err)
	require.Len(t, conflicts, 1)
	local, err := st.LoadPersonVCardSnapshotContext(ctx, personID)
	require.NoError(t, err)
	assert.Equal(t, local.Fingerprint, conflicts[0].LocalHash)
	preview, err := service.PreviewConflictPublication(ctx, conflicts[0].ID)
	require.NoError(t, err)
	assert.NotContains(t, preview.VCard, "SOCIALPROFILE")
	require.NoError(t, service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepLocal))
	assert.Contains(t, string(fixture.body), "alice.updated@example.test")
	assert.NotContains(t, string(fixture.body), "SOCIALPROFILE")
	_, err = st.GetCardDAVPublicationContext(ctx, personID)
	require.ErrorIs(t, err, store.ErrCardDAVPublicationNotFound)

	require.NoError(t, service.PublishPerson(ctx, personID))
	require.Contains(t, string(fixture.body), "SERVICE-TYPE=telegram")
	require.Contains(t, string(fixture.body), "SERVICE-TYPE=linkedin:")
	rewritten := strings.NewReplacer("SERVICE-TYPE=telegram", "SERVICE-TYPE=Telegram", "SERVICE-TYPE=linkedin:", "SERVICE-TYPE=LinkedIn;VALUE=uri:")
	puts := fixture.puts
	fixture.setRemote([]byte(rewritten.Replace(string(fixture.body))), `"recased"`)
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(t, err)
	require.NoError(t, service.ReconcilePublications(ctx))
	assert.Equal(t, puts, fixture.puts)
	assert.Equal(t, 2, strings.Count(string(fixture.body), "SOCIALPROFILE"))
	roles.ChatHandles = new(false)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	require.NoError(t, service.ReconcilePublications(ctx))
	assert.NotContains(t, string(fixture.body), "SOCIALPROFILE")
}
