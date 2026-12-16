package store_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func correction(address string) store.TriageFeedbackInput {
	return store.TriageFeedbackInput{Source: "human", IdentifierType: "email", Identifier: address, Category: "newsletters"}
}

func triageLookup(t *testing.T, st *store.Store, kind, value string) []store.TriageFeedback {
	t.Helper()
	list, err := st.TriageExclusionsContext(t.Context(), store.TriageFilter{IdentifierType: kind, Identifier: value, Category: " Newsletters "})
	require.NoError(t, err)
	return list.Exclusions
}

func TestTriageFeedbackExactHandle(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	in := correction(" ANN@example.com ")
	in.Category = " NewsLetters "
	row, err := f.Store.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, "excluded", row.Outcome)
	assert.Equal(t, "ann@example.com", row.Identifier)
	assert.Empty(t, row.PersonUID)
	got := triageLookup(t, f.Store, "email", "ann@example.com")
	require.Len(t, got, 1)
	assert.Equal(t, row.ID, got[0].ID)
	for _, address := range []string{"joann@example.com", "ann@example.com.evil.io"} {
		assert.Empty(t, triageLookup(t, f.Store, "email", address))
	}
	id := f.EnsureParticipant("ann@example.com", "Ann", "example.com")
	signal, err := f.Store.EnsureParticipantByIdentifierContext(ctx, "signal", "signal-id", "Ann")
	require.NoError(t, err)
	_, err = f.Store.LinkParticipants(id, signal)
	require.NoError(t, err)
	person, _, err := f.Store.CreatePersonFromParticipantContext(ctx, id)
	require.NoError(t, err)
	assert.Len(t, triageLookup(t, f.Store, "email", " ANN@example.com "), 1)
	assert.Empty(t, triageLookup(t, f.Store, "signal", "signal-id"), "fallback stays on the exact handle")
	require.NoError(t, f.Store.RemoveTriageExclusionContext(ctx, row.ID))
	require.ErrorIs(t, f.Store.RemoveTriageExclusionContext(ctx, row.ID), store.ErrTriageExclusionNotFound)
	assert.Empty(t, triageLookup(t, f.Store, "email", in.Identifier))
	removedID := row.ID
	row, err = f.Store.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, person.VCardUID, row.PersonUID)
	assert.Len(t, triageLookup(t, f.Store, "signal", "signal-id"), 1)
	assert.Empty(t, triageLookup(t, f.Store, "signal", "SIGNAL-ID"))
	assert.Empty(t, triageLookup(t, f.Store, "discord", "signal-id"))
	duplicate, err := f.Store.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, "existing", duplicate.Outcome)
	var retained string
	require.NoError(t, f.Store.DB().QueryRowContext(ctx,
		f.Store.Rebind(`SELECT identifier_value FROM triage_feedback WHERE id=? AND removed_at IS NOT NULL`), removedID).Scan(&retained))
	assert.Equal(t, "ann@example.com", retained)
}

func TestTriageSyntheticMailboxesDoNotCountTowardSweep(t *testing.T) {
	for _, domain := range []string{"facebook.messenger", "instagram.messages"} {
		t.Run(domain, func(t *testing.T) {
			f := storetest.New(t)
			ctx := t.Context()
			address := "ann@" + domain
			id := f.EnsureParticipant(address, "Ann", domain)
			_, _, err := f.Store.CreatePersonFromParticipantContext(ctx, id)
			require.NoError(t, err)
			for i := range 8 {
				row, err := f.Store.RecordTriageFeedbackContext(ctx, correction(fmt.Sprintf("sender%d@example.com", i)))
				require.NoError(t, err)
				assert.Equal(t, "excluded", row.Outcome)
			}
			_, err = f.Store.RecordTriageFeedbackContext(ctx, correction(" "+strings.ToUpper(address)+" "))
			require.ErrorIs(t, err, store.ErrInvalidTriageFeedback)
			_, err = f.Store.TriageExclusionsContext(ctx, store.TriageFilter{IdentifierType: "email", Identifier: address})
			require.ErrorIs(t, err, store.ErrInvalidTriageFeedback)
			var count int
			require.NoError(t, f.Store.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM triage_feedback").Scan(&count))
			assert.Equal(t, 8, count)

			ninth, err := f.Store.RecordTriageFeedbackContext(ctx, correction(address+".example.com"))
			require.NoError(t, err)
			assert.Equal(t, "excluded", ninth.Outcome)
			assert.Len(t, triageLookup(t, f.Store, "", ""), 9)
		})
	}
}

func TestTriageInvalidGitHubLoginsDoNotCountTowardSweep(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	in := correction("")
	in.IdentifierType = "github"
	for _, login := range []string{"ghost", "@GhOsT", "@@Ann"} {
		in.Identifier = login
		_, err := st.RecordTriageFeedbackContext(ctx, in)
		require.ErrorIs(t, err, store.ErrInvalidTriageFeedback, login)
		_, err = st.TriageExclusionsContext(ctx, store.TriageFilter{IdentifierType: "github", Identifier: login})
		require.ErrorIs(t, err, store.ErrInvalidTriageFeedback, login)
	}
	var count int
	require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM triage_feedback").Scan(&count))
	assert.Zero(t, count)
	for i := range 9 {
		in.Identifier = fmt.Sprintf("@sender%d[bot]", i)
		row, err := st.RecordTriageFeedbackContext(ctx, in)
		require.NoError(t, err)
		assert.Equal(t, "excluded", row.Outcome)
	}
	assert.Len(t, triageLookup(t, st, "", ""), 9)
}

func TestTriageIPv6Mailbox(t *testing.T) {
	st := storetest.New(t).Store
	row, err := st.RecordTriageFeedbackContext(t.Context(), correction("Ann@[IPv6:2001:db8::1]"))
	require.NoError(t, err)
	got := triageLookup(t, st, "email", "ann@[ipv6:2001:db8::1]")
	require.Len(t, got, 1)
	assert.Equal(t, row.ID, got[0].ID)
	assert.Empty(t, triageLookup(t, st, "email", "ann@[IPv6:2001:db8::2]"))
}

func TestTriageRelayTypeWithColon(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	for kind, value := range map[string]string{"org:relay": "ann", "org": "relay:ann"} {
		_, err := st.EnsureParticipantByIdentifierContext(ctx, kind, value, "Ann")
		require.NoError(t, err)
	}
	in := correction("ann")
	in.IdentifierType = "org:relay"
	row, err := st.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Empty(t, row.PersonUID)
	got := triageLookup(t, st, "org:relay", "ann")
	require.Len(t, got, 1)
	assert.Equal(t, row.ID, got[0].ID)
	assert.Empty(t, triageLookup(t, st, "org", "relay:ann"))
}

func TestTriageSlackScope(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	in := correction("T1:U1")
	in.IdentifierType = "slack"
	_, err := st.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Len(t, triageLookup(t, st, "slack", "T1:U1"), 1)
	assert.Empty(t, triageLookup(t, st, "slack", "T2:U1"))
	for _, handle := range []string{"U1", "T1:", ":U1"} {
		in.Identifier = handle
		_, err := st.RecordTriageFeedbackContext(ctx, in)
		require.ErrorIs(t, err, store.ErrInvalidTriageFeedback, in.Identifier)
		_, err = st.TriageExclusionsContext(ctx, store.TriageFilter{IdentifierType: "slack", Identifier: in.Identifier})
		require.ErrorIs(t, err, store.ErrInvalidTriageFeedback, in.Identifier)
	}
	var count int
	require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM triage_feedback").Scan(&count))
	assert.Equal(t, 1, count)
}

func TestTriageSavedPhoneEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, original, kind, number string
		service                      *string
	}{
		{"extension", "+49 30 555123 ext 4", "phone", "+49305551234", nil},
		{"whatsapp", "+1 (202) 555-0123", "whatsapp", "+12025550123", new("whatsapp")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := storetest.New(t).Store
			ctx := t.Context()
			const email = "ann@example.com"
			person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{
				Name: "Ann Example", Emails: []store.PersonCreateContact{{Value: email}},
			})
			require.NoError(t, err)
			_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
				AddressKind: store.ContactAddressPhone, ServiceSlug: tc.service, OriginalValue: tc.original,
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			})
			require.NoError(t, err)
			in := correction(tc.number)
			in.IdentifierType = tc.kind
			row, err := st.RecordTriageFeedbackContext(ctx, in)
			require.NoError(t, err)
			if tc.service == nil {
				assert.Empty(t, row.PersonUID)
				assert.Empty(t, triageLookup(t, st, "email", email))
				assert.Len(t, triageLookup(t, st, "phone", tc.number), 1)
			} else {
				assert.Equal(t, person.VCardUID, row.PersonUID)
				assert.Len(t, triageLookup(t, st, "email", email), 1)
			}
		})
	}
}

func TestTriageCardDAVPhoneOwnership(t *testing.T) {
	for _, tc := range []struct {
		tel, number string
		matches     bool
	}{
		{"tel:+12025550100;ext=42", "+12025550100", false},
		{"tel:555-0100;phone-context=+1-202;ext=42", "+12025550100", false},
		{"tel:555-0100;phone-context=+1-202", "+12025550100", true},
		{"0012025550100", "+12025550100", true},
		{"+44 (0)20 7946 0100", "+442079460100", true},
		{"+49/30/555123", "+4930555123", true},
	} {
		t.Run(tc.tel, func(t *testing.T) {
			st, account, book := newCardDAVResourceStore(t)
			const email = "ann@example.test"
			card := remoteResource(book.CanonicalURL+"ann.vcf", "ann", "Ann Example", email, "one")
			card.RemoteBody = bytes.Replace(card.RemoteBody, []byte("END:VCARD"), []byte("TEL:"+tc.tel+"\r\nEND:VCARD"), 1)
			card.Phones = []string{tc.tel}
			applyParticipantBindingCards(t, st, account, book, card)
			person := bindingCardPerson(t, st, book, card.Href)

			in := correction(tc.number)
			in.IdentifierType = "phone"
			row, err := st.RecordTriageFeedbackContext(t.Context(), in)
			require.NoError(t, err)
			assert.Len(t, triageLookup(t, st, "phone", tc.number), 1)
			if tc.matches {
				assert.Equal(t, person.VCardUID, row.PersonUID)
				assert.Len(t, triageLookup(t, st, "email", email), 1)
			} else {
				assert.Empty(t, row.PersonUID)
				assert.Empty(t, triageLookup(t, st, "email", email))
			}
		})
	}
}

func TestTriageSignalPhoneObservation(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	const email = "ann@example.com"
	id := f.EnsureParticipant(email, "Ann", "example.com")
	person, _, err := f.Store.CreatePersonFromParticipantContext(ctx, id)
	require.NoError(t, err)
	// Beeper records a Signal phone as an observation without a Signal identifier.
	_, err = f.Store.RecordContactObservationContext(ctx, id, store.ParticipantContactObservationInput{
		AddressKind: store.ContactAddressPhone, ServiceSlug: new("signal"), OriginalValue: "+12025550123",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	in := correction("+1 (202) 555-0123")
	in.IdentifierType = "signal"
	row, err := f.Store.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, person.VCardUID, row.PersonUID)
	assert.Len(t, triageLookup(t, f.Store, "email", email), 1)
	assert.Len(t, triageLookup(t, f.Store, "signal", "+12025550123"), 1)
	assert.Empty(t, triageLookup(t, f.Store, "whatsapp", "+12025550123"))
}

func TestTriageExactContactOwners(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	id := matrixCuratedContact(f, store.ContactAddressEmail, "Saved@Example.com")
	person, err := f.Store.GetPersonContext(ctx, id)
	require.NoError(t, err)
	row, err := f.Store.RecordTriageFeedbackContext(ctx, correction(" saved@example.com "))
	require.NoError(t, err)
	assert.Equal(t, person.VCardUID, row.PersonUID)

	// A mixed-case identifier on a different profile makes ownership ambiguous.
	participant, err := f.Store.EnsureParticipantByIdentifierContext(ctx, "email", "SAVED@example.com", "Existing Example")
	require.NoError(t, err)
	other, _, err := f.Store.CreatePersonFromParticipantContext(ctx, participant)
	require.NoError(t, err)
	assert.Empty(t, triageLookup(t, f.Store, "email", "saved@example.com"))
	row, err = f.Store.RecordTriageFeedbackContext(ctx, correction("saved@example.com"))
	require.NoError(t, err)
	assert.Empty(t, row.PersonUID)

	_, err = f.Store.RecordContactObservationContext(ctx, participant, store.ParticipantContactObservationInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "Observed@Example.com",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	assert.Empty(t, triageLookup(t, f.Store, "email", "observed@example.com"))
	row, err = f.Store.RecordTriageFeedbackContext(ctx, correction("observed@example.com"))
	require.NoError(t, err)
	assert.Equal(t, other.VCardUID, row.PersonUID)
}

func bindTriageIdentifier(t *testing.T, st *store.Store, kind, value string) *store.Person {
	t.Helper()
	id, err := st.EnsureParticipantByIdentifierContext(t.Context(), kind, value, "Ann")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(t.Context(), id)
	require.NoError(t, err)
	return person
}

func TestTriageIdentifierNamespaces(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	const address = "ann@example.com"
	bindTriageIdentifier(t, st, "relay", address)
	row, err := st.RecordTriageFeedbackContext(ctx, correction(address))
	require.NoError(t, err)
	assert.Empty(t, row.PersonUID)
	assert.Empty(t, triageLookup(t, st, "relay", address))

	relay := bindTriageIdentifier(t, st, "Relay", address)
	in := correction(address)
	in.IdentifierType = "Relay"
	row, err = st.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, relay.VCardUID, row.PersonUID)
	assert.Empty(t, triageLookup(t, st, "relay", address))

	for _, kind := range []string{"reddit", "github"} {
		uid := bindTriageIdentifier(t, st, kind, "ann").VCardUID
		row, err := st.RecordTriageFeedbackContext(ctx, store.TriageFeedbackInput{
			Source: "human", IdentifierType: kind, Identifier: " Ann ", Category: "newsletters",
		})
		require.NoError(t, err)
		assert.Equal(t, uid, row.PersonUID)
		assert.Equal(t, "ann", row.Identifier)
		for _, login := range []string{"ann", "@ANN"} {
			got := triageLookup(t, st, kind, login)
			require.Len(t, got, 1)
			assert.Equal(t, row.ID, got[0].ID)
		}
	}
}

func TestTriageRejectsUnsafeIdentifiers(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	_, _, err := st.EnsureCommunicationServiceContext(ctx, store.CommunicationServiceInput{
		Slug: "example-chat", DisplayLabel: "Example Chat", ScopePolicy: store.ScopePolicyRequired,
		DefaultScopeKind: new("workspace"), Normalization: store.NormalizationStripAtLower, NormalizationVersion: 1,
	})
	require.NoError(t, err)
	person := bindTriageIdentifier(t, st, "signal", "+16045550123")
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressUsername, ServiceSlug: new("example-chat"), OriginalValue: "@ann",
		ScopeKind: new("workspace"), ScopeValue: new("one"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	for _, tc := range []struct{ kind, value string }{
		{"phone", "+16045550123junk"}, {"phone", "+160455５０１２３"}, {"phone", "6045550123"},
		{"", "ann"}, {"emial", "ann@example.com"}, {"display_name", "Alex Lee"},
		{"example-chat", "@ann"}, {"example-chat", "ann"}, {"reddit", "Kate"}, {"reddit", "r/ann"}, {"github", "Kate"},
		{"message_import", "name:source:Alex Lee"}, {"message_import", "name-sha256:abc"},
		{"whatsapp_txt", "abc"}, {"linkedin_export_name", "1:abc"}, {"imazing_csv", "synthetic:sender:Alex"},
	} {
		if tc.kind == "message_import" || tc.kind == "whatsapp_txt" || tc.kind == "linkedin_export_name" || tc.kind == "imazing_csv" {
			bindTriageIdentifier(t, st, tc.kind, tc.value)
		}
		in := correction(tc.value)
		in.IdentifierType = tc.kind
		_, err := st.RecordTriageFeedbackContext(ctx, in)
		require.ErrorIs(t, err, store.ErrInvalidTriageFeedback, tc.kind)
		_, err = st.TriageExclusionsContext(ctx, store.TriageFilter{IdentifierType: tc.kind, Identifier: tc.value})
		require.ErrorIs(t, err, store.ErrInvalidTriageFeedback, tc.kind)
	}
	assert.Empty(t, triageLookup(t, st, "", ""))
}

func TestTriageRedditContactOwnership(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	person := bindTriageIdentifier(t, st, "signal", "owner")
	_, err := st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressUsername, ServiceSlug: new("reddit"), OriginalValue: "@Ann",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	in := correction("@ANN")
	in.IdentifierType = "reddit"
	row, err := st.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, person.VCardUID, row.PersonUID)
	assert.Len(t, triageLookup(t, st, "signal", "owner"), 1)
	bindTriageIdentifier(t, st, "reddit", "ann")
	assert.Empty(t, triageLookup(t, st, "reddit", "ann"))
	row, err = st.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Empty(t, row.PersonUID)
	assert.Len(t, triageLookup(t, st, "reddit", "u/Ann"), 1)
}

func TestTriageIMessageMailbox(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	const handle = "Ann@Example.COM"
	const mailbox = "ann@example.com"
	// iMessage imports a generic email participant and preserves the original handle as evidence.
	id := f.EnsureParticipant(mailbox, "", "example.com")
	_, err := f.Store.RecordContactObservationContext(ctx, id, store.ParticipantContactObservationInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: handle,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: new("imessage:handle:" + handle)},
	})
	require.NoError(t, err)
	person, _, err := f.Store.CreatePersonFromParticipantContext(ctx, id)
	require.NoError(t, err)
	in := correction(handle)
	in.IdentifierType = "imessage"
	row, err := f.Store.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, person.VCardUID, row.PersonUID)
	assert.Equal(t, "email", row.IdentifierType)
	assert.Equal(t, mailbox, row.Identifier)
	got := triageLookup(t, f.Store, "email", mailbox)
	require.Len(t, got, 1)
	assert.Equal(t, row.ID, got[0].ID)
}

func TestTriageIMessageFormattedPhone(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	const phone = "+12025550123"
	const email = "ann@example.com"
	phoneID, err := f.Store.EnsureParticipantByPhone(ctx, phone, "", "imessage")
	require.NoError(t, err)
	emailID := f.EnsureParticipant(email, "Ann", "example.com")
	_, err = f.Store.LinkParticipants(phoneID, emailID)
	require.NoError(t, err)
	person, _, err := f.Store.CreatePersonFromParticipantContext(ctx, phoneID)
	require.NoError(t, err)

	in := correction("+1 (202) 555-0123")
	in.IdentifierType = "imessage"
	row, err := f.Store.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, person.VCardUID, row.PersonUID)
	assert.Equal(t, "imessage", row.IdentifierType)
	assert.Equal(t, phone, row.Identifier)
	got := triageLookup(t, f.Store, "email", email)
	require.Len(t, got, 1)
	assert.Equal(t, row.ID, got[0].ID)
}

func TestTriageNativeEmailIdentifiers(t *testing.T) {
	st := storetest.New(t).Store
	for _, kind := range []string{"synctech_sms", "apple_id", "imessage"} {
		address := kind + "@example.com"
		person := bindTriageIdentifier(t, st, kind, address)
		row, err := st.RecordTriageFeedbackContext(t.Context(), correction(address))
		require.NoError(t, err)
		assert.Equal(t, person.VCardUID, row.PersonUID)
	}
}

func TestTriageRequiresFullEvidence(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	src, err := st.GetOrCreateSourceContext(ctx, "slack", "workspace@example.test")
	require.NoError(t, err)
	room, err := st.EnsureConversation(ctx, src.ID, "room", "Room")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "room", conversationpolicy.Full))
	const address = "room-only@example.test"
	const handle = "T1:U1"
	member, err := st.ResolveConversationParticipantContext(ctx, room, store.ConversationParticipantIdentity{
		IdentifierType: "slack", IdentifierValue: handle, Email: address,
	})
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, member.ParticipantID)
	require.NoError(t, err)
	row, err := st.RecordTriageFeedbackContext(ctx, correction(address))
	require.NoError(t, err)
	assert.Equal(t, person.VCardUID, row.PersonUID)
	assert.Len(t, triageLookup(t, st, "slack", handle), 1)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "room", conversationpolicy.Cold))
	assert.Empty(t, triageLookup(t, st, "slack", handle))
	assert.Empty(t, triageLookup(t, st, "email", address))
	row, err = st.RecordTriageFeedbackContext(ctx, correction(address))
	require.NoError(t, err)
	assert.Empty(t, row.PersonUID, "a Cold-only address can only exclude the exact handle")
}

func TestTriageUsernameAndDeletedPerson(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	id := f.EnsureParticipant("ann@example.com", "Ann", "example.com")
	person, _, err := f.Store.CreatePersonFromParticipantContext(ctx, id)
	require.NoError(t, err)
	obs, err := f.Store.RecordContactObservationContext(ctx, id, store.ParticipantContactObservationInput{
		AddressKind: store.ContactAddressUsername, ServiceSlug: new("telegram"), OriginalValue: "Ann",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	in := store.TriageFeedbackInput{Source: "human", IdentifierType: "telegram", Identifier: " @ANN ", Category: "newsletters"}
	row, err := f.Store.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, "@ann", row.Identifier)
	assert.Equal(t, person.VCardUID, row.PersonUID)
	assert.Len(t, triageLookup(t, f.Store, "telegram", "@ann"), 1)
	assert.Len(t, triageLookup(t, f.Store, "email", "ann@example.com"), 1)
	assert.Empty(t, triageLookup(t, f.Store, "instagram", "@Ann"))

	// Superseding the observation detaches only the username.
	require.NoError(t, f.Store.SupersedeParticipantObservationContext(ctx, id, obs.Observation.Envelope.ID, nil))
	assert.Empty(t, triageLookup(t, f.Store, "telegram", "@ann"))
	assert.Len(t, triageLookup(t, f.Store, "email", "ann@example.com"), 1)

	assertDeletedPersonTriageHistory(t, f.Store, person.ID, row)
	row, err = f.Store.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Empty(t, row.PersonUID)
	assert.Len(t, triageLookup(t, f.Store, "telegram", "@ann"), 1)
}

func assertDeletedPersonTriageHistory(t *testing.T, st *store.Store, personID int64, row *store.TriageFeedback) {
	t.Helper()
	ctx := t.Context()
	person, err := st.GetPersonContext(ctx, personID)
	require.NoError(t, err)
	require.NoError(t, st.DeletePersonContext(ctx, person.ID, person.Revision))
	assert.Empty(t, triageLookup(t, st, "", ""))
	list, err := st.TriageExclusionsContext(ctx, store.TriageFilter{IncludeRolledBack: true})
	require.NoError(t, err)
	assert.Empty(t, list.Exclusions)
	var retained string
	require.NoError(t, st.DB().QueryRowContext(ctx,
		st.Rebind(`SELECT identifier_value FROM triage_feedback WHERE id=?`), row.ID).Scan(&retained))
	assert.Equal(t, row.Identifier, retained)
}

func TestTriagePersonMergeAndSplit(t *testing.T) {
	ctx := t.Context()
	f := newPersonSplitFixtureWithAbsorbedSetup(t, func(st *store.Store, person *store.Person) {
		row, err := st.RecordTriageFeedbackContext(ctx, correction("split-absorbed-1@example.com"))
		require.NoError(t, err)
		assert.Equal(t, person.VCardUID, row.PersonUID)
	})
	assert.Len(t, triageLookup(t, f.store, "email", "split-survivor@example.com"), 1)
	duplicate, err := f.store.RecordTriageFeedbackContext(ctx, correction("split-survivor@example.com"))
	require.NoError(t, err)
	assert.Equal(t, "existing", duplicate.Outcome)
	_, err = f.store.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: f.survivor.ID, MergeID: f.merge.Merge.ID, ParticipantIDs: f.absorbedParticipants,
		ExpectedSourceRevision: f.survivor.Revision, IdempotencyKey: "triage-split", Actor: "test",
	})
	require.NoError(t, err)
	assert.Empty(t, triageLookup(t, f.store, "email", "split-survivor@example.com"))
	assert.Len(t, triageLookup(t, f.store, "email", "split-absorbed-2@example.com"), 1)
}

func TestTriageServiceFormattedPhone(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	id := matrixCuratedContact(f, store.ContactAddressPhone, "+1 (604) 555-0123")
	person, err := f.Store.GetPersonContext(ctx, id)
	require.NoError(t, err)
	in := correction("0016045550123")
	in.IdentifierType = "phone"
	row, err := f.Store.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, person.VCardUID, row.PersonUID)
	assert.Len(t, triageLookup(t, f.Store, "phone", "+16045550123"), 1)
}

func TestTriagePhoneOnlyMatchesPhoneBearingServices(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	const phone = "+16045550123"
	bindTriageIdentifier(t, st, "discord", phone)
	in := store.TriageFeedbackInput{Source: "human", Category: "newsletters", IdentifierType: "phone", Identifier: "+1 (604) 555-0123"}
	person := bindTriageIdentifier(t, st, "signal", phone)
	row, err := st.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, person.VCardUID, row.PersonUID)
	assert.Len(t, triageLookup(t, st, "signal", phone), 1)
	assert.Empty(t, triageLookup(t, st, "discord", phone))
	assert.Empty(t, triageLookup(t, st, "whatsapp", phone))
	bindTriageIdentifier(t, st, "whatsapp", phone)
	assert.Empty(t, triageLookup(t, st, "phone", phone))
	row, err = st.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Empty(t, row.PersonUID)
	assert.Empty(t, triageLookup(t, st, "whatsapp", phone))
	assert.Len(t, triageLookup(t, st, "phone", phone), 1)
}

func TestTriageFeedbackSources(t *testing.T) {
	f := storetest.New(t)
	for i, tc := range []struct {
		source            string
		instructed, batch bool
		want              string
	}{
		{"agent", false, false, "unconfirmed"}, {"rule", false, false, "rule"}, {"human", false, true, "batch"},
		{"agent", true, true, "batch"}, {"agent", true, false, "excluded"},
	} {
		in := correction(fmt.Sprintf("source%d@example.com", i))
		in.Source, in.Instructed, in.Batch = tc.source, tc.instructed, tc.batch
		row, err := f.Store.RecordTriageFeedbackContext(t.Context(), in)
		require.NoError(t, err)
		assert.Equal(t, tc.want, row.Outcome)
	}
	var count int
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM triage_feedback").Scan(&count))
	assert.Equal(t, 5, count)
	rows := triageLookup(t, f.Store, "", "")
	require.Len(t, rows, 1)
	assert.Equal(t, "agent", rows[0].Source)
	assert.True(t, rows[0].Instructed)
	for _, in := range []store.TriageFeedbackInput{
		correction("Ann <ann@example.com>"), correction(""), {Source: "human", IdentifierType: "email", Identifier: "ann@example.com"},
		{Source: "rule", Instructed: true}, {Source: "other"}, {Source: "human", ReconfirmID: &rows[0].ID},
	} {
		_, err := f.Store.RecordTriageFeedbackContext(t.Context(), in)
		require.ErrorIs(t, err, store.ErrInvalidTriageFeedback)
	}
}

func TestTriageSweepIgnoresAutomatedFeedback(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	record := func(in store.TriageFeedbackInput, outcome string) {
		t.Helper()
		row, err := st.RecordTriageFeedbackContext(ctx, in)
		require.NoError(t, err)
		assert.Equal(t, outcome, row.Outcome)
	}
	for i := range 5 {
		record(correction(fmt.Sprintf("human%d@example.com", i)), "excluded")
	}
	noise := correction("automated@example.com")
	noise.Source = "agent"
	for range 5 {
		record(noise, "unconfirmed")
	}
	assert.Len(t, triageLookup(t, st, "", ""), 5)
	for i := range 4 {
		record(correction(fmt.Sprintf("more%d@example.com", i)), "excluded")
	}
	record(noise, "unconfirmed")
	noise.Batch = true
	noise.Source = "rule"
	record(noise, "rule")
	assert.Len(t, triageLookup(t, st, "", ""), 9)
	agent := correction("instructed@example.com")
	agent.Source, agent.Instructed = "agent", true
	record(agent, "sweep")
	assert.Empty(t, triageLookup(t, st, "", ""))
}

func TestTriageSweepCountsRepeatedRemovals(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	in := correction("repeat@example.com")
	first, err := st.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	require.NoError(t, st.RemoveTriageExclusionContext(ctx, first.ID))
	for i := range 8 {
		in.Batch = i == 0
		_, err = st.RecordTriageFeedbackContext(ctx, in)
		require.NoError(t, err)
	}
	assert.Len(t, triageLookup(t, st, "", ""), 1)
	tenth, err := st.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, "sweep", tenth.Outcome)
	assert.Len(t, tenth.RolledBackIDs, 1)
	assert.Empty(t, triageLookup(t, st, "", ""))
}

func TestTriageSweepRollsBackDeletedPersonWithoutReportingID(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	const email = "retired@example.com"
	person := bindTriageIdentifier(t, st, "email", email)
	retired, err := st.RecordTriageFeedbackContext(ctx, correction(email))
	require.NoError(t, err)
	require.Equal(t, person.VCardUID, retired.PersonUID)
	assertDeletedPersonTriageHistory(t, st, person.ID, retired)

	var visible []int64
	for i := range 8 {
		row, err := st.RecordTriageFeedbackContext(ctx, correction(fmt.Sprintf("sender%d@example.com", i)))
		require.NoError(t, err)
		visible = append(visible, row.ID)
	}
	tenth, err := st.RecordTriageFeedbackContext(ctx, correction("tenth@example.com"))
	require.NoError(t, err)
	assert.Equal(t, "sweep", tenth.Outcome)
	assert.ElementsMatch(t, visible, tenth.RolledBackIDs)
	var trigger int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(
		`SELECT rolled_back_by FROM triage_feedback WHERE id=? AND outcome='rolled_back'`), retired.ID).Scan(&trigger))
	assert.Equal(t, tenth.ID, trigger)
}

func TestTriageSweepRollbackAndReconfirm(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	at := time.Date(2026, 10, 10, 10, 0, 0, 0, time.UTC)
	record := func(in store.TriageFeedbackInput, when time.Time) *store.TriageFeedback {
		t.Helper()
		row, err := f.Store.RecordTriageFeedbackAt(ctx, in, when)
		require.NoError(t, err)
		return row
	}
	earlier := record(correction("earlier@example.com"), at.Add(-15*time.Minute))
	other := correction("other@example.com")
	other.Category = "another"
	record(other, at)
	var ids []int64
	for i := range 9 {
		in := correction(fmt.Sprintf("sender%d@example.com", i))
		in.ConversationID = &f.ConvID
		row := record(in, at)
		assert.Equal(t, "excluded", row.Outcome)
		ids = append(ids, row.ID)
	}
	assert.Len(t, triageLookup(t, f.Store, "", ""), 10)
	tenth := record(correction("tenth@example.com"), at)
	assert.Equal(t, "sweep", tenth.Outcome)
	assert.ElementsMatch(t, ids, tenth.RolledBackIDs)
	active := triageLookup(t, f.Store, "", "")
	require.Len(t, active, 1)
	assert.Equal(t, earlier.ID, active[0].ID)
	history, err := f.Store.TriageExclusionsContext(ctx, store.TriageFilter{Category: "newsletters", IncludeRolledBack: true})
	require.NoError(t, err)
	require.Len(t, history.Exclusions, 11)
	assert.Equal(t, tenth.ID, history.Exclusions[0].ID)
	for _, row := range history.Exclusions[:10] {
		assert.Equal(t, "rolled_back", row.State)
		assert.Equal(t, &tenth.ID, row.RolledBackBy)
		require.NotNil(t, row.RolledBackAt)
		assert.True(t, row.RolledBackAt.Equal(at))
		if row.ID != tenth.ID {
			assert.Equal(t, &f.ConvID, row.ConversationID)
		}
	}
	for _, source := range []string{"rule", "agent"} {
		_, err = f.Store.RecordTriageFeedbackContext(ctx, store.TriageFeedbackInput{Source: source, ReconfirmID: &ids[0]})
		require.ErrorIs(t, err, store.ErrInvalidTriageFeedback)
	}
	reconfirm := store.TriageFeedbackInput{Source: "agent", Instructed: true, ReconfirmID: &ids[0]}
	restored := record(reconfirm, at)
	assert.Equal(t, "excluded", restored.Outcome)
	assert.Equal(t, &ids[0], restored.ReconfirmsID)
	assert.Equal(t, "existing", record(reconfirm, at).Outcome)
	eleventh := record(correction("eleventh@example.com"), at)
	assert.Equal(t, "sweep", eleventh.Outcome)
	assert.Empty(t, eleventh.RolledBackIDs)
	all, err := f.Store.TriageExclusionsContext(ctx, store.TriageFilter{})
	require.NoError(t, err)
	require.Len(t, all.Exclusions, 3)
	assert.Equal(t, restored.ID, all.Exclusions[0].ID)
	assert.Equal(t, "another", all.Exclusions[1].Category)
	assert.Equal(t, earlier.ID, all.Exclusions[2].ID)
	for _, row := range history.Exclusions[:10] {
		reconfirmed := record(store.TriageFeedbackInput{Source: "human", ReconfirmID: &row.ID}, at)
		assert.Equal(t, row.Identifier, reconfirmed.Identifier)
		assert.Len(t, triageLookup(t, f.Store, "email", row.Identifier), 1)
	}
}

func TestTriageReconfirmReplacesOrdinaryAdd(t *testing.T) {
	f := storetest.New(t)
	st := f.Store
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	record := func(in store.TriageFeedbackInput) *store.TriageFeedback {
		t.Helper()
		row, err := st.RecordTriageFeedbackAt(t.Context(), in, at)
		require.NoError(t, err)
		return row
	}
	in := correction("repeat@example.test")
	first := record(in)
	for range 9 {
		record(in)
	}
	assert.Empty(t, triageLookup(t, st, "", ""))
	at = at.Add(16 * time.Minute)
	add := record(in)
	require.Equal(t, "excluded", add.Outcome)
	// Binding the handle after both corrections must not widen their scope.
	id := f.EnsureParticipant(in.Identifier, "Ann", "example.test")
	person, _, err := st.CreatePersonFromParticipantContext(t.Context(), id)
	require.NoError(t, err)
	reconfirm := store.TriageFeedbackInput{Source: "human", ReconfirmID: &first.ID}
	protected := record(reconfirm)
	assert.Equal(t, "excluded", protected.Outcome)
	assert.Empty(t, protected.PersonUID)
	assert.Equal(t, &first.ID, protected.ReconfirmsID)
	assert.Equal(t, "existing", record(reconfirm).Outcome)
	require.ErrorIs(t, st.RemoveTriageExclusionContext(t.Context(), add.ID), store.ErrTriageExclusionNotFound)
	profile := record(in)
	assert.Equal(t, "excluded", profile.Outcome)
	assert.Equal(t, person.VCardUID, profile.PersonUID)
	for range 7 {
		assert.Equal(t, "existing", record(in).Outcome)
	}
	assert.Equal(t, "sweep", record(in).Outcome, "the replaced add still counts")
	active := triageLookup(t, st, "", "")
	require.Len(t, active, 1)
	assert.Equal(t, protected.ID, active[0].ID)
}

func TestTriageCardDAVCleanup(t *testing.T) {
	ctx := t.Context()
	st, account, book := newCardDAVResourceStore(t)
	plan := store.CardDAVSyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, ReplaceAll: true,
	}
	for _, name := range []string{"active", "rolled", "removed"} {
		plan.Upserts = append(plan.Upserts, remoteResource(book.CanonicalURL+name+".vcf", "remote-"+name, name, name+"@example.test", `"one"`))
	}
	_, err := st.ApplyCardDAVSyncPlanContext(ctx, plan)
	require.NoError(t, err)
	record := func(name, category string) *store.TriageFeedback {
		t.Helper()
		in := correction(name + "@example.test")
		in.Category = category
		row, err := st.RecordTriageFeedbackContext(ctx, in)
		require.NoError(t, err)
		require.NotEmpty(t, row.PersonUID)
		return row
	}
	active := record("active", "updates")
	removed := record("removed", "updates")
	require.NoError(t, st.RemoveTriageExclusionContext(ctx, removed.ID))
	rolled := record("rolled", "newsletters")
	for range 9 {
		record("rolled", "newsletters")
	}
	plan.SyncRevision++
	plan.Upserts = nil
	_, err = st.ApplyCardDAVSyncPlanContext(ctx, plan)
	require.NoError(t, err)
	list, err := st.TriageExclusionsContext(ctx, store.TriageFilter{})
	require.NoError(t, err)
	require.Len(t, list.Exclusions, 1)
	assert.Equal(t, active.ID, list.Exclusions[0].ID)
	restored, err := st.RecordTriageFeedbackContext(ctx, store.TriageFeedbackInput{Source: "human", ReconfirmID: &rolled.ID})
	require.NoError(t, err)
	assert.Equal(t, rolled.PersonUID, restored.PersonUID)
	_, err = st.GetPersonByUIDContext(ctx, removed.PersonUID)
	assert.ErrorIs(t, err, store.ErrPersonNotFound, "removed exclusions do not block remote cleanup")
}

func TestTriageSweepBoundaryAndBatch(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	for i := range 9 {
		_, err := st.RecordTriageFeedbackContext(ctx, correction(fmt.Sprintf("sender%d@example.com", i)))
		require.NoError(t, err)
	}
	in := correction("batch@example.com")
	in.Batch = true
	tenth, err := st.RecordTriageFeedbackContext(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, "sweep", tenth.Outcome)
	assert.Len(t, tenth.RolledBackIDs, 9)
	assert.Empty(t, triageLookup(t, st, "", ""))
	_, err = st.RecordTriageFeedbackContext(ctx, store.TriageFeedbackInput{Source: "human", ReconfirmID: &tenth.ID})
	require.ErrorIs(t, err, store.ErrInvalidTriageFeedback)
}

func TestTriageReconfirmationFollowsOriginalPerson(t *testing.T) {
	ctx := t.Context()
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var original, earlier *store.TriageFeedback
	f := newPersonSplitFixtureWithAbsorbedSetup(t, func(st *store.Store, person *store.Person) {
		var err error
		earlier, err = st.RecordTriageFeedbackAt(ctx, correction("split-survivor@example.com"), at.Add(-store.TriageSweepWindow))
		require.NoError(t, err)
		require.NotEmpty(t, earlier.PersonUID)
		original, err = st.RecordTriageFeedbackAt(ctx, correction("split-absorbed-1@example.com"), at)
		require.NoError(t, err)
		for i := range 9 {
			_, err = st.RecordTriageFeedbackAt(ctx, correction(fmt.Sprintf("sweep%d@example.com", i)), at)
			require.NoError(t, err)
		}
	})
	in := store.TriageFeedbackInput{Source: "human", ReconfirmID: &original.ID}
	restored, err := f.store.RecordTriageFeedbackAt(ctx, in, at)
	require.NoError(t, err)
	assert.Equal(t, original.PersonUID, restored.PersonUID)
	assert.Len(t, triageLookup(t, f.store, "email", "split-survivor@example.com"), 2)
	_, err = f.store.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: f.survivor.ID, MergeID: f.merge.Merge.ID, ParticipantIDs: f.absorbedParticipants,
		ExpectedSourceRevision: f.survivor.Revision, IdempotencyKey: "triage-reconfirm-split", Actor: "test",
	})
	require.NoError(t, err)
	survivor := triageLookup(t, f.store, "email", "split-survivor@example.com")
	require.Len(t, survivor, 1)
	assert.Equal(t, earlier.ID, survivor[0].ID)
	assert.Len(t, triageLookup(t, f.store, "email", "split-absorbed-2@example.com"), 1)
}
