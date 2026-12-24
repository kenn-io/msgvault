package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuerySQLStopsAboveTheResultLimit(t *testing.T) {
	previous := maxSQLResultBytes
	t.Cleanup(func() { maxSQLResultBytes = previous })
	maxSQLResultBytes = 1 << 20
	engine := NewTestDataBuilder(t).BuildEngine()

	result, err := engine.QuerySQL(t.Context(), `SELECT repeat('x', 100000) AS text FROM range(10)`)
	require.NoError(t, err)
	assert.Equal(t, 10, result.RowCount)

	const text = `repeat('x', 100000)`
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
			require.ErrorContains(t, err, "query result needs more than 1 MiB")
		})
	}
	_, err = engine.QuerySQL(t.Context(), `SELECT 1 AS a, 2 AS b, 3 AS c, 4 AS d FROM range(10000)`)
	require.ErrorContains(t, err, "query result needs more than 1 MiB", "many small rows need memory too")
}
