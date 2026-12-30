package store

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/testutil/logtest"
)

// openLoggedMem opens an in-memory sqlite DB wrapped by loggedDB.
func openLoggedMem(t *testing.T) *loggedDB {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err, "open mem db")
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(
		t.Context(),
		"CREATE TABLE t(id INTEGER PRIMARY KEY, val TEXT)",
	)
	require.NoError(t, err, "create table")
	return newLoggedDB(db, nil)
}

// TestLoggedDB_RequestIDFromContext proves the request id stashed via
// sqltrace.WithRequestID flows through loggedDB into the emitted log line, so a slow or
// failing query can be correlated with the API request that issued it.
func TestLoggedDB_RequestIDFromContext(t *testing.T) {
	sqltrace.Configure(sqltrace.Options{FullTrace: true})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })

	buf := logtest.Capture(t)
	db := openLoggedMem(t)

	ctx := sqltrace.WithRequestID(t.Context(), "msgvault-99")
	rows, err := db.QueryContext(ctx, "SELECT id FROM t")
	require.NoError(t, err, "query")
	for rows.Next() {
	}
	require.NoError(t, rows.Close(), "close")

	rec := findLogLine(t, buf)
	assert.Equal(t, "msgvault-99", rec["request_id"],
		"log line must carry the context request id")
}

func TestLoggedDB_ExecLogsStatement(t *testing.T) {
	assert := assert.New(t)
	// Force full trace so every exec shows up at INFO.
	sqltrace.Configure(sqltrace.Options{FullTrace: true})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })

	buf := logtest.Capture(t)
	db := openLoggedMem(t)

	res, err := db.Exec(
		"INSERT INTO t (val) VALUES (?)", "hello",
	)
	require.NoError(t, err, "exec")
	n, _ := res.RowsAffected()
	assert.Equal(int64(1), n, "rows_affected")

	// Find the sql line in the captured output.
	rec := findLogLine(t, buf)
	assert.Equal("exec", rec["kind"], "kind")
	assert.Contains(rec["stmt"], "INSERT INTO t", "stmt")
	assert.InDelta(float64(1), rec["rows_affected"], 1e-9, "rows_affected")
	assert.InDelta(float64(1), rec["nargs"], 1e-9, "nargs")
}

func TestLoggedDB_OperationTrace(t *testing.T) {
	daemon := logtest.Capture(t)
	var stream bytes.Buffer
	ctx := sqltrace.WithLogger(t.Context(), slog.New(slog.NewTextHandler(&stream, nil)), sqltrace.Options{SlowMs: 5})
	sqltrace.FromContext(ctx).Statement("exec", "SELECT 1", nil, nil, 10*time.Millisecond)
	assert.Contains(t, stream.String(), "sql slow")
	assert.Empty(t, daemon.String())
	sqltrace.FromContext(t.Context()).Statement("exec", "SELECT 2", nil, nil, time.Second)
	assert.Contains(t, daemon.String(), "SELECT 2")
	assert.NotContains(t, stream.String(), "SELECT 2")
}

func TestLogStmt_SlowQueryLogsAtInfo(t *testing.T) {
	assert := assert.New(t)
	// Drive the emitter directly with a synthetic elapsed time
	// to avoid flakiness from "actually make a query slow".
	sqltrace.Configure(sqltrace.Options{SlowMs: 50})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })

	buf := logtest.Capture(t)
	sqltrace.FromContext(sqltrace.WithRequestID(t.Context(), "msgvault-42")).Statement(
		"exec", "INSERT INTO t VALUES (?)", []any{"v"},
		nil, 100*time.Millisecond,
	)

	rec := findLogLineByMsg(t, buf, "sql slow")
	require.NotNil(t, rec, "no sql slow line found; buf=%s", buf.String())
	assert.Equal("INFO", rec["level"],
		"a statement just over the threshold is a diagnostic, not a warning")
	assert.InDelta(float64(100), rec["duration_ms"], 1e-9, "duration_ms")
	assert.Equal("msgvault-42", rec["request_id"],
		"slow line must carry the issuing request id")
}

func TestLogStmt_VerySlowQueryPromotedToWarn(t *testing.T) {
	assert := assert.New(t)
	sqltrace.Configure(sqltrace.Options{SlowMs: 50})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })

	buf := logtest.Capture(t)
	sqltrace.FromContext(sqltrace.WithRequestID(t.Context(), "msgvault-42")).Statement(
		"exec", "INSERT INTO t VALUES (?)", []any{"v"},
		nil, 500*time.Millisecond, // 10x the 50ms threshold
	)

	rec := findLogLineByMsg(t, buf, "sql slow")
	require.NotNil(t, rec, "no sql slow line found; buf=%s", buf.String())
	assert.Equal("WARN", rec["level"], "10x the threshold escalates to Warn")
	assert.InDelta(float64(500), rec["duration_ms"], 1e-9, "duration_ms")
}

func TestLoggedDB_ErrorAlwaysLogged(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	sqltrace.Configure(sqltrace.Options{})
	buf := logtest.Capture(t)
	db := openLoggedMem(t)

	_, err := db.ExecContext(
		t.Context(), "INSERT INTO no_such_table VALUES (1)",
	)
	require.Error(err, "expected exec error")

	rec := findLogLineByMsg(t, buf, "sql error")
	require.NotNil(rec, "no sql error line; buf=%s", buf.String())
	assert.Equal("WARN", rec["level"], "level")
	_, ok := rec["error"]
	assert.True(ok, "error attr missing: %v", rec)
}

func TestLoggedDB_QueryRowLogsButNoError(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	sqltrace.Configure(sqltrace.Options{FullTrace: true})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })

	buf := logtest.Capture(t)
	db := openLoggedMem(t)

	_, err := db.Exec(
		"INSERT INTO t (val) VALUES ('row')",
	)
	require.NoError(err, "seed")
	var got string
	require.NoError(db.QueryRow(
		"SELECT val FROM t WHERE id = ?", 1,
	).Scan(&got), "queryrow")
	assert.Equal("row", got, "got")

	// Expect to see both an exec line and a queryrow line.
	seen := map[string]bool{}
	for _, rec := range logtest.Decode(t, buf) {
		if kind, ok := rec["kind"].(string); ok {
			seen[kind] = true
		}
	}
	assert.True(seen["exec"] && seen["queryrow"], "missing kinds; seen=%v", seen)
}

// TestLoggedRows_LogsAtClose verifies that the timing log line
// for a streaming Query is emitted on Close, not at QueryContext
// return. This is the behaviour change that gives streaming queries
// honest duration_ms numbers.
func TestLoggedRows_LogsAtClose(t *testing.T) {
	require := require.New(t)
	sqltrace.Configure(sqltrace.Options{FullTrace: true})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })

	buf := logtest.Capture(t)
	db := openLoggedMem(t)
	_, err := db.Exec(
		"INSERT INTO t (val) VALUES ('a'), ('b'), ('c')",
	)
	require.NoError(err, "seed")
	// Reset buffer so we only see the post-Query log line(s).
	buf.Reset()

	rows, err := db.Query("SELECT val FROM t ORDER BY id")
	require.NoError(err, "query")
	require.Nil(findLogLineByMsg(t, buf, "sql"),
		"query log emitted before Close; want only at Close. buf=%s", buf.String())

	for rows.Next() {
		var v string
		require.NoError(rows.Scan(&v), "scan")
	}
	require.NoError(rows.Err(), "rows.Err")
	require.NoError(rows.Close(), "close")

	rec := findLogLine(t, buf)
	assert.Equal(t, "query", rec["kind"], "kind")
}

// TestLoggedRows_CloseIdempotent verifies that double-Close
// (e.g. an early-return defer plus an explicit close) does not
// emit two log lines.
func TestLoggedRows_CloseIdempotent(t *testing.T) {
	sqltrace.Configure(sqltrace.Options{FullTrace: true})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })

	buf := logtest.Capture(t)
	db := openLoggedMem(t)
	rows, err := db.Query("SELECT 1")
	require.NoError(t, err, "query")
	for rows.Next() {
		var n int
		_ = rows.Scan(&n)
	}
	_ = rows.Close()
	_ = rows.Close()

	count := 0
	for _, rec := range logtest.Decode(t, buf) {
		if rec["msg"] == "sql" && rec["kind"] == "query" {
			count++
		}
	}
	assert.Equal(t, 1, count, "query log lines")
}

// TestLoggedRows_QueryErrorLogsImmediately verifies that an
// error returned from db.Query (e.g. bad SQL, no such table)
// is logged at the QueryContext call site, not deferred to a
// Close call that would never happen because no rows handle
// is returned.
func TestLoggedRows_QueryErrorLogsImmediately(t *testing.T) {
	sqltrace.Configure(sqltrace.Options{})
	buf := logtest.Capture(t)
	db := openLoggedMem(t)

	_, err := db.Query("SELECT * FROM no_such_table")
	require.Error(t, err, "expected query error")
	rec := findLogLineByMsg(t, buf, "sql error")
	require.NotNil(t, rec, "no sql error line; buf=%s", buf.String())
}

// TestLoggedRows_FinalizesAtEndOfScan verifies that duration_ms
// is captured when iteration ends (Next returns false), not when
// Close is eventually called. Most callers defer Close, so any
// time spent between the last row and the deferred Close (count
// queries, batchPopulate, unrelated work) would otherwise be
// charged to the streaming query. The end-of-Next finalizer
// keeps the timing honest.
func TestLoggedRows_FinalizesAtEndOfScan(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	// Keep this test about finalization timing, independent of whether a busy
	// CI host would classify the tiny query as slow.
	sqltrace.Configure(sqltrace.Options{FullTrace: true, SlowMs: 60_000})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })

	buf := logtest.Capture(t)
	db := openLoggedMem(t)
	_, err := db.Exec(
		"INSERT INTO t (val) VALUES ('a'), ('b'), ('c')",
	)
	require.NoError(err, "seed")
	buf.Reset()

	rows, err := db.Query("SELECT val FROM t ORDER BY id")
	require.NoError(err, "query")
	for rows.Next() {
		var v string
		require.NoError(rows.Scan(&v), "scan")
	}
	// The log line must be emitted by the time Next returns
	// false, before any deferred Close fires.
	rec := findLogLine(t, buf)
	assert.Equal("query", rec["kind"], "kind")
	durAtEndOfScan, ok := rec["duration_ms"].(float64)
	require.True(ok, "duration_ms is float64")

	// Close must not re-emit the log line or change the recorded duration.
	require.NoError(rows.Close(), "close")

	count := 0
	var lastDuration float64
	for _, r := range logtest.Decode(t, buf) {
		if r["msg"] == "sql" && r["kind"] == "query" {
			count++
			dur, ok := r["duration_ms"].(float64)
			require.True(ok, "duration_ms is float64")
			lastDuration = dur
		}
	}
	assert.Equal(1, count, "query log lines")
	// Equality proves Close does not re-record the duration after end-of-scan.
	assert.InDelta(durAtEndOfScan, lastDuration, 0, "duration_ms changed after Close")
}

// TestLoggedRows_EarlyExitFinalizesOnClose covers the path where
// the caller breaks out of the Next loop without exhausting rows.
// The finalizer must run from Close on that path so the log line
// is still emitted exactly once.
func TestLoggedRows_EarlyExitFinalizesOnClose(t *testing.T) {
	require := require.New(t)
	sqltrace.Configure(sqltrace.Options{FullTrace: true})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })

	buf := logtest.Capture(t)
	db := openLoggedMem(t)
	_, err := db.Exec(
		"INSERT INTO t (val) VALUES ('a'), ('b'), ('c')",
	)
	require.NoError(err, "seed")
	buf.Reset()

	rows, err := db.Query("SELECT val FROM t ORDER BY id")
	require.NoError(err, "query")
	// Read a single row and break — finalizer should not fire yet.
	require.True(rows.Next(), "expected at least one row")
	var v string
	require.NoError(rows.Scan(&v), "scan")
	require.Nil(findLogLineByMsg(t, buf, "sql"),
		"log line emitted before Close on early-exit path")
	require.NoError(rows.Close(), "close")
	rec := findLogLine(t, buf)
	assert.Equal(t, "query", rec["kind"], "kind")
}

// TestLoggedRows_IterationErrorSurfacedOnClose verifies that a
// context cancellation discovered during rows.Next() is logged
// as an error on Close, even when Rows.Close() itself returns
// nil. Without checking Rows.Err(), a cancelled scan would log
// as a successful query.
func TestLoggedRows_IterationErrorSurfacedOnClose(t *testing.T) {
	require := require.New(t)
	sqltrace.Configure(sqltrace.Options{})
	buf := logtest.Capture(t)
	db := openLoggedMem(t)
	_, err := db.Exec(
		"INSERT INTO t (val) VALUES ('a'), ('b'), ('c')",
	)
	require.NoError(err, "seed")
	buf.Reset()

	ctx, cancel := context.WithCancel(t.Context())
	rows, err := db.QueryContext(ctx, "SELECT val FROM t ORDER BY id")
	require.NoError(err, "query")
	// Cancel before iterating; Next() will see the cancellation
	// and stop, leaving the error on Rows.Err(), not Close().
	cancel()
	for rows.Next() {
	}
	_ = rows.Close()

	records := logtest.Decode(t, buf)
	require.Len(records, 1)
	assert.Equal(t, "DEBUG", records[0]["level"])
	assert.Equal(t, "sql benign error", records[0]["msg"])
	assert.Equal(t, context.Canceled.Error(), records[0]["error"])
}

// TestLogStmt_SlowQueryIncludesArgsShape verifies that a slow
// query attaches an "args_shape" attr describing each bound
// parameter's type and length, but never the raw value. Raw
// values can carry PII (addresses, subjects, tokens) and must
// not be persisted in logs by default.
func TestLogStmt_SlowQueryIncludesArgsShape(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	sqltrace.Configure(sqltrace.Options{SlowMs: 50})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })

	buf := logtest.Capture(t)
	sqltrace.FromContext(t.Context()).Statement(
		"query", "SELECT * FROM t WHERE id = ? AND src = ?",
		[]any{int64(42), "gmail"},
		nil, 100*time.Millisecond,
	)

	rec := findLogLineByMsg(t, buf, "sql slow")
	require.NotNil(rec, "no sql slow line; buf=%s", buf.String())
	gotShape, ok := rec["args_shape"].(string)
	require.True(ok, "args_shape attr missing or wrong type: %v", rec["args_shape"])
	// Type info present.
	assert.Contains(gotShape, "int64", "args_shape int64 type")
	assert.Contains(gotShape, "string(len=5)", "args_shape string length")
	// Raw values must not appear.
	assert.NotContains(gotShape, "42", "args_shape leaked numeric value")
	assert.NotContains(gotShape, "gmail", "args_shape leaked string value")
	// Legacy "args" attr must not be present.
	_, present := rec["args"]
	assert.False(present, "legacy args attr should not be set: %v", rec)
}

// TestLogStmt_FullTraceOmitsArgs verifies that --full-trace mode
// does not attach args or args_shape. nargs is enough at
// high-volume Info level.
func TestLogStmt_FullTraceOmitsArgs(t *testing.T) {
	sqltrace.Configure(sqltrace.Options{FullTrace: true})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })

	buf := logtest.Capture(t)
	sqltrace.FromContext(t.Context()).Statement(
		"query", "SELECT * FROM t WHERE id = ?",
		[]any{int64(42)},
		nil, 1*time.Millisecond,
	)

	rec := findLogLine(t, buf)
	_, present := rec["args"]
	assert.False(t, present, "args should not be present on info/full-trace lines: %v", rec)
	_, present = rec["args_shape"]
	assert.False(t, present, "args_shape should not be present on info/full-trace lines: %v", rec)
	assert.InDelta(t, float64(1), rec["nargs"], 1e-9, "nargs")
}

// ---- test helpers ----

// findLogLine returns the first record whose msg is exactly "sql".
func findLogLine(
	t *testing.T, buf *bytes.Buffer,
) map[string]any {
	t.Helper()
	const msg = "sql"
	for _, rec := range logtest.Decode(t, buf) {
		if rec["msg"] == msg {
			return rec
		}
	}
	require.FailNow(t, fmt.Sprintf("no log line with msg=%q; buf=%s", msg, buf.String()))
	return nil
}

// findLogLineByMsg is like findLogLine but returns nil rather
// than failing so callers can assert absence.
func findLogLineByMsg(
	t *testing.T, buf *bytes.Buffer, msg string,
) map[string]any {
	t.Helper()
	for _, rec := range logtest.Decode(t, buf) {
		if rec["msg"] == msg {
			return rec
		}
	}
	return nil
}

func TestCanceledStatementLogsAtDebug(t *testing.T) {
	buf := logtest.Capture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := openLoggedMem(t).ExecContext(ctx, "DELETE FROM t")
	require.ErrorIs(t, err, context.Canceled)
	records := logtest.Decode(t, buf)
	require.Len(t, records, 1)
	require.Equal(t, "DEBUG", records[0]["level"])
}

func TestFinishedRollbackDoesNotWarn(t *testing.T) {
	st := openTestStore(t)
	buf := logtest.Capture(t)
	err := st.withTxContext(t.Context(), func(tx *loggedTx) error {
		require.NoError(t, tx.Rollback())
		return context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, buf.String(), "sql tx rollback failed")
}
