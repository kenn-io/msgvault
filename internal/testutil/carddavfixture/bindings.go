package carddavfixture

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func ApplyParticipantBindingCards(t *testing.T, st *store.Store, account store.CardDAVAccount, book store.CardDAVAddressBook, cards ...store.CardDAVRemoteResource) {
	t.Helper()
	books, err := st.ListCardDAVAddressBooksContext(t.Context(), store.AllCardDAVAccounts)
	require.NoError(t, err)
	for _, current := range books {
		if current.ID == book.ID {
			book = current
		}
	}
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), store.CardDAVSyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: cards,
	})
	require.NoError(t, err)
}

func BindingCardPerson(t *testing.T, st *store.Store, book store.CardDAVAddressBook, href string) *store.Person {
	t.Helper()
	resource, err := st.GetCardDAVResourceContext(t.Context(), book.ID, href)
	require.NoError(t, err)
	require.NotNil(t, resource.PersonID)
	person, err := st.GetPersonContext(t.Context(), *resource.PersonID)
	require.NoError(t, err)
	return person
}

func BindingOwned(t *testing.T, st *store.Store, participantID int64) bool {
	t.Helper()
	var owned bool
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT carddav_owned FROM person_participants WHERE participant_id = ?`), participantID).Scan(&owned))
	return owned
}

func RecordBindingConflict(t *testing.T, st *store.Store, bookID int64, card store.CardDAVRemoteResource, personID int64, remoteBody []byte) {
	t.Helper()
	resource, err := st.GetCardDAVResourceContext(t.Context(), bookID, card.Href)
	require.NoError(t, err)
	_, err = st.RecordCardDAVConflictContext(t.Context(), store.CardDAVConflictCapture{
		AddressBookID: bookID, Href: card.Href, ExpectedPersonID: personID,
		ExpectedMappingRevision: resource.MappingRevision, BaseLocalHash: resource.LocalHash,
		LocalHash: resource.LocalHash, BaseRemoteHash: resource.RemoteSemanticHash,
		BaseRemoteETag: resource.RemoteETag, RemoteETag: "two", LocalBody: card.RemoteBody,
		RemoteBody: remoteBody,
	})
	require.NoError(t, err)
}
