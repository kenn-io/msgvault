package query_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestLabelAggregateMergedMessages(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	other, err := f.Store.GetOrCreateSource("gmail", "other@example.com")
	require.NoError(t, err)
	work := f.EnsureLabels(map[string]string{"work": "Work"}, "user")["work"]
	second, err := f.Store.EnsureLabel(t.Context(), other.ID, "work", "Work", "user")
	require.NoError(t, err)
	for _, id := range f.CreateMessages(3) {
		require.NoError(t, f.Store.AddMessageLabels(t.Context(), id, []int64{work, second}))
	}
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	rows, err := engine.Aggregate(t.Context(), query.ViewLabels, query.DefaultAggregateOptions())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "Work", rows[0].Key)
	assert.Equal(t, int64(3), rows[0].Count)
	assert.Equal(t, int64(3000), rows[0].TotalSize)
	messages, err := engine.ListMessages(t.Context(), query.MessageFilter{Label: rows[0].Key})
	require.NoError(t, err)
	assert.Len(t, messages, int(rows[0].Count))
}

func TestTotalStatsLabelCaseVariants(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	f.EnsureLabels(map[string]string{"a": "Receipts", "b": "receipts"}, "user")
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	stats, err := engine.GetTotalStats(t.Context(), query.StatsOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.LabelCount)
}

func TestLabelAggregateCaseVariants(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	labels := f.EnsureLabels(map[string]string{"a": "Receipts", "b": "receipts"}, "user")
	a, b := labels["a"], labels["b"]
	var ids []int64
	for _, group := range [][]int64{{a}, {a}, {b}, {b}, {b}, {a, b}} {
		id := f.NewMessage().WithSubject("Invoice").Create(t, f.Store)
		require.NoError(t, f.Store.AddMessageLabels(t.Context(), id, group))
		ids = append(ids, id)
	}
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	opts := query.DefaultAggregateOptions()
	opts.SearchQuery = "subject:Invoice"
	rows, err := engine.Aggregate(t.Context(), query.ViewLabels, opts)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Contains(t, []string{"Receipts", "receipts"}, rows[0].Key)
	assert.Equal(t, int64(6), rows[0].Count)
	resolver, ok := engine.(query.DeletionTargetAggregateSearchResolver)
	require.True(t, ok)
	targets, err := resolver.GetDeletionTargetsByAggregateSearch(t.Context(), opts.SearchQuery, query.MessageFilter{}, query.ViewLabels, rows[0].Key)
	require.NoError(t, err)
	var got []int64
	for _, target := range targets {
		got = append(got, target.MessageID)
	}
	assert.ElementsMatch(t, ids, got)

	if text, ok := engine.(query.TextEngine); ok {
		chat, err := f.Store.UpsertMessage(&store.Message{SourceID: f.Source.ID, ConversationID: f.ConvID, SourceMessageID: "chat", MessageType: "sms"})
		require.NoError(t, err)
		require.NoError(t, f.Store.AddMessageLabels(t.Context(), chat, []int64{a, b}))
		rows, err := text.TextAggregate(t.Context(), query.TextViewLabels, query.TextAggregateOptions{})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, int64(1), rows[0].Count)
	}
}

func TestCachedLabelAggregateUnicodeDeletionTargets(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	cache := query.NewTestDataBuilder(t)
	src := cache.AddSource("owner@example.com")
	names := map[string]string{"a": "École", "b": "école"}
	labels := f.EnsureLabels(names, "user")
	cached := map[string]int64{"a": cache.AddLabel(names["a"]), "b": cache.AddLabel(names["b"])}
	var ids []int64
	for _, group := range []string{"a", "b", "ab"} {
		id := f.NewMessage().WithSubject("Invoice").Create(t, f.Store)
		ids = append(ids, id)
		mail := cache.AddMessage(query.MessageOpt{SourceID: src, Subject: "Invoice"})
		for _, key := range group {
			cache.AddMessageLabel(mail, cached[string(key)])
			require.NoError(t, f.Store.AddMessageLabels(t.Context(), id, []int64{labels[string(key)]}))
		}
	}
	rows, err := cache.BuildEngine().Aggregate(t.Context(), query.ViewLabels, query.DefaultAggregateOptions())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, int64(3), rows[0].Count)
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	messages, err := engine.ListMessages(t.Context(), query.MessageFilter{Label: rows[0].Key})
	require.NoError(t, err)
	assert.Len(t, messages, len(ids))
	stats, err := engine.GetTotalStats(t.Context(), query.StatsOptions{SearchQuery: "subject:Invoice"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.LabelCount)
	resolver := engine.(query.DeletionTargetAggregateSearchResolver)
	targets, err := resolver.GetDeletionTargetsByAggregateSearch(t.Context(), "subject:Invoice", query.MessageFilter{}, query.ViewLabels, rows[0].Key)
	require.NoError(t, err)
	var got []int64
	for _, target := range targets {
		got = append(got, target.MessageID)
	}
	assert.ElementsMatch(t, ids, got)
}
