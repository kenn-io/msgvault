package store

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSplitSchemaDDL(t *testing.T) {
	t.Run("literal syntax cases", func(t *testing.T) {
		input := strings.Join([]string{
			`-- comment with ; and CREATE INDEX IF NOT EXISTS fake ON t(a);`,
			`/* block comment ; CREATE INDEX IF NOT EXISTS fake2 ON t(a); */`,
			`CREATE TABLE IF NOT EXISTS items (id INTEGER PRIMARY KEY, label TEXT DEFAULT 'a; ''b''', "col;""x""" TEXT);`,
			`CREATE UNIQUE INDEX IF NOT EXISTS idx_items_unique ON items(label);`,
			`-- leading comment before deferred index`,
			`CREATE INDEX IF NOT EXISTS idx_items_label ON items(label);`,
			`CREATE TRIGGER IF NOT EXISTS trg_items_upd AFTER UPDATE ON items FOR EACH ROW BEGIN`,
			`  UPDATE items SET label = CASE WHEN NEW.id > 0 THEN 'ok;1' ELSE 'no;2' END WHERE id = NEW.id;`,
			`  INSERT INTO audit(msg) VALUES ('done;');`,
			`END;`,
			`CREATE OR REPLACE FUNCTION pg_guard() RETURNS TRIGGER AS $body$`,
			`BEGIN`,
			`  IF NEW.id < 0 THEN RAISE EXCEPTION 'bad; id'; END IF;`,
			`  RETURN NEW;`,
			`END;`,
			`$body$ LANGUAGE plpgsql;`,
			`CREATE OR REPLACE FUNCTION pg_dollar() RETURNS TRIGGER AS $$ BEGIN RETURN NEW; END; $$ LANGUAGE plpgsql;`,
			`CREATE INDEX IF NOT EXISTS idx_items_second ON items(id);`,
			`-- trailing comment only`,
		}, "\n")

		immediate, deferredIndexes := splitSchemaDDL(input)
		require.Len(t, immediate, 5)
		require.Len(t, deferredIndexes, 2)

		assert.Contains(t, immediate[0], `CREATE TABLE IF NOT EXISTS items`)
		assert.Contains(t, immediate[0], `'a; ''b'''`)
		assert.Contains(t, immediate[1], `CREATE UNIQUE INDEX IF NOT EXISTS idx_items_unique`)
		assert.Contains(t, immediate[2], `CREATE TRIGGER IF NOT EXISTS trg_items_upd`)
		assert.Contains(t, immediate[2], `INSERT INTO audit`)
		assert.Contains(t, immediate[3], `CREATE OR REPLACE FUNCTION pg_guard()`)
		assert.Contains(t, immediate[3], `$body$ LANGUAGE plpgsql`)
		assert.Contains(t, immediate[4], `CREATE OR REPLACE FUNCTION pg_dollar()`)

		assert.Equal(t, "-- leading comment before deferred index\nCREATE INDEX IF NOT EXISTS idx_items_label ON items(label)", deferredIndexes[0])
		assert.Equal(t, "CREATE INDEX IF NOT EXISTS idx_items_second ON items(id)", deferredIndexes[1])
	})

	for _, filename := range []string{"schema.sql", "schema_pg.sql"} {
		t.Run(filename, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			raw, err := schemaFS.ReadFile(filename)
			require.NoError(err)
			immediate, deferredIndexes := splitSchemaDDL(string(raw))
			assert.NotEmpty(immediate)
			assert.NotEmpty(deferredIndexes)
			for _, stmt := range deferredIndexes {
				assert.NotContains(strings.ToUpper(stmt), "CREATE UNIQUE INDEX")
			}
		})
	}

	// Verify executing immediate statements then deferred indexes on a fresh
	// SQLite database produces the exact same schema objects as executing
	// schema.sql wholesale.
	t.Run("sqlite matches whole schema execution", func(t *testing.T) {
		require := require.New(t)
		raw, err := schemaFS.ReadFile("schema.sql")
		require.NoError(err)
		immediate, deferredIndexes := splitSchemaDDL(string(raw))

		dir := t.TempDir()
		splitDB, err := OpenForTest(t.Context(), filepath.Join(dir, "split.db"))
		require.NoError(err)
		t.Cleanup(func() { require.NoError(splitDB.Close()) })

		wholeDB, err := OpenForTest(t.Context(), filepath.Join(dir, "whole.db"))
		require.NoError(err)
		t.Cleanup(func() { require.NoError(wholeDB.Close()) })

		_, err = wholeDB.db.ExecContext(t.Context(), string(raw))
		require.NoError(err)

		for _, stmt := range immediate {
			_, err := splitDB.db.ExecContext(t.Context(), stmt)
			require.NoError(err, "immediate stmt failed: %.120s", stmt)
		}
		var indexCountBefore int
		require.NoError(splitDB.db.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_attachments_storage_path'`).Scan(&indexCountBefore))
		assert.Zero(t, indexCountBefore)

		for _, stmt := range deferredIndexes {
			_, err := splitDB.db.ExecContext(t.Context(), stmt)
			require.NoError(err, "deferred index stmt failed: %.120s", stmt)
		}

		readObjects := func(s *Store) []string {
			t.Helper()
			rows, err := s.db.QueryContext(t.Context(), `SELECT type || ':' || name || ':' || COALESCE(sql, '') FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`)
			require.NoError(err)
			defer func() { require.NoError(rows.Close()) }()
			var out []string
			for rows.Next() {
				var row string
				require.NoError(rows.Scan(&row))
				out = append(out, row)
			}
			require.NoError(rows.Err())
			return out
		}
		assert.Equal(t, readObjects(wholeDB), readObjects(splitDB))
	})
}
