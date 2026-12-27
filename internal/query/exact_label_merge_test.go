package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/search"
)

func TestMergedLabelFilterMatchesExactLabel_DuckDB(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	b.AddSource("owner@example.com")
	work := b.AddMessage(parquettest.MessageOpt{Subject: "Plan Work"})
	workshop := b.AddMessage(parquettest.MessageOpt{Subject: "Plan Workshop"})
	b.AddMessageLabel(work, b.AddLabel("Work"))
	b.AddMessageLabel(workshop, b.AddLabel("Workshop"))
	engine := BuildEngine(b)

	merged := MergeFilterIntoQuery(search.Parse("subject:Plan"), MessageFilter{Label: "work"})
	typed := search.Parse("subject:Plan label:Work")

	rows, err := engine.SearchFast(t.Context(), merged, MessageFilter{}, 50, 0)
	require.NoError(t, err, "SearchFast merged")
	assertMessageIDs(t, rows, []int64{work})
	count, err := engine.SearchFastCount(t.Context(), merged, MessageFilter{})
	require.NoError(t, err, "SearchFastCount merged")
	assert.Equal(t, int64(1), count, "merged count")

	rows, err = engine.SearchFast(t.Context(), typed, MessageFilter{}, 50, 0)
	require.NoError(t, err, "SearchFast typed")
	assertMessageIDs(t, rows, []int64{work, workshop})
}
