package store_test

import (
	"fmt"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func inferenceReviewPerson(t *testing.T, st *store.Store) int64 {
	t.Helper()
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `INSERT INTO persons (vcard_uid, display_name) VALUES ('review-person', 'Review Person') RETURNING id`).Scan(&id))
	return id
}

func TestCardDAVReviewSourceUnpublishedTarget(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	id := inferenceReviewPerson(t, st)
	source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), id)
	require.NoError(err)
	assert.Equal(book, source.Book)
	assert.Equal(account.ConnectionGeneration, source.ConnectionGeneration)
	assert.Equal(source.Snapshot.Profile.Person, source.Person)
	assert.Equal(id, source.Inference.PersonID)
	assert.Nil(source.Publication)
	assert.Nil(source.Resource)
	assert.Nil(source.Envelope)
	assert.Nil(source.Conflict)
	require.NoError(st.SetCardDAVBookRolesContext(t.Context(), book.ID, store.CardDAVBookRoles{}, nil))
	_, err = st.LoadCardDAVPublicationReviewSourceContext(t.Context(), id)
	assert.ErrorIs(err, store.ErrCardDAVNoWriteTarget)
}

func TestCardDAVReviewSourceMissingAccount(t *testing.T) {
	st := testutil.NewTestStore(t)
	id := inferenceReviewPerson(t, st)
	_, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), id)
	require.ErrorIs(t, err, store.ErrCardDAVNoWriteTarget)
	_, err = st.LoadCardDAVPublicationReviewSourceContext(t.Context(), id+1)
	require.ErrorIs(t, err, store.ErrPersonNotFound)
}

func TestCardDAVReviewSourceMappedEnvelopeAndConflict(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, account, book, mapping := seededCardDAVConflictMapping(t)
	source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	require.NotNil(source.Resource)
	require.NotNil(source.Envelope)
	assert.Equal(mapping, source.Resource)
	assert.Equal(mapping.RemoteBody, source.Envelope.StoredBody)
	assert.Equal(account.ConnectionGeneration, source.ConnectionGeneration)
	assert.Equal(book.ID, source.Book.ID)
	assert.Nil(source.Conflict)
	conflict, err := st.RecordCardDAVConflictContext(t.Context(), conflictCapture(mapping))
	require.NoError(err)
	source, err = st.LoadCardDAVPublicationReviewSourceContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	assert.Equal(conflict, source.Conflict)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_conflicts SET status = 'resolved', resolution = 'keep_local', resolved_at = CURRENT_TIMESTAMP WHERE id = ?`), conflict.ID)
	require.NoError(err)
	source, err = st.LoadCardDAVPublicationReviewSourceContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	assert.Nil(source.Conflict)
}

func TestCardDAVReviewSourcePendingRetainsCapturedTarget(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, _, book := storetest.NewCardDAVStore(t)
	id := inferenceReviewPerson(t, st)
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), id)
	require.NoError(err)
	pending, err := st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
		PersonID: id, Desired: true, AddressBookID: book.ID, Href: book.CanonicalURL + "review-person.vcf",
		OutgoingBody: []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:review-person\r\nFN:Review Person\r\nEND:VCARD\r\n"), OutgoingSemanticHash: "pending", LocalHash: snapshot.Fingerprint,
	})
	require.NoError(err)
	// Legacy artifacts can outlive a target role change; review retains the exact target.
	_, err = st.DB().ExecContext(t.Context(), `UPDATE carddav_address_books SET is_write_target = FALSE, is_subscribed = FALSE`)
	require.NoError(err)
	source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), id)
	require.NoError(err)
	assert.Equal(pending, source.Publication)
	assert.Equal(book.ID, source.Book.ID)
	assert.Nil(source.Resource)
}

func TestCardDAVReviewSourcePropagatesBrokenOptionalRecords(t *testing.T) {
	for _, broken := range []string{"resource", "envelope", "conflict", "missing envelope"} {
		t.Run(broken, func(t *testing.T) {
			st, _, book, mapping := seededCardDAVConflictMapping(t)
			var err error
			switch broken {
			case "resource":
				_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE carddav_resources RENAME COLUMN remote_etag TO broken_etag`)
			case "envelope":
				_, err = st.DB().ExecContext(t.Context(), `UPDATE vcard_resource_envelopes SET resource_metadata = '{}'`)
			case "conflict":
				_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE carddav_conflicts RENAME COLUMN status TO broken_status`)
			case "missing envelope":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM vcard_resource_envelopes WHERE source_ref = ?`), fmt.Sprintf("carddav:%d", book.ID))
			}
			require.NoError(t, err)
			_, err = st.LoadCardDAVPublicationReviewSourceContext(t.Context(), *mapping.PersonID)
			require.Error(t, err)
			if broken == "missing envelope" {
				assert.ErrorIs(t, err, store.ErrVCardResourceNotFound)
			}
		})
	}
}

func TestCardDAVInferenceApprovalClearedWhenDiscoveryDeletesBook(t *testing.T) {
	for _, identityChange := range []bool{false, true} {
		t.Run(fmt.Sprintf("identity_change_%t", identityChange), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			id := inferenceReviewPerson(t, st)
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO person_carddav_inference_state
 (person_id,inference_revision,approved_revision,approved_connection_generation,approved_address_book_id)
 VALUES (?,7,7,?,?)`), id, account.ConnectionGeneration, book.ID)
			require.NoError(err)
			input := cardDAVRediscoveryForBook(account, book)
			if identityChange {
				input.Username = "replacement"
			} else {
				input.Books = nil
			}
			_, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), input)
			require.NoError(err, "book deletion must clear both nullable approval fields before FK cleanup")
			if !identityChange {
				require.Empty(books)
			}
			var revision, approved int64
			var generation, bookID *int64
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT inference_revision, approved_revision,
 approved_connection_generation, approved_address_book_id FROM person_carddav_inference_state WHERE person_id=?`), id).Scan(&revision, &approved, &generation, &bookID))
			assert.Equal(int64(7), revision)
			assert.Zero(approved)
			assert.Nil(generation)
			assert.Nil(bookID)
			// Reuse the canonical book URL under discovery without inheriting approval.
			if !identityChange {
				input = cardDAVRediscoveryForBook(account, book)
			}
			_, books, err = st.ReplaceCardDAVDiscoveryContext(t.Context(), input)
			require.NoError(err)
			require.Len(books, 1)
			assert.NotEqual(book.ID, books[0].ID)
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT approved_revision, approved_address_book_id FROM person_carddav_inference_state WHERE person_id=?`), id).Scan(&approved, &bookID))
			assert.Zero(approved)
			assert.Nil(bookID)
		})
	}
}

func TestCardDAVReviewSourceSettledPublicationRequiresUsableTarget(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, _, book := storetest.NewCardDAVStore(t)
	id, _ := settleCardDAVTestPublication(t, st, book, "review-settled")
	source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), id)
	require.NoError(err)
	require.NotNil(source.Publication)
	require.NotNil(source.Resource)
	require.NotNil(source.Envelope)
	assert.True(source.Publication.Desired)
	// Model role drift from a legacy writer. Only captured pending artifacts may
	// still be reviewed at an unavailable ordinary publication target.
	_, err = st.DB().ExecContext(t.Context(), `UPDATE carddav_address_books SET is_write_target=FALSE`)
	require.NoError(err)
	_, err = st.LoadCardDAVPublicationReviewSourceContext(t.Context(), id)
	assert.ErrorIs(err, store.ErrCardDAVNoWriteTarget)
}

func TestCardDAVReviewSourceRejectsPublicationMissingCapturedBook(t *testing.T) {
	st, _, book := storetest.NewCardDAVStore(t)
	id, _ := settleCardDAVTestPublication(t, st, book, "review-missing-book")
	// Settled legacy rows allow NULL scope, but cannot authorize choosing a new
	// target on behalf of a publication that still claims to be desired.
	_, err := st.DB().ExecContext(t.Context(), `UPDATE carddav_publications SET address_book_id=NULL`)
	require.NoError(t, err)
	_, err = st.LoadCardDAVPublicationReviewSourceContext(t.Context(), id)
	assert.ErrorIs(t, err, store.ErrCardDAVAddressBookNotFound)
}

func TestCardDAVInitialContactsFilterBoundAddresses(t *testing.T) {
	ctx := t.Context()
	st, _, _ := storetest.NewCardDAVStore(t)
	owner := inferenceReviewPerson(t, st)
	// A different person's automatic binding also holds a service identifier.
	work, err := st.EnsureParticipant("work@example.test", "Ana Example", "example.test")
	require.NoError(t, err)
	require.NoError(t, st.SetParticipantIdentifier(work, "whatsapp", "+12025550103"))
	_, err = st.DB().ExecContext(ctx, st.Rebind(
		`INSERT INTO person_participants (person_id, participant_id, carddav_owned) VALUES (?, ?, TRUE)`),
		owner, work)
	require.NoError(t, err)

	primary, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
	require.NoError(t, err)
	require.NoError(t, st.SetParticipantIdentifier(primary, "email", "alias@example.test"))
	for _, row := range []struct{ email, phone string }{
		{"Alex@example.test", "+12025550101"},
		{"held@example.test", "+1 (202) 555-0101"},
		{"opaque-user", "+12025550100"},
		{"saved@example.test", "service:12025550102"},
		{"uri@example.test", "+12025550103"},
	} {
		var id int64
		require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(
			`INSERT INTO participants (email_address, phone_number) VALUES (?, ?) RETURNING id`),
			row.email, row.phone).Scan(&id))
		_, err := st.LinkParticipants(primary, id)
		require.NoError(t, err)
	}
	person, _, err := st.CreatePersonFromParticipantContext(ctx, primary)
	require.NoError(t, err)
	for _, input := range []store.PersonContactPointInput{
		{AddressKind: store.ContactAddressEmail, OriginalValue: "held@example.test"},
		{AddressKind: store.ContactAddressPhone, OriginalValue: "+1 (202) 555-0100", ServiceSlug: new("telegram")},
	} {
		input.Envelope.Source = store.ProvenanceUser
		_, err := st.AddPersonContactPointContext(ctx, owner, input)
		require.NoError(t, err)
	}
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "saved@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "uri@example.test", URI: new("mailto:other@example.test"),
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	automatic, err := st.EnsureParticipant("automatic@example.test", "Automatic Example", "example.test")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(
		`INSERT INTO person_participants (person_id, participant_id, carddav_owned) VALUES (?, ?, TRUE)`),
		person.ID, automatic)
	require.NoError(t, err)
	source, err := st.LoadCardDAVPublicationReviewSourceContext(ctx, person.ID)
	require.NoError(t, err)
	require.Len(t, source.InitialContacts, 3)
	assert.Equal(t, "alex@example.test", source.InitialContacts[0].Value)
	assert.Equal(t, "+12025550101", source.InitialContacts[1].Value)
	assert.Equal(t, "uri@example.test", source.InitialContacts[2].Value)
}

func TestCardDAVInitialContactsCheckRoomSupportAtPrepare(t *testing.T) {
	ctx := t.Context()
	st, _, _ := storetest.NewCardDAVStore(t)
	_, err := st.ConfigureConversationPolicy(ctx, conversationpolicy.RecommendedSettings(), time.Now())
	require.NoError(t, err)
	account, err := st.GetOrCreateSource("slack", "chat")
	require.NoError(t, err)
	room, err := st.EnsureConversation(ctx, account.ID, "room", "Room")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, account.ID, "room", conversationpolicy.Full))
	member, err := st.ResolveConversationParticipantContext(ctx, room, store.ConversationParticipantIdentity{
		IdentifierType: "slack", IdentifierValue: "WORKSPACE:USER", Email: "chat@example.test",
	})
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, member.ParticipantID)
	require.NoError(t, err)
	before, err := st.LoadCardDAVPublicationReviewSourceContext(ctx, person.ID)
	require.NoError(t, err)
	require.Len(t, before.InitialContacts, 1)
	href := before.Book.CanonicalURL + person.VCardUID + ".vcf"
	body := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alex Example\r\nEMAIL:chat@example.test\r\nEND:VCARD\r\n")
	fence, err := store.CardDAVCurrentReviewFence(before, body, href)
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, account.ID, "room", conversationpolicy.Cold))
	after, err := st.LoadCardDAVPublicationReviewSourceContext(ctx, person.ID)
	require.NoError(t, err)
	assert.Empty(t, after.InitialContacts)
	assert.Equal(t, before.Snapshot.Fingerprint, after.Snapshot.Fingerprint)
	_, err = st.PrepareCardDAVPublicationContext(ctx, store.CardDAVPublicationPlan{
		PersonID: person.ID, Desired: true, AddressBookID: before.Book.ID,
		Href: href, OutgoingBody: body, OutgoingSemanticHash: "semantic",
		LocalHash: before.Snapshot.Fingerprint, SourceFence: &fence,
	})
	assert.ErrorIs(t, err, store.ErrCardDAVStalePlan)
}
