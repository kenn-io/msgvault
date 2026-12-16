package beeper

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	reader := query.NewEngine(st.DB(), st.IsPostgreSQL())
	src, err := st.GetSourceByTypeAndIdentifier(ctx, "beeper", "signal")
	require.NoError(t, err)
	original, found, err := st.LookupConversationIDContext(ctx, src.ID, old.ID)
	require.NoError(t, err)
	require.True(t, found)
	survivor, found, err := st.LookupConversationIDContext(ctx, src.ID, next.ID)
	require.NoError(t, err)
	require.True(t, found)

	for id, count := range map[int64]int{original: 1, survivor: 2} {
		rows, err := reader.ListMessages(ctx, query.MessageFilter{SourceID: &src.ID, ConversationID: &id})
		require.NoError(t, err)
		assert.Len(t, rows, count)
	}

	_, err = st.BeeperReplacementsContext(ctx, store.BeeperReplacementRequest{SourceID: src.ID, Apply: true, Pairs: []store.BeeperReplacementPair{{OldID: original, NewID: survivor}}})
	require.NoError(t, err)
	text, hasText := reader.(query.TextEngine)
	if hasText {
		chats, err := text.ListConversations(ctx, query.TextFilter{})
		require.NoError(t, err)
		require.Len(t, chats, 1)
		assert.EqualValues(t, 3, chats[0].MessageCount, "identical-looking backfill must stay visible")
	}

	late := old.Msgs[0]
	late.ID, late.Text, late.SortKey, late.Timestamp = "late", "late message", 3, time.Now().UTC()
	f.appendMsg(old.ID, late)
	_, err = imp.Import(ctx, opts)
	require.NoError(t, err)
	if hasText {
		messages, err := text.ListConversationMessages(ctx, survivor, query.TextFilter{SortDirection: query.SortDesc})
		require.NoError(t, err)
		require.Len(t, messages, 4)
		assert.Equal(t, original, messages[0].ConversationID)
		assert.Equal(t, "late", messages[0].SourceMessageID)
	}
	for _, id := range []int64{original, survivor} {
		filter := query.MessageFilter{ConversationID: &id, MessageType: "beeper"}
		filter.Sorting.Direction = query.SortDesc
		rows, err := reader.ListMessages(ctx, filter)
		require.NoError(t, err)
		require.Len(t, rows, 4)
		assert.Equal(t, original, rows[0].ConversationID)
		assert.Equal(t, "late", rows[0].SourceMessageID)
		page := filter
		page.SourceID = &src.ID
		page.Pagination = query.Pagination{Limit: 2, Offset: 1}
		got, err := reader.ListMessages(ctx, page)
		require.NoError(t, err)
		assert.Equal(t, rows[1:3], got)
		raw, err := st.GetMessageRawContext(ctx, rows[0].ID)
		require.NoError(t, err)
		assert.Contains(t, string(raw), "late message")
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
