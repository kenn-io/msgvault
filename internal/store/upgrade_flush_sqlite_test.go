//go:build cgo

package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPrepareSchemaForDaemonRollbackJournal(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite connection settings")
	ctx := t.Context()
	s, err := store.Open("file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "archive.db")) + "?_journal_mode=DELETE")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.InitSchemaContext(ctx))
	db := s.DB()
	var mode string
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode))
	require.Equal(t, "delete", mode)
	_, err = db.ExecContext(ctx, `UPDATE archive_metadata SET value = '73' WHERE key = 'schema_version';
		DELETE FROM applied_migrations WHERE name = 'drop_document_index_v1';
		CREATE TRIGGER check_upgrade BEFORE INSERT ON applied_migrations
		WHEN (SELECT synchronous FROM pragma_synchronous) <> 2
		BEGIN SELECT RAISE(ABORT, 'expected FULL'); END`)
	require.NoError(t, err)
	_, err = s.PrepareSchemaForDaemonContext(ctx)
	require.NoError(t, err)
	var applied bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM applied_migrations WHERE name = 'drop_document_index_v1')").Scan(&applied))
	require.True(t, applied)
}

func TestPrepareSchemaForDaemonSQLiteDurability(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite connection settings")
	ctx := t.Context()
	s, err := store.Open(filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.InitSchemaContext(ctx))
	db := s.DB()
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(2)
	eachConn := func(check func(*sql.Conn)) {
		t.Helper()
		for range 2 {
			conn, err := db.Conn(ctx)
			require.NoError(t, err)
			defer func() { require.NoError(t, conn.Close()) }()
			check(conn)
		}
	}
	checkFull := func(conn *sql.Conn) {
		t.Helper()
		var level int
		require.NoError(t, conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&level))
		require.Equal(t, 2, level)
	}
	reset := func() {
		t.Helper()
		_, err := db.ExecContext(ctx, "UPDATE archive_metadata SET value = ? WHERE key = 'schema_version'", store.SchemaVersion-1)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, "DELETE FROM applied_migrations WHERE name = 'drop_document_index_v1'")
		require.NoError(t, err)
	}

	reset()
	eachConn(checkFull)
	_, err = db.ExecContext(ctx, `CREATE TRIGGER check_upgrade BEFORE INSERT ON applied_migrations
		WHEN (SELECT synchronous FROM pragma_synchronous) <> 1
		BEGIN SELECT RAISE(ABORT, 'expected NORMAL'); END`)
	require.NoError(t, err)
	finish, err := s.PrepareSchemaForDaemonContext(ctx)
	require.NoError(t, err)
	require.NotNil(t, finish)
	eachConn(checkFull)
	var applied bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM applied_migrations WHERE name = 'drop_document_index_v1')").Scan(&applied))
	require.True(t, applied)

	_, err = db.ExecContext(ctx, `DROP TRIGGER check_upgrade;
		CREATE TRIGGER check_finish BEFORE INSERT ON archive_metadata
		WHEN NEW.key = 'schema_version' AND (SELECT synchronous FROM pragma_synchronous) <> 2
		BEGIN SELECT RAISE(ABORT, 'expected FULL'); END`)
	require.NoError(t, err)
	version, err := s.SchemaVersionContext(ctx)
	require.NoError(t, err)
	require.Equal(t, store.SchemaVersion-1, version)
	require.NoError(t, finish(ctx))
	version, err = s.SchemaVersionContext(ctx)
	require.NoError(t, err)
	require.Equal(t, store.SchemaVersion, version)

	reset()
	upgradeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// TEMP triggers and registered functions belong to one connection.
	eachConn(func(conn *sql.Conn) {
		require.NoError(t, conn.Raw(func(raw any) error {
			sqliteConn, ok := raw.(*sqlite3.SQLiteConn)
			require.True(t, ok, "unexpected SQLite connection type %T", raw)
			return sqliteConn.RegisterFunc("cancel_write", func() int {
				cancel()
				return 0
			}, false)
		}))
		_, err := conn.ExecContext(ctx, `CREATE TEMP TRIGGER interrupt_upgrade BEFORE INSERT ON applied_migrations
			BEGIN SELECT cancel_write(); SELECT RAISE(ABORT, 'canceled'); END`)
		require.NoError(t, err)
	})
	_, err = s.PrepareSchemaForDaemonContext(upgradeCtx)
	require.Error(t, err)
	require.ErrorIs(t, upgradeCtx.Err(), context.Canceled)
	eachConn(checkFull)
}
