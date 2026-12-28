package store_test

import (
	"strconv"
	"strings"
	"testing"

	"go.kenn.io/msgvault/internal/testutil/storetest"

	Assert "github.com/stretchr/testify/assert"   //nolint:importas // Keep constructors available in nested assertion scopes.
	Require "github.com/stretchr/testify/require" //nolint:importas // Keep constructors available in nested assertion scopes.
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

func applyParticipantBindingCards(t *testing.T, st *store.Store, account store.CardDAVAccount, book store.CardDAVAddressBook, cards ...store.CardDAVRemoteResource) {
	t.Helper()
	books, err := st.ListCardDAVAddressBooksContext(t.Context(), store.AllCardDAVAccounts)
	Require.NoError(t, err)
	for _, current := range books {
		if current.ID == book.ID {
			book = current
		}
	}
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), store.CardDAVSyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: cards,
	})
	Require.NoError(t, err)
}

func TestCardDAVParticipantBindingExactAndIncremental(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	email, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
	require.NoError(err)
	alias, err := st.EnsureParticipant("alias@example.test", "Alias Example", "example.test")
	require.NoError(err)
	_, err = st.LinkParticipants(email, alias)
	require.NoError(err)
	phone, err := st.EnsureParticipantByPhone(t.Context(), "+12025550100", "Alex Example", "imessage")
	require.NoError(err)
	unrelated, err := st.EnsureParticipant("other@example.test", "Other Example", "example.test")
	require.NoError(err)
	card := remoteResource(book.CanonicalURL+"alex.vcf", "card-alex", "Alex Example", "ALEX@EXAMPLE.TEST", "one")
	card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:card-alex\r\nFN:Alex Example\r\nEMAIL:ALEX@EXAMPLE.TEST\r\nTEL;TYPE=cell:tel:+1-202-555-0100\r\nEND:VCARD\r\n")
	card.Phones = []string{"tel:+1-202-555-0100"}
	applyParticipantBindingCards(t, st, account, book, card)
	mapping, err := st.GetCardDAVResourceContext(t.Context(), book.ID, card.Href)
	require.NoError(err)
	require.NotNil(mapping.PersonID)
	person, err := st.GetPersonContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	assert.ElementsMatch([]int64{email, alias, phone}, person.ParticipantIDs)
	noPerson, err := st.PersonForParticipantsContext(t.Context(), []int64{unrelated})
	require.NoError(err)
	assert.Nil(noPerson)

	later, err := st.EnsureParticipant("later@example.test", "Later Example", "example.test")
	require.NoError(err)
	card.Emails = append(card.Emails, "later@example.test")
	card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:card-alex\r\nFN:Alex Example\r\nEMAIL:alex@example.test\r\nEMAIL:later@example.test\r\nTEL:tel:+12025550100\r\nEND:VCARD\r\n")
	card.RemoteETag, card.SemanticHash = "two", "semantic-two"
	applyParticipantBindingCards(t, st, account, book, card)
	person, err = st.GetPersonContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	assert.ElementsMatch([]int64{email, alias, phone, later}, person.ParticipantIDs)
	before := person.Revision
	applyParticipantBindingCards(t, st, account, book)
	person, err = st.GetPersonContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	assert.Equal(before, person.Revision)
}

func bindingCardPerson(t *testing.T, st *store.Store, book store.CardDAVAddressBook, href string) *store.Person {
	t.Helper()
	resource, err := st.GetCardDAVResourceContext(t.Context(), book.ID, href)
	Require.NoError(t, err)
	Require.NotNil(t, resource.PersonID)
	person, err := st.GetPersonContext(t.Context(), *resource.PersonID)
	Require.NoError(t, err)
	return person
}

func bindingOwned(t *testing.T, st *store.Store, participantID int64) bool {
	t.Helper()
	var owned bool
	Require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT carddav_owned FROM person_participants WHERE participant_id = ?`), participantID).Scan(&owned))
	return owned
}

func TestCardDAVParticipantBindingPreviewUndoAndLaterArrival(t *testing.T) {
	t.Run("preview is read only", func(t *testing.T) {
		assert := Assert.New(t)
		require := Require.New(t)
		st, account, book := storetest.NewCardDAVStore(t)
		card := remoteResource(book.CanonicalURL+"alex.vcf", "preview-alex", "Alex Example", "alex@example.test", "one")
		applyParticipantBindingCards(t, st, account, book, card)
		person := bindingCardPerson(t, st, book, card.Href)
		participant, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
		require.NoError(err)
		before, err := st.IdentityRevision()
		require.NoError(err)
		installBindingWriteFailure(t, st, "archive_metadata", "UPDATE")
		preview, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{DryRun: true})
		require.NoError(err)
		assert.Equal(1, preview.CardsScanned)
		assert.Equal(1, preview.ParticipantsBound)
		assert.Zero(preview.Conflicts)
		bound, err := st.PersonForParticipantsContext(t.Context(), []int64{participant})
		require.NoError(err)
		assert.Nil(bound)
		current, err := st.GetPersonContext(t.Context(), person.ID)
		require.NoError(err)
		assert.Equal(person.Revision, current.Revision)
		revision, err := st.IdentityRevision()
		require.NoError(err)
		assert.Equal(before, revision)
	})
	t.Run("undo", func(t *testing.T) {
		assert := Assert.New(t)
		require := Require.New(t)
		st, account, book := storetest.NewCardDAVStore(t)
		participant, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
		require.NoError(err)
		card := remoteResource(book.CanonicalURL+"alex.vcf", "undo-alex", "Alex Example", "alex@example.test", "one")
		applyParticipantBindingCards(t, st, account, book, card)
		require.True(bindingOwned(t, st, participant))
		preview, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{DryRun: true, Undo: true})
		require.NoError(err)
		assert.Equal(1, preview.ParticipantsUnbound)
		assert.Equal([]int64{participant}, bindingCardPerson(t, st, book, card.Href).ParticipantIDs)
		result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{Undo: true})
		require.NoError(err)
		assert.Equal(1, result.ParticipantsUnbound)
		assert.Empty(bindingCardPerson(t, st, book, card.Href).ParticipantIDs)
		applyParticipantBindingCards(t, st, account, book)
		assert.Equal([]int64{participant}, bindingCardPerson(t, st, book, card.Href).ParticipantIDs)
	})
	t.Run("later arrival", func(t *testing.T) {
		assert := Assert.New(t)
		require := Require.New(t)
		st, account, book := storetest.NewCardDAVStore(t)
		card := remoteResource(book.CanonicalURL+"alex.vcf", "later-alex", "Alex Example", "alex@example.test", "one")
		applyParticipantBindingCards(t, st, account, book, card)
		participant, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
		require.NoError(err)
		applyParticipantBindingCards(t, st, account, book)
		assert.Equal([]int64{participant}, bindingCardPerson(t, st, book, card.Href).ParticipantIDs)
		assert.True(bindingOwned(t, st, participant))
	})
}

func TestCardDAVParticipantBindingConflictsNeverSteal(t *testing.T) {
	t.Run("manual alias after binding", func(t *testing.T) {
		assert := Assert.New(t)
		require := Require.New(t)
		st, account, book := storetest.NewCardDAVStore(t)
		primary, err := st.EnsureParticipant("shared@example.test", "Primary", "example.test")
		require.NoError(err)
		alias, err := st.EnsureParticipant("other@example.test", "Other", "example.test")
		require.NoError(err)
		card := remoteResource(book.CanonicalURL+"order.vcf", "order", "Card", "shared@example.test", "one")
		applyParticipantBindingCards(t, st, account, book, card)
		person := bindingCardPerson(t, st, book, card.Href)
		require.Equal([]int64{primary}, person.ParticipantIDs)
		require.True(bindingOwned(t, st, primary))
		owner, _, err := st.CreatePersonFromParticipant(alias)
		require.NoError(err)
		require.NoError(st.SetParticipantIdentifier(alias, "email", "SHARED@example.test"))
		card.RemoteETag, card.SemanticHash = "two", "two"
		applyParticipantBindingCards(t, st, account, book, card)
		result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{})
		require.NoError(err)
		assert.ElementsMatch([]store.CardDAVParticipantBindingConflict{
			{ParticipantID: primary, PersonIDs: []int64{person.ID, owner.ID}, Reason: "existing_person"},
			{ParticipantID: alias, PersonIDs: []int64{person.ID, owner.ID}, Reason: "existing_person"},
		}, result.ConflictDetails)
		bound, err := st.PersonForParticipantsContext(t.Context(), []int64{primary})
		require.NoError(err)
		assert.Nil(bound)
		owner, err = st.GetPersonContext(t.Context(), owner.ID)
		require.NoError(err)
		assert.Equal([]int64{alias}, owner.ParticipantIDs)
	})
}

func TestCardDAVParticipantBindingCardJoinsArchivedOwner(t *testing.T) {
	for _, kind := range []string{"phone", "email aliases"} {
		t.Run(kind, func(t *testing.T) {
			assert := Assert.New(t)
			require := Require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			var ownerID, otherID int64
			var err error
			card := remoteResource(book.CanonicalURL+"shared-holder.vcf", "shared-holder", "Shared", "shared@example.test", "one")
			if kind == "phone" {
				old, err := st.EnsureParticipantByPhone(t.Context(), "+12025550101", "Old", "imessage")
				require.NoError(err)
				ownerID, err = st.EnsureParticipantByPhone(t.Context(), "+12025550102", "Owner", "whatsapp")
				require.NoError(err)
				require.NoError(st.MergeParticipants(old, ownerID))
				otherID, err = st.EnsureParticipantByPhone(t.Context(), "+12025550101", "Other", "imessage")
				require.NoError(err)
				card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:shared-holder\r\nFN:Shared\r\nTEL:+12025550101\r\nEND:VCARD\r\n")
				card.Emails = nil
				card.Phones = []string{"+12025550101"}
			} else {
				ownerID, err = st.EnsureParticipant("owner@example.test", "Owner", "example.test")
				require.NoError(err)
				otherID, err = st.EnsureParticipant("other@example.test", "Other", "example.test")
				require.NoError(err)
				require.NoError(st.SetParticipantIdentifier(ownerID, "imessage", "shared@example.test"))
				require.NoError(st.SetParticipantIdentifier(otherID, "email", "shared@example.test"))
			}
			require.NotEqual(ownerID, otherID)
			owner, _, err := st.CreatePersonFromParticipant(ownerID)
			require.NoError(err)
			applyParticipantBindingCards(t, st, account, book, card)
			person := bindingCardPerson(t, st, book, card.Href)
			assert.Equal(owner.ID, person.ID)
			result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{})
			require.NoError(err)
			assert.Empty(result.ConflictDetails)
			assert.False(bindingOwned(t, st, ownerID))
			other, err := st.PersonForParticipantsContext(t.Context(), []int64{otherID})
			require.NoError(err)
			require.NotNil(other)
			assert.Equal(owner.ID, other.ID)
			assert.True(bindingOwned(t, st, otherID))
		})
	}
}

func TestCardDAVParticipantBindingPrimaryAndAliasHoldersBindIndependently(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	absorbed, err := st.EnsureParticipant("absorbed@example.test", "Absorbed", "example.test")
	require.NoError(err)
	third, err := st.EnsureParticipant("third@example.test", "Third", "example.test")
	require.NoError(err)
	require.NoError(st.SetParticipantIdentifier(third, "email", "absorbed@example.test"))
	card := remoteResource(book.CanonicalURL+"collision.vcf", "email-collision", "Absorbed", "ABSORBED@example.test", "one")
	applyParticipantBindingCards(t, st, account, book, card)
	person := bindingCardPerson(t, st, book, card.Href)
	assert.ElementsMatch([]int64{absorbed, third}, person.ParticipantIDs)
	var links int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participant_links`).Scan(&links))
	assert.Zero(links)
}

func TestCardDAVParticipantBindingPhoneAdmission(t *testing.T) {
	for _, tc := range []struct {
		raw, phone string
		bound      bool
	}{
		{"+1 202/555-0100", "+12025550100", true},
		{"0012025550100", "+12025550100", true},
		{"12025550100", "+12025550100", false},
		{"+202-555-0100 ext 99", "+202555010099", false},
		{"tel:+12025550100;ext=99", "+12025550100", false},
		{"tel:+12025550100;phone-context=example.test", "+12025550100", false},
		{"+1\u00a0202-555-0100", "+12025550100", true},
		{"tel:555-0100;phone-context=+1-202", "+12025550100", true},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			assert := Assert.New(t)
			require := Require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			id, err := st.EnsureParticipantByPhone(t.Context(), tc.phone, "Phone Example", "phone")
			require.NoError(err)
			card := remoteResource(book.CanonicalURL+"phone.vcf", "phone-card", "Phone Example", "unmatched@example.test", "one")
			card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:phone-card\r\nFN:Phone Example\r\nTEL:" + tc.raw + "\r\nEND:VCARD\r\n")
			card.Phones, card.Emails = []string{tc.raw}, nil
			applyParticipantBindingCards(t, st, account, book, card)
			person, err := st.PersonForParticipantsContext(t.Context(), []int64{id})
			require.NoError(err)
			if tc.bound {
				require.NotNil(person)
				assert.Equal(bindingCardPerson(t, st, book, card.Href).ID, person.ID)
			} else {
				assert.Nil(person)
			}
		})
	}
	t.Run("scoped beeper identifier", func(t *testing.T) {
		require := Require.New(t)
		st, account, book := storetest.NewCardDAVStore(t)
		_, err := st.EnsureParticipantByIdentifier("beeper", "+12025550101", "Alex Example")
		require.NoError(err)
		require.NoError(st.ClassifyParticipantIdentifierServiceContext(t.Context(), "beeper", "+12025550101", nil, new("account"), new("example")))
		card := remoteResource(book.CanonicalURL+"scoped.vcf", "scoped-card", "Alex Example", "unmatched@example.test", "one")
		card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:scoped-card\r\nFN:Alex Example\r\nTEL:+12025550101\r\nEND:VCARD\r\n")
		card.Emails = nil
		card.Phones = []string{"+12025550101"}
		applyParticipantBindingCards(t, st, account, book, card)
		require.Empty(bindingCardPerson(t, st, book, card.Href).ParticipantIDs)
	})
}

func cardDAVBeeperObserver(t *testing.T, st *store.Store, source *store.Source, room int64) func(string, string, string, store.Provenance) int64 {
	t.Helper()
	require := Require.New(t)
	ctx := t.Context()
	return func(identifier, user, slug string, provenance store.Provenance) int64 {
		t.Helper()
		service, err := st.ResolveCommunicationServiceContext(ctx, slug)
		require.NoError(err)
		id, err := st.EnsureParticipantByIdentifierContext(ctx, "beeper", identifier, "")
		require.NoError(err)
		require.NoError(st.ClassifyParticipantIdentifierServiceContext(ctx, "beeper", identifier, &service.ID, nil, nil))
		key := beeperidentity.Fallback(source.Identifier, user)
		_, err = st.RecordContactObservationContext(ctx, id, store.ParticipantContactObservationInput{
			SourceID: &source.ID, ConversationID: &room, ServiceSlug: &service.Slug,
			AddressKind: store.ContactAddressProviderIdentity, OriginalValue: key, ProviderUserID: &key,
			Envelope: store.ValueEnvelopeInput{Source: provenance, SourceRef: new("beeper:" + source.Identifier + ":" + user)},
		})
		require.NoError(err)
		return id
	}
}

func TestCardDAVParticipantBindingBeeperIMessageCloudExplicitPhone(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)
	ctx := t.Context()
	st, account, book := storetest.NewCardDAVStore(t)
	source, err := st.GetOrCreateSourceContext(ctx, "beeper", "imessage:example")
	require.NoError(err)
	observe := cardDAVBeeperObserver(t, st, source, storetest.FullObservationRoom(t, st, source.ID))
	const phone = "+12025550101"
	const user = "@_alex_imessagecloud_+12025550100:beeper.com"
	key := beeperidentity.Fallback(source.Identifier, user)
	participant, err := st.EnsureParticipantByPhone(ctx, phone, "", "beeper")
	require.NoError(err)
	require.NoError(st.SetParticipantIdentifierContext(ctx, participant, "beeper", key))
	require.Equal(participant, observe(key, user, "imessage", store.ProvenanceArchiveObservation))

	// A phone stored only as an unscoped identifier also takes precedence.
	const other = "@_sam_imessagecloud_+12025550100:beeper.com"
	alias := observe(beeperidentity.Fallback(source.Identifier, other), other, "imessage", store.ProvenanceArchiveObservation)
	require.NoError(st.SetParticipantIdentifierContext(ctx, alias, "phone", phone))
	explicit := phoneCard(book, "explicit", phone)
	embedded := phoneCard(book, "embedded", "+12025550100")
	applyParticipantBindingCards(t, st, account, book, explicit)
	want := []int64{participant, alias}
	require.ElementsMatch(want, bindingCardPerson(t, st, book, explicit.Href).ParticipantIDs)

	applyParticipantBindingCards(t, st, account, book, embedded)
	assert.ElementsMatch(want, bindingCardPerson(t, st, book, explicit.Href).ParticipantIDs)
	assert.Empty(bindingCardPerson(t, st, book, embedded.Href).ParticipantIDs)
	preview, err := st.ReconcileCardDAVParticipantBindingsContext(ctx, store.CardDAVParticipantBindingOptions{DryRun: true})
	require.NoError(err)
	assert.Empty(preview.ConflictDetails)
}

func TestCardDAVParticipantBindingBeeperIMessageCloud(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)
	ctx := t.Context()
	st, account, book := storetest.NewCardDAVStore(t)
	source, err := st.GetOrCreateSourceContext(ctx, "beeper", "imessage:éxample")
	require.NoError(err)
	const roomID = "!synthetic:beeper.com"
	room, err := st.EnsureConversation(ctx, source.ID, roomID, "Synthetic")
	require.NoError(err)
	require.NoError(st.SetConversationPolicyOverride(ctx, source.ID, roomID, conversationpolicy.Full))
	observeAs := cardDAVBeeperObserver(t, st, source, room)

	observe := func(identifier, user string) int64 {
		t.Helper()
		return observeAs(identifier, user, "imessage", store.ProvenanceArchiveObservation)
	}
	const user = "@_alex_imessagecloud_+12025550100:beeper.com"
	ghost := observe(beeperidentity.Fallback(source.Identifier, user), user)
	const legacy = "@_sam_imessagecloud_+12025550100:beeper.com"
	observe(legacy, legacy) // Legacy raw IDs have no account ownership.
	for _, invalid := range []string{
		"prefix:" + user,
		"@_alex_imessagecloud_+12025550100:beeper.com.example.test",
		"@_alex_imessagecloud_2025550100:beeper.com",
		"@_alex_imessagecloud_+12025550100;ext=1:beeper.com",
		"@_alex_other_imessagecloud_+12025550100:beeper.com",
		"@_alex_imessagecloud_+12025550101:beeper.com",
	} {
		observe(beeperidentity.Fallback(source.Identifier, invalid), invalid)
	}
	observe(beeperidentity.Fallback("another-account", user), user)
	observe("beeper:1:"+source.Identifier+":"+beeperidentity.EncodePart(user), user)
	const wrongService = "@_other_imessagecloud_+12025550100:beeper.com"
	observeAs(beeperidentity.Fallback(source.Identifier, wrongService), wrongService, "telegram", store.ProvenanceArchiveObservation)
	const declared = "@_declared_imessagecloud_+12025550100:beeper.com"
	observeAs(beeperidentity.Fallback(source.Identifier, declared), declared, "imessage", store.ProvenanceUser)
	service, err := st.ResolveCommunicationServiceContext(ctx, "imessage")
	require.NoError(err)
	unobserved := beeperidentity.Fallback(source.Identifier, "@_unobserved_imessagecloud_+12025550100:beeper.com")
	_, err = st.EnsureParticipantByIdentifierContext(ctx, "beeper", unobserved, "")
	require.NoError(err)
	require.NoError(st.ClassifyParticipantIdentifierServiceContext(ctx, "beeper", unobserved, &service.ID, nil, nil))
	const scoped = "@_scoped_imessagecloud_+12025550100:beeper.com"
	scopedKey := beeperidentity.Fallback(source.Identifier, scoped)
	observe(scopedKey, scoped)
	require.NoError(st.ClassifyParticipantIdentifierServiceContext(ctx, "beeper", scopedKey, &service.ID, new("account"), &source.Identifier))

	plain, err := st.EnsureParticipantByPhone(ctx, "+12025550100", "Example", "imessage")
	require.NoError(err)
	card := phoneCard(book, "cloud", "tel:+1-202-555-0100")
	applyParticipantBindingCards(t, st, account, book, card)
	require.ElementsMatch([]int64{ghost, plain}, bindingCardPerson(t, st, book, card.Href).ParticipantIDs)
	require.True(bindingOwned(t, st, ghost))
	assert.Zero(storetest.TableRowCount(t, st, "participant_links"))

	// Multiple observations for one anchor must not repeat the component
	// lookups for other participants holding the same phone.
	logs := captureAttachmentQueryLogs(t)
	previewQueries := func() int {
		t.Helper()
		logs.Reset()
		_, err := st.ReconcileCardDAVParticipantBindingsContext(ctx, store.CardDAVParticipantBindingOptions{DryRun: true})
		require.NoError(err)
		return strings.Count(logs.String(), `"msg":"sql`)
	}
	before := previewQueries()
	require.Positive(before)
	_, err = st.GetOrCreateSourceContext(ctx, "beeper", "another-account")
	require.NoError(err)
	_, err = st.RecordContactObservationContext(ctx, ghost, store.ParticipantContactObservationInput{
		SourceID: &source.ID, ConversationID: &room, ServiceSlug: &service.Slug,
		AddressKind: store.ContactAddressEmail, OriginalValue: "alex@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: new("beeper:" + source.Identifier + ":" + user)},
	})
	require.NoError(err)
	assert.Equal(before, previewQueries())

	// Two verified bridge IDs on one participant can name the same phone.
	const second = "@_alex2_imessagecloud_+12025550100:beeper.com"
	secondKey := beeperidentity.Fallback(source.Identifier, second)
	require.NoError(st.SetParticipantIdentifierContext(ctx, ghost, "beeper", secondKey))
	require.Equal(ghost, observe(secondKey, second))
	assert.Equal(before, previewQueries())

	// A temporarily unreadable phone on the same card preserves both
	// kinds of automatic phone membership.
	unreadable := card
	unreadable.RemoteETag, unreadable.SemanticHash = "two", "unreadable"
	unreadable.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:2.1\r\nUID:cloud\r\nFN:Alex Example\r\nTEL;CHARSET=NO-SUCH-CHARSET:123\r\nEND:VCARD\r\n")
	unreadable.Phones = nil
	applyParticipantBindingCards(t, st, account, book, unreadable)
	assert.ElementsMatch([]int64{ghost, plain}, bindingCardPerson(t, st, book, card.Href).ParticipantIDs)

	_, err = st.ReconcileCardDAVParticipantBindingsContext(ctx, store.CardDAVParticipantBindingOptions{Undo: true})
	require.NoError(err)
	assert.Empty(bindingCardPerson(t, st, book, card.Href).ParticipantIDs)

	// A manual ghost owner blocks binding without attracting the new card.
	const manual = "@_manual_imessagecloud_+12025550102:beeper.com"
	member := observe(beeperidentity.Fallback(source.Identifier, manual), manual)
	owner, _, err := st.CreatePersonFromParticipantContext(ctx, member)
	require.NoError(err)
	other := phoneCard(book, "other", "+12025550102")
	applyParticipantBindingCards(t, st, account, book, card, other)
	mapped := bindingCardPerson(t, st, book, other.Href)
	assert.NotEqual(owner.ID, mapped.ID)
	assert.Empty(mapped.ParticipantIDs)
	preview, err := st.ReconcileCardDAVParticipantBindingsContext(ctx, store.CardDAVParticipantBindingOptions{DryRun: true})
	require.NoError(err)
	assert.Equal([]store.CardDAVParticipantBindingConflict{
		{ParticipantID: member, PersonIDs: []int64{owner.ID, mapped.ID}, Reason: "existing_person"},
	}, preview.ConflictDetails)

	require.NoError(st.SetConversationPolicyOverride(ctx, source.ID, roomID, conversationpolicy.Cold))
	require.True(bindingOwned(t, st, ghost), "policy changes wait for CardDAV reconciliation")
	preview, err = st.ReconcileCardDAVParticipantBindingsContext(ctx, store.CardDAVParticipantBindingOptions{DryRun: true})
	require.NoError(err)
	assert.Equal(1, preview.ParticipantsUnbound)
	applyParticipantBindingCards(t, st, account, book)
	assert.Equal([]int64{plain}, bindingCardPerson(t, st, book, card.Href).ParticipantIDs)
}

func TestCardDAVParticipantBindingManualPromotionAndLinkConfirmOwnership(t *testing.T) {
	for _, action := range []string{"promote", "link", "repeat-link"} {
		t.Run(action, func(t *testing.T) {
			assert := Assert.New(t)
			require := Require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			a, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
			require.NoError(err)
			b, err := st.EnsureParticipant("alias@example.test", "Alias Example", "example.test")
			require.NoError(err)
			if action == "repeat-link" {
				_, err = st.LinkParticipants(a, b)
				require.NoError(err)
			}
			card := remoteResource(book.CanonicalURL+"manual.vcf", "manual-card", "Alex Example", "alex@example.test", "one")
			applyParticipantBindingCards(t, st, account, book, card)
			require.True(bindingOwned(t, st, a))
			if action == "promote" {
				_, _, err = st.CreatePersonFromParticipant(a)
			} else {
				_, err = st.LinkParticipants(a, b)
			}
			require.NoError(err)
			assert.False(bindingOwned(t, st, a))
			_, err = st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{Undo: true})
			require.NoError(err)
			person := bindingCardPerson(t, st, book, card.Href)
			assert.Contains(person.ParticipantIDs, a)
		})
	}
}

func TestCardDAVParticipantBindingEmailIdentifiersAndEncoding(t *testing.T) {
	for _, tc := range []struct {
		name, kind, value, email, property string
	}{
		{"legacy encoding", "email", "josé@example.test", "jos=E9@example.test", "EMAIL;CHARSET=ISO-8859-1;ENCODING=QUOTED-PRINTABLE:jos=E9@example.test"},
		{"imessage alias", "imessage", "Alias@Example.test", "alias@example.test", "EMAIL:alias@example.test"},
		{"synctech", "synctech_sms", "Alex@Example.Test", "alex@example.test", "EMAIL:alex@example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := Assert.New(t)
			require := Require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			var id int64
			var err error
			switch tc.kind {
			case "email":
				id, err = st.EnsureParticipant(tc.value, "Alex", "example.test")
			case "imessage":
				id, err = st.EnsureParticipantByPhone(t.Context(), "+12025550100", "Alex", "imessage")
				require.NoError(err)
				err = st.SetParticipantIdentifier(id, "imessage", tc.value)
			default:
				id, err = st.EnsureParticipantByIdentifier(tc.kind, tc.value, "Alex")
			}
			require.NoError(err)
			card := remoteResource(book.CanonicalURL+"email.vcf", "email-card", "Alex", tc.email, "one")
			card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:2.1\r\nUID:email-card\r\nFN:Alex\r\n" + tc.property + "\r\nEND:VCARD\r\n")
			applyParticipantBindingCards(t, st, account, book, card)
			person, err := st.PersonForParticipantsContext(t.Context(), []int64{id})
			require.NoError(err)
			require.NotNil(person)
			assert.Equal(bindingCardPerson(t, st, book, card.Href).ID, person.ID)
		})
	}
}

func TestCardDAVParticipantBindingCandidateOwnership(t *testing.T) {
	t.Run("automatic membership", func(t *testing.T) {
		for _, mode := range []string{"system", "user", "stale-system"} {
			t.Run(mode, func(t *testing.T) {
				assert := Assert.New(t)
				require := Require.New(t)
				st, account, book := storetest.NewCardDAVStore(t)
				a, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
				require.NoError(err)
				b, err := st.EnsureParticipant("other@example.test", "Other Example", "example.test")
				require.NoError(err)
				card := remoteResource(book.CanonicalURL+"candidate.vcf", "candidate-card", "Alex Example", "alex@example.test", "one")
				applyParticipantBindingCards(t, st, account, book, card)
				candidate, _, err := st.UpsertIdentityMatchCandidateContext(t.Context(), store.IdentityMatchCandidateInput{LeftKind: store.IdentityMatchParticipant, LeftID: a, RightKind: store.IdentityMatchParticipant, RightID: b, Basis: store.IdentityMatchStableProviderID, NormalizedValue: new("synthetic-provider-id"), State: store.IdentityMatchStateCandidate, Source: store.ProvenanceUser})
				require.NoError(err)
				switch mode {
				case "system", "user":
					_, _, err = st.AcceptIdentityMatchCandidateContext(t.Context(), candidate.ID, mode, nil)
					require.NoError(err)
				case "stale-system":
					stale, err := st.DecideIdentityMatchCandidateContext(t.Context(), candidate.ID, store.IdentityMatchStateAccepted, "system", nil)
					require.NoError(err)
					_, err = st.DecideIdentityMatchCandidateContext(t.Context(), candidate.ID, store.IdentityMatchStateAccepted, "user", nil)
					require.NoError(err)
					require.NoError(st.ApplyAcceptedIdentityMatchSnapshotForTest(t.Context(), stale, "system"))
				}
				automatic := mode == "system"
				assert.Equal(automatic, bindingOwned(t, st, a))
				assert.Equal(automatic, bindingOwned(t, st, b))
			})
		}
	})
	t.Run("mixed membership", func(t *testing.T) {
		for _, actor := range []string{"system", "user"} {
			t.Run(actor, func(t *testing.T) {
				assert := Assert.New(t)
				require := Require.New(t)
				st, account, book := storetest.NewCardDAVStore(t)
				a, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
				require.NoError(err)
				other, err := st.EnsureParticipant("work@example.test", "Alex Example", "example.test")
				require.NoError(err)
				_, err = st.LinkParticipants(a, other)
				require.NoError(err)
				person, _, err := st.CreatePersonFromParticipant(a)
				require.NoError(err)
				_, err = st.UnlinkParticipants(a, other)
				require.NoError(err)
				b, err := st.EnsureParticipant("alias@example.test", "Alex Example", "example.test")
				require.NoError(err)
				card := remoteResource(book.CanonicalURL+"mixed-ownership.vcf", person.VCardUID, "Alex Example", "alex@example.test", "one")
				card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + person.VCardUID + "\r\nFN:Alex Example\r\nEMAIL:alex@example.test\r\nEMAIL:alias@example.test\r\nEND:VCARD\r\n")
				card.Emails = []string{"alex@example.test", "alias@example.test"}
				applyParticipantBindingCards(t, st, account, book, card)
				assert.Equal(person.ID, bindingCardPerson(t, st, book, card.Href).ID)
				assert.False(bindingOwned(t, st, a))
				require.True(bindingOwned(t, st, b))

				candidate, _, err := st.UpsertIdentityMatchCandidateContext(t.Context(), store.IdentityMatchCandidateInput{
					LeftKind: store.IdentityMatchParticipant, LeftID: a,
					RightKind: store.IdentityMatchParticipant, RightID: b,
					Basis: store.IdentityMatchStableProviderID, NormalizedValue: new("synthetic-provider-id"),
					State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation,
				})
				require.NoError(err)
				_, _, err = st.AcceptIdentityMatchCandidateContext(t.Context(), candidate.ID, actor, nil)
				require.NoError(err)
				assert.False(bindingOwned(t, st, a))
				assert.Equal(actor == "system", bindingOwned(t, st, b))

				result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{Undo: true})
				require.NoError(err)
				if actor == "system" {
					assert.Equal(1, result.ParticipantsUnbound)
					assert.True(storetest.LinkedPair(t, st, a, b))
					assert.ElementsMatch([]int64{a, other}, bindingCardPerson(t, st, book, card.Href).ParticipantIDs)
				} else {
					assert.Zero(result.ParticipantsUnbound)
					assert.ElementsMatch([]int64{a, b, other}, bindingCardPerson(t, st, book, card.Href).ParticipantIDs)
				}
				shared, err := st.ProfilePeersContext(t.Context(), []int64{b})
				require.NoError(err)
				assert.Equal([]int64{other}, shared[b], "the linked alias represents a profile shared with the work address")
			})
		}
	})
}

func TestCardDAVParticipantBindingMergedAliasRemainsClaimed(t *testing.T) {
	t.Run("email", func(t *testing.T) {
		assert := Assert.New(t)
		require := Require.New(t)
		st, account, book := storetest.NewCardDAVStore(t)
		a, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
		require.NoError(err)
		b, err := st.EnsureParticipant("survivor@example.test", "Survivor Example", "example.test")
		require.NoError(err)
		card := remoteResource(book.CanonicalURL+"collapse.vcf", "collapse-card", "Alex Example", "alex@example.test", "one")
		applyParticipantBindingCards(t, st, account, book, card)
		require.NoError(st.MergeParticipants(a, b))
		assert.True(bindingOwned(t, st, b))
		result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{})
		require.NoError(err)
		assert.Zero(result.ParticipantsBound)
		assert.Zero(result.ParticipantsUnbound)
		assert.True(bindingOwned(t, st, b))
		card = remoteResource(card.Href, card.RemoteUID, "Remote Updated", "alex@example.test", "two")
		card.SemanticHash = "updated-baseline"
		applyParticipantBindingCards(t, st, account, book, card)
		assert.Equal("Remote Updated", *bindingCardPerson(t, st, book, card.Href).DisplayName)

		undo, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{Undo: true})
		require.NoError(err)
		assert.Equal(1, undo.ParticipantsUnbound)
		assert.Empty(bindingCardPerson(t, st, book, card.Href).ParticipantIDs)
	})
	t.Run("phone", func(t *testing.T) {
		for _, identifierType := range []string{"imessage", "google_voice", "imazing_csv", "beeper", "chatwoot"} {
			t.Run(identifierType, func(t *testing.T) {
				assert := Assert.New(t)
				require := Require.New(t)
				st, account, book := storetest.NewCardDAVStore(t)
				absorbed, err := st.EnsureParticipantByPhone(t.Context(), "+12025550101", "Alex Example", identifierType)
				require.NoError(err)
				survivor, err := st.EnsureParticipantByPhone(t.Context(), "+12025550102", "Alex Example", "beeper")
				require.NoError(err)
				card := remoteResource(book.CanonicalURL+"phone-alias.vcf", "phone-alias-card", "Alex Example", "unmatched@example.test", "one")
				card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:phone-alias-card\r\nFN:Alex Example\r\nTEL:+12025550101\r\nEND:VCARD\r\n")
				card.Emails = nil
				card.Phones = []string{"+12025550101"}
				applyParticipantBindingCards(t, st, account, book, card)
				require.True(bindingOwned(t, st, absorbed))
				require.NoError(st.MergeParticipants(absorbed, survivor))
				require.True(bindingOwned(t, st, survivor))

				result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{})
				require.NoError(err)
				assert.Zero(result.ParticipantsBound)
				assert.Zero(result.ParticipantsUnbound)
				assert.Equal([]int64{survivor}, bindingCardPerson(t, st, book, card.Href).ParticipantIDs)
				assert.True(bindingOwned(t, st, survivor))
			})
		}
	})
}

func TestCardDAVParticipantBindingLifecycleCleanup(t *testing.T) {
	for _, test := range []struct {
		action  string
		tracked bool
	}{{"delete", false}, {"demote", true}, {"discovery", true}, {"conflict-edit", true}, {"conflict-reset", true}, {"publication-commit", true}} {
		t.Run(test.action+"/tracked="+strconv.FormatBool(test.tracked), func(t *testing.T) {
			assert := Assert.New(t)
			require := Require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			id, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
			require.NoError(err)
			card := remoteResource(book.CanonicalURL+"lifecycle.vcf", "lifecycle-card", "Alex Example", "alex@example.test", "one")
			applyParticipantBindingCards(t, st, account, book, card)
			require.True(bindingOwned(t, st, id))
			person := bindingCardPerson(t, st, book, card.Href)
			if test.tracked {
				_, err = st.SetPersonTrackingContext(t.Context(), person.ID, true)
				require.NoError(err)
			}
			before, err := st.IdentityRevision()
			require.NoError(err)
			switch test.action {
			case "delete":
				books, readErr := st.ListCardDAVAddressBooksContext(t.Context(), store.AllCardDAVAccounts)
				require.NoError(readErr)
				_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), store.CardDAVSyncPlan{AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration, SyncRevision: books[0].SyncRevision, RemovedHrefs: []string{card.Href}})
			case "demote":
				err = st.SetCardDAVBookRolesContext(t.Context(), book.ID, store.CardDAVBookRoles{IsLookupSource: true}, nil)
			case "discovery":
				allowed := true
				_, _, err = st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{BaseURL: "https://contacts.example/dav", Username: "alice", PrincipalURL: "https://contacts.example/principal/alice/", HomeURL: "https://contacts.example/books/alice/", Books: []store.CardDAVDiscoveredBook{{CanonicalURL: "https://contacts.example/books/alice/replacement/", DisplayName: "Replacement", CanCreate: &allowed}}})
			case "conflict-reset":
				mapping, readErr := st.GetCardDAVResourceContext(t.Context(), book.ID, card.Href)
				require.NoError(readErr)
				snapshot, readErr := st.LoadPersonVCardSnapshotContext(t.Context(), person.ID)
				require.NoError(readErr)
				capture := conflictCapture(mapping)
				capture.LocalHash = snapshot.Fingerprint
				capture.LocalBody = card.RemoteBody
				capture.RemoteBody = card.RemoteBody
				conflict, readErr := st.RecordCardDAVConflictContext(t.Context(), capture)
				require.NoError(readErr)
				require.NoError(st.ApproveCardDAVConflictLocalContext(t.Context(), conflictApprovalPlan(t, st, conflict.ID)))
				conflict, readErr = st.GetCardDAVConflictContext(t.Context(), conflict.ID)
				require.NoError(readErr)
				pending, readErr := st.PrepareCardDAVConflictLocalContext(t.Context(), store.CardDAVConflictLocalPlan{ConflictID: conflict.ID, ExpectedMappingRevision: conflict.MappingRevision, RemoteETag: conflict.RemoteETag, OutgoingSemanticHash: "approved"})
				require.NoError(readErr)
				remote := store.CardDAVRemoteResource{Href: pending.Href, RemoteETag: `"different"`, RemoteBody: []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:lifecycle-card\r\nFN:Alex Example\r\nEND:VCARD\r\n"), SemanticHash: "different"}
				err = st.ResetCardDAVConflictLocalIntentContext(t.Context(), *pending, remote, false)
			case "publication-commit":
				snapshot, readErr := st.LoadPersonVCardSnapshotContext(t.Context(), person.ID)
				require.NoError(readErr)
				card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:lifecycle-card\r\nFN:Alex Example\r\nEND:VCARD\r\n")
				card.Emails = nil
				card.RemoteETag, card.SemanticHash = "two", "changed"
				pending, readErr := st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{PersonID: person.ID, Desired: true, AddressBookID: book.ID, Href: card.Href, OutgoingBody: card.RemoteBody, OutgoingSemanticHash: card.SemanticHash, LocalHash: snapshot.Fingerprint})
				require.NoError(readErr)
				err = st.CommitCardDAVPublicationContext(t.Context(), store.CardDAVCanonicalMutation{Publication: *pending, Remote: card})
			default:
				recordBindingConflict(t, st, book.ID, card, person.ID, []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Changed Example\r\nEND:VCARD\r\n"))
			}
			require.NoError(err)
			bound, err := st.PersonForParticipantsContext(t.Context(), []int64{id})
			require.NoError(err)
			assert.Nil(bound)
			if test.tracked {
				_, err = st.GetPersonContext(t.Context(), person.ID)
				assert.NoError(err)
			} else {
				after, err := st.IdentityRevision()
				require.NoError(err)
				assert.Greater(after, before)
				_, err = st.GetPersonContext(t.Context(), person.ID)
				assert.ErrorIs(err, store.ErrPersonNotFound)
			}
		})
	}
}

func TestCardDAVParticipantBindingActiveMergeAllowsIndependentMembership(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	a, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
	require.NoError(err)
	b, err := st.EnsureParticipant("blair@example.test", "Blair Example", "example.test")
	require.NoError(err)
	first := remoteResource(book.CanonicalURL+"merge-first.vcf", "merge-first-card", "Alex Example", "alex@example.test", "one")
	first.Emails = []string{"alex@example.test", "late@example.test"}
	first.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:merge-first-card\r\nFN:Alex Example\r\nEMAIL:alex@example.test\r\nEMAIL:late@example.test\r\nEND:VCARD\r\n")
	second := remoteResource(book.CanonicalURL+"merge-second.vcf", "merge-second-card", "Blair Example", "blair@example.test", "one")
	applyParticipantBindingCards(t, st, account, book, first, second)
	left, right := bindingCardPerson(t, st, book, first.Href), bindingCardPerson(t, st, book, second.Href)
	merged, err := st.MergePersonsContext(t.Context(), store.PersonMergeRequest{
		SurvivorID: left.ID, AbsorbedID: right.ID,
		ExpectedSurvivorRevision: left.Revision, ExpectedAbsorbedRevision: right.Revision,
		IdempotencyKey: "carddav-active-merge-noop", Actor: "test",
	})
	require.NoError(err)
	assert.False(bindingOwned(t, st, a))
	assert.False(bindingOwned(t, st, b))
	undo, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{Undo: true})
	require.NoError(err)
	assert.Zero(undo.ParticipantsUnbound)

	late, err := st.EnsureParticipant("late@example.test", "Late Example", "example.test")
	require.NoError(err)
	preview, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{DryRun: true})
	require.NoError(err)
	assert.Empty(preview.ConflictDetails)
	assert.Zero(preview.Conflicts)
	assert.Equal(1, preview.ParticipantsBound)
	assert.Zero(preview.ParticipantsUnbound)

	result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{})
	require.NoError(err)
	assert.Equal(preview, result)
	assert.True(bindingOwned(t, st, late))
	current, err := st.GetPersonContext(t.Context(), merged.Person.ID)
	require.NoError(err)
	assert.ElementsMatch([]int64{a, b, late}, current.ParticipantIDs)
	var lineageCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM person_merge_participants WHERE participant_id = ?`), late).Scan(&lineageCount))
	assert.Zero(lineageCount, "automatic bindings must not inherit merge lineage")
	noop, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{DryRun: true})
	require.NoError(err)
	assert.Zero(noop.Conflicts)
	assert.Zero(noop.ParticipantsBound)

	participants := []int64{b}

	split, err := st.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{
		SourcePersonID: merged.Person.ID, MergeID: merged.Merge.ID, ParticipantIDs: participants,
		ExpectedSourceRevision: current.Revision, IdempotencyKey: "carddav-active-merge-split", Actor: "test",
	})
	require.NoError(err)
	assert.False(bindingOwned(t, st, a))
	assert.False(bindingOwned(t, st, b))
	result, err = st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{})
	require.NoError(err)
	assert.Zero(result.Conflicts)
	assert.Zero(result.ParticipantsBound)
	latePerson, err := st.PersonForParticipantsContext(t.Context(), []int64{late})
	require.NoError(err)
	require.NotNil(latePerson)
	assert.Equal(split.SourcePerson.ID, latePerson.ID)
	assert.True(bindingOwned(t, st, late))
	absorbedPerson, err := st.PersonForParticipantsContext(t.Context(), []int64{b})
	require.NoError(err)
	require.NotNil(absorbedPerson)
	assert.Equal(split.NewPerson.ID, absorbedPerson.ID)
}

func TestCardDAVParticipantBindingLegacyOwnershipMigration(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)
	st, _, _ := storetest.NewCardDAVStore(t)
	id, err := st.EnsureParticipant("legacy@example.test", "Legacy Example", "example.test")
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(id)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE person_participants DROP COLUMN carddav_owned`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE carddav_sync_runs DROP COLUMN binding_conflicts`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE archive_metadata SET value = ? WHERE key = 'schema_version'`), strconv.Itoa(store.SchemaVersion-1))
	require.NoError(err)
	require.NoError(st.InitSchemaContext(t.Context()))
	_, err = st.ListCardDAVSyncRunsContext(t.Context(), 10, nil, store.AllCardDAVAccounts)
	require.NoError(err)
	assert.False(bindingOwned(t, st, id))
	current, err := st.GetPersonContext(t.Context(), person.ID)
	require.NoError(err)
	assert.Equal([]int64{id}, current.ParticipantIDs)
}

func installBindingWriteFailure(t *testing.T, st *store.Store, table, operation string) {
	t.Helper()
	// Fault injection covers rollback through real Store transactions on both
	// backends, including trigger side effects and resource/person persistence.
	if st.IsPostgreSQL() {
		_, err := st.DB().ExecContext(t.Context(), `CREATE FUNCTION reject_carddav_binding_write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic binding failure'; END $$`)
		Require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_carddav_binding_write BEFORE `+operation+` ON `+table+` FOR EACH ROW EXECUTE FUNCTION reject_carddav_binding_write()`)
		Require.NoError(t, err)
	} else {
		_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_carddav_binding_write BEFORE `+operation+` ON `+table+` BEGIN SELECT RAISE(ABORT, 'synthetic binding failure'); END`)
		Require.NoError(t, err)
	}
}

func TestCardDAVParticipantBindingApplyRollsBackResourceAndMembership(t *testing.T) {
	for _, operation := range []string{"INSERT", "DELETE"} {
		t.Run(operation, func(t *testing.T) {
			assert := Assert.New(t)
			require := Require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			id, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
			require.NoError(err)
			card := remoteResource(book.CanonicalURL+"rollback.vcf", "rollback-card", "Alex Example", "alex@example.test", "one")
			plan := store.CardDAVSyncPlan{AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration, SyncRevision: book.SyncRevision, Upserts: []store.CardDAVRemoteResource{card}}
			if operation == "DELETE" {
				applyParticipantBindingCards(t, st, account, book, card)
				books, err := st.ListCardDAVAddressBooksContext(t.Context(), store.AllCardDAVAccounts)
				require.NoError(err)
				plan.SyncRevision = books[0].SyncRevision
				plan.Upserts = nil
				plan.RemovedHrefs = []string{card.Href}
			}
			installBindingWriteFailure(t, st, "person_participants", operation)
			_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), plan)
			require.Error(err)
			resource, err := st.GetCardDAVResourceContext(t.Context(), book.ID, card.Href)
			if operation == "INSERT" {
				assert.ErrorIs(err, store.ErrCardDAVResourceNotFound)
			} else {
				require.NoError(err)
				require.NotNil(resource.PersonID)
				assert.True(bindingOwned(t, st, id))
			}
		})
	}
}

func TestCardDAVParticipantBindingCreateCollision(t *testing.T) {
	for _, scenario := range []string{"provisional collision", "recorded conflict"} {
		t.Run(scenario, func(t *testing.T) {
			require := Require.New(t)
			assert := Assert.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			id, err := st.EnsureParticipant("shared@example.test", "Shared", "example.test")
			require.NoError(err)
			if scenario == "recorded conflict" {
				card := remoteResource(book.CanonicalURL+"owner.vcf", "owner", "Owner", "shared@example.test", "one")
				applyParticipantBindingCards(t, st, account, book, card)
				owner := bindingCardPerson(t, st, book, card.Href)
				require.Equal([]int64{id}, owner.ParticipantIDs)
			}
			localID, err := st.EnsureParticipant("local@example.test", "Local", "example.test")
			require.NoError(err)
			localPerson, _, err := st.CreatePersonFromParticipant(localID)
			require.NoError(err)
			snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), localPerson.ID)
			require.NoError(err)
			local := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:local\r\nFN:Local\r\nEMAIL:local@example.test\r\nEND:VCARD\r\n")
			pending, err := st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{PersonID: localPerson.ID, Desired: true, AddressBookID: book.ID, Href: book.CanonicalURL + "collision.vcf", OutgoingBody: local, OutgoingSemanticHash: "local", LocalHash: snapshot.Fingerprint})
			require.NoError(err)
			remote := remoteResource(pending.Href, "collision", "Remote", "shared@example.test", "remote")
			fenced, err := st.FenceCardDAVCreateCollisionContext(t.Context(), *pending, remote)
			require.NoError(err)
			if scenario == "provisional collision" {
				result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{})
				require.NoError(err)
				assert.Zero(result.ParticipantsBound)
				person, err := st.PersonForParticipantsContext(t.Context(), []int64{id})
				require.NoError(err)
				assert.Nil(person)
				require.NoError(st.RollbackCardDAVPublicationContext(t.Context(), fenced))
				result, err = st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{})
				require.NoError(err)
				assert.Zero(result.ParticipantsBound)
				mapping, err := st.GetCardDAVResourceContext(t.Context(), book.ID, remote.Href)
				require.NoError(err)
				assert.Equal(store.CardDAVMappingUnbound, mapping.MappingStatus)
				assert.Nil(mapping.PersonID)
				return
			}
			mapping, err := st.GetCardDAVResourceContext(t.Context(), book.ID, remote.Href)
			require.NoError(err)
			conflict, err := st.RecordCardDAVPublicationConflictRetainingIntentContext(t.Context(), *fenced, store.CardDAVConflictCapture{
				AddressBookID: book.ID, Href: remote.Href, ExpectedMappingRevision: mapping.MappingRevision,
				BaseLocalHash: mapping.LocalHash, LocalHash: fenced.LocalHash,
				BaseRemoteHash: mapping.RemoteSemanticHash, BaseRemoteETag: mapping.RemoteETag,
				LocalBody: local, RemoteETag: remote.RemoteETag, RemoteBody: remote.RemoteBody,
			})
			require.NoError(err)
			require.NotNil(conflict)
			require.Equal(store.CardDAVConflictUnresolved, conflict.Status)
			publication, err := st.GetCardDAVPublicationContext(t.Context(), localPerson.ID)
			require.NoError(err)
			require.Empty(publication.PendingOperation)
			bound, err := st.PersonForParticipantsContext(t.Context(), []int64{id})
			require.NoError(err)
			assert.Nil(bound)
		})
	}
}

func TestCardDAVParticipantBindingMovedAddressRebinds(t *testing.T) {
	for _, mode := range []string{"move", "shared"} {
		t.Run(mode, func(t *testing.T) {
			assert := Assert.New(t)
			require := Require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			id, err := st.EnsureParticipant("alex@example.test", "Alex", "example.test")
			require.NoError(err)
			a := remoteResource(book.CanonicalURL+"a.vcf", "card-a", "A", "alex@example.test", "one")
			b := remoteResource(book.CanonicalURL+"b.vcf", "card-b", "B", "other@example.test", "one")
			applyParticipantBindingCards(t, st, account, book, a, b)
			first, second := bindingCardPerson(t, st, book, a.Href), bindingCardPerson(t, st, book, b.Href)
			require.NotEqual(first.ID, second.ID)
			if mode == "move" {
				a = remoteResource(a.Href, "card-a", "A", "other-a@example.test", "two")
				a.SemanticHash = "changed-a"
			}
			b = remoteResource(b.Href, "card-b", "B", "alex@example.test", "two")
			b.SemanticHash = "changed-b"
			applyParticipantBindingCards(t, st, account, book, a, b)
			result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{DryRun: true})
			require.NoError(err)
			if mode == "move" {
				assert.Empty(bindingCardPerson(t, st, book, a.Href).ParticipantIDs)
				assert.Equal([]int64{id}, bindingCardPerson(t, st, book, b.Href).ParticipantIDs)
				assert.Zero(result.Conflicts)
			} else {
				bound, err := st.PersonForParticipantsContext(t.Context(), []int64{id})
				require.NoError(err)
				assert.Nil(bound)
				require.Len(result.ConflictDetails, 1)
				assert.Equal("shared_address", result.ConflictDetails[0].Reason)
				assert.ElementsMatch([]int64{first.ID, second.ID}, result.ConflictDetails[0].PersonIDs)
			}
		})
	}
}

func TestCardDAVParticipantBindingSkipsUnreadableCard(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	goodID, err := st.EnsureParticipant("good@example.test", "Good", "example.test")
	require.NoError(err)
	badID, err := st.EnsureParticipant("bad@example.test", "Bad", "example.test")
	require.NoError(err)
	good := remoteResource(book.CanonicalURL+"good.vcf", "good", "Good", "good@example.test", "one")
	bad := remoteResource(book.CanonicalURL+"bad.vcf", "bad", "Bad", "bad@example.test", "one")
	bad.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:2.1\r\nUID:bad\r\nFN:Bad\r\nEMAIL;CHARSET=NO-SUCH-CHARSET:bad@example.test\r\nEND:VCARD\r\n")
	applyParticipantBindingCards(t, st, account, book, bad, good)
	assert.Equal([]int64{goodID}, bindingCardPerson(t, st, book, good.Href).ParticipantIDs)
	bound, err := st.PersonForParticipantsContext(t.Context(), []int64{badID})
	require.NoError(err)
	assert.Nil(bound)
	preview, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{DryRun: true})
	require.NoError(err)
	assert.Equal(2, preview.CardsScanned)
}

func TestCardDAVParticipantBindingReconcilesReadableEmailWithUnreadablePhone(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	alex, err := st.EnsureParticipant("alex@example.test", "Alex", "example.test")
	require.NoError(err)
	other, err := st.EnsureParticipant("other@example.test", "Other", "example.test")
	require.NoError(err)
	phone, err := st.EnsureParticipantByPhone(t.Context(), "+12025550100", "Alex", "imessage")
	require.NoError(err)
	card := remoteResource(book.CanonicalURL+"alex.vcf", "alex", "Alex", "alex@example.test", "one")
	card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:alex\r\nFN:Alex\r\nEMAIL:alex@example.test\r\nTEL:+12025550100\r\nEND:VCARD\r\n")
	applyParticipantBindingCards(t, st, account, book, card)
	require.ElementsMatch([]int64{alex, phone}, bindingCardPerson(t, st, book, card.Href).ParticipantIDs)

	card = remoteResource(card.Href, card.RemoteUID, "Alex Updated", "other@example.test", "two")
	card.SemanticHash = "updated"
	card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:2.1\r\nUID:alex\r\nFN:Alex Updated\r\nEMAIL:other@example.test\r\nTEL;CHARSET=NO-SUCH-CHARSET:123\r\nEND:VCARD\r\n")
	applyParticipantBindingCards(t, st, account, book, card)
	updated := bindingCardPerson(t, st, book, card.Href)
	assert.ElementsMatch([]int64{other, phone}, updated.ParticipantIDs)
	require.NotNil(updated.DisplayName)
	assert.Equal("Alex Updated", *updated.DisplayName)
	person, err := st.PersonForParticipantsContext(t.Context(), []int64{alex})
	require.NoError(err)
	assert.Nil(person)
}

func TestCardDAVParticipantBindingRetainsMatchWhenAddressIsUnreadable(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	id, err := st.EnsureParticipant("alex@example.test", "Alex", "example.test")
	require.NoError(err)
	card := remoteResource(book.CanonicalURL+"alex.vcf", "alex", "Alex", "alex@example.test", "one")
	applyParticipantBindingCards(t, st, account, book, card)
	person := bindingCardPerson(t, st, book, card.Href)
	require.Equal([]int64{id}, person.ParticipantIDs)
	other, err := st.EnsureParticipant("other@example.test", "Other", "example.test")
	require.NoError(err)
	second := remoteResource(book.CanonicalURL+"other.vcf", "other", "Other", "other@example.test", "one")
	card.RemoteETag, card.SemanticHash = "two", "unreadable"
	card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:2.1\r\nUID:alex\r\nFN:Alex\r\nEMAIL;CHARSET=NO-SUCH-CHARSET:alex@example.test\r\nEND:VCARD\r\n")
	applyParticipantBindingCards(t, st, account, book, card, second)
	assert.Equal([]int64{id}, bindingCardPerson(t, st, book, card.Href).ParticipantIDs)
	assert.Equal([]int64{other}, bindingCardPerson(t, st, book, second.Href).ParticipantIDs)
	second = remoteResource(second.Href, second.RemoteUID, "Other", "alex@example.test", "two")
	second.SemanticHash = "competing"
	applyParticipantBindingCards(t, st, account, book, second)
	assert.Equal([]int64{id}, bindingCardPerson(t, st, book, card.Href).ParticipantIDs)
	assert.Empty(bindingCardPerson(t, st, book, second.Href).ParticipantIDs)
	preview, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{DryRun: true})
	require.NoError(err)
	require.Len(preview.ConflictDetails, 1)
	assert.Equal("shared_address", preview.ConflictDetails[0].Reason)
	card.RemoteETag, card.SemanticHash = "three", "removed"
	card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:alex\r\nFN:Alex\r\nEND:VCARD\r\n")
	card.Emails = nil
	applyParticipantBindingCards(t, st, account, book, card)
	assert.Empty(bindingCardPerson(t, st, book, card.Href).ParticipantIDs)
}

func recordBindingConflict(t *testing.T, st *store.Store, bookID int64, card store.CardDAVRemoteResource, personID int64, remoteBody []byte) {
	t.Helper()
	resource, err := st.GetCardDAVResourceContext(t.Context(), bookID, card.Href)
	Require.NoError(t, err)
	_, err = st.RecordCardDAVConflictContext(t.Context(), store.CardDAVConflictCapture{
		AddressBookID: bookID, Href: card.Href, ExpectedPersonID: personID,
		ExpectedMappingRevision: resource.MappingRevision, BaseLocalHash: resource.LocalHash,
		LocalHash: resource.LocalHash, BaseRemoteHash: resource.RemoteSemanticHash,
		BaseRemoteETag: resource.RemoteETag, RemoteETag: "two", LocalBody: card.RemoteBody,
		RemoteBody: remoteBody,
	})
	Require.NoError(t, err)
}

func TestCardDAVPublicationCreateCleansUpDisputedBindings(t *testing.T) {
	ctx := t.Context()
	st, account, book := storetest.NewCardDAVStore(t)
	id, err := st.EnsureParticipantContext(ctx, "shared@example.test", "Alice", "example.test")
	Require.NoError(t, err)
	card := remoteResource(book.CanonicalURL+"alice.vcf", "alice", "Alice", "shared@example.test", "one")
	applyParticipantBindingCards(t, st, account, book, card)
	Require.True(t, bindingOwned(t, st, id))

	// The competing create must release the binding before another sync runs.
	settleCardDAVTestPublication(t, st, book, "shared")
	owner, err := st.PersonForParticipantsContext(ctx, []int64{id})
	Require.NoError(t, err)
	Assert.Nil(t, owner)
}

func TestCardDAVParticipantBindingDisputedAddresses(t *testing.T) {
	t.Run("shared address", func(t *testing.T) {
		require := Require.New(t)
		assert := Assert.New(t)
		st, account, book := storetest.NewCardDAVStore(t)
		localOnly, err := st.EnsureParticipant("local@example.test", "Local", "example.test")
		require.NoError(err)
		remoteOnly, err := st.EnsureParticipant("remote@example.test", "Remote", "example.test")
		require.NoError(err)
		first := remoteResource(book.CanonicalURL+"first.vcf", "first", "First", "shared@example.test", "one")
		first.Emails = []string{"shared@example.test", "local@example.test", "new@example.test"}
		first.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:first\r\nFN:First\r\nEMAIL:shared@example.test\r\nEMAIL:local@example.test\r\nEMAIL:new@example.test\r\nEND:VCARD\r\n")
		second := remoteResource(book.CanonicalURL+"second.vcf", "second", "Second", "shared@example.test", "one")
		second.Emails = []string{"shared@example.test", "local@example.test", "remote@example.test"}
		second.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:second\r\nFN:Second\r\nEMAIL:shared@example.test\r\nEMAIL:local@example.test\r\nEMAIL:remote@example.test\r\nEND:VCARD\r\n")
		applyParticipantBindingCards(t, st, account, book, first, second)
		firstPerson := bindingCardPerson(t, st, book, first.Href)
		secondPerson := bindingCardPerson(t, st, book, second.Href)
		require.NotEqual(firstPerson.ID, secondPerson.ID)
		newParticipant, err := st.EnsureParticipant("new@example.test", "New", "example.test")
		require.NoError(err)
		recordBindingConflict(t, st, book.ID, first, firstPerson.ID, []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:first\r\nFN:Changed Name\r\nEMAIL:shared@example.test\r\nEMAIL:remote@example.test\r\nEMAIL:new@example.test\r\nEND:VCARD\r\n"))
		result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{})
		require.NoError(err)
		assert.ElementsMatch([]store.CardDAVParticipantBindingConflict{
			{ParticipantID: localOnly, PersonIDs: []int64{firstPerson.ID, secondPerson.ID}, Reason: "shared_address"},
			{ParticipantID: remoteOnly, PersonIDs: []int64{firstPerson.ID, secondPerson.ID}, Reason: "shared_address"},
		}, result.ConflictDetails)
		bound, err := st.PersonForParticipantsContext(t.Context(), []int64{newParticipant})
		require.NoError(err)
		assert.Nil(bound)
		for _, participant := range []int64{localOnly, remoteOnly} {
			bound, err = st.PersonForParticipantsContext(t.Context(), []int64{participant})
			require.NoError(err)
			assert.Nil(bound)
		}
	})
	t.Run("linked addresses", func(t *testing.T) {
		require := Require.New(t)
		assert := Assert.New(t)
		st, account, book := storetest.NewCardDAVStore(t)
		first := remoteResource(book.CanonicalURL+"first.vcf", "first", "First", "first@example.test", "one")
		second := remoteResource(book.CanonicalURL+"second.vcf", "second", "Second", "second@example.test", "one")
		applyParticipantBindingCards(t, st, account, book, first, second)
		firstPerson := bindingCardPerson(t, st, book, first.Href)
		secondPerson := bindingCardPerson(t, st, book, second.Href)
		recordBindingConflict(t, st, book.ID, first, firstPerson.ID, []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:first\r\nFN:Changed Name\r\nEMAIL:first@example.test\r\nEND:VCARD\r\n"))
		firstID, err := st.EnsureParticipant("first@example.test", "Sender", "example.test")
		require.NoError(err)
		secondID, err := st.EnsureParticipant("second@example.test", "Sender", "example.test")
		require.NoError(err)
		_, err = st.LinkParticipants(firstID, secondID)
		require.NoError(err)
		result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{})
		require.NoError(err)
		if assert.Len(result.ConflictDetails, 1) {
			assert.ElementsMatch([]int64{firstPerson.ID, secondPerson.ID}, result.ConflictDetails[0].PersonIDs)
		}
		for _, id := range []int64{firstID, secondID} {
			bound, err := st.PersonForParticipantsContext(t.Context(), []int64{id})
			require.NoError(err)
			assert.Nil(bound)
		}
	})
}

func TestCardDAVParticipantBindingKeepsPendingConflictClaims(t *testing.T) {
	require := Require.New(t)
	assert := Assert.New(t)
	st, account, book, mapping, _, pending := prepareCardDAVKeepLocalCreate(t)
	personID := *mapping.PersonID
	require.Equal(store.CardDAVMutationCreate, pending.PendingOperation)
	participant, err := st.EnsureParticipant("alice@example.test", "Shared", "example.test")
	require.NoError(err)
	second := remoteResource(book.CanonicalURL+"second.vcf", "second", "Second", "alice@example.test", "one")
	applyParticipantBindingCards(t, st, account, book, second)
	secondPerson := bindingCardPerson(t, st, book, second.Href)
	result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{DryRun: true})
	require.NoError(err)
	require.Len(result.ConflictDetails, 1)
	assert.ElementsMatch([]int64{personID, secondPerson.ID}, result.ConflictDetails[0].PersonIDs)
	bound, err := st.PersonForParticipantsContext(t.Context(), []int64{participant})
	require.NoError(err)
	assert.Nil(bound)
}

func TestCardDAVParticipantBindingDisputedAddressFindsManualOwner(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	supported, err := st.EnsureParticipant("supported@example.test", "Supported", "example.test")
	require.NoError(err)
	ownerAlias, err := st.EnsureParticipant("owner@example.test", "Owner", "example.test")
	require.NoError(err)
	require.NoError(st.SetParticipantIdentifier(supported, "email", "owner@example.test"))

	card := remoteResource(book.CanonicalURL+"supported.vcf", "supported", "Supported", "supported@example.test", "one")
	card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:supported\r\nFN:Supported\r\nEMAIL:supported@example.test\r\nEND:VCARD\r\n")
	applyParticipantBindingCards(t, st, account, book, card)
	person := bindingCardPerson(t, st, book, card.Href)
	require.Equal([]int64{supported}, person.ParticipantIDs)
	require.True(bindingOwned(t, st, supported))

	recordBindingConflict(t, st, book.ID, card, person.ID, []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:supported\r\nFN:Changed\r\nEMAIL:supported@example.test\r\nEMAIL:owner@example.test\r\nEMAIL:remote-only@example.test\r\nEND:VCARD\r\n"))
	ownerPerson, _, err := st.CreatePersonFromParticipant(ownerAlias)
	require.NoError(err)
	preview, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{DryRun: true})
	require.NoError(err)
	require.Len(preview.ConflictDetails, 1)
	assert.Equal("existing_person", preview.ConflictDetails[0].Reason)
	assert.ElementsMatch([]int64{person.ID, ownerPerson.ID}, preview.ConflictDetails[0].PersonIDs)
	assert.Equal(1, preview.ParticipantsUnbound)

	result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{})
	require.NoError(err)
	assert.Equal(preview.ConflictDetails, result.ConflictDetails)
	person, err = st.PersonForParticipantsContext(t.Context(), []int64{supported})
	require.NoError(err)
	assert.Nil(person, "conflicting automatic membership must be removed")
	owner, err := st.PersonForParticipantsContext(t.Context(), []int64{ownerAlias})
	require.NoError(err)
	require.NotNil(owner)
	assert.Equal(ownerPerson.ID, owner.ID)
}

func TestCardDAVParticipantBindingIndirectCandidateAfterUndo(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	a, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
	require.NoError(err)
	b, err := st.EnsureParticipant("blair@example.test", "Blair Example", "example.test")
	require.NoError(err)
	c, err := st.EnsureParticipant("casey@example.test", "Casey Example", "example.test")
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(a)
	require.NoError(err)
	d, err := st.EnsureParticipant("drew@example.test", "Drew Example", "example.test")
	require.NoError(err)
	other, _, err := st.CreatePersonFromParticipant(d)
	require.NoError(err)
	merged, err := st.MergePersonsContext(t.Context(), store.PersonMergeRequest{
		SurvivorID: other.ID, AbsorbedID: person.ID,
		ExpectedSurvivorRevision: other.Revision, ExpectedAbsorbedRevision: person.Revision,
		IdempotencyKey: "indirect-candidate-merge", Actor: "test",
	})
	require.NoError(err)
	person = &merged.Person
	card := remoteResource(book.CanonicalURL+"indirect.vcf", person.VCardUID, "Alex Example", "alex@example.test", "one")
	card.Emails = []string{"alex@example.test", "blair@example.test", "casey@example.test"}
	card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + person.VCardUID + "\r\nFN:Alex Example\r\nEMAIL:alex@example.test\r\nEMAIL:blair@example.test\r\nEMAIL:casey@example.test\r\nEND:VCARD\r\n")
	applyParticipantBindingCards(t, st, account, book, card)
	candidate := func(left, right int64, value, actor string) {
		t.Helper()
		match, _, matchErr := st.UpsertIdentityMatchCandidateContext(t.Context(), store.IdentityMatchCandidateInput{
			LeftKind: store.IdentityMatchParticipant, LeftID: left, RightKind: store.IdentityMatchParticipant, RightID: right,
			Basis: store.IdentityMatchStableProviderID, NormalizedValue: &value,
			State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation,
		})
		require.NoError(matchErr)
		_, _, matchErr = st.AcceptIdentityMatchCandidateContext(t.Context(), match.ID, actor, nil)
		require.NoError(matchErr)
	}
	candidate(a, b, "ab", "system")
	candidate(b, c, "bc", "system")
	require.True(bindingOwned(t, st, b))
	require.True(bindingOwned(t, st, c))
	_, err = st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{Undo: true})
	require.NoError(err)
	before, err := st.GetPersonContext(t.Context(), person.ID)
	require.NoError(err)
	require.ElementsMatch([]int64{a, d}, before.ParticipantIDs)
	identityBefore, err := st.IdentityRevision()
	require.NoError(err)
	candidate(a, c, "ac", "user")
	after, err := st.GetPersonContext(t.Context(), person.ID)
	require.NoError(err)
	assert.ElementsMatch([]int64{a, b, c, d}, after.ParticipantIDs)
	assert.Greater(after.Revision, before.Revision)
	identityAfter, err := st.IdentityRevision()
	require.NoError(err)
	assert.Greater(identityAfter, identityBefore)
	var links int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participant_links`).Scan(&links))
	assert.Equal(3, links)
	var lineage int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM person_merge_participants WHERE merge_id = ? AND participant_id IN (?, ?)`), merged.Merge.ID, b, c).Scan(&lineage))
	assert.Equal(2, lineage)
	if assert.Contains(after.ParticipantIDs, b) && assert.Contains(after.ParticipantIDs, c) {
		assert.False(bindingOwned(t, st, b))
		assert.False(bindingOwned(t, st, c))
	}
	applyParticipantBindingCards(t, st, account, book, card)
	after, err = st.GetPersonContext(t.Context(), person.ID)
	require.NoError(err)
	assert.ElementsMatch([]int64{a, b, c, d}, after.ParticipantIDs)
	_, err = st.LinkParticipants(a, c)
	require.ErrorIs(err, store.ErrAlreadyLinked)
	split, err := st.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{
		SourcePersonID: person.ID, MergeID: merged.Merge.ID, ParticipantIDs: []int64{a, b, c},
		ExpectedSourceRevision: after.Revision, IdempotencyKey: "indirect-candidate-split", Actor: "test",
	})
	require.NoError(err)
	assert.Equal([]int64{d}, split.SourcePerson.ParticipantIDs)
	assert.ElementsMatch([]int64{a, b, c}, split.NewPerson.ParticipantIDs)
}
