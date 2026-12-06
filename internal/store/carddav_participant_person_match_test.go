package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func phoneCard(book store.CardDAVAddressBook, uid, tel string) store.CardDAVRemoteResource {
	card := remoteResource(book.CanonicalURL+uid+".vcf", uid, "Alex Example", "unused@example.test", "one")
	card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + uid + "\r\nFN:Alex Example\r\nTEL;TYPE=cell:" + tel + "\r\nEND:VCARD\r\n")
	card.Emails, card.Phones = nil, []string{tel}
	return card
}

func TestCardDAVImportBindsCardToPersonHoldingAddressAsParticipant(t *testing.T) {
	for _, tc := range []struct {
		name string
		hold func(t *testing.T, st *store.Store) int64
		card func(book store.CardDAVAddressBook) store.CardDAVRemoteResource
	}{{
		name: "participant phone",
		hold: func(t *testing.T, st *store.Store) int64 {
			t.Helper()
			id, err := st.EnsureParticipantByPhone(t.Context(), "+12025550100", "", "imessage")
			require.NoError(t, err)
			return id
		},
		card: func(book store.CardDAVAddressBook) store.CardDAVRemoteResource {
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
		card: func(book store.CardDAVAddressBook) store.CardDAVRemoteResource {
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
		card: func(book store.CardDAVAddressBook) store.CardDAVRemoteResource {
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
		card: func(book store.CardDAVAddressBook) store.CardDAVRemoteResource {
			return phoneCard(book, "formatted-identifier-card", "+12025550100")
		},
	}, {
		name: "participant email",
		hold: func(t *testing.T, st *store.Store) int64 {
			t.Helper()
			id, err := st.EnsureParticipant("alex@example.test", "", "example.test")
			require.NoError(t, err)
			return id
		},
		card: func(book store.CardDAVAddressBook) store.CardDAVRemoteResource {
			return remoteResource(book.CanonicalURL+"email.vcf", "email-card", "Alex Example", "ALEX@example.test", "one")
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st, account, book := newCardDAVResourceStore(t)
			participant := tc.hold(t, st)
			archived, _, err := st.CreatePersonFromParticipant(participant)
			require.NoError(err)
			card := tc.card(book)

			applyParticipantBindingCards(t, st, account, book, card)

			resource, err := st.GetCardDAVResourceContext(t.Context(), book.ID, card.Href)
			require.NoError(err)
			require.NotNil(resource.PersonID)
			assert.Equal(archived.ID, *resource.PersonID)
			assert.Equal(store.CardDAVMappingMapped, resource.MappingStatus)
			people, err := st.ListPersonsContext(t.Context())
			require.NoError(err)
			assert.Len(people, 1)
			person, err := st.GetPersonContext(t.Context(), archived.ID)
			require.NoError(err)
			assert.Equal([]int64{participant}, person.ParticipantIDs)
			result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{DryRun: true})
			require.NoError(err)
			assert.Empty(result.ConflictDetails)
		})
	}
}

func TestCardDAVImportMatchingTwoParticipantPeopleCreatesReviewCandidates(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, account, book := newCardDAVResourceStore(t)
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

	applyParticipantBindingCards(t, st, account, book, card)

	resource, err := st.GetCardDAVResourceContext(t.Context(), book.ID, card.Href)
	require.NoError(err)
	assert.Nil(resource.PersonID)
	assert.Equal(store.CardDAVMappingAmbiguous, resource.MappingStatus)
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
	st, account, book := newCardDAVResourceStore(t)
	first := phoneCard(book, "first-card", "+12025550100")
	applyParticipantBindingCards(t, st, account, book, first)
	_, err := st.EnsureParticipantByPhone(t.Context(), "+12025550100", "", "imessage")
	require.NoError(err)
	applyParticipantBindingCards(t, st, account, book)
	firstPerson := bindingCardPerson(t, st, book, first.Href)
	require.Len(firstPerson.ParticipantIDs, 1)

	second := phoneCard(book, "second-card", "+12025550100")
	applyParticipantBindingCards(t, st, account, book, second)

	secondPerson := bindingCardPerson(t, st, book, second.Href)
	assert.NotEqual(firstPerson.ID, secondPerson.ID)
}

func TestCardDAVImportBindsOnlyFirstCardInPlanToParticipantPerson(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, account, book := newCardDAVResourceStore(t)
	participant, err := st.EnsureParticipantByPhone(t.Context(), "+12025550100", "", "imessage")
	require.NoError(err)
	archived, _, err := st.CreatePersonFromParticipant(participant)
	require.NoError(err)
	first := phoneCard(book, "first-card", "+12025550100")
	second := phoneCard(book, "second-card", "+12025550100")

	applyParticipantBindingCards(t, st, account, book, first, second)

	people := map[int64]bool{}
	for _, card := range []store.CardDAVRemoteResource{first, second} {
		people[bindingCardPerson(t, st, book, card.Href).ID] = true
	}
	assert.Len(people, 2)
	assert.True(people[archived.ID])
}
