package beeper

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

func TestCardDAVBindsImportedIMessageCloudUserAfterSourceMerge(t *testing.T) {
	ctx := t.Context()
	require := require.New(t)
	const user = "@_alex_imessagecloud_+12025550100:beeper.com"
	chat := observationChat("imessage-origin", "iMessage", user,
		map[string]any{"id": "@me:beeper.local", "isSelf": true},
		map[string]any{"id": user, "fullName": "Alex Example"},
	)
	f := newFakeBeeper(t)
	f.addChat(chat)
	imp, st, closeServer := newTestImporter(t, f)
	t.Cleanup(closeServer)
	summary, err := imp.Import(ctx, ImportOptions{AccountID: chat.AccountID, NoMedia: true})
	require.NoError(err)
	ghost := participantForBeeperUser(t, st, user)

	// The room moves to another account, but the observation and identifier
	// still name the original account.
	destination := newBeeperTestSource(t, st, "imessage-destination")
	_, err = st.EnsureConversation(ctx, destination, chat.ID, chat.Title)
	require.NoError(err)
	require.NoError(st.SetConversationPolicyOverride(ctx, summary.SourceID, chat.ID, conversationpolicy.Full))
	require.NoError(st.SetConversationPolicyOverride(ctx, destination, chat.ID, conversationpolicy.Full))
	_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: summary.SourceID, IntoSourceID: destination})
	require.NoError(err)

	account, books, err := st.ReplaceCardDAVDiscoveryContext(ctx, store.CardDAVDiscoveryInput{
		BaseURL: "https://contacts.example/dav", Username: "alex",
		PrincipalURL: "https://contacts.example/alex/", HomeURL: "https://contacts.example/books/",
		Books: []store.CardDAVDiscoveredBook{{CanonicalURL: "https://contacts.example/books/personal/", CanCreate: new(true)}},
	})
	require.NoError(err)
	require.Len(books, 1)
	book := books[0]
	require.True(book.IsSubscribed)
	card := store.CardDAVRemoteResource{
		Href: book.CanonicalURL + "alex.vcf", RemoteUID: "alex", RemoteETag: "one", SemanticHash: "alex-one",
		DisplayName: "Alex Example", Phones: []string{"+12025550100"},
		RemoteBody: []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:alex\r\nFN:Alex Example\r\nTEL:+12025550100\r\nEND:VCARD\r\n"),
	}
	_, err = st.ApplyCardDAVSyncPlanContext(ctx, store.CardDAVSyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, Upserts: []store.CardDAVRemoteResource{card},
	})
	require.NoError(err)
	resource, err := st.GetCardDAVResourceContext(ctx, book.ID, card.Href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	person, err := st.GetPersonContext(ctx, *resource.PersonID)
	require.NoError(err)
	assert.Equal(t, []int64{ghost}, person.ParticipantIDs)
}
