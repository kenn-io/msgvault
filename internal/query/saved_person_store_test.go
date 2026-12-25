package query_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// Metadata search finds an unnamed handle's saved person as the sender, and as
// a recipient of another message.
func TestSavedPersonNameOnUnnamedHandle(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	seeded := storetest.SeedSavedPersonChat(t, st)
	member, chat, id := seeded.Participant, seeded.Conversation, seeded.Message

	// With and without the trigram index.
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
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	assertMessageAndThreadSender(t, engine, id, "Ann Lee")

	_, total, err := st.SearchMessagesQuery(search.Parse("from:Ann"), 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), total, "store from:")
	rows, err := engine.Search(t.Context(), search.Parse("from:Ann"), 10, 0)
	require.NoError(err)
	assert.Len(rows, 1, "engine from:")
	for _, term := range []string{"Ann", "An"} {
		hits, err := engine.SearchFast(t.Context(), &search.Query{TextTerms: []string{term}}, query.MessageFilter{}, 10, 0)
		require.NoError(err)
		assert.Len(hits, 1, term)
	}
}

// A chat import can leave a hidden name on an imported handle. The handle's
// direct chat still takes the saved person's name, like its sender.
func TestSavedPersonNameTitlesChatOverColdRoomName(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	seeded := storetest.SeedSavedPersonChat(t, st)
	source, err := st.GetOrCreateSource("slack", "synthetic:hidden-title")
	require.NoError(err)
	room, err := st.EnsureConversation(t.Context(), source.ID, "hidden", "Synthetic hidden")
	require.NoError(err)
	require.NoError(st.SetConversationPolicyOverride(t.Context(), source.ID, "hidden", conversationpolicy.Full))
	member, err := st.ResolveConversationParticipantContext(t.Context(), room, store.ConversationParticipantIdentity{
		IdentifierType: "slack", IdentifierValue: "SYNTHETIC:MEMBER",
		DisplayName: "Hidden Handle", Phone: storetest.UnnamedHandle,
	})
	require.NoError(err)
	require.Equal(seeded.Participant, member.ParticipantID, "one participant for the number")
	require.NoError(st.SetConversationPolicyOverride(t.Context(), source.ID, "hidden", conversationpolicy.Cold))
	var stored string
	require.NoError(st.DB().QueryRowContext(t.Context(),
		st.Rebind(`SELECT display_name FROM participants WHERE id = ?`), seeded.Participant).Scan(&stored))
	require.Equal("Hidden Handle", stored)

	message, err := st.GetMessageContext(t.Context(), seeded.Message)
	require.NoError(err)
	assert.Equal("Ann Lee", message.FromName)
	assert.Equal("Ann Lee", message.ConversationTitle, "message chat title")
	rows, err := query.NewEngine(st.DB(), st.IsPostgreSQL()).ListMessages(t.Context(),
		query.MessageFilter{Pagination: query.Pagination{Limit: 10}})
	require.NoError(err)
	require.Len(rows, 1)
	assert.Equal("Ann Lee", rows[0].ConversationTitle, "list chat title")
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

// assertMessageAndThreadSender checks the sender name that reading one message
// and reading its thread show.
func assertMessageAndThreadSender(t *testing.T, engine query.Engine, id int64, want string) {
	t.Helper()
	require := require.New(t)
	assert := assert.New(t)
	detail, err := engine.GetMessage(t.Context(), id)
	require.NoError(err)
	require.Len(detail.From, 1)
	assert.Equal(want, detail.From[0].Name, "message")
	reader, ok := engine.(query.OriginalMessageReader)
	require.True(ok)
	page, err := reader.ListThread(t.Context(), query.ThreadQuery{ID: id, Limit: 10})
	require.NoError(err)
	require.Len(page.Messages, 1)
	require.Len(page.Messages[0].From, 1)
	assert.Equal(want, page.Messages[0].From[0].Name, "thread")
}

// A caller with a source scope finds and reads an unnamed handle by its number,
// not by the owner's saved name.
func TestSavedPersonNameWithheldFromSourceScopedCallers(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	seeded := storetest.SeedSavedPersonChat(t, st)
	require.NoError(st.ReplaceMessageRecipients(seeded.Message, "from", []int64{seeded.Participant}, []string{""}))
	ctx := sourcescope.WithSourceIDs(t.Context(), []int64{seeded.Source})
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	const handle = storetest.UnnamedHandle

	detail, err := engine.GetMessage(ctx, seeded.Message)
	require.NoError(err)
	require.Len(detail.From, 1)
	assert.Equal(handle, detail.From[0].Name, "message sender")

	reader, ok := engine.(query.OriginalMessageReader)
	require.True(ok)
	page, err := reader.ListThread(ctx, query.ThreadQuery{ID: seeded.Message, Limit: 10})
	require.NoError(err)
	require.Len(page.Messages, 1)
	require.Len(page.Messages[0].From, 1)
	assert.Equal(handle, page.Messages[0].From[0].Name, "thread sender")

	rows, err := engine.ListMessages(ctx, query.MessageFilter{Pagination: query.Pagination{Limit: 10}})
	require.NoError(err)
	require.Len(rows, 1)
	assert.Equal(handle, rows[0].FromName, "list sender")
	assert.Equal(handle, rows[0].ConversationTitle, "list chat title")

	named, err := engine.ListMessages(ctx, query.MessageFilter{SenderName: "Ann Lee", Pagination: query.Pagination{Limit: 10}})
	require.NoError(err)
	assert.Empty(named, "sender name filter")

	named, err = engine.ListMessages(ctx, query.MessageFilter{SenderName: handle, Pagination: query.Pagination{Limit: 10}})
	require.NoError(err)
	assert.Len(named, 1, "handle as sender name")

	found, err := engine.Search(ctx, search.Parse("from:Ann"), 10, 0)
	require.NoError(err)
	assert.Empty(found, "from:")
	for _, term := range []string{"Ann", "An"} {
		hits, err := engine.SearchFast(ctx, &search.Query{TextTerms: []string{term}}, query.MessageFilter{}, 10, 0)
		require.NoError(err)
		assert.Empty(hits, "metadata %s", term)
	}
}
