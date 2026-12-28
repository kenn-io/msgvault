package cachebuild

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestBuildCacheMessageIDAcrossExports(t *testing.T) {
	for _, mode := range []string{"scanner", "csv"} {
		t.Run(mode, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			cachetest.SetPairedCacheSnapshotMode(t, mode == "csv")
			dir := cachetest.SetupSQLite(t)
			dbPath := filepath.Join(dir, "test.db")
			analytics := filepath.Join(dir, "analytics")
			db, err := sql.Open("sqlite3", dbPath)
			requirements.NoError(err)
			defer func() { _ = db.Close() }()
			_, err = db.ExecContext(t.Context(), `UPDATE messages SET rfc822_message_id = 'Case-ID@example.test' WHERE id = 1`)
			requirements.NoError(err)
			_, err = Build(t.Context(), dbPath, analytics, false)
			requirements.NoError(err)
			duck, err := sql.Open("duckdb", "")
			requirements.NoError(err)
			defer func() { _ = duck.Close() }()
			pattern := filepath.Join(analytics, "messages", "**", "*.parquet")
			var id sql.NullString
			requirements.NoError(duck.QueryRowContext(t.Context(), `SELECT rfc822_message_id FROM read_parquet(?) WHERE id = 1`, pattern).Scan(&id))
			assertions.Equal(sql.NullString{String: "Case-ID@example.test", Valid: true}, id)
			requirements.NoError(duck.QueryRowContext(t.Context(), `SELECT rfc822_message_id FROM read_parquet(?) WHERE id = 2`, pattern).Scan(&id))
			assertions.False(id.Valid)

			_, err = db.ExecContext(t.Context(), `INSERT INTO messages (id,source_id,source_message_id,conversation_id,subject,sent_at,rfc822_message_id)
    VALUES (6,1,'msg6',105,'New message','2024-03-15 10:00:00','<legacy@example.test>')`)
			requirements.NoError(err)
			result, err := Build(t.Context(), dbPath, analytics, false)
			requirements.NoError(err)
			assertions.False(result.Skipped)
			requirements.NoError(duck.QueryRowContext(t.Context(), `SELECT rfc822_message_id FROM read_parquet(?) WHERE id = 6`, pattern).Scan(&id))
			assertions.Equal(sql.NullString{String: "<legacy@example.test>", Valid: true}, id)
			var count int
			requirements.NoError(duck.QueryRowContext(t.Context(), `SELECT count(*) FROM read_parquet(?) WHERE id IN (1,6)`, pattern).Scan(&count))
			assertions.Equal(2, count)

			_, err = db.ExecContext(t.Context(), `DELETE FROM message_recipients; DELETE FROM message_labels; DELETE FROM attachments; DELETE FROM messages;`)
			requirements.NoError(err)
			_, err = Build(t.Context(), dbPath, analytics, true)
			requirements.NoError(err)
			var kind string
			requirements.NoError(duck.QueryRowContext(t.Context(), `SELECT typeof(first(rfc822_message_id)), count(*) FROM read_parquet(?)`, pattern).Scan(&kind, &count))
			assertions.Equal("VARCHAR", kind)
			assertions.Zero(count)
		})
	}
}
