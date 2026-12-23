package query_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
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
