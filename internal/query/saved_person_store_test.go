package query_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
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

// A name seen only in a Cold room is hidden, so the handle reads as its saved
// person and from: finds it by that name.
func TestSavedPersonNameOverColdRoomName(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "synthetic:saved-name")
	require.NoError(err)
	room := func(key string) int64 {
		id, err := st.EnsureConversation(t.Context(), source.ID, key, "Synthetic "+key)
		require.NoError(err)
		require.NoError(st.SetConversationPolicyOverride(t.Context(), source.ID, key, conversationpolicy.Full))
		return id
	}
	hidden, shown := room("hidden"), room("shown")
	member, err := st.ResolveConversationParticipantContext(t.Context(), hidden, store.ConversationParticipantIdentity{
		IdentifierType: "slack", IdentifierValue: "SYNTHETIC:MEMBER", DisplayName: "Hidden Handle",
	})
	require.NoError(err)
	id, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: shown, SourceMessageID: "g1", MessageType: "slack",
		SenderID: sql.NullInt64{Int64: member.ParticipantID, Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(id, "from", []int64{member.ParticipantID}, []string{""}))
	require.NoError(st.SetConversationPolicyOverride(t.Context(), source.ID, "hidden", conversationpolicy.Cold))
	_, _, err = st.CreatePersonFromParticipantWithDisplayNameContext(t.Context(), member.ParticipantID, new("Ann Lee"))
	require.NoError(err)

	message, err := st.GetMessageContext(t.Context(), id)
	require.NoError(err)
	assert.Equal("Ann Lee", message.FromName)

	_, total, err := st.SearchMessagesQuery(search.Parse("from:Ann"), 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), total, "store from:")
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	rows, err := engine.Search(t.Context(), search.Parse("from:Ann"), 10, 0)
	require.NoError(err)
	assert.Len(rows, 1, "engine from:")
	for _, term := range []string{"Ann", "An"} {
		hits, err := engine.SearchFast(t.Context(), &search.Query{TextTerms: []string{term}}, query.MessageFilter{}, 10, 0)
		require.NoError(err)
		assert.Len(hits, 1, term)
	}
}

// Renaming or removing a saved person changes what a chat timeline shows, so it
// changes the timeline's revision.
func TestSavedPersonNameChangesTimelineRevision(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	seeded := storetest.SeedSavedPersonChat(t, st)
	// A fresh edit stamp would give every read its own revision.
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET content_changed_at = '2020-01-01 00:00:00'`)
	require.NoError(err)
	engine := query.NewSQLiteEngine(st.DB())
	read := func() (string, string) {
		page, revision, err := engine.ListConversationMessagesSnapshot(t.Context(), seeded.Conversation, query.TextFilter{})
		require.NoError(err)
		require.Len(page, 1)
		return page[0].FromName, revision
	}
	name, before := read()
	assert.Equal("Ann Lee", name)
	_, unchanged := read()
	assert.Equal(before, unchanged)

	person, err := st.PersonForParticipants([]int64{seeded.Participant})
	require.NoError(err)
	require.NotNil(person)
	person, err = st.UpdatePersonDisplayName(person.ID, person.Revision, new("Ann Park"))
	require.NoError(err)
	name, renamed := read()
	assert.Equal("Ann Park", name)
	assert.NotEqual(before, renamed)

	require.NoError(st.DeletePerson(person.ID, person.Revision))
	name, removed := read()
	assert.Equal(storetest.UnnamedHandle, name)
	assert.NotEqual(renamed, removed)
}
