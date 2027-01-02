package beeper_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
)

func TestCardDAVBindsImportedIMessageCloudUserAfterSourceMerge(t *testing.T) {
	ctx := t.Context()
	assert := assert.New(t)
	require := require.New(t)
	st, ghost := beeper.ImportMergedIMessageCloudUser(t)
	account, books, err := st.ReplaceCardDAVDiscoveryContext(ctx, store.CardDAVDiscoveryInput{
		BaseURL: "https://contacts.example/dav", Username: "alex",
		PrincipalURL: "https://contacts.example/alex/", HomeURL: "https://contacts.example/books/",
		Books: []store.CardDAVDiscoveredBook{{CanonicalURL: "https://contacts.example/books/personal/", CanCreate: new(true)}},
	})
	require.NoError(err)
	require.Len(books, 1)
	book := books[0]
	require.True(book.IsSubscribed)
	card, err := carddav.NewRemoteResource(book.CanonicalURL+"alex.vcf", "one",
		[]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:alex\r\nFN:Alex Example\r\nTEL:+12025550100\r\nEND:VCARD\r\n"))
	require.NoError(err)
	_, err = st.ApplyCardDAVSyncPlanContext(ctx, carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{card},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(ctx, book.ID, card.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	person, err := st.GetPersonContext(ctx, *resource.PersonID)
	require.NoError(err)
	assert.Equal([]int64{ghost}, person.ParticipantIDs)
}
