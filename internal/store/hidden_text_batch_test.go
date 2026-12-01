package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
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
	sqliteConn, ok := conn.(*sqlite3.SQLiteConn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("unexpected SQLite connection type %T", conn)
	}
	return &hiddenTextCountingConn{SQLiteConn: sqliteConn, count: c.count}, nil
}

type hiddenTextCountingConn struct {
	*sqlite3.SQLiteConn

	count *atomic.Int64
}

func (c *hiddenTextCountingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.count.Add(1)
	rows, err := c.SQLiteConn.QueryContext(ctx, query, args)
	if err != nil {
		return nil, fmt.Errorf("query SQLite: %w", err)
	}
	return rows, nil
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
