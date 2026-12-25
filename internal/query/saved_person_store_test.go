package query_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// A handle imported without a name reads as its saved person, while the
// participant row stays unnamed.
func TestSavedPersonNameOnUnnamedHandle(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	const number = "+15550100001"
	source, err := st.GetOrCreateSource("apple_messages", "local")
	require.NoError(err)
	member, err := st.EnsureParticipantByPhone(t.Context(), number, "", "imessage")
	require.NoError(err)
	chat, err := st.EnsureConversationWithType(source.ID, "chat", "direct_chat", number)
	require.NoError(err)
	require.NoError(st.EnsureConversationParticipant(chat, member, "member"))
	id, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, SourceMessageID: "g1", ConversationID: chat, MessageType: "imessage",
		SenderID: sql.NullInt64{Int64: member, Valid: true},
	})
	require.NoError(err)
	_, _, err = st.CreatePersonFromParticipantWithDisplayNameContext(t.Context(), member, new("Ann Lee"))
	require.NoError(err)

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

	var observed string
	require.NoError(st.DB().QueryRowContext(t.Context(),
		st.Rebind(`SELECT COALESCE(display_name, '') FROM participants WHERE id = ?`), member).Scan(&observed))
	assert.Empty(observed)
}
