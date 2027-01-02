package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query/querydialect"
)

var _ Engine = (*SQLiteEngine)(nil)
var _ Engine = (*DuckDBEngine)(nil)

// TestPostgresEngineExposesTextEngine verifies that the PostgreSQL engine
// exposes TextEngine and its snapshot interfaces now that text queries use
// dialect-aware SQL.
func TestPostgresEngineExposesTextEngine(t *testing.T) {
	t.Parallel()
	e := NewPostgreSQLEngine(nil)
	_, ok := e.(TextEngine)
	require.True(t, ok, "PostgreSQL engine should satisfy TextEngine")
	_, ok = e.(TextSnapshotter)
	require.True(t, ok, "PostgreSQL engine should satisfy TextSnapshotter")
	_, ok = e.(TextSnapshotReader)
	require.True(t, ok, "PostgreSQL engine should satisfy TextSnapshotReader")
	// Sanity: the SQLite engine must still satisfy TextEngine.
	_, ok = any(NewSQLiteEngine(nil)).(TextEngine)
	require.True(t, ok, "SQLite engine should satisfy TextEngine")
}

func TestPostgresEngineExposesAggregateDeletionResolver(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	engine := NewPostgreSQLEngine(nil)

	_, ok := engine.(DeletionTargetAggregateSearchResolver)
	requirements.True(ok, "PostgreSQL engine must forward aggregate deletion resolution")
}

// TestPostgresTimeTruncExpression verifies the PostgreSQL time truncation expressions.
func TestPostgresTimeTruncExpression(t *testing.T) {
	t.Parallel()
	d := querydialect.PostgreSQL{}
	for _, tc := range []struct {
		gran string
		want string
	}{
		{"year", "to_char(col AT TIME ZONE 'UTC', 'YYYY')"},
		{"month", "to_char(col AT TIME ZONE 'UTC', 'YYYY-MM')"},
		{"day", "to_char(col AT TIME ZONE 'UTC', 'YYYY-MM-DD')"},
	} {
		got := d.TimeTruncExpression("col", tc.gran)
		assert.Equal(t, tc.want, got, "TimeTruncExpression(%q, %q)", "col", tc.gran)
	}
}
