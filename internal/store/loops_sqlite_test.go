//go:build cgo

package store_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestLoopEvidenceWriteDurability(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite connection settings")
	f := storetest.New(t)
	id := f.CreateMessage("question")
	db := f.Store.DB()
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(2)
	ctx := t.Context()
	checkPool := func(setFull bool) {
		t.Helper()
		for range 2 {
			conn, err := db.Conn(ctx)
			require.NoError(t, err)
			defer func() { require.NoError(t, conn.Close()) }()
			if setFull {
				_, err = conn.ExecContext(ctx, "PRAGMA synchronous = FULL")
				require.NoError(t, err)
			}
			var setting int
			require.NoError(t, conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&setting))
			require.Equal(t, 2, setting)
		}
	}
	checkPool(true)
	// Observe the actual writes: FULL would force a WAL flush per commit.
	for _, op := range []string{"INSERT", "UPDATE"} {
		_, err := db.ExecContext(ctx, `CREATE TRIGGER check_sync_`+op+` BEFORE `+op+` ON loop_message_evidence
			WHEN (SELECT synchronous FROM pragma_synchronous) <> 1
			BEGIN SELECT RAISE(ABORT, 'expected NORMAL'); END`)
		require.NoError(t, err)
	}
	_, token, _, err := f.Store.LoopMessageEvidenceContext(ctx, id, 1)
	require.NoError(t, err)
	require.NotEmpty(t, token)
	checkPool(false)
	save := func(ctx context.Context) error {
		return f.Store.SaveLoopMessageEvidenceContext(ctx, id, 1, token, store.LoopMessageEvidence{Asks: true})
	}
	require.NoError(t, save(ctx))
	checkPool(false)

	// Cancel inside the write, after the connection has changed settings.
	writeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		sqliteConn, ok := sqliteutil.SQLiteConnection(raw)
		require.True(t, ok, "unexpected SQLite connection type %T", raw)
		return sqliteConn.RegisterFunc("cancel_write", func() int {
			cancel()
			return 0
		}, false)
	}))
	_, err = conn.ExecContext(ctx, `CREATE TEMP TRIGGER interrupt_save BEFORE UPDATE ON loop_message_evidence
		BEGIN SELECT cancel_write(); SELECT RAISE(ABORT, 'canceled'); END`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	require.Error(t, save(writeCtx))
	require.ErrorIs(t, writeCtx.Err(), context.Canceled)
	checkPool(false)
}
