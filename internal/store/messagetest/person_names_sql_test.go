package messagetest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// A handle imported without a name reads as its saved person across the
// archive's reads.
func TestStoreReadsNameUnnamedHandleFromSavedPerson(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	seeded := storetest.SeedSavedPersonChat(t, st)
	chat, id := seeded.Conversation, seeded.Message

	message, err := st.GetMessageContext(t.Context(), id)
	require.NoError(err)
	assert.Equal("Ann Lee", message.FromName)
	assert.Equal("Ann Lee <"+storetest.UnnamedHandle+">", message.From)
	assert.Equal("Ann Lee", message.ConversationTitle)

	window, err := st.GetConversationWindow(chat, id, 0, 0)
	require.NoError(err)
	require.Len(window.Messages, 1)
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

	var names []string
	for conv, err := range st.LoopConversationsContext(t.Context(), store.LoopQuery{ConversationID: chat}) {
		require.NoError(err)
		for walked, err := range conv.Walk() {
			require.NoError(err)
			names = append(names, walked.Sender.DisplayName)
		}
	}
	assert.Equal([]string{"Ann Lee"}, names)

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sink := &collectingMessageExportSink{}
	_, err = st.ExportMessages(t.Context(), store.MessageExportFilter{Start: start, End: start.Add(24 * time.Hour)}, sink)
	require.NoError(err)
	require.Len(sink.conversations, 1)
	assert.Equal("Ann Lee", sink.conversations[0].Title)

	projector, err := activity.NewProjector(st, activity.Options{Timezone: "UTC"})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	page, err := st.ListTimelineBurstsContext(t.Context(), store.TimelineBurstQuery{
		FromDate: "2026-01-01", ToDate: "2026-01-01", Limit: 10,
	})
	require.NoError(err)
	require.Len(page.Bursts, 1)
	assert.Equal("Ann Lee", page.Bursts[0].ConversationTitle)

	timelineMessage, err := st.GetTimelineMessageContext(t.Context(), id)
	require.NoError(err)
	assert.Equal("Ann Lee", timelineMessage.ConversationTitle)
}

// A chat import can leave a hidden name on an imported handle. Follow-ups name
// that handle by its saved person, like message reads.
func TestLoopsNameColdRoomHandleFromSavedPerson(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	seeded := storetest.SeedSavedPersonChat(t, st)
	source, err := st.GetOrCreateSource("slack", "synthetic:hidden-name")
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

	var names []string
	for conv, err := range st.LoopConversationsContext(t.Context(), store.LoopQuery{ConversationID: seeded.Conversation}) {
		require.NoError(err)
		for walked, err := range conv.Walk() {
			require.NoError(err)
			names = append(names, walked.Sender.DisplayName)
		}
	}
	assert.Equal([]string{"Ann Lee"}, names)
}

// A saved name may come only from the owner's address book, so a caller with a
// source scope reads the handle instead, even for a source it may read.
func TestStoreWithholdsSavedNamesFromSourceScopedCallers(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	seeded := storetest.SeedSavedPersonChat(t, st)
	chat, id := seeded.Conversation, seeded.Message
	ctx := sourcescope.WithSourceIDs(t.Context(), []int64{seeded.Source})
	const handle = storetest.UnnamedHandle

	message, err := st.GetMessageContext(ctx, id)
	require.NoError(err)
	assert.Empty(message.FromName, "message sender")
	assert.Equal(handle, message.ConversationTitle, "message chat title")

	window, err := st.GetConversationWindowContext(ctx, chat, id, 0, 0, nil, nil)
	require.NoError(err)
	require.Len(window.Messages, 1)
	assert.Empty(window.Messages[0].FromName, "window sender")
	assert.Equal(handle, window.Messages[0].ConversationTitle, "window chat title")

	listed, _, err := st.ListMessagesContext(ctx, 0, 10, nil)
	require.NoError(err)
	require.Len(listed, 1)
	assert.Empty(listed[0].FromName, "list sender")

	_, total, err := st.SearchMessagesQueryContext(ctx, search.Parse("from:Ann"), 0, 10)
	require.NoError(err)
	assert.Zero(total, "from:")
	_, total, err = st.SearchMessagesQueryContext(ctx, search.Parse("-from:Ann"), 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), total, "-from:")

	chats, err := st.SearchChatsContext(ctx, store.ChatDiscoveryQuery{Query: "Ann"})
	require.NoError(err)
	// Chat search matches saved people on its own; only the title is checked.
	for _, found := range chats.Results {
		assert.Equal(handle, found.Title, "chat search title")
	}

	var names []string
	for conv, err := range st.LoopConversationsContext(ctx, store.LoopQuery{ConversationID: chat}) {
		require.NoError(err)
		for walked, err := range conv.Walk() {
			require.NoError(err)
			names = append(names, walked.Sender.DisplayName)
		}
	}
	assert.NotContains(names, "Ann Lee", "loops")

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sink := &collectingMessageExportSink{}
	_, err = st.ExportMessages(ctx, store.MessageExportFilter{Start: start, End: start.Add(24 * time.Hour)}, sink)
	require.NoError(err)
	require.Len(sink.conversations, 1)
	assert.Equal(handle, sink.conversations[0].Title, "export chat title")
	require.Len(sink.messages, 1)
	require.NotNil(sink.messages[0].Author)
	// Exports named the author by the saved person before this change, for every caller.
	assert.Equal("Ann Lee", sink.messages[0].Author.DisplayName, "export author")

	projector, err := activity.NewProjector(st, activity.Options{Timezone: "UTC"})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)
	page, err := st.ListTimelineBurstsContext(ctx, store.TimelineBurstQuery{
		FromDate: "2026-01-01", ToDate: "2026-01-01", Limit: 10,
	})
	require.NoError(err)
	require.Len(page.Bursts, 1)
	assert.Equal(handle, page.Bursts[0].ConversationTitle, "timeline bursts")
	timelineMessage, err := st.GetTimelineMessageContext(ctx, id)
	require.NoError(err)
	assert.Equal(handle, timelineMessage.ConversationTitle, "timeline message")
}
