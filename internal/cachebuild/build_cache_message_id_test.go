package cachebuild

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestBuildCacheAppendsMessageID(t *testing.T) {
	for _, mode := range []string{"scanner", "csv"} {
		t.Run(mode, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			cachetest.SetPairedCacheSnapshotMode(t, mode == "csv")
			_, dbPath, analytics := setupPublishedSQLite(t)
			db, err := sql.Open("sqlite3", dbPath)
			requirements.NoError(err)
			defer func() { _ = db.Close() }()
			duck, err := sql.Open("duckdb", smallDuckDB)
			requirements.NoError(err)
			defer func() { _ = duck.Close() }()
			pattern := filepath.Join(analytics, "messages", "**", "*.parquet")
			var id sql.NullString
			requirements.NoError(duck.QueryRowContext(t.Context(), `SELECT rfc822_message_id FROM read_parquet(?) WHERE id = 2`, pattern).Scan(&id))
			assertions.False(id.Valid)

			_, err = db.ExecContext(t.Context(), `INSERT INTO messages (id,source_id,source_message_id,conversation_id,subject,sent_at,rfc822_message_id)
    VALUES (6,1,'msg6',105,'New message','2024-03-15 10:00:00','<Case-ID@example.test>')`)
			requirements.NoError(err)
			result, err := Build(t.Context(), dbPath, analytics, false)
			requirements.NoError(err)
			assertions.False(result.Skipped)
			requirements.NoError(duck.QueryRowContext(t.Context(), `SELECT rfc822_message_id FROM read_parquet(?) WHERE id = 6`, pattern).Scan(&id))
			assertions.Equal(sql.NullString{String: "<Case-ID@example.test>", Valid: true}, id)
		})
	}
}
