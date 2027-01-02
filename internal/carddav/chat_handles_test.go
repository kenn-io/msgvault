package carddav

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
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

func rediscoverChatBook(t *testing.T, st *store.Store, book carddavrecord.AddressBook, discovered store.CardDAVDiscoveredBook) {
	t.Helper()
	ctx := t.Context()
	account, err := carddavrepo.New(st.Core()).GetAccountByID(ctx, book.AccountID)
	require.NoError(t, err)
	discovered.CanonicalURL, discovered.CanCreate = book.CanonicalURL, new(true)
	_, _, err = st.ReplaceCardDAVDiscoveryContext(ctx, store.CardDAVDiscoveryInput{
		BaseURL: account.BaseURL, Username: account.Username, PrincipalURL: account.PrincipalURL, HomeURL: account.HomeURL,
		Books: []store.CardDAVDiscoveredBook{discovered},
	})
	require.NoError(t, err)
}

func TestPublishChatHandlesAfterPersonMerge(t *testing.T) {
	ctx := t.Context()
	fixture := &mutationFixture{exactGet: true}
	service, st, personID, book := seededMutationService(t, fixture)
	linkTelegramHandle(t, st, personID)
	pid, err := st.EnsureParticipantByIdentifierContext(ctx, "beeper", "alice-bridge", "Alice Example")
	require.NoError(t, err)
	absorbed, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
	require.NoError(t, err)
	for slug, value := range map[string]string{"telegram": "@ALICE", "discord": "alice.01"} {
		_, err = st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
			AddressKind: store.ContactAddressUsername, ServiceSlug: &slug, OriginalValue: value,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
		})
		require.NoError(t, err)
	}
	survivor, err := st.GetPersonContext(ctx, personID)
	require.NoError(t, err)
	_, err = st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: personID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision, ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey: "chat-handle-merge", Actor: "test",
	})
	require.NoError(t, err)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, BookRoles{WriteTarget: true, Subscribed: true, ChatHandles: new(true)}))
	require.NoError(t, service.PublishPerson(ctx, personID))
	body := string(fixture.body)
	assert.Equal(t, 2, strings.Count(body, "X-SOCIALPROFILE"))
	assert.Contains(t, body, "type=telegram;x-user=alice:x-apple:alice")
	assert.Contains(t, body, "type=discord;x-user=alice.01:x-apple:alice.01")
}

func TestPublishChatHandles(t *testing.T) {
	ctx := t.Context()
	fixture := &mutationFixture{exactGet: true}
	service, st, personID, book := seededMutationService(t, fixture)
	_, sourceID := linkTelegramHandle(t, st, personID)
	roles := BookRoles{WriteTarget: true, Subscribed: true, LookupSource: true, ChatHandles: new(true)}
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	require.NoError(t, service.PublishPerson(ctx, personID))
	const line = "x-socialprofile;type=telegram;x-user=alice:x-apple:alice"
	require.Contains(t, strings.ToLower(string(fixture.body)), line)
	syncCard := func() {
		t.Helper()
		_, err := service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		conflicts, err := carddavrepo.New(st.Core()).ListConflicts(ctx, true, carddavrecord.AllAccounts)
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
	fixture.body = []byte(removed)
	fixture.etag = `"deleted"`
	syncCard()
	require.NoError(t, service.PublishPerson(ctx, personID))
	assert.Contains(t, strings.ToLower(string(fixture.body)), line)
	require.NoError(t, telegram.RecordUsername(ctx, st, sourceID, "user12345", "renamed"))
	require.NoError(t, service.ReconcilePublications(ctx))
	assert.Equal(t, 1, strings.Count(string(fixture.body), "X-SOCIALPROFILE"))
	assert.Contains(t, string(fixture.body), ";x-user=renamed:x-apple:renamed")
	syncCard()
	stripped := strings.Replace(string(fixture.body), ";x-user=renamed", "", 1)
	stripped = strings.Replace(stripped, ";type=telegram", ";type=telegram;TYPE=pref", 1)
	fixture.setRemote([]byte(stripped), `"stripped"`)
	syncCard()
	require.NoError(t, service.PublishPerson(ctx, personID))
	assert.Equal(t, 1, strings.Count(string(fixture.body), "X-SOCIALPROFILE"))
	tagged := strings.Replace(string(fixture.body), ":x-apple:renamed", ";x-userid=123:x-apple:renamed", 1)
	require.Contains(t, tagged, ";x-userid=123")
	fixture.setRemote([]byte(tagged), `"tagged"`)
	syncCard()
	assert.Equal(t, 1, strings.Count(string(fixture.body), "X-SOCIALPROFILE"))
	roles.ChatHandles = new(false)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	require.NoError(t, service.ReconcilePublications(ctx))
	assert.NotContains(t, string(fixture.body), "SOCIALPROFILE")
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
		OriginalValue: "alice.01", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: new("beeper:fixture:@alice:bridge.example")},
	})
	require.NoError(t, err)
	return source.ID
}

func TestChatHandleDifferentCuratedURI(t *testing.T) {
	ctx := t.Context()
	service, st, personID, book := seededMutationService(t, &mutationFixture{exactGet: true})
	linkTelegramHandle(t, st, personID)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, BookRoles{WriteTarget: true, Subscribed: true, ChatHandles: new(true)}))
	for _, kind := range []store.ContactAddressKind{store.ContactAddressUsername, store.ContactAddressSocial} {
		_, err := st.AddPersonContactPointContext(ctx, personID, store.PersonContactPointInput{
			AddressKind: kind, ServiceSlug: new("telegram"), OriginalValue: "alice", URI: new("https://t.me/bob"),
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(t, err)
	}
	preview, err := service.PreviewPublication(ctx, personID)
	require.NoError(t, err)
	assert.Contains(t, preview.VCard, "IMPP:https://t.me/bob")
	assert.Contains(t, preview.VCard, "type=telegram;x-user=alice:x-apple:alice")
	rediscoverChatBook(t, st, book, store.CardDAVDiscoveredBook{SupportedVCardVersions: []string{"4.0"}})
	preview, err = service.PreviewPublication(ctx, personID)
	require.NoError(t, err)
	assert.Contains(t, preview.VCard, "SOCIALPROFILE;SERVICE-TYPE=telegram:https://t.me/bob")
	assert.Contains(t, preview.VCard, "SOCIALPROFILE;SERVICE-TYPE=telegram;VALUE=text:alice")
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
	addPoint := func(kind store.ContactAddressKind, slug, value string) {
		t.Helper()
		_, err := st.AddPersonContactPointContext(ctx, personID, store.PersonContactPointInput{AddressKind: kind, ServiceSlug: &slug, OriginalValue: value, Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
		require.NoError(t, err)
	}
	addPoint(store.ContactAddressUsername, "telegram", "alice")
	addPoint(store.ContactAddressSocial, "instagram", "alice")
	addPoint(store.ContactAddressSocial, "telegram", "Alice")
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
	assert.Contains(t, preview.VCard, "X-SOCIALPROFILE;type=signal;x-user=alice.01:x-apple:alice.01")
	assert.Contains(t, preview.VCard, "X-SOCIALPROFILE;type=linkedin:https://profiles.example/alice")
	rediscoverChatBook(t, st, book, store.CardDAVDiscoveredBook{SupportedVCardVersions: []string{"4.0"}})
	preview, err = service.PreviewPublication(ctx, personID)
	require.NoError(t, err)
	assert.Contains(t, preview.VCard, "SOCIALPROFILE;SERVICE-TYPE=signal;VALUE=text:alice.01")
	assert.Contains(t, preview.VCard, "SOCIALPROFILE;SERVICE-TYPE=linkedin:https://profiles.example/alice")
	assert.NotContains(t, preview.VCard, "X-SOCIALPROFILE")
	rediscoverChatBook(t, st, book, store.CardDAVDiscoveredBook{})
	require.NoError(t, service.PublishPerson(ctx, personID))
	roles.ChatHandles = new(false)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	require.NoError(t, service.ReconcilePublications(ctx))
	points, err := st.ListPersonContactPointsContext(ctx, personID, false)
	require.NoError(t, err)
	assert.Len(t, points, 4, "disabling handles must leave curated points intact")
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
			pending, err := carddavrepo.New(st.Core()).GetPublication(ctx, personID)
			require.NoError(t, err)
			require.Contains(t, string(pending.OutgoingBody), "type=signal;x-user=alice.01:x-apple:alice.01")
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
			current, err := carddavrepo.New(st.Core()).GetPublication(ctx, personID)
			require.NoError(t, err)
			assert.Empty(t, current.PendingOperation)
			assert.Empty(t, current.OutgoingBody)
			require.NoError(t, service.ReconcilePublications(ctx))
			assert.Equal(t, 2, fixture.puts)
			assert.NotContains(t, string(fixture.body), "type=signal;x-user=alice.01:x-apple:alice.01")
			if change == "demote" {
				assert.NotContains(t, string(fixture.body), "alice.01")
			} else {
				assert.Contains(t, string(fixture.body), "type=discord;x-user=alice.01:x-apple:alice.01")
			}
			assert.Contains(t, string(fixture.body), "type=telegram;x-user=alice:x-apple:alice")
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
	pending, err := carddavrepo.New(st.Core()).GetPublication(ctx, personID)
	require.NoError(t, err)
	require.Equal(t, carddavrecord.MutationCreate, pending.PendingOperation)
	require.Contains(t, string(pending.OutgoingBody), "type=telegram;x-user=alice:x-apple:alice")

	observations, err := st.ListFullParticipantObservationsContext(ctx, pid)
	require.NoError(t, err)
	require.Len(t, observations, 1)
	require.NoError(t, st.SupersedeParticipantObservationContext(ctx, pid, observations[0].Envelope.ID, nil))
	require.ErrorIs(t, service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepLocal), store.ErrCardDAVReviewStale)
	assert.Equal(t, 2, fixture.puts)
	current, err := carddavrepo.New(st.Core()).GetPublication(ctx, personID)
	require.NoError(t, err)
	assert.Empty(t, current.PendingOperation)
	assert.True(t, current.Desired)
}

func TestChatHandleKeepRemoteAfterUnpublishAcceptsNextRemoteEdit(t *testing.T) {
	ctx := t.Context()
	fixture := &conflictMutationServer{delete412: true}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, book := seededMutationServiceForServer(t, server)
	linkTelegramHandle(t, st, personID)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, BookRoles{
		WriteTarget: true, Subscribed: true, ChatHandles: new(true),
	}))
	require.NoError(t, service.PublishPerson(ctx, personID))

	fixture.mu.Lock()
	first := strings.Replace(string(fixture.body), "END:VCARD", "NOTE:first\r\nEND:VCARD", 1)
	fixture.body, fixture.etag = []byte(first), `"first"`
	fixture.mu.Unlock()
	require.Contains(t, first, "type=telegram;x-user=alice:x-apple:alice")
	var conflict *ConflictError
	require.ErrorAs(t, service.UnpublishPerson(ctx, personID), &conflict)
	require.NoError(t, service.ResolveConflict(ctx, conflict.ID, ResolutionKeepRemote))
	pub, err := carddavrepo.New(st.Core()).GetPublication(ctx, personID)
	require.NoError(t, err)
	require.True(t, pub.Desired)

	// The address book changes again before publication reconciliation.
	fixture.mu.Lock()
	fixture.body = []byte(strings.Replace(first, "NOTE:first", "NOTE:second", 1))
	fixture.etag = `"second"`
	fixture.mu.Unlock()
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(t, err)
	conflicts, err := service.ListConflicts(ctx)
	require.NoError(t, err)
	assert.Empty(t, conflicts)
	resource, err := carddavrepo.New(st.Core()).GetResource(ctx, book.ID, pub.Href)
	require.NoError(t, err)
	assert.Contains(t, string(resource.RemoteBody), "NOTE:second")
	assert.Contains(t, string(resource.RemoteBody), "type=telegram;x-user=alice:x-apple:alice")
}

func TestChatHandlesRequirePublicationInTarget(t *testing.T) {
	ctx := t.Context()
	fixture := &mutationFixture{body: conflictCard("alice", "Alice Example"), etag: `"base"`, exactGet: true}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/books/other/") {
			writeDAVXML(t, w, syncResponse("", ""))
			return
		}
		fixture.handler(t)(w, r)
	}))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, false)
	_, books, err := st.ReplaceCardDAVDiscoveryContext(ctx, store.CardDAVDiscoveryInput{
		BaseURL: server.URL, Username: "alice", PrincipalURL: server.URL + "/principal/", HomeURL: server.URL + "/books/",
		Books: []store.CardDAVDiscoveredBook{
			{CanonicalURL: book.CanonicalURL, SupportsMultiget: true, CanCreate: new(true)},
			{CanonicalURL: server.URL + "/books/other/", CanCreate: new(true)},
		},
	})
	require.NoError(t, err)
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(t, err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(ctx, book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(t, err)
	require.NotNil(t, mapping.PersonID)
	personID := *mapping.PersonID
	pid, _ := linkTelegramHandle(t, st, personID)
	roles := BookRoles{WriteTarget: true, Subscribed: true, ChatHandles: new(true)}

	// An explicit participant binding protects the local label. The remote
	// rename must still apply before publication, whichever book is the target.
	for _, tc := range []struct {
		target     int64
		name, etag string
	}{
		{books[1].ID, "Alice Updated", `"subscribed"`},
		{book.ID, "Alice Renamed", `"target"`},
	} {
		require.NoError(t, service.SetBookRoles(ctx, tc.target, roles))
		if tc.target != book.ID {
			preview, err := service.PreviewPublication(ctx, personID)
			require.NoError(t, err)
			require.Contains(t, preview.VCard, "type=telegram;x-user=alice:x-apple:alice")
		}
		fixture.setRemote(conflictCard("alice", tc.name), tc.etag)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		conflicts, err := service.ListConflicts(ctx)
		require.NoError(t, err)
		assert.Empty(t, conflicts)
		renamed, err := carddavrepo.New(st.Core()).GetResource(ctx, book.ID, mapping.Href)
		require.NoError(t, err)
		assert.Equal(t, mapping.LocalHash, renamed.LocalHash)
		assert.Equal(t, fixture.body, renamed.RemoteBody)
		assert.Zero(t, fixture.puts)
	}

	_, err = st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
		AddressKind: store.ContactAddressURL, ServiceSlug: new("linkedin"), OriginalValue: "https://profiles.example/alice",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	addProjectedEmail(t, st, personID)
	fixture.setRemote(conflictCard("alice", "Alice Changed"), `"changed"`)
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(t, err)
	conflicts, err := service.ListConflicts(ctx)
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
	_, err = carddavrepo.New(st.Core()).GetPublication(ctx, personID)
	require.ErrorIs(t, err, carddavrecord.ErrPublicationNotFound)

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
	// Withdrawal must also remove the provider's rewritten occurrences.
	roles.ChatHandles = new(false)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
	require.NoError(t, service.ReconcilePublications(ctx))
	assert.NotContains(t, string(fixture.body), "SOCIALPROFILE")
}

func TestChatHandlesSyncWhenProviderDropsServices(t *testing.T) {
	ctx := t.Context()
	fixture := &mutationFixture{}
	service, st, personID, book := seededMutationService(t, fixture)
	rediscoverChatBook(t, st, book, store.CardDAVDiscoveredBook{SupportedVCardVersions: []string{"4.0"}})
	pid, _ := linkTelegramHandle(t, st, personID)
	_, err := st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
		AddressKind: store.ContactAddressUsername, ServiceSlug: new("discord"), OriginalValue: "alice",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, BookRoles{WriteTarget: true, Subscribed: true, ChatHandles: new(true)}))
	require.NoError(t, service.PublishPerson(ctx, personID))
	const telegram = "SOCIALPROFILE;SERVICE-TYPE=telegram;VALUE=text:alice\r\n"
	const discord = "SOCIALPROFILE;SERVICE-TYPE=discord;VALUE=text:alice\r\n"
	require.Contains(t, string(fixture.body), telegram)
	require.Contains(t, string(fixture.body), discord)
	merged := strings.NewReplacer(telegram, "SOCIALPROFILE;VALUE=text:alice\r\n", discord, "")
	fixture.setRemote([]byte(merged.Replace(string(fixture.body))), `"merged"`)
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(t, err)
}

func TestChatHandleMoveWithRemoteEdit(t *testing.T) {
	ctx := t.Context()
	// The imported v4 card lives in a book that defaults to v3 for new cards.
	fixture, service, st, personID := publishedImportFixture(t)
	pub, err := carddavrepo.New(st.Core()).GetPublication(ctx, personID)
	require.NoError(t, err)
	linkTelegramHandle(t, st, personID)
	_, err = st.AddPersonContactPointContext(ctx, personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressSocial, ServiceSlug: new("telegram"), OriginalValue: "Alice",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	require.NoError(t, service.SetBookRoles(ctx, pub.AddressBookID, BookRoles{
		WriteTarget: true, Subscribed: true, ChatHandles: new(true),
	}))
	require.NoError(t, service.PublishPerson(ctx, personID))
	require.Contains(t, string(fixture.body), "VERSION:4.0")
	require.Equal(t, 1, strings.Count(string(fixture.body), "SOCIALPROFILE"))
	require.Contains(t, string(fixture.body), "SERVICE-TYPE=telegram;VALUE=text:Alice")
	puts := fixture.puts
	edited := strings.Replace(string(fixture.body), "e1@example.test", "updated@example.test", 1)
	require.Contains(t, edited, "updated@example.test")
	fixture.setRemote([]byte(edited), `"moved"`)
	fixture.href = "/books/personal/moved.vcf"
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(t, err)
	moved, err := carddavrepo.New(st.Core()).GetPublication(ctx, personID)
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(moved.Href, "/moved.vcf"))
	resource, err := carddavrepo.New(st.Core()).GetResource(ctx, pub.AddressBookID, moved.Href)
	require.NoError(t, err)
	assert.Contains(t, string(resource.RemoteBody), "updated@example.test")
	conflicts, err := service.ListConflicts(ctx)
	require.NoError(t, err)
	assert.Empty(t, conflicts)
	require.NoError(t, service.ReconcilePublications(ctx))
	assert.Equal(t, puts, fixture.puts)
}

func TestChatHandleWriteConfirmation(t *testing.T) {
	const telegram = "SOCIALPROFILE;SERVICE-TYPE=telegram;VALUE=text:alice"
	const recased = "SOCIALPROFILE;SERVICE-TYPE=Telegram;VALUE=text:alice"
	for _, tc := range []struct {
		name     string
		rewrite  *strings.Replacer
		conflict bool
	}{
		{"preference", strings.NewReplacer(telegram, "SOCIALPROFILE;PREF=1;SERVICE-TYPE=telegram;VALUE=text:alice"), false},
		{"service case", strings.NewReplacer(telegram, recased), false},
		{"default URI", strings.NewReplacer("SERVICE-TYPE=linkedin:", "SERVICE-TYPE=linkedin;VALUE=uri:"), false},
		{"ambiguous", strings.NewReplacer(telegram, recased+"\r\nitem1."+recased), true},
		{"changed handle", strings.NewReplacer(telegram, recased+"2"), true},
		{"other edit", strings.NewReplacer(telegram, recased+"\r\nNOTE:Changed"), true},
		{"curated profile", strings.NewReplacer(telegram, recased, "SERVICE-TYPE=instagram", "SERVICE-TYPE=Instagram"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			fixture := &mutationFixture{rewritePut: tc.rewrite}
			service, st, personID, book := seededMutationService(t, fixture)
			rediscoverChatBook(t, st, book, store.CardDAVDiscoveredBook{SupportedVCardVersions: []string{"4.0"}})
			pid, _ := linkTelegramHandle(t, st, personID)
			_, err := st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
				AddressKind: store.ContactAddressURL, ServiceSlug: new("linkedin"), OriginalValue: "https://profiles.example/alice",
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
			})
			require.NoError(t, err)
			_, err = st.AddPersonContactPointContext(ctx, personID, store.PersonContactPointInput{
				AddressKind: store.ContactAddressSocial, ServiceSlug: new("instagram"), OriginalValue: "alice",
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			})
			require.NoError(t, err)
			roles := BookRoles{WriteTarget: true, Subscribed: true, ChatHandles: new(true)}
			require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
			preview, err := service.PreviewPublication(ctx, personID)
			require.NoError(t, err)
			require.Contains(t, preview.VCard, "SERVICE-TYPE=instagram")
			require.NotEqual(t, preview.VCard, tc.rewrite.Replace(preview.VCard))
			err = service.PublishPerson(ctx, personID)
			if tc.conflict {
				require.ErrorIs(t, err, ErrCardDAVConflictPending)
				return
			}
			require.NoError(t, err)
			pub, err := carddavrepo.New(st.Core()).GetPublication(ctx, personID)
			require.NoError(t, err)
			resource, err := carddavrepo.New(st.Core()).GetResource(ctx, book.ID, pub.Href)
			require.NoError(t, err)
			hash, err := SemanticHash(fixture.body)
			require.NoError(t, err)
			assert.Equal(t, hash, resource.RemoteSemanticHash)
			require.NoError(t, service.ReconcilePublications(ctx))
			assert.Equal(t, 1, fixture.puts)
			roles.ChatHandles = new(false)
			require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
			require.NoError(t, service.ReconcilePublications(ctx))
			assert.Equal(t, 1, strings.Count(string(fixture.body), "SOCIALPROFILE"))
			assert.Contains(t, string(fixture.body), "SERVICE-TYPE=instagram")
		})
	}
}

func TestChatHandleRetryOlderDuplicate(t *testing.T) {
	ctx := t.Context()
	fixture := &mutationFixture{putFailures: 1, exactGet: true}
	service, st, personID, book := seededMutationService(t, fixture)
	older, err := st.EnsureParticipantByIdentifierContext(ctx, "telegram", "user67890", "Alice Example")
	require.NoError(t, err)
	source, err := st.GetOrCreateSourceContext(ctx, "telegram", "other-fixture")
	require.NoError(t, err)
	require.NoError(t, telegram.RecordUsername(ctx, st, source.ID, "user67890", "alice"))
	linkTelegramHandle(t, st, personID)
	require.NoError(t, service.SetBookRoles(ctx, book.ID, BookRoles{
		WriteTarget: true, Subscribed: true, ChatHandles: new(true),
	}))
	require.Error(t, service.PublishPerson(ctx, personID))
	pending, err := carddavrepo.New(st.Core()).GetPublication(ctx, personID)
	require.NoError(t, err)
	require.Contains(t, string(pending.OutgoingBody), "type=telegram;x-user=alice")
	require.Equal(t, older, linkChatParticipant(t, st, personID, "telegram", "user67890"))
	require.NoError(t, service.ReconcilePublications(ctx))
	assert.Equal(t, pending.OutgoingBody, fixture.body)
}

func TestChatHandleKeepsRemoteProfile(t *testing.T) {
	for _, tc := range []struct {
		version, service, line string
		wantProfiles           int
	}{
		{"3.0", "telegram", "X-SOCIALPROFILE;type=telegram;x-user=alice:x-apple:alice", 1},
		{"3.0", "Telegram", "X-SOCIALPROFILE;type=Telegram;x-user=alice:x-apple:alice", 1},
		{"4.0", "telegram", "SOCIALPROFILE;SERVICE-TYPE=telegram;VALUE=text:alice", 1},
		{"4.0", "Telegram", "SOCIALPROFILE;SERVICE-TYPE=Telegram;VALUE=text:alice", 1},
		{"3.0", "explicit URI", "X-SOCIALPROFILE;type=telegram;x-user=alice;VALUE=uri:x-apple:alice", 1},
		{"3.0", "changed user", "X-SOCIALPROFILE;type=telegram;x-user=bob:x-apple:alice", 2},
		{"3.0", "linkedin", "X-SOCIALPROFILE;type=linkedin;x-user=alice:https://profiles.example/alice", 1},
	} {
		t.Run(tc.version+"/"+tc.service, func(t *testing.T) {
			ctx := t.Context()
			fixture := &mutationFixture{exactGet: true}
			service, st, personID, book := seededMutationService(t, fixture)
			rediscoverChatBook(t, st, book, store.CardDAVDiscoveredBook{SupportedVCardVersions: []string{tc.version}})
			if tc.service == "linkedin" {
				pid := linkChatParticipant(t, st, personID, "telegram", "user12345")
				_, err := st.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
					AddressKind: store.ContactAddressURL, ServiceSlug: new("linkedin"), OriginalValue: "https://profiles.example/alice",
					Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
				})
				require.NoError(t, err)
			} else {
				linkTelegramHandle(t, st, personID)
			}
			require.NoError(t, service.PublishPerson(ctx, personID))
			line := tc.line
			fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD", line+"\r\nEND:VCARD", 1)), `"typed"`)
			_, err := service.Sync(ctx, SyncOptions{Full: true})
			require.NoError(t, err)

			roles := BookRoles{WriteTarget: true, Subscribed: true, ChatHandles: new(true)}
			require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
			addProjectedEmail(t, st, personID)
			require.NoError(t, service.PublishPerson(ctx, personID))
			check := func(want int) {
				t.Helper()
				assert.Equal(t, want, strings.Count(string(fixture.body), "SOCIALPROFILE"))
				assert.Contains(t, string(fixture.body), line)
			}
			check(tc.wantProfiles)
			puts := fixture.puts
			_, err = service.Sync(ctx, SyncOptions{Full: true})
			require.NoError(t, err)
			require.NoError(t, service.ReconcilePublications(ctx))
			assert.Equal(t, puts, fixture.puts)
			check(tc.wantProfiles)
			roles.ChatHandles = new(false)
			require.NoError(t, service.SetBookRoles(ctx, book.ID, roles))
			require.NoError(t, service.ReconcilePublications(ctx))
			check(1)
			conflicts, err := carddavrepo.New(st.Core()).ListConflicts(ctx, true, carddavrecord.AllAccounts)
			require.NoError(t, err)
			assert.Empty(t, conflicts)
		})
	}
}
