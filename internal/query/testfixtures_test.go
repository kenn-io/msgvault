package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query/parquettest"
)

// BuildEngine generates Parquet files and returns a DuckDBEngine.
// Cleanup is registered via t.Cleanup.
func BuildEngine(b *parquettest.Builder) *DuckDBEngine {
	b.T.Helper()
	analyticsDir, cleanup := b.Build()
	b.T.Cleanup(cleanup)
	engine, err := NewDuckDBEngine(b.T.Context(), analyticsDir, "", nil)
	require.NoError(b.T, err, "NewDuckDBEngine")
	b.T.Cleanup(func() { _ = engine.Close() })
	return engine
}

// createEngineFromBuilder builds Parquet files from the builder and returns a
// DuckDBEngine. Cleanup is registered via t.Cleanup.
func createEngineFromBuilder(tb testing.TB, pb *parquettest.TableBuilder) *DuckDBEngine {
	tb.Helper()
	analyticsDir, cleanup := pb.Build()
	tb.Cleanup(cleanup)
	engine, err := NewDuckDBEngine(tb.Context(), analyticsDir, "", nil)
	require.NoError(tb, err, "NewDuckDBEngine")
	tb.Cleanup(func() { _ = engine.Close() })
	return engine
}

// assertAggregateCounts verifies that every key in want exists in got with the
// expected count, and that there are no extra rows.
func assertAggregateCounts(tb testing.TB, got []AggregateRow, want map[string]int64) {
	tb.Helper()
	gotMap := make(map[string]int64, len(got))
	for _, r := range got {
		_, seen := gotMap[r.Key]
		assert.False(tb, seen, "duplicate key %q in aggregate results", r.Key)
		gotMap[r.Key] = r.Count
	}
	for key, wantCount := range want {
		gotCount, ok := gotMap[key]
		if !assert.True(tb, ok, "missing expected key %q", key) {
			continue
		}
		assert.Equal(tb, wantCount, gotCount, "key %q count", key)
	}
	for _, r := range got {
		_, ok := want[r.Key]
		assert.True(tb, ok, "unexpected key %q (count=%d)", r.Key, r.Count)
	}
}

// assertDescendingOrder verifies that aggregate results are sorted by count descending.
func assertDescendingOrder(tb testing.TB, got []AggregateRow) {
	tb.Helper()
	for i := 1; i < len(got); i++ {
		assert.LessOrEqual(tb, got[i].Count, got[i-1].Count,
			"results not in descending order: %q (count=%d) after %q (count=%d)",
			got[i].Key, got[i].Count, got[i-1].Key, got[i-1].Count)
	}
}
