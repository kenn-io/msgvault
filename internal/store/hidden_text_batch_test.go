package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync/atomic"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sqliteutil"
)

type hiddenTextCountingConnector struct {
	driver.Connector
	count *atomic.Int64
}

func (c hiddenTextCountingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &hiddenTextCountingConn{SQLiteConn: conn.(*sqlite3.SQLiteConn), count: c.count}, nil
}

type hiddenTextCountingConn struct {
	*sqlite3.SQLiteConn
	count *atomic.Int64
}

func (c *hiddenTextCountingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.count.Add(1)
	return c.SQLiteConn.QueryContext(ctx, query, args)
}

func TestHiddenTextBackfillBatchesBodyReads(t *testing.T) {
	st := metadataTrigramStore(t)
	_, err := st.DB().ExecContext(t.Context(), `WITH RECURSIVE ids(n) AS (SELECT 2 UNION ALL SELECT n+1 FROM ids WHERE n<101)
 INSERT INTO messages(id,conversation_id,source_id,message_type,source_message_id) SELECT n,1,1,'email','synthetic-' || n FROM ids;
 INSERT INTO message_bodies(message_id,body_html) SELECT id,CASE WHEN id=101 THEN '<div hidden>hidden</div>' ELSE '<p>visible</p>' END FROM messages WHERE id>=2`)
	require.NoError(t, err)
	var count atomic.Int64
	connector := &rfc822IDBackfillSQLiteConnector{driver: &sqlite3.SQLiteDriver{ConnectHook: sqliteutil.RegisterFunctions}, dsn: st.dbPath + testSQLiteParams}
	db := sql.OpenDB(hiddenTextCountingConnector{Connector: connector, count: &count})
	original := st.db
	st.db = newLoggedDB(db, st.dialect.Rebind)
	t.Cleanup(func() { require.NoError(t, db.Close()); st.db = original })
	require.NoError(t, st.backfillMessagesHiddenText(t.Context()))
	var flagged int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE hidden_text_present`).Scan(&flagged))
	assert.Equal(t, 1, flagged)
	assert.LessOrEqual(t, count.Load(), int64(8), "body reads should stay bounded for a batch")
}

func TestHiddenTextBackfillSparseResumeAfterFailure(t *testing.T) {
	st := metadataTrigramStore(t)
	_, err := st.DB().ExecContext(t.Context(), `WITH RECURSIVE ids(n) AS (SELECT 2 UNION ALL SELECT n+1 FROM ids WHERE n<2002)
 INSERT INTO messages(id,conversation_id,source_id,message_type,source_message_id) SELECT n,1,1,'email','sparse-' || n FROM ids;
 INSERT INTO message_bodies(message_id,body_html) VALUES(2,'<div hidden>two</div>'),(2002,'<div hidden>last</div>');
 INSERT INTO archive_metadata(key,value) VALUES('hidden_text_backfill_cursor','1');
 CREATE TRIGGER fail_sparse_hidden_ledger BEFORE INSERT ON applied_migrations WHEN NEW.name='messages_hidden_text_backfill_v1' BEGIN SELECT RAISE(ABORT, 'fail completion'); END`)
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBody(1, sql.NullString{}, sql.NullString{String: `<div hidden>updated</div>`, Valid: true}))
	require.Error(t, st.backfillMessagesHiddenText(t.Context()))
	var cursor string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT value FROM archive_metadata WHERE key='hidden_text_backfill_cursor'`).Scan(&cursor))
	assert.Equal(t, "1", cursor, "a failed sparse batch retains its committed cursor")
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_sparse_hidden_ledger;
 INSERT INTO messages(id,conversation_id,source_id,message_type,source_message_id) VALUES(2003,1,1,'email','inserted-after-failure')`)
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBody(2003, sql.NullString{}, sql.NullString{String: `<div hidden>new</div>`, Valid: true}))
	require.NoError(t, st.backfillMessagesHiddenText(t.Context()))
	var flagged, cursors int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE hidden_text_present`).Scan(&flagged))
	assert.Equal(t, 4, flagged)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM archive_metadata WHERE key='hidden_text_backfill_cursor'`).Scan(&cursors))
	assert.Zero(t, cursors)
}
