package carddavtest

import (
	"strings"
	"testing"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
)

func phoneCard(book carddavrecord.AddressBook, uid, tel string) carddavrecord.RemoteResource {
	card := carddavfixture.RemoteResource(book.CanonicalURL+uid+".vcf", uid, "Alex Example", "unused@example.test", "one")
	card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + uid + "\r\nFN:Alex Example\r\nTEL;TYPE=cell:" + tel + "\r\nEND:VCARD\r\n")
	card.Emails, card.Phones = nil, []string{tel}
	return card
}

func TestCardDAVImportBindsCardToPersonHoldingAddressAsParticipant(t *testing.T) {
	for _, tc := range []struct {
		name string
		hold func(t *testing.T, st *store.Store) int64
		card func(book carddavrecord.AddressBook) carddavrecord.RemoteResource
	}{{
		name: "participant phone",
		hold: func(t *testing.T, st *store.Store) int64 {
			t.Helper()
			id, err := st.EnsureParticipantByPhone(t.Context(), "+12025550100", "", "imessage")
			require.NoError(t, err)
			return id
		},
		card: func(book carddavrecord.AddressBook) carddavrecord.RemoteResource {
			return phoneCard(book, "phone-card", "+1 202 555 0100")
		},
	}, {
		name: "phone identifier on another participant",
		hold: func(t *testing.T, st *store.Store) int64 {
			t.Helper()
			id, err := st.EnsureParticipant("alex@example.test", "", "example.test")
			require.NoError(t, err)
			require.NoError(t, st.SetParticipantIdentifier(id, "whatsapp", "+12025550100"))
			require.NoError(t, st.SetParticipantIdentifier(id, "imessage", "+12025550100"))
			return id
		},
		card: func(book carddavrecord.AddressBook) carddavrecord.RemoteResource {
			return phoneCard(book, "identifier-card", "tel:+1-202-555-0100")
		},
	}, {
		name: "formatted participant phone",
		hold: func(t *testing.T, st *store.Store) int64 {
			t.Helper()
			id, err := st.EnsureParticipantByPhone(t.Context(), "+1 (202) 555-0100", "", "imessage")
			require.NoError(t, err)
			return id
		},
		card: func(book carddavrecord.AddressBook) carddavrecord.RemoteResource {
			return phoneCard(book, "formatted-card", "+12025550100")
		},
	}, {
		name: "formatted phone identifier",
		hold: func(t *testing.T, st *store.Store) int64 {
			t.Helper()
			id, err := st.EnsureParticipant("alex@example.test", "", "example.test")
			require.NoError(t, err)
			require.NoError(t, st.SetParticipantIdentifier(id, "whatsapp", "+1 202-555-0100"))
			return id
		},
		card: func(book carddavrecord.AddressBook) carddavrecord.RemoteResource {
			return phoneCard(book, "formatted-identifier-card", "+12025550100")
		},
	}, {
		name: "email-shaped imessage identifier",
		hold: func(t *testing.T, st *store.Store) int64 {
			t.Helper()
			id, err := st.EnsureParticipantByPhone(t.Context(), "+12025550100", "", "imessage")
			require.NoError(t, err)
			require.NoError(t, st.SetParticipantIdentifier(id, "imessage", "alex@example.test"))
			return id
		},
		card: func(book carddavrecord.AddressBook) carddavrecord.RemoteResource {
			return carddavfixture.RemoteResource(book.CanonicalURL+"imessage.vcf", "imessage-card", "Alex Example", "Alex@Example.test", "one")
		},
	}, {
		name: "participant email",
		hold: func(t *testing.T, st *store.Store) int64 {
			t.Helper()
			id, err := st.EnsureParticipant("alex@example.test", "", "example.test")
			require.NoError(t, err)
			return id
		},
		card: func(book carddavrecord.AddressBook) carddavrecord.RemoteResource {
			return carddavfixture.RemoteResource(book.CanonicalURL+"email.vcf", "email-card", "Alex Example", "ALEX@example.test", "one")
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			participant := tc.hold(t, st)
			archived, _, err := st.CreatePersonFromParticipant(participant)
			require.NoError(err)
			card := tc.card(book)

			carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)

			resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, card.Href)
			require.NoError(err)
			require.NotNil(resource.PersonID)
			assert.Equal(archived.ID, *resource.PersonID)
			assert.Equal(carddavrecord.MappingMapped, resource.MappingStatus)
			people, err := st.ListPersonsContext(t.Context())
			require.NoError(err)
			assert.Len(people, 1)
			person, err := st.GetPersonContext(t.Context(), archived.ID)
			require.NoError(err)
			assert.Equal([]int64{participant}, person.ParticipantIDs)
			require.NotNil(person.DisplayName)
			assert.Equal("Alex Example", *person.DisplayName)
			assert.True(resource.OwnsDisplayName)
			assert.Positive(cardDAVImportedRows(t, st, archived.ID))
			result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{DryRun: true})
			require.NoError(err)
			assert.Empty(result.ConflictDetails)
		})
	}
}

// cardDAVImportedRows counts the person's current names and contact points
// imported from a card.
func cardDAVImportedRows(t *testing.T, st *store.Store, personID int64) int {
	t.Helper()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT
		(SELECT COUNT(*) FROM person_names WHERE person_id = ? AND source = 'carddav_import' AND superseded_at IS NULL)
		+ (SELECT COUNT(*) FROM person_contact_points WHERE person_id = ? AND source = 'carddav_import' AND superseded_at IS NULL)`),
		personID, personID).Scan(&count))
	return count
}

func archivedPhonePerson(t *testing.T, st *store.Store, displayName *string) *store.Person {
	t.Helper()
	id, err := st.EnsureParticipantByPhone(t.Context(), "+12025550100", "", "imessage")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantWithDisplayNameContext(t.Context(), id, displayName)
	require.NoError(t, err)
	return person
}

func TestCardDAVImportKeepsExistingPersonName(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	archived := archivedPhonePerson(t, st, new("Alex Local"))
	card := phoneCard(book, "named-card", "+12025550100")

	carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)

	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, card.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	assert.Equal(archived.ID, *resource.PersonID)
	assert.False(resource.OwnsDisplayName)
	person, err := st.GetPersonContext(t.Context(), archived.ID)
	require.NoError(err)
	require.NotNil(person.DisplayName)
	assert.Equal("Alex Local", *person.DisplayName)
	assert.Zero(cardDAVImportedRows(t, st, archived.ID))
}

func TestCardDAVLookupOnlyCardDoesNotNameExistingPerson(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_address_books
		SET is_write_target = FALSE, is_subscribed = FALSE, is_lookup_source = TRUE WHERE id = ?`), book.ID)
	require.NoError(err)
	archived := archivedPhonePerson(t, st, nil)
	card := phoneCard(book, "lookup-card", "+12025550100")

	carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)

	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, card.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	assert.Equal(archived.ID, *resource.PersonID)
	person, err := st.GetPersonContext(t.Context(), archived.ID)
	require.NoError(err)
	assert.Nil(person.DisplayName)
	assert.Zero(cardDAVImportedRows(t, st, archived.ID))
}

func TestCardDAVAdoptedNameOwnership(t *testing.T) {
	t.Run("card removal keeps adopted name", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st, account, book := storetest.NewCardDAVStore(t)
		archived := archivedPhonePerson(t, st, nil)
		card := phoneCard(book, "adopted-card", "+12025550100")
		carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)
		books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
		require.NoError(err)

		_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
			AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
			SyncRevision: books[0].SyncRevision, RemovedHrefs: []string{card.Href},
		})
		require.NoError(err)

		person, err := st.GetPersonContext(t.Context(), archived.ID)
		require.NoError(err)
		assert.Equal(archived.ParticipantIDs, person.ParticipantIDs)
		require.NotNil(person.DisplayName)
		assert.Equal("Alex Example", *person.DisplayName)
	})
	t.Run("local rename takes ownership", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st, account, book := storetest.NewCardDAVStore(t)
		archived := archivedPhonePerson(t, st, nil)
		card := phoneCard(book, "renamed-card", "+12025550100")
		carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)
		person, err := st.GetPersonContext(t.Context(), archived.ID)
		require.NoError(err)

		_, err = st.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, new("Alex Local"))
		require.NoError(err)

		resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, card.Href)
		require.NoError(err)
		assert.False(resource.OwnsDisplayName)
	})
}

func TestCardDAVImportMatchingTwoParticipantPeopleCreatesReviewCandidates(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	first, err := st.EnsureParticipantByPhone(t.Context(), "+12025550100", "", "imessage")
	require.NoError(err)
	second, err := st.EnsureParticipant("other@example.test", "", "example.test")
	require.NoError(err)
	require.NoError(st.SetParticipantIdentifier(second, "whatsapp", "+12025550100"))
	firstPerson, _, err := st.CreatePersonFromParticipant(first)
	require.NoError(err)
	secondPerson, _, err := st.CreatePersonFromParticipant(second)
	require.NoError(err)
	card := phoneCard(book, "shared-phone", "+12025550100")

	carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)

	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, card.Href)
	require.NoError(err)
	assert.Nil(resource.PersonID)
	assert.Equal(carddavrecord.MappingAmbiguous, resource.MappingStatus)
	people, err := st.ListPersonsContext(t.Context())
	require.NoError(err)
	assert.Len(people, 2)
	candidates, err := st.ListIdentityMatchCandidatesContext(t.Context(), []store.IdentityMatchState{store.IdentityMatchStateConflict}, 10, 0)
	require.NoError(err)
	var right []int64
	for _, candidate := range candidates {
		assert.Equal(store.IdentityMatchCardDAVResource, candidate.LeftKind)
		assert.Equal(resource.ID, candidate.LeftID)
		assert.Equal(store.IdentityMatchPhone, candidate.Basis)
		right = append(right, candidate.RightID)
	}
	assert.ElementsMatch([]int64{firstPerson.ID, secondPerson.ID}, right)
}

func TestCardDAVImportIgnoresParticipantPersonAlreadyHoldingAnotherCard(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	first := phoneCard(book, "first-card", "+12025550100")
	carddavfixture.ApplyParticipantBindingCards(t, st, account, book, first)
	_, err := st.EnsureParticipantByPhone(t.Context(), "+12025550100", "", "imessage")
	require.NoError(err)
	carddavfixture.ApplyParticipantBindingCards(t, st, account, book)
	firstPerson := carddavfixture.BindingCardPerson(t, st, book, first.Href)
	require.Len(firstPerson.ParticipantIDs, 1)

	second := phoneCard(book, "second-card", "+12025550100")
	carddavfixture.ApplyParticipantBindingCards(t, st, account, book, second)

	secondPerson := carddavfixture.BindingCardPerson(t, st, book, second.Href)
	assert.NotEqual(firstPerson.ID, secondPerson.ID)
}

func TestCardDAVImportBindsOnlyFirstCardInPlanToParticipantPerson(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	participant, err := st.EnsureParticipantByPhone(t.Context(), "+12025550100", "", "imessage")
	require.NoError(err)
	archived, _, err := st.CreatePersonFromParticipant(participant)
	require.NoError(err)
	first := phoneCard(book, "first-card", "+12025550100")
	second := phoneCard(book, "second-card", "+12025550100")

	carddavfixture.ApplyParticipantBindingCards(t, st, account, book, first, second)

	people := map[int64]bool{}
	for _, card := range []carddavrecord.RemoteResource{first, second} {
		people[carddavfixture.BindingCardPerson(t, st, book, card.Href).ID] = true
	}
	assert.Len(people, 2)
	assert.True(people[archived.ID])
}

func TestCardDAVImportKeepsRejectedParticipantPersonExcluded(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	for phone, alias := range map[string]string{"+12025550100": "whatsapp", "+12025550101": "google_voice"} {
		id, err := st.EnsureParticipantByPhone(t.Context(), phone, "", "imessage")
		require.NoError(err)
		require.NoError(st.SetParticipantIdentifier(id, alias, "+12025550199"))
		_, _, err = st.CreatePersonFromParticipant(id)
		require.NoError(err)
	}
	card := phoneCard(book, "shared-card", "+12025550199")
	carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)
	candidates, err := st.ListIdentityMatchCandidatesContext(t.Context(), nil, 10, 0)
	require.NoError(err)
	require.Len(candidates, 2)
	rejected, err := st.DecideIdentityMatchCandidateContext(t.Context(), candidates[0].ID,
		store.IdentityMatchStateRejected, "user", nil)
	require.NoError(err)
	other, err := st.GetPersonContext(t.Context(), candidates[1].RightID)
	require.NoError(err)
	require.NoError(st.DeletePersonContext(t.Context(), other.ID, other.Revision))

	card.RemoteETag = "two"
	carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)

	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, card.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	assert.NotEqual(rejected.RightID, *resource.PersonID)
	assert.Equal(carddavrecord.GovernanceRemote, resource.Governance)
}

func TestCardDAVAcceptedCandidateNamesUnnamedArchivedPerson(t *testing.T) {
	for _, tc := range []struct {
		name, version, fullNames, want string
	}{
		{"blank name before the real one", "4.0", "FN: \r\nFN:Alex Example", "Alex Example"},
		{"structured name", "4.0", "N:Example;Alex", "Alex Example"},
		{"legacy encoding", "2.1", "FN;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:=D0=90=D0=BD=D0=BD=D0=B0", "Анна"},
		{"undecodable bytes", "2.1", "FN;CHARSET=X-UNKNOWN:Al\xe9x", "Al\uFFFDx"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			for phone, alias := range map[string]string{"+12025550100": "whatsapp", "+12025550101": "google_voice"} {
				id, err := st.EnsureParticipantByPhone(t.Context(), phone, "", "imessage")
				require.NoError(err)
				require.NoError(st.SetParticipantIdentifier(id, alias, "+12025550199"))
				_, _, err = st.CreatePersonFromParticipant(id)
				require.NoError(err)
			}
			card := phoneCard(book, "accepted-card", "+12025550199")
			card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:" + tc.version + "\r\nUID:accepted-card\r\n" +
				tc.fullNames + "\r\nTEL:+12025550199\r\nEND:VCARD\r\n")
			carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)
			candidates, err := st.ListIdentityMatchCandidatesContext(t.Context(), nil, 10, 0)
			require.NoError(err)
			require.Len(candidates, 2)
			chosen := candidates[0].RightID

			_, _, err = st.AcceptIdentityMatchCandidateContext(t.Context(), candidates[0].ID, "user", nil)
			require.NoError(err)

			resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, card.Href)
			require.NoError(err)
			require.NotNil(resource.PersonID)
			assert.Equal(chosen, *resource.PersonID)
			assert.True(resource.OwnsDisplayName)
			person, err := st.GetPersonContext(t.Context(), chosen)
			require.NoError(err)
			require.NotNil(person.DisplayName)
			assert.Equal(tc.want, *person.DisplayName)
			names, err := st.ListPersonNamesContext(t.Context(), chosen, true)
			require.NoError(err)
			if strings.HasPrefix(tc.fullNames, "N:") {
				// The fallback supplies a display name without inventing an FN.
				assert.Empty(names)
			} else {
				require.Len(names, 1)
				require.NotNil(names[0].Formatted)
				assert.Equal(tc.want, *names[0].Formatted)
			}
			assert.Positive(cardDAVImportedRows(t, st, chosen))
			other, err := st.GetPersonContext(t.Context(), candidates[1].RightID)
			require.NoError(err)
			assert.Nil(other.DisplayName)
		})
	}
}

func TestCardDAVAcceptRejectsCandidateWithStaleParticipantEvidence(t *testing.T) {
	for _, change := range []string{"identifier removed", "person bound to another card"} {
		t.Run(change, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st, account, book := storetest.NewCardDAVStore(t)
			people := map[string]int64{}
			for phone, alias := range map[string]string{"+12025550100": "whatsapp", "+12025550101": "google_voice"} {
				id, err := st.EnsureParticipantByPhone(t.Context(), phone, "", "imessage")
				require.NoError(err)
				require.NoError(st.SetParticipantIdentifier(id, alias, "+12025550199"))
				person, _, err := st.CreatePersonFromParticipant(id)
				require.NoError(err)
				people[alias] = person.ID
			}
			card := phoneCard(book, "stale-card", "+12025550199")
			carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)
			candidates, err := st.ListIdentityMatchCandidatesContext(t.Context(), nil, 10, 0)
			require.NoError(err)
			require.Len(candidates, 2)
			var stale, current store.IdentityMatchCandidate
			for _, candidate := range candidates {
				if candidate.RightID == people["whatsapp"] {
					stale = candidate
				} else {
					current = candidate
				}
			}

			if change == "identifier removed" {
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM participant_identifiers
					WHERE identifier_type = 'whatsapp' AND identifier_value = ?`), "+12025550199")
				require.NoError(err)
			} else {
				carddavfixture.ApplyParticipantBindingCards(t, st, account, book, phoneCard(book, "other-card", "+12025550100"))
				other := carddavfixture.BindingCardPerson(t, st, book, book.CanonicalURL+"other-card.vcf")
				require.Equal(people["whatsapp"], other.ID)
			}

			_, _, err = st.AcceptIdentityMatchCandidateContext(t.Context(), stale.ID, "user", nil)
			require.ErrorIs(err, store.ErrIdentityMatchReviewStale)
			resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, card.Href)
			require.NoError(err)
			assert.Nil(resource.PersonID)

			_, _, err = st.AcceptIdentityMatchCandidateContext(t.Context(), current.ID, "user", nil)
			require.NoError(err)
			resource, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, card.Href)
			require.NoError(err)
			require.NotNil(resource.PersonID)
			assert.Equal(current.RightID, *resource.PersonID)
		})
	}
}

func TestCardDAVImportContactPointAndParticipantPeopleAreAmbiguous(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	var curatedID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`INSERT INTO persons (vcard_uid) VALUES (?) RETURNING id`), "curated-uid").Scan(&curatedID))
	_, err := st.AddPersonContactPointContext(t.Context(), curatedID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alex@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	archived := archivedPhonePerson(t, st, nil)
	card := phoneCard(book, "mixed-card", "+12025550100")
	card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:mixed-card\r\nFN:Alex Example\r\nEMAIL:alex@example.test\r\nTEL:+12025550100\r\nEND:VCARD\r\n")
	card.Emails = []string{"alex@example.test"}

	carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)

	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, card.Href)
	require.NoError(err)
	assert.Nil(resource.PersonID)
	assert.Equal(carddavrecord.MappingAmbiguous, resource.MappingStatus)
	candidates, err := st.ListIdentityMatchCandidatesContext(t.Context(), []store.IdentityMatchState{store.IdentityMatchStateConflict}, 10, 0)
	require.NoError(err)
	var right []int64
	for _, candidate := range candidates {
		right = append(right, candidate.RightID)
	}
	assert.ElementsMatch([]int64{curatedID, archived.ID}, right)
}

func TestCardDAVAdoptionDecodesLegacyContactValues(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	participant, err := st.EnsureParticipant("alex@example.test", "", "example.test")
	require.NoError(err)
	archived, _, err := st.CreatePersonFromParticipant(participant)
	require.NoError(err)
	card := carddavfixture.RemoteResource(book.CanonicalURL+"legacy.vcf", "legacy-card", "Alex Example", "alex@example.test", "one")
	card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:2.1\r\nUID:legacy-card\r\nFN:Alex Example\r\n" +
		"EMAIL;ENCODING=QUOTED-PRINTABLE:alex=40example.test\r\nEND:VCARD\r\n")

	carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)

	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, card.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	assert.Equal(archived.ID, *resource.PersonID)
	var values []string
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT original_value FROM person_contact_points
		WHERE person_id = ? AND source = 'carddav_import' ORDER BY id`), archived.ID)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var value string
		require.NoError(rows.Scan(&value))
		values = append(values, value)
	}
	require.NoError(rows.Err())
	assert.Equal([]string{"alex@example.test"}, values)
}
