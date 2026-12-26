//go:build cgo

package duckdbutil

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/duckdb/duckdb-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func openExecTestDB(t *testing.T, memoryLimit string) *sql.DB {
	t.Helper()
	policy := BuilderPolicyWithOverrides(t.TempDir(), BuilderOverrides{MemoryLimit: memoryLimit, MaxTempDirectorySize: "1MB"})
	db, err := Open(t.Context(), policy)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	return db
}

// forEachRunner runs test with a DB and with a Tx.
func forEachRunner(t *testing.T, memoryLimit string, test func(*testing.T, execer)) {
	t.Helper()
	t.Run("database", func(t *testing.T) {
		db := openExecTestDB(t, memoryLimit)
		test(t, DB{db})
	})
	t.Run("transaction", func(t *testing.T) {
		db := openExecTestDB(t, memoryLimit)
		// The test context ends before cleanup, which would roll back first.
		tx, err := BeginTx(context.WithoutCancel(t.Context()), db)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, tx.Rollback()) })
		test(t, tx)
	})
}

func TestExecReportsChangedRowsAndRunsEveryStatement(t *testing.T) {
	forEachRunner(t, "", func(t *testing.T, runner execer) {
		t.Helper()
		_, err := runner.ExecContext(t.Context(), "CREATE TABLE a (n INTEGER); INSERT INTO a VALUES (1), (2)")
		require.NoError(t, err)
		for _, insert := range []struct {
			query string
			args  []any
		}{{"INSERT INTO a SELECT n + 2 FROM a", nil}, {"INSERT INTO a VALUES (?), (?)", []any{5, 6}}} {
			result, err := runner.ExecContext(t.Context(), insert.query, insert.args...)
			require.NoError(t, err)
			changed, err := result.RowsAffected()
			require.NoError(t, err)
			assert.Equal(t, int64(2), changed, insert.query)
		}
		var total int
		require.NoError(t, runner.QueryRowContext(t.Context(), "SELECT SUM(n)::INTEGER FROM a").Scan(&total))
		assert.Equal(t, 21, total)
	})
}

func TestExecKeepsDuckDBErrorType(t *testing.T) {
	forEachRunner(t, "4MB", func(t *testing.T, runner execer) {
		t.Helper()
		_, err := runner.ExecContext(t.Context(), "CREATE TEMP TABLE big AS SELECT random() AS n FROM range(20000000)")
		require.Error(t, err)
		assert.True(t, IsOutOfMemory(err), "%v", err)
	})
	_, err := DB{openExecTestDB(t, "")}.ExecContext(t.Context(), "SELECT missing")
	var duckErr *duckdb.Error
	require.ErrorAs(t, err, &duckErr)
	assert.Equal(t, duckdb.ErrorTypeBinder, duckErr.Type)
}

// cancelFunc is a SQL function that cancels the statement that calls it.
type cancelFunc struct {
	cancel  context.CancelFunc
	integer duckdb.TypeInfo
}

func (f cancelFunc) Config() duckdb.ScalarFuncConfig {
	return duckdb.ScalarFuncConfig{InputTypeInfos: []duckdb.TypeInfo{f.integer}, ResultTypeInfo: f.integer, Volatile: true}
}

func (f cancelFunc) Executor() duckdb.ScalarFuncExecutor {
	return duckdb.ScalarFuncExecutor{RowExecutor: func(values []driver.Value) (any, error) {
		f.cancel()
		return values[0], nil
	}}
}

func TestExecStopsWhenCanceledAndLeavesTheConnectionUsable(t *testing.T) {
	db := openExecTestDB(t, "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	integer, err := duckdb.NewTypeInfo(duckdb.TYPE_BIGINT)
	require.NoError(t, err)
	require.NoError(t, duckdb.RegisterScalarUDF(conn, "cancel_statement", cancelFunc{cancel, integer}))
	require.NoError(t, conn.Close())

	// Without the interrupt, this statement would run for hours.
	_, err = DB{db}.ExecContext(ctx, "CREATE TABLE endless AS SELECT SUM(cancel_statement(1) + a.range * b.range) FROM range(10000000) a, range(10000000) b")
	require.ErrorIs(t, err, context.Canceled)

	var one int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT 1").Scan(&one))
	_, err = DB{db}.ExecContext(t.Context(), "CREATE TABLE after_cancel (n INTEGER)")
	require.NoError(t, err)
}

func TestCanceledTxRunsNothingMore(t *testing.T) {
	db := openExecTestDB(t, "")
	ctx, cancel := context.WithCancel(t.Context())
	tx, err := BeginTx(ctx, db)
	require.NoError(t, err)
	// Race a statement with cancellation while holding the connection.
	outcome := make(chan error, 1)
	require.NoError(t, tx.conn.Raw(func(any) error {
		go func() {
			_, err := tx.ExecContext(t.Context(), "CREATE TABLE outside (n INTEGER)")
			outcome <- err
		}()
		cancel()
		return nil
	}))
	// Automatic rollback can close the connection before the statement acquires
	// it. Both errors mean that the canceled transaction ran nothing more.
	err = <-outcome
	if !errors.Is(err, sql.ErrConnDone) {
		require.ErrorIs(t, err, sql.ErrTxDone)
	}
	// database/sql may have rolled the transaction back already.
	if err := tx.Rollback(); err != nil {
		require.ErrorIs(t, err, sql.ErrTxDone)
	}

	var tables int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM duckdb_tables()").Scan(&tables))
	assert.Zero(t, tables)
}

func TestRolledBackTxFreesTheConnectionAndRunsNothingMore(t *testing.T) {
	db := openExecTestDB(t, "")
	tx, err := BeginTx(t.Context(), db)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), "CREATE TABLE undone (n INTEGER)")
	require.NoError(t, err)
	// A statement that waits for the connection while Rollback runs either ends
	// first and is undone, or does not run.
	outcome, rolledBack := make(chan error, 1), make(chan error, 1)
	require.NoError(t, tx.conn.Raw(func(any) error {
		go func() {
			_, err := tx.ExecContext(t.Context(), "CREATE TABLE concurrent (n INTEGER)")
			outcome <- err
		}()
		go func() { rolledBack <- tx.Rollback() }()
		return nil
	}))
	require.NoError(t, <-rolledBack)
	<-outcome
	_, err = tx.ExecContext(t.Context(), "CREATE TABLE outside (n INTEGER)")
	require.ErrorIs(t, err, sql.ErrConnDone)

	// The pool has one connection, so this waits unless Rollback returned it.
	var tables int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM duckdb_tables()").Scan(&tables))
	assert.Zero(t, tables)
}
