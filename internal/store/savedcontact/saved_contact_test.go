package savedcontact_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// curatedContact saves value on an existing person and returns that person.
func curatedContact(f *storetest.Fixture, kind store.ContactAddressKind, value string, service *string) int64 {
	existing, err := f.Store.CreateStandalonePersonContext(f.T.Context(),
		store.PersonCreateInput{Name: "Existing Example"})
	require.NoError(f.T, err)
	_, err = f.Store.AddPersonContactPointContext(f.T.Context(), existing.ID, store.PersonContactPointInput{
		AddressKind: kind, ServiceSlug: service, OriginalValue: value,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(f.T, err)
	return existing.ID
}

// telegramObservedPhone records value as a Telegram phone observation, as a
// bridge import does for a contact's phone number.
func telegramObservedPhone(f *storetest.Fixture, value string) {
	participantID := f.EnsureParticipant("primary@example.org", "Existing Example", "example.org")
	_, err := f.Store.RecordContactObservationContext(f.T.Context(), participantID,
		store.ParticipantContactObservationInput{
			AddressKind: store.ContactAddressPhone, ServiceSlug: new("telegram"), OriginalValue: value,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
		})
	require.NoError(f.T, err)
}

func upsertPairCandidate(
	t *testing.T, st *store.Store, left, right int64,
) *store.IdentityMatchCandidate {
	t.Helper()
	require := require.New(t)

	candidate, _, err := st.UpsertIdentityMatchCandidateContext(
		t.Context(), store.IdentityMatchCandidateInput{
			LeftKind: store.IdentityMatchParticipant, LeftID: left,
			RightKind: store.IdentityMatchParticipant, RightID: right,
			Basis:           store.IdentityMatchStableProviderID,
			NormalizedValue: new("beeper:@alice:beeper.local"),
			State:           store.IdentityMatchStateCandidate,
			Source:          store.ProvenanceArchiveObservation,
		})
	require.NoError(err, "UpsertIdentityMatchCandidateContext")
	return candidate
}

func policyObservationFixture(t *testing.T) (*store.Store, int64, int64) {
	t.Helper()
	s := testutil.NewTestStore(t)
	s.DB().SetMaxOpenConns(1)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	require.NoError(t, err)
	source, err := s.GetOrCreateSource("beeper", "observation-account")
	require.NoError(t, err)
	full, err := s.EnsureConversation(t.Context(), source.ID, "full", "Full")
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "full", conversationpolicy.Full))
	return s, source.ID, full
}

func assertSavedOwner(t *testing.T, st *store.Store, id, owner int64) {
	t.Helper()
	p, err := st.PersonForParticipantsContext(t.Context(), []int64{id})
	require.NoError(t, err)
	require.NotNil(t, p)
	assert.Equal(t, owner, p.ID)
}

func TestSavedContactServicePhone(t *testing.T) {
	for _, service := range []string{"whatsapp", "imessage"} {
		t.Run(service, func(t *testing.T) {
			f := storetest.New(t)
			const phone = "+12025550143"
			owner := curatedContact(f, store.ContactAddressPhone, phone, new(service))
			id, err := f.Store.EnsurePhoneParticipantContext(t.Context(), phone, "Dana")
			require.NoError(t, err)
			require.NoError(t, f.Store.CompleteSync(f.StartSync(), ""))
			assertSavedOwner(t, f.Store, id, owner)
		})
	}
}

func TestSavedContactFormattedHolderBlocks(t *testing.T) {
	f := storetest.New(t)
	st, ctx := f.Store, t.Context()
	const phone = "+12025550143"
	held, err := st.EnsureParticipantByPhone(ctx, "+1 (202) 555-0143", "Sam", "imessage")
	require.NoError(t, err)
	_, _, err = st.CreatePersonFromParticipantWithDisplayNameContext(ctx, held, nil)
	require.NoError(t, err)
	curatedContact(f, store.ContactAddressPhone, phone, nil)
	sender, err := st.EnsurePhoneParticipantContext(ctx, phone, "Dana")
	require.NoError(t, err)
	require.NotEqual(t, held, sender)
	require.NoError(t, st.CompleteSync(f.StartSync(), ""))
	owner, err := st.PersonForParticipantsContext(ctx, []int64{sender})
	require.NoError(t, err)
	assert.Nil(t, owner)
}

// A shared address matches nobody, so a pass must not retry it per sender.
func TestSavedContactSharedAddressQueries(t *testing.T) {
	queries := func(t *testing.T, shared int) int {
		t.Helper()
		f := storetest.New(t)
		for i := range shared {
			email := fmt.Sprintf("shared%d@example.com", i)
			f.EnsureParticipant(email, "Shared", "example.com")
			curatedContact(f, store.ContactAddressEmail, email, nil)
			curatedContact(f, store.ContactAddressEmail, email, nil)
		}
		var logs bytes.Buffer
		previous := slog.Default()
		store.ConfigureSQLLogging(store.SQLLogOptions{FullTrace: true})
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
		defer func() {
			slog.SetDefault(previous)
			store.ConfigureSQLLogging(store.SQLLogOptions{})
		}()
		f.Store.AttachSavedContacts(t.Context())
		return strings.Count(logs.String(), "stmt=")
	}
	one := queries(t, 1)
	require.Positive(t, one)
	assert.Equal(t, one, queries(t, 10))
}

func TestSavedContactUnmatched(t *testing.T) {
	for _, scenario := range []string{"shared", "formatted", "referenced"} {
		t.Run(scenario, func(t *testing.T) {
			f := storetest.New(t)
			ctx := t.Context()
			const phone = "+12025550143"
			p, err := f.Store.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Dana Kim"})
			require.NoError(t, err)
			envelope := store.ValueEnvelopeInput{Source: store.ProvenanceUser}
			if scenario == "referenced" {
				ref := "example-import"
				envelope = store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment, SourceRef: &ref}
			}
			_, err = f.Store.AddPersonContactPointContext(ctx, p.ID, store.PersonContactPointInput{AddressKind: store.ContactAddressPhone, OriginalValue: phone, Envelope: envelope})
			require.NoError(t, err)
			switch scenario {
			case "shared":
				curatedContact(f, store.ContactAddressPhone, phone, nil)
			case "formatted":
				curatedContact(f, store.ContactAddressPhone, "+1 202 555 0143", new("telegram"))
			}
			id, err := f.Store.EnsurePhoneParticipantContext(ctx, phone, "Dana")
			require.NoError(t, err)
			require.NoError(t, f.Store.CompleteSync(f.StartSync(), ""))
			owner, err := f.Store.PersonForParticipantsContext(ctx, []int64{id})
			require.NoError(t, err)
			assert.Nil(t, owner)
			if scenario == "formatted" {
				_, created, err := f.Store.CreatePersonFromParticipantWithDisplayNameContext(ctx, id, nil)
				require.NoError(t, err)
				assert.True(t, created)
			}
		})
	}
}

func TestSavedContactPromote(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	const email = "dana@example.com"
	id, err := f.Store.EnsureParticipantContext(ctx, email, "Dana", "example.com")
	require.NoError(t, err)
	owner := curatedContact(f, store.ContactAddressEmail, email, nil)
	name := "New Name"
	p, created, err := f.Store.CreatePersonFromParticipantWithDisplayNameContext(ctx, id, &name)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, owner, p.ID)
	require.NotNil(t, p.DisplayName)
	assert.Equal(t, "Existing Example", *p.DisplayName)
	assertSavedOwner(t, f.Store, id, owner)
}

func TestSavedContactEmail(t *testing.T) {
	f := storetest.New(t)
	st := f.Store
	ctx := t.Context()
	p, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Dana Kim"})
	require.NoError(t, err)
	const email = "DANA@example.com"
	point, err := st.AddPersonContactPointContext(ctx, p.ID, store.PersonContactPointInput{AddressKind: store.ContactAddressEmail, OriginalValue: strings.ToLower(email), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment}})
	require.NoError(t, err)
	batch, err := st.EnsureParticipantsBatch(ctx, []mime.Address{{Email: email, Domain: "example.com"}})
	require.NoError(t, err)
	require.NoError(t, st.CompleteSyncAndUpdateSourceCursorContext(ctx, f.StartSync(), f.Source.ID, "cursor"))
	assertSavedOwner(t, st, batch[email], p.ID)
	person, err := st.GetPersonContext(ctx, p.ID)
	require.NoError(t, err)
	_, err = st.ApplyPersonProfilePatchContext(ctx, p.ID, person.Revision, store.PersonProfilePatch{
		ContactPoints: &store.PersonContactPointPatch{Supersede: []int64{point.Envelope.ID}},
	})
	require.NoError(t, err)
	owner, err := st.PersonForParticipantsContext(ctx, []int64{batch[email]})
	require.NoError(t, err)
	assert.Nil(t, owner)
}

func TestSavedContactRetryAndUnrelatedUnlink(t *testing.T) {
	f := storetest.New(t)
	st, ctx := f.Store, t.Context()
	id := f.EnsureParticipant("first@example.com", "Dana", "example.com")
	person, _, err := st.CreatePersonFromParticipantWithDisplayNameContext(ctx, id, nil)
	require.NoError(t, err)
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{AddressKind: store.ContactAddressEmail, OriginalValue: "second@example.com", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
	require.NoError(t, err)
	second := f.EnsureParticipant("second@example.com", "Dana", "example.com")
	// Force the first attach to fail after sync has committed.
	_, err = st.DB().ExecContext(ctx, "ALTER TABLE person_participants RENAME COLUMN match_owned TO unavailable")
	require.NoError(t, err)
	require.NoError(t, st.CompleteSync(f.StartSync(), ""))
	owner, err := st.PersonForParticipantsContext(ctx, []int64{second})
	require.NoError(t, err)
	assert.Nil(t, owner)
	_, err = st.DB().ExecContext(ctx, "ALTER TABLE person_participants RENAME COLUMN unavailable TO match_owned")
	require.NoError(t, err)
	require.NoError(t, st.CompleteSync(f.StartSync(), ""))
	assertSavedOwner(t, st, second, person.ID)
	left := f.EnsureParticipant("left@example.com", "Left", "example.com")
	right := f.EnsureParticipant("right@example.com", "Right", "example.com")
	candidate := upsertPairCandidate(t, st, left, right)
	_, _, err = st.AcceptIdentityMatchCandidateContext(ctx, candidate.ID, "system", new("stable provider ID"))
	require.NoError(t, err)
	_, err = st.DecideIdentityMatchCandidateContext(ctx, candidate.ID, store.IdentityMatchStateRejected, "user", new("different people"))
	require.NoError(t, err)
	assertSavedOwner(t, st, second, person.ID)
}

func TestSavedContactOwnershipChanges(t *testing.T) {
	for _, change := range []string{"reject", "remove", "linked before sync"} {
		t.Run(change, func(t *testing.T) {
			f := storetest.New(t)
			st, ctx := f.Store, t.Context()
			const phone = "+12025550143"
			p, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Dana", Phones: []store.PersonCreateContact{{Value: phone}}})
			require.NoError(t, err)
			id, err := st.EnsureParticipantByPhone(ctx, phone, "Dana", "imessage")
			require.NoError(t, err)
			email := f.EnsureParticipant("dana@example.com", "Dana", "example.com")
			if change != "linked before sync" {
				require.NoError(t, st.CompleteSync(f.StartSync(), ""))
				assertSavedOwner(t, st, id, p.ID)
			}
			unbound := func(id int64) {
				t.Helper()
				owner, err := st.PersonForParticipantsContext(ctx, []int64{id})
				require.NoError(t, err)
				assert.Nil(t, owner)
			}
			candidate := upsertPairCandidate(t, st, id, email)
			_, _, err = st.AcceptIdentityMatchCandidateContext(ctx, candidate.ID, "system", new("stable provider ID"))
			require.NoError(t, err)
			if change == "linked before sync" {
				require.NoError(t, st.CompleteSync(f.StartSync(), ""))
			}
			assertSavedOwner(t, st, id, p.ID)
			assertSavedOwner(t, st, email, p.ID)
			switch change {
			case "reject":
				_, err = st.DecideIdentityMatchCandidateContext(ctx, candidate.ID, store.IdentityMatchStateRejected, "user", new("different people"))
				require.NoError(t, err)
				assertSavedOwner(t, st, id, p.ID)
				unbound(email)
			case "remove":
				profile, err := st.GetPersonProfileContext(ctx, p.ID)
				require.NoError(t, err)
				require.Len(t, profile.ContactPoints, 1)
				require.NoError(t, st.SupersedePersonContactPointContext(ctx, p.ID, profile.ContactPoints[0].Envelope.ID, nil))
				unbound(id)
				unbound(email)
			}
		})
	}
}

func TestSavedContactIdentifierSurvivesUnrelatedEdit(t *testing.T) {
	f := storetest.New(t)
	st, ctx := f.Store, t.Context()
	const email = "dana@example.com"
	owner := curatedContact(f, store.ContactAddressEmail, email, nil)
	id, err := st.EnsureParticipantByIdentifierContext(ctx, "imessage", strings.ToUpper(email), "Dana")
	require.NoError(t, err)
	// Twilio and Bland complete their runs without replacing the cursor.
	require.NoError(t, st.CompleteSyncAndPreserveSourceCursorContext(ctx, f.StartSync(), f.Source.ID, ""))
	assertSavedOwner(t, st, id, owner)

	other := curatedContact(f, store.ContactAddressEmail, email, nil)
	point, err := st.AddPersonContactPointContext(ctx, other, store.PersonContactPointInput{
		AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550143", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	require.NoError(t, st.SupersedePersonContactPointContext(ctx, other, point.Envelope.ID, nil))
	assertSavedOwner(t, st, id, owner)
}

func TestSavedContactObservation(t *testing.T) {
	for _, action := range []string{"sync", "promote", "conflict"} {
		t.Run(action, func(t *testing.T) {
			f := storetest.New(t)
			st, ctx := f.Store, t.Context()
			const phone = "+12025550143"
			owner := curatedContact(f, store.ContactAddressPhone, phone, nil)
			id := f.EnsureParticipant("primary@example.com", "Dana", "example.com")
			_, err := st.RecordContactObservationContext(ctx, id, store.ParticipantContactObservationInput{
				AddressKind: store.ContactAddressPhone, OriginalValue: phone,
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
			})
			require.NoError(t, err)
			switch action {
			case "promote":
				p, created, err := st.CreatePersonFromParticipantWithDisplayNameContext(ctx, id, nil)
				require.NoError(t, err)
				assert.False(t, created)
				assert.Equal(t, owner, p.ID)
			case "conflict":
				curatedContact(f, store.ContactAddressEmail, "primary@example.com", nil)
				require.NoError(t, st.CompleteSync(f.StartSync(), ""))
				p, err := st.PersonForParticipantsContext(ctx, []int64{id})
				require.NoError(t, err)
				assert.Nil(t, p)
			case "sync":
				require.NoError(t, st.CompleteSync(f.StartSync(), ""))
				assertSavedOwner(t, st, id, owner)
			}
		})
	}
}

func TestSavedContactKeepsFormattedPhone(t *testing.T) {
	f := storetest.New(t)
	st, ctx := f.Store, t.Context()
	owner := curatedContact(f, store.ContactAddressPhone, "+12025550143", nil)
	email, err := st.AddPersonContactPointContext(ctx, owner, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "primary@example.org", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	telegramObservedPhone(f, "+1 202 555 0143")
	id := f.EnsureParticipant("primary@example.org", "Existing Example", "example.org")
	require.NoError(t, st.CompleteSync(f.StartSync(), ""))
	assertSavedOwner(t, st, id, owner)
	require.NoError(t, st.SupersedePersonContactPointContext(ctx, owner, email.Envelope.ID, nil))
	assertSavedOwner(t, st, id, owner)
}

func TestSavedContactAttachedEmailConflict(t *testing.T) {
	f := storetest.New(t)
	st, ctx := f.Store, t.Context()
	const email = "dana@example.com"
	id := f.EnsureParticipant(email, "Dana", "example.com")
	_, _, err := st.CreatePersonFromParticipantWithDisplayNameContext(ctx, id, nil)
	require.NoError(t, err)
	curatedContact(f, store.ContactAddressEmail, email, nil)
	sender, err := st.EnsureParticipantByIdentifierContext(ctx, "imessage", strings.ToUpper(email), "Dana")
	require.NoError(t, err)
	require.NotEqual(t, id, sender)
	require.NoError(t, st.CompleteSync(f.StartSync(), ""))
	owner, err := st.PersonForParticipantsContext(ctx, []int64{sender})
	require.NoError(t, err)
	assert.Nil(t, owner)
}

func TestSavedContactFormattedObservationOnly(t *testing.T) {
	f := storetest.New(t)
	owner := curatedContact(f, store.ContactAddressPhone, "+12025550143", nil)
	telegramObservedPhone(f, "+1 202 555 0143")
	id := f.EnsureParticipant("primary@example.org", "Existing Example", "example.org")
	require.NoError(t, f.Store.CompleteSync(f.StartSync(), ""))
	assertSavedOwner(t, f.Store, id, owner)
}

func TestSavedContactAutomaticLink(t *testing.T) {
	f := storetest.New(t)
	st, ctx := f.Store, t.Context()
	owner := curatedContact(f, store.ContactAddressPhone, "+12025550143", nil)
	curatedContact(f, store.ContactAddressEmail, "other@example.org", nil)
	id, err := st.EnsureParticipantByPhone(ctx, "+12025550143", "Dana", "imessage")
	require.NoError(t, err)
	require.NoError(t, st.CompleteSync(f.StartSync(), ""))
	email := f.EnsureParticipant("other@example.org", "Other", "example.org")
	candidate := upsertPairCandidate(t, st, id, email)
	_, _, err = st.AcceptIdentityMatchCandidateContext(ctx, candidate.ID, "system", new("stable provider ID"))
	require.NoError(t, err)
	require.NoError(t, st.CompleteSync(f.StartSync(), ""))
	assertSavedOwner(t, st, id, owner)
	assertSavedOwner(t, st, email, owner)
}

func TestSavedContactRoomEvidence(t *testing.T) {
	for _, scenario := range []string{"cold", "unverified"} {
		t.Run(scenario, func(t *testing.T) {
			st, source, room := policyObservationFixture(t)
			ctx := t.Context()
			const email = "member@example.org"
			_, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Dana", Emails: []store.PersonCreateContact{{Value: email}}})
			require.NoError(t, err)
			input := store.ConversationParticipantIdentity{IdentifierType: "beeper", IdentifierValue: "member", Email: email}
			if scenario == "unverified" {
				_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE sources SET source_type='teams' WHERE id=?"), source)
				require.NoError(t, err)
				input.IdentifierType, input.Email, input.UnverifiedEmail = "teams", "", email
			}
			member, err := st.ResolveConversationParticipantContext(ctx, room, input)
			require.NoError(t, err)
			if scenario == "cold" {
				require.NoError(t, st.SetConversationPolicyOverride(ctx, source, "full", conversationpolicy.Cold))
			}
			evidence, err := st.ListParticipantObservationsContext(ctx, member.ParticipantID, true)
			require.NoError(t, err)
			require.Contains(t, observationEmails(evidence), email)
			st.AttachSavedContacts(ctx)
			p, err := st.PersonForParticipantsContext(ctx, []int64{member.ParticipantID})
			require.NoError(t, err)
			assert.Nil(t, p)
		})
	}
}

func observationEmails(observations []store.ParticipantContactObservation) []string {
	var emails []string
	for _, observation := range observations {
		if observation.AddressKind == store.ContactAddressEmail {
			emails = append(emails, observation.NormalizedValue)
		}
	}
	return emails
}

func TestSavedContactLocalPhone(t *testing.T) {
	f := storetest.New(t)
	owner := curatedContact(f, store.ContactAddressPhone, "+12025550143", nil)
	telegramObservedPhone(f, "(202) 555-0143")
	id := f.EnsureParticipant("primary@example.org", "Existing Example", "example.org")
	require.NoError(t, f.Store.CompleteSync(f.StartSync(), ""))
	assertSavedOwner(t, f.Store, id, owner)
}

func TestSavedContactOtherPersonEdit(t *testing.T) {
	f := storetest.New(t)
	st, ctx := f.Store, t.Context()
	owner := curatedContact(f, store.ContactAddressPhone, "+12025550143", nil)
	other := curatedContact(f, store.ContactAddressEmail, "bob@example.org", nil)
	id := f.EnsureParticipant("primary@example.org", "Dana", "example.org")
	obs, err := st.RecordContactObservationContext(ctx, id, store.ParticipantContactObservationInput{
		AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550143",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	require.NoError(t, st.CompleteSync(f.StartSync(), ""))
	assertSavedOwner(t, st, id, owner)
	require.NoError(t, st.SupersedeParticipantObservationContext(ctx, id, obs.Observation.Envelope.ID, nil))
	assertSavedOwner(t, st, id, owner)
	profile, err := st.GetPersonProfileContext(ctx, other)
	require.NoError(t, err)
	require.Len(t, profile.ContactPoints, 1)
	require.NoError(t, st.SupersedePersonContactPointContext(ctx, other, profile.ContactPoints[0].Envelope.ID, nil))
	assertSavedOwner(t, st, id, owner)
	left := f.EnsureParticipant("left@example.com", "Left", "example.com")
	right := f.EnsureParticipant("right@example.com", "Right", "example.com")
	candidate := upsertPairCandidate(t, st, left, right)
	_, _, err = st.AcceptIdentityMatchCandidateContext(ctx, candidate.ID, "system", new("stable provider ID"))
	require.NoError(t, err)
	_, err = st.DecideIdentityMatchCandidateContext(ctx, candidate.ID, store.IdentityMatchStateRejected, "user", new("different people"))
	require.NoError(t, err)
	assertSavedOwner(t, st, id, owner)
}
