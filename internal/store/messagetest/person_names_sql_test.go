package messagetest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/search"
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
