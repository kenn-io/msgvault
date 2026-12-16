package beeper

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

func TestBeeperReplacementSync(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFakeBeeper(t)
	base := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	old := budgetTestChat("!old:example.test", 1, base)
	next := budgetTestChat("!new:example.test", 2, base)
	f.addChat(old)
	f.addChat(next)
	imp, st, done := newTestImporter(t, f)
	t.Cleanup(done)
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	_, err := imp.Import(ctx, opts)
	require.NoError(t, err)
	engine := query.NewSQLiteEngine(st.DB())
	if st.IsPostgreSQL() {
		engine = query.NewEngineWithDialect(st.DB(), query.PostgreSQLQueryDialect{})
	}
	projector, err := activity.NewProjector(st, activity.Options{Timezone: "UTC"})
	require.NoError(t, err)
	_, err = projector.RunOnce(ctx)
	require.NoError(t, err)
	chats, err := engine.ListConversations(ctx, query.TextFilter{})
	require.NoError(t, err)
	require.Len(t, chats, 2)
	bursts, err := st.ListTimelineBurstsContext(ctx, store.TimelineBurstQuery{Limit: 10})
	require.NoError(t, err)
	require.Len(t, bursts.Bursts, 2)

	src, err := st.GetSourceByTypeAndIdentifier(ctx, "beeper", "signal")
	require.NoError(t, err)
	survivor, original := chats[0].ConversationID, chats[1].ConversationID
	_, err = st.BeeperReplacementsContext(ctx, store.BeeperReplacementRequest{SourceID: src.ID, Apply: true, Pairs: []store.BeeperReplacementPair{{OldID: original, NewID: survivor}}})
	require.NoError(t, err)
	chats, err = engine.ListConversations(ctx, query.TextFilter{})
	require.NoError(t, err)
	require.Len(t, chats, 1)
	assert.Equal(t, survivor, chats[0].ConversationID)
	assert.EqualValues(t, 3, chats[0].MessageCount, "identical-looking backfill must stay visible")
	bursts, err = st.ListTimelineBurstsContext(ctx, store.TimelineBurstQuery{Limit: 10})
	require.NoError(t, err)
	require.Len(t, bursts.Bursts, 1)
	assert.Equal(t, survivor, bursts.Bursts[0].ConversationID)
	assert.Equal(t, 3, bursts.Bursts[0].MessageCount)

	late := old.Msgs[0]
	late.ID, late.Text, late.SortKey, late.Timestamp = "late", "late message", 3, time.Now().UTC()
	f.appendMsg(old.ID, late)
	_, err = imp.Import(ctx, opts)
	require.NoError(t, err)
	messages, err := engine.ListConversationMessages(ctx, survivor, query.TextFilter{SortDirection: query.SortDesc})
	require.NoError(t, err)
	require.Len(t, messages, 4)
	assert.Equal(t, original, messages[0].ConversationID)
	assert.Equal(t, "late", messages[0].SourceMessageID)
	raw, err := st.GetMessageRawContext(ctx, messages[0].ID)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "late message")
	chats, err = engine.ListConversations(ctx, query.TextFilter{})
	require.NoError(t, err)
	require.Len(t, chats, 1)
	assert.Equal(t, "late message", chats[0].LastPreview)
	reader := query.NewEngine(st.DB(), st.IsPostgreSQL())
	for _, id := range []int64{original, survivor} {
		filter := query.MessageFilter{ConversationID: &id, MessageType: "beeper"}
		rows, err := reader.ListMessages(ctx, filter)
		require.NoError(t, err)
		assert.Len(t, rows, 4)
		stats, err := reader.GetTotalStats(ctx, query.StatsOptions{Filter: &filter})
		require.NoError(t, err)
		assert.EqualValues(t, len(rows), stats.MessageCount)
		years, err := reader.SubAggregate(ctx, filter, query.ViewTime, query.AggregateOptions{})
		require.NoError(t, err)
		var count int64
		for _, year := range years {
			count += year.Count
		}
		assert.EqualValues(t, len(rows), count)
	}
	for _, ids := range [][]int64{nil, {src.ID}} {
		stats, err := st.GetStatsForScopeContext(ctx, ids)
		require.NoError(t, err)
		assert.EqualValues(t, 1, stats.ThreadCount)
	}
}
