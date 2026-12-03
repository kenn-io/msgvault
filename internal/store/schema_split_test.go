package store

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSplitSchemaDDL(t *testing.T) {
	for _, filename := range []string{"schema.sql", "schema_pg.sql"} {
		t.Run(filename, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			raw, err := schemaFS.ReadFile(filename)
			require.NoError(err)
			immediate, deferredIndexes := splitSchemaDDL(string(raw))
			assert.NotEmpty(immediate)
			assert.NotEmpty(deferredIndexes)
			for _, stmt := range immediate {
				assert.False(isDeferrableCreateIndex(stmt), "non-unique CREATE INDEX stayed immediate: %.80s", stmt)
			}
			for _, stmt := range deferredIndexes {
				assert.True(isDeferrableCreateIndex(stmt), "non-index statement was deferred: %.80s", stmt)
				assert.NotContains(strings.ToUpper(stmt), "CREATE UNIQUE INDEX")
			}
		})
	}

	// Verify executing immediate statements then deferred indexes on a fresh
	// SQLite database succeeds and creates tables, triggers, unique indexes,
	// and non-unique indexes.
	t.Run("sqlite execution", func(t *testing.T) {
		require := require.New(t)
		raw, err := schemaFS.ReadFile("schema.sql")
		require.NoError(err)
		immediate, deferredIndexes := splitSchemaDDL(string(raw))

		s, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "split.db"))
		require.NoError(err)
		t.Cleanup(func() { require.NoError(s.Close()) })

		for _, stmt := range immediate {
			_, err := s.db.ExecContext(t.Context(), stmt)
			require.NoError(err, "immediate stmt failed: %.120s", stmt)
		}
		var indexCountBefore int
		require.NoError(s.db.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_attachments_storage_path'`).Scan(&indexCountBefore))
		assert.Zero(t, indexCountBefore)

		for _, stmt := range deferredIndexes {
			_, err := s.db.ExecContext(t.Context(), stmt)
			require.NoError(err, "deferred index stmt failed: %.120s", stmt)
		}
		var indexCountAfter int
		require.NoError(s.db.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_attachments_storage_path'`).Scan(&indexCountAfter))
		assert.Equal(t, 1, indexCountAfter)
	})
}
