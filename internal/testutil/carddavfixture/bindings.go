package carddavfixture

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
)

func ApplyParticipantBindingCards(t *testing.T, st *store.Store, account carddavrecord.Account, book carddavrecord.AddressBook, cards ...carddavrecord.RemoteResource) {
	t.Helper()
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(t, err)
	for _, current := range books {
		if current.ID == book.ID {
			book = current
		}
	}
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: cards,
	})
	require.NoError(t, err)
}

func BindingCardPerson(t *testing.T, st *store.Store, book carddavrecord.AddressBook, href string) *store.Person {
	t.Helper()
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, href)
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

func RecordBindingConflict(t *testing.T, st *store.Store, bookID int64, card carddavrecord.RemoteResource, personID int64, remoteBody []byte) {
	t.Helper()
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), bookID, card.Href)
	require.NoError(t, err)
	_, err = st.RecordCardDAVConflictContext(t.Context(), carddavrecord.ConflictCapture{
		AddressBookID: bookID, Href: card.Href, ExpectedPersonID: personID,
		ExpectedMappingRevision: resource.MappingRevision, BaseLocalHash: resource.LocalHash,
		LocalHash: resource.LocalHash, BaseRemoteHash: resource.RemoteSemanticHash,
		BaseRemoteETag: resource.RemoteETag, RemoteETag: "two", LocalBody: card.RemoteBody,
		RemoteBody: remoteBody,
	})
	require.NoError(t, err)
}
