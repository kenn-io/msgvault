package query

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/query/readonly"
)

func TestQuerySQLRunsOneReadOnlyStatement(t *testing.T) {
	engine, err := NewDuckDBEngine(t.Context(), "", "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, engine.Close()) })
	target := filepath.Join(t.TempDir(), "out.csv")
	copyTo := "COPY (SELECT 1) TO '" + parquettest.EscapePath(target) + "'"

	for _, tc := range []struct {
		name, sql string
		allowed   bool
	}{
		{"select", "SELECT 1", true},
		{"select with comments", "SELECT /* a */ 1 -- b", true},
		{"values", "VALUES (1), (2)", true},
		{"show", "SHOW TABLES", true},
		{"describe", "DESCRIBE SELECT 1 AS n", true},
		{"summarize", "SUMMARIZE SELECT 1 AS n", true},
		{"explain", "EXPLAIN SELECT 1", true},
		{"pivot", "PIVOT (SELECT 'a' AS k, 1 AS n) ON k USING sum(n)", true},
		{"pivot inside a query", "WITH p AS (PIVOT (SELECT 'a' AS k, 1 AS n) ON k USING sum(n)) SELECT * FROM p", true},
		{"hidden after carriage return", "SELECT 1 --\r; " + copyTo, false},
		{"hidden by escape string", `SELECT E'\''; ` + copyTo + " --'", false},
		{"hidden by common table name", "WITH values AS (SELECT 1) INSERT INTO t SELECT * FROM values", false},
		{"hidden behind pivot", "WITH values AS (SELECT 1), p AS (PIVOT (SELECT 'a' AS k, 1 AS n) ON k USING sum(n)) INSERT INTO t SELECT a FROM p", false},
		{"explain analyze", "EXPLAIN (ANALYZE) WITH values AS (SELECT 1) INSERT INTO t SELECT * FROM values", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := engine.db.ExecContext(t.Context(), "CREATE OR REPLACE TABLE t (n INTEGER)")
			require.NoError(t, err)
			_, err = engine.QuerySQL(t.Context(), tc.sql)
			if tc.allowed {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, readonly.ErrQueryNotReadOnly)
			assert.NoFileExists(t, target)
			var rows int
			require.NoError(t, engine.db.QueryRowContext(t.Context(), "SELECT count(*) FROM t").Scan(&rows))
			assert.Zero(t, rows)
		})
	}

	_, err = engine.QuerySQL(t.Context(), "SELECT missing_column FROM t")
	require.Error(t, err)
	assert.NotErrorIs(t, err, readonly.ErrQueryNotReadOnly, "an ordinary mistake keeps DuckDB's own message")
}
