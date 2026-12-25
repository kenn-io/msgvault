package query_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// A handle imported without a name reads as its saved person, while the
// participant row stays unnamed.
func TestSavedPersonNameOnUnnamedHandle(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	const number = storetest.UnnamedHandle
	seeded := storetest.SeedSavedPersonChat(t, st)
	member, chat, id := seeded.Participant, seeded.Conversation, seeded.Message

	message, err := st.GetMessageContext(t.Context(), id)
	require.NoError(err)
	assert.Equal("Ann Lee", message.FromName)
	assert.Equal("Ann Lee <"+number+">", message.From)
	assert.Equal("Ann Lee", message.ConversationTitle)

	window, err := st.GetConversationWindow(chat, id, 0, 0)
	require.NoError(err)
	require.Len(window.Messages, 1)
	require.NoError(st.PopulateMessageBodiesContext(t.Context(), window.Messages))
	assert.Equal("Ann Lee", window.Messages[0].FromName)
	assert.Equal("Ann Lee", window.Messages[0].ConversationTitle)

	listed, _, err := st.ListMessagesContext(t.Context(), 0, 10, nil)
	require.NoError(err)
	require.Len(listed, 1)
	assert.Equal("Ann Lee", listed[0].FromName)

	found, total, err := st.SearchMessagesQuery(search.Parse("from:Ann"), 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), total)
	require.Len(found, 1)
	assert.Equal(id, found[0].ID)
	_, total, err = st.SearchMessagesQuery(search.Parse("-from:Ann"), 0, 10)
	require.NoError(err)
	assert.Zero(total)

	chats, err := st.SearchChatsContext(t.Context(), store.ChatDiscoveryQuery{Query: "Ann"})
	require.NoError(err)
	require.Len(chats.Results, 1)
	assert.Equal("Ann Lee", chats.Results[0].Title)

	// Metadata search finds the sender, and a recipient of another message,
	// with and without the trigram index.
	sent, err := st.UpsertMessage(&store.Message{
		SourceID: seeded.Source, SourceMessageID: "g2", ConversationID: chat, MessageType: "imessage",
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(sent, "to", []int64{member}, []string{""}))
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	for _, term := range []string{"Ann", "An"} {
		hits, err := engine.SearchFast(t.Context(), &search.Query{TextTerms: []string{term}}, query.MessageFilter{}, 10, 0)
		require.NoError(err)
		var ids []int64
		for _, hit := range hits {
			ids = append(ids, hit.ID)
		}
		assert.ElementsMatch([]int64{id, sent}, ids, term)
	}

	var observed string
	require.NoError(st.DB().QueryRowContext(t.Context(),
		st.Rebind(`SELECT COALESCE(display_name, '') FROM participants WHERE id = ?`), member).Scan(&observed))
	assert.Empty(observed)
}
