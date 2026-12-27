package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query/parquettest"
)

func TestQuerySQLStopsAboveTheResultLimit(t *testing.T) {
	previous := maxSQLResultBytes
	t.Cleanup(func() { maxSQLResultBytes = previous })
	maxSQLResultBytes = 1 << 14
	engine := BuildEngine(parquettest.NewBuilder(t))

	result, err := engine.QuerySQL(t.Context(), `SELECT repeat('x', 1500) AS text FROM range(10)`)
	require.NoError(t, err)
	assert.Equal(t, 10, result.RowCount)

	const text = `repeat('x', 1500)`
	for name, column := range map[string]string{
		"text":   text,
		"blob":   text + `::BLOB`,
		"list":   `[` + text + `]`,
		"struct": `{'a': ` + text + `}`,
		"map":    `MAP {'a': ` + text + `}`,
		"nested": `[{'a': [` + text + `::BLOB]}]`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := engine.QuerySQL(t.Context(), `SELECT `+column+` AS value FROM range(11)`)
			require.ErrorIs(t, err, ErrSQLResultTooLarge)
		})
	}
	maxSQLResultBytes = 1 << 10
	_, err = engine.QuerySQL(t.Context(), `SELECT 1 AS a, 2 AS b, 3 AS c, 4 AS d FROM range(10)`)
	require.ErrorIs(t, err, ErrSQLResultTooLarge, "many small rows need memory too")
}
