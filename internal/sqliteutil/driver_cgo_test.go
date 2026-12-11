//go:build cgo

package sqliteutil

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDriverSetsJournalSizeLimit(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "archive.db")
	db, err := sql.Open(DriverName(), dbPath+"?_journal_mode=WAL")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(3)

	// Hold three pooled connections at once so ConnectHook must configure each one.
	conns := make([]*sql.Conn, 3)
	for i := range conns {
		conn, connErr := db.Conn(t.Context())
		require.NoError(t, connErr)
		conns[i] = conn
		var limit int64
		require.NoError(t, conn.QueryRowContext(t.Context(), "PRAGMA journal_size_limit").Scan(&limit))
		assert.Equal(t, DefaultJournalSizeLimit, limit, "connection %d must inherit journal_size_limit", i)
	}
	for _, conn := range conns {
		require.NoError(t, conn.Close())
	}

	// Read-only query_only opens use the same driver and must still succeed.
	roDSN, _, err := QueryOnlyDSN(dbPath)
	require.NoError(t, err)
	roDB, err := sql.Open(DriverName(), roDSN)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, roDB.Close()) })
	var roLimit int64
	require.NoError(t, roDB.QueryRowContext(t.Context(), "PRAGMA journal_size_limit").Scan(&roLimit))
	assert.Equal(t, DefaultJournalSizeLimit, roLimit)
}
