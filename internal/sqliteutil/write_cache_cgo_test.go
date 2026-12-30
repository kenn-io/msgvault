//go:build cgo

package sqliteutil

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openWriteCacheConn returns one connection with a parent and a child table and
// a counter of compiled INSERT INTO child statements.
func openWriteCacheConn(t *testing.T) (*sql.Conn, *int) {
	t.Helper()
	db, err := sql.Open(DriverName(), filepath.Join(t.TempDir(), "test.db")+"?_foreign_keys=ON&_stmt_cache_size=4")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), `CREATE TABLE parent(id INTEGER PRIMARY KEY);
		CREATE TABLE child(id INTEGER PRIMARY KEY, parent_id INTEGER REFERENCES parent(id) ON DELETE RESTRICT);
		INSERT INTO parent VALUES (1)`)
	require.NoError(t, err)
	compiles := new(int)
	require.NoError(t, conn.Raw(func(driverConn any) error {
		sqliteConn, ok := SQLiteConnection(driverConn)
		require.True(t, ok)
		sqliteConn.RegisterAuthorizer(func(action int, table, _, _ string) int {
			if action == sqlite3.SQLITE_INSERT && table == "child" {
				*compiles++
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	return conn, compiles
}

func TestRepeatedWritesCompileOnce(t *testing.T) {
	conn, compiles := openWriteCacheConn(t)
	for range 3 {
		_, err := conn.ExecContext(t.Context(), "INSERT INTO child(parent_id) VALUES (?)", 1)
		require.NoError(t, err)
	}
	assert.Equal(t, 1, *compiles)

	*compiles = 0
	for want := int64(4); want < 7; want++ {
		var id int64
		require.NoError(t, conn.QueryRowContext(t.Context(), "INSERT INTO child(parent_id) VALUES (?) RETURNING id", 1).Scan(&id))
		assert.Equal(t, want, id)
	}
	assert.Equal(t, 1, *compiles, "a write that returns rows is reused too")

	*compiles = 0
	assert.False(t, singleWrite("WITH attribution AS (SELECT ? AS parent_id) SELECT parent_id FROM attribution"))
	const upsert = `
		WITH attribution AS (SELECT ? AS parent_id)
		INSERT INTO child(id, parent_id)
		SELECT 1, parent_id FROM attribution WHERE TRUE
		ON CONFLICT(id) DO UPDATE SET parent_id = excluded.parent_id`
	for range 3 {
		_, err := conn.ExecContext(t.Context(), upsert, 1)
		require.NoError(t, err)
	}
	assert.Equal(t, 1, *compiles)
}

func TestReusedWriteChecksForeignKeys(t *testing.T) {
	const insert = "INSERT INTO child(parent_id) VALUES (?)"
	conn, _ := openWriteCacheConn(t)
	exec := func(query string, args ...any) error {
		_, err := conn.ExecContext(t.Context(), query, args...)
		return err
	}
	require.NoError(t, exec(insert, 1))
	require.ErrorContains(t, exec(insert, 99), "FOREIGN KEY constraint failed")
	require.NoError(t, exec(insert, 1), "a failed write leaves the connection usable")

	require.NoError(t, exec("PRAGMA foreign_keys = OFF"))
	require.NoError(t, exec(insert, 99))
	require.NoError(t, exec("PRAGMA foreign_keys = ON"))
	require.ErrorContains(t, exec(insert, 98), "FOREIGN KEY constraint failed")
}

// SQLite turns defer_foreign_keys off after each transaction without expiring
// the writes compiled while it was on. Reusing one would delete a row that
// ON DELETE RESTRICT protects.
func TestDeferredForeignKeysEndWithTheirTransaction(t *testing.T) {
	const remove = "DELETE FROM node WHERE id >= ?"
	conn, _ := openWriteCacheConn(t)
	exec := func(query string, args ...any) error {
		_, err := conn.ExecContext(t.Context(), query, args...)
		return err
	}
	for _, query := range []string{
		"CREATE TABLE node(id INTEGER PRIMARY KEY, parent_id INTEGER REFERENCES node(id) ON DELETE RESTRICT)",
		"INSERT INTO node VALUES (1, NULL), (2, 1)",
		"PRAGMA defer_foreign_keys = ON",
	} {
		require.NoError(t, exec(query))
	}
	require.NoError(t, exec(remove, 0), "the deferred check runs after both rows are gone")
	require.NoError(t, exec("INSERT INTO node VALUES (1, NULL), (2, 1)"))
	require.ErrorContains(t, exec(remove, 0), "FOREIGN KEY constraint failed")
}

func TestWriteReuseResumesAfterDeferredForeignKeys(t *testing.T) {
	const (
		remove = "DELETE FROM node WHERE id >= ?"
		insert = "INSERT INTO child(parent_id) VALUES (?)"
	)
	conn, compiles := openWriteCacheConn(t)
	for _, query := range []string{
		"CREATE TABLE node(id INTEGER PRIMARY KEY, parent_id INTEGER REFERENCES node(id) ON DELETE RESTRICT)",
		"INSERT INTO node VALUES (1, NULL), (2, 1)",
	} {
		_, err := conn.ExecContext(t.Context(), query)
		require.NoError(t, err)
	}
	tx, err := conn.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), "PRAGMA defer_foreign_keys = ON")
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), remove, 0)
	require.NoError(t, err, "the deferred check runs after both rows are gone")
	_, err = tx.ExecContext(t.Context(), "INSERT INTO node VALUES (1, NULL), (2, 1)")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	tx, err = conn.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), remove, 0)
	require.ErrorContains(t, err, "FOREIGN KEY constraint failed")
	*compiles = 0
	for range 3 {
		_, err = tx.ExecContext(t.Context(), insert, 1)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
	assert.Equal(t, 1, *compiles)
}

func TestReusedWriteRunsWhileItsRowsAreOpen(t *testing.T) {
	const insert = "INSERT INTO child(parent_id) VALUES (?), (?) RETURNING id"
	conn, _ := openWriteCacheConn(t)
	rows, err := conn.QueryContext(t.Context(), insert, 1, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	require.True(t, rows.Next())
	var second int64
	require.NoError(t, conn.QueryRowContext(t.Context(), insert, 1, 1).Scan(&second))
	assert.Equal(t, int64(3), second)
	var ids []int64
	for next := true; next; next = rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []int64{1, 2}, ids)
}

func TestWriteCacheRunsEveryStatementOfAScript(t *testing.T) {
	conn, _ := openWriteCacheConn(t)
	_, err := conn.ExecContext(t.Context(), "INSERT INTO child(parent_id) VALUES (1); INSERT INTO child(parent_id) VALUES (1)")
	require.NoError(t, err)
	var count int
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT count(*) FROM child").Scan(&count))
	assert.Equal(t, 2, count)
}

func TestWriteCacheKeepsABoundedNumberOfStatements(t *testing.T) {
	conn, compiles := openWriteCacheConn(t)
	for range 2 {
		for i := range 5 {
			_, err := conn.ExecContext(t.Context(), fmt.Sprintf("INSERT INTO child(parent_id) VALUES (?) /* %d */", i), 1)
			require.NoError(t, err)
		}
	}
	assert.Equal(t, 10, *compiles)
	require.NoError(t, conn.Raw(func(driverConn any) error {
		cached, ok := driverConn.(*writeCacheConn)
		require.True(t, ok)
		assert.Len(t, cached.writes, 4)
		return nil
	}))
}
