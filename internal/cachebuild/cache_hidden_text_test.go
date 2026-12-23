package cachebuild

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestBuildCacheExportsHiddenText(t *testing.T) {
	for _, csv := range []bool{false, true} {
		name := "sqlite scanner"
		if csv {
			name = "CSV snapshot"
		}
		t.Run(name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			cachetest.SetPairedCacheSnapshotMode(t, csv)
			dir := cachetest.SetupSQLite(t)
			dbPath := filepath.Join(dir, "test.db")
			analyticsDir := filepath.Join(dir, "analytics")
			db, err := sql.Open("sqlite3", dbPath)
			require.NoError(err)
			_, err = db.ExecContext(t.Context(), `UPDATE messages SET hidden_text_present = TRUE WHERE id = 1`)
			require.NoError(err)
			require.NoError(db.Close())
			_, err = Build(t.Context(), dbPath, analyticsDir, false)
			require.NoError(err)
			duckdb, err := sql.Open("duckdb", "")
			require.NoError(err)
			t.Cleanup(func() { require.NoError(duckdb.Close()) })
			var hidden bool
			err = duckdb.QueryRowContext(t.Context(), `SELECT hidden_text_present FROM read_parquet(?) WHERE id = 1`, filepath.Join(analyticsDir, "messages", "**", "*.parquet")).Scan(&hidden)
			require.NoError(err)
			assert.True(hidden)
		})
	}
}
