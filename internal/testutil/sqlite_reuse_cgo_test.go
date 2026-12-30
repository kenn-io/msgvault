//go:build cgo

package testutil

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

// reuseSQLiteStoresForTest turns reuse on for one test.
func reuseSQLiteStoresForTest(t *testing.T) {
	t.Helper()
	require.Empty(t, sqliteReuse.dir)
	sqliteReuse.dir, sqliteReuse.all = t.TempDir(), true
	t.Cleanup(func() {
		for _, archive := range sqliteReuse.idle {
			assert.NoError(t, archive.close())
		}
		sqliteReuse.dir, sqliteReuse.all, sqliteReuse.next, sqliteReuse.idle = "", false, 0, nil
	})
}

func TestReusedSQLiteStoreHasTheContentOfANewArchive(t *testing.T) {
	reuseSQLiteStoresForTest(t)
	var first *store.Store
	var firstDB *sql.DB
	var firstUID string
	t.Run("fill", func(t *testing.T) {
		first = NewSQLiteTestStore(t)
		firstDB = first.DB()
		var err error
		firstUID, err = first.ArchiveUIDContext(t.Context())
		require.NoError(t, err)
		_, _, err = CreateIndexedSourceMessage(t.Context(), first, "first@example.com", "first", "Subject", "searchable orchard")
		require.NoError(t, err)
		participant, err := first.EnsureParticipant("alice@example.com", "Alice", "example.com")
		require.NoError(t, err)
		_, _, err = first.CreatePersonFromParticipant(participant)
		require.NoError(t, err)
		_, err = first.DB().ExecContext(t.Context(), `UPDATE relationship_types SET description = 'changed'`)
		require.NoError(t, err, "change seeded rows")
	})

	st := NewSQLiteTestStore(t)
	require.Same(t, firstDB, st.DB(), "the second test reuses the connections")
	assert.NotSame(t, first, st, "no cache or hook of the first test stays")
	uid, err := st.ArchiveUIDContext(t.Context())
	require.NoError(t, err)
	assert.NotEqual(t, firstUID, uid)

	conn, err := st.DB().Conn(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	_, err = conn.ExecContext(t.Context(), `ATTACH DATABASE ? AS template`, filepath.Join(sqliteReuse.dir, "template.db"))
	require.NoError(t, err)
	tables := templateTables(t, conn)
	require.Contains(t, tables, "sqlite_sequence", "row IDs restart")
	for _, table := range tables {
		where := ""
		if table == "archive_metadata" {
			where = " WHERE key <> 'archive_uid'"
		}
		var different int
		require.NoError(t, conn.QueryRowContext(t.Context(), fmt.Sprintf(`SELECT
			(SELECT COUNT(*) FROM (SELECT * FROM main.%[1]q%[2]s EXCEPT SELECT * FROM template.%[1]q)) +
			(SELECT COUNT(*) FROM (SELECT * FROM template.%[1]q%[2]s EXCEPT SELECT * FROM main.%[1]q))`, table, where)).Scan(&different))
		assert.Zerof(t, different, "rows of %s", table)
	}

	_, id, err := CreateIndexedSourceMessage(t.Context(), st, "second@example.com", "second", "Subject", "searchable meadow")
	require.NoError(t, err)
	assert.Equal(t, int64(1), id)
	for term, want := range map[string]int{"orchard": 0, "meadow": 1} {
		var found int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?`, term).Scan(&found))
		assert.Equal(t, want, found, term)
	}
}

func templateTables(t *testing.T, conn *sql.Conn) []string {
	t.Helper()
	rows, err := conn.QueryContext(t.Context(), `SELECT name FROM template.sqlite_schema WHERE type = 'table' AND sql NOT LIKE 'CREATE VIRTUAL TABLE%'`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var tables []string
	for rows.Next() {
		var table string
		require.NoError(t, rows.Scan(&table))
		tables = append(tables, table)
	}
	require.NoError(t, rows.Err())
	return tables
}

func TestChangedSQLiteStoreIsNotReused(t *testing.T) {
	exec := func(query string) func(*testing.T, *store.Store) {
		return func(t *testing.T, st *store.Store) {
			t.Helper()
			_, err := st.DB().ExecContext(t.Context(), query)
			require.NoError(t, err)
		}
	}
	var leaked *sql.Conn
	leak := func(t *testing.T, st *store.Store) {
		t.Helper()
		var err error
		leaked, err = st.DB().Conn(t.Context())
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *store.Store)
	}{
		{"schema", exec(`CREATE TRIGGER fail AFTER INSERT ON sources BEGIN SELECT RAISE(ABORT, 'forced'); END`)},
		{"temporary trigger", exec(`CREATE TEMP TRIGGER fail AFTER INSERT ON sources BEGIN SELECT RAISE(ABORT, 'forced'); END`)},
		{"connection setting", exec(`PRAGMA foreign_keys = OFF`)},
		{"planner statistics", exec(`UPDATE sqlite_stat1 SET stat = '1000 1'`)},
		{"query left open", leak},
		{"only connection left in use", func(t *testing.T, st *store.Store) {
			t.Helper()
			st.DB().SetMaxOpenConns(1)
			leak(t, st)
		}},
		{"closed store", func(t *testing.T, st *store.Store) {
			t.Helper()
			require.NoError(t, st.Close())
		}},
		{"file next to the database", func(t *testing.T, _ *store.Store) {
			t.Helper()
			dirs, err := filepath.Glob(filepath.Join(sqliteReuse.dir, "archive-*"))
			require.NoError(t, err)
			require.Len(t, dirs, 1)
			require.NoError(t, os.WriteFile(filepath.Join(dirs[0], "attachment"), nil, 0o600))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reuseSQLiteStoresForTest(t)
			t.Cleanup(func() {
				// Windows cannot delete the archive while a connection is open.
				if leaked != nil {
					_ = leaked.Close()
					leaked = nil
				}
			})
			var changed *sql.DB
			t.Run("change", func(t *testing.T) {
				st := NewSQLiteTestStore(t)
				changed = st.DB()
				tc.change(t, st)
			})
			assert.Empty(t, sqliteReuse.idle)
			assert.NotSame(t, changed, NewSQLiteTestStore(t).DB())
		})
	}
}

func TestSQLiteStoreReuseOnRequest(t *testing.T) {
	reuseSQLiteStoresForTest(t)
	sqliteReuse.all = false
	var used *sql.DB
	t.Run("use", func(t *testing.T) { used = NewReusedSQLiteTestStore(t).DB() })
	assert.NotSame(t, used, NewSQLiteTestStore(t).DB(), "only a test that asks gets a used archive")
	assert.Same(t, used, NewReusedSQLiteTestStore(t).DB())
}
