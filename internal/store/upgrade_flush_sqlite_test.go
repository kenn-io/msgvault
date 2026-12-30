package store_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPrepareSchemaForDaemonFlushes(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite connection settings")
	const normal, full = 1, 2
	for _, tc := range []struct {
		name, options string
		during, after int
		cancel        bool
	}{
		{name: "default", during: normal, after: full},
		{name: "canceled", during: normal, after: full, cancel: true},
		{name: "rollback journal", options: "?_journal_mode=DELETE", during: full, after: full},
		{name: "configured NORMAL", options: "?_synchronous=NORMAL", during: normal, after: normal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s, err := store.Open("file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "archive.db")) + tc.options)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			require.NoError(t, s.InitSchemaContext(ctx))
			db := s.DB()
			checkPool := func() {
				for range 2 {
					conn, err := db.Conn(t.Context())
					require.NoError(t, err)
					defer func() { require.NoError(t, conn.Close()) }()
					var level int
					require.NoError(t, conn.QueryRowContext(t.Context(), "PRAGMA synchronous").Scan(&level))
					assert.Equal(t, tc.after, level)
				}
			}
			checkPool()
			// Record the level that one upgrade step committed at.
			_, err = db.ExecContext(ctx, `UPDATE archive_metadata SET value = '73' WHERE key = 'schema_version';
				DELETE FROM applied_migrations WHERE name = 'drop_document_index_v1';
				CREATE TABLE seen (level INTEGER);
				CREATE TRIGGER see_level AFTER INSERT ON applied_migrations
				WHEN NEW.name = 'drop_document_index_v1'
				BEGIN INSERT INTO seen SELECT synchronous FROM pragma_synchronous; END`)
			require.NoError(t, err)
			if tc.cancel {
				defer s.SetAttributeSeedReadHookForTest(func(string) { cancel() })()
			}
			finish, err := s.PrepareSchemaForDaemonContext(ctx)
			if tc.cancel {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
				var level int
				require.NoError(t, db.QueryRowContext(ctx, "SELECT level FROM seen").Scan(&level))
				assert.Equal(t, tc.during, level)
			}
			if tc.name == "default" {
				// The background work records the new version at FULL.
				_, err = db.ExecContext(ctx, `CREATE TRIGGER check_finish BEFORE INSERT ON archive_metadata
					WHEN NEW.key = 'schema_version' AND (SELECT synchronous FROM pragma_synchronous) <> 2
					BEGIN SELECT RAISE(ABORT, 'expected FULL'); END`)
				require.NoError(t, err)
				require.NotNil(t, finish)
				require.NoError(t, finish(ctx))
				version, err := s.SchemaVersionContext(ctx)
				require.NoError(t, err)
				assert.Equal(t, store.SchemaVersion, version)
			}
			checkPool()
		})
	}
}
