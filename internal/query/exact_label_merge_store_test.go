package query_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// A merged label view selects one label exactly, while a typed label: operator
// keeps its substring meaning. Work must not also select Workshop.
func TestMergedLabelFilterMatchesExactLabel(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	work := f.NewMessage().WithSubject("Plan Work").Create(t, f.Store)
	workshop := f.NewMessage().WithSubject("Plan Workshop").Create(t, f.Store)
	labels := f.EnsureLabels(map[string]string{"work": "Work", "workshop": "Workshop"}, "user")
	require.NoError(t, f.Store.AddMessageLabels(t.Context(), work, []int64{labels["work"]}))
	require.NoError(t, f.Store.AddMessageLabels(t.Context(), workshop, []int64{labels["workshop"]}))
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())

	ids := func(rows []query.MessageSummary) []int64 {
		out := make([]int64, 0, len(rows))
		for _, row := range rows {
			out = append(out, row.ID)
		}
		return out
	}
	merged := query.MergeFilterIntoQuery(search.Parse("subject:Plan"), query.MessageFilter{Label: "work"})
	typed := search.Parse("subject:Plan label:Work")

	rows, err := engine.Search(t.Context(), merged, 50, 0)
	require.NoError(t, err, "Search merged")
	assert.ElementsMatch(t, []int64{work}, ids(rows), "Search merged")
	rows, err = engine.SearchFast(t.Context(), merged, query.MessageFilter{}, 50, 0)
	require.NoError(t, err, "SearchFast merged")
	assert.ElementsMatch(t, []int64{work}, ids(rows), "SearchFast merged")
	count, err := engine.SearchFastCount(t.Context(), merged, query.MessageFilter{})
	require.NoError(t, err, "SearchFastCount merged")
	assert.Equal(t, int64(1), count, "merged count")

	rows, err = engine.Search(t.Context(), typed, 50, 0)
	require.NoError(t, err, "Search typed")
	assert.ElementsMatch(t, []int64{work, workshop}, ids(rows), "Search typed")
	rows, err = engine.SearchFast(t.Context(), typed, query.MessageFilter{}, 50, 0)
	require.NoError(t, err, "SearchFast typed")
	assert.ElementsMatch(t, []int64{work, workshop}, ids(rows), "SearchFast typed")
}
