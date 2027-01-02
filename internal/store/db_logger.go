package store

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// loggedDB wraps *sql.DB and emits slog records for every query
// it executes. It embeds *sql.DB so store methods continue to
// compile against the sql.DB method surface — the Query/Exec
// overrides below shadow the embedded ones.
//
// loggedDB also owns the dialect's placeholder-rebind step: every
// SQL string passed to Query/Exec/QueryRow is run through rebind
// before reaching the driver. Call sites in the store package can
// emit portable `?` placeholders and get the correct `$N` form on
// PostgreSQL without any per-call wrapping.
type loggedDB struct {
	*sql.DB

	rebind func(string) string
	// postgres makes every bound text value storable by PostgreSQL.
	postgres bool
}

func newLoggedDB(db *sql.DB, rebind func(string) string) *loggedDB {
	if rebind == nil {
		rebind = identityRebind
	}
	return &loggedDB{DB: db, rebind: rebind}
}

func newPostgresLoggedDB(db *sql.DB, rebind func(string) string) *loggedDB {
	return &loggedDB{DB: db, rebind: rebind, postgres: true}
}

func identityRebind(q string) string { return q }

// Query logs the statement and delegates to the
// embedded sql.DB. Uses a background context to match the
// sql.DB.Query semantics.
func (d *loggedDB) Query(
	query string, args ...any,
) (*sqltrace.Rows, error) {
	return d.QueryContext(context.Background(), query, args...)
}

// QueryContext returns a *sqltrace.Rows whose Close emits the
// real wall-clock duration of prepare + scan. The immediate
// post-Query log line is emitted only on error, because the
// success-case duration that matters is the one measured at
// Close — most queries return *sql.Rows in microseconds and
// then spend their real time inside rows.Next.
func (d *loggedDB) QueryContext(
	ctx context.Context, query string, args ...any,
) (*sqltrace.Rows, error) {
	query, args = dbcore.Bind(query, args, d.rebind, d.postgres)
	return sqltrace.Query(ctx, ReadDBContext(ctx, d.DB), query, args...)
}

// QueryRow logs and delegates. sql.Row does not expose its error
// until Scan, so we can only record issue time + duration here.
func (d *loggedDB) QueryRow(
	query string, args ...any,
) *sql.Row {
	return d.QueryRowContext(context.Background(), query, args...)
}

// QueryRowContext logs and delegates.
func (d *loggedDB) QueryRowContext(
	ctx context.Context, query string, args ...any,
) (result *sql.Row) {
	query, args = dbcore.Bind(query, args, d.rebind, d.postgres)
	start := time.Now()
	row := ReadDBContext(ctx, d.DB).QueryRowContext(ctx, query, args...)
	// Scan is the only way to close a Row. If logging panics before
	// handoff, the caller cannot release the connection.
	defer func() {
		if result == nil {
			_ = row.Scan()
		}
	}()
	sqltrace.FromContext(ctx).Statement("queryrow", query, args, nil, time.Since(start))
	return row
}

// Exec logs and delegates.
func (d *loggedDB) Exec(
	query string, args ...any,
) (sql.Result, error) {
	return d.ExecContext(context.Background(), query, args...)
}

// ExecContext logs and delegates. Records rows affected when
// available so write sizes show up in the log.
func (d *loggedDB) ExecContext(
	ctx context.Context, query string, args ...any,
) (sql.Result, error) {
	query, args = dbcore.Bind(query, args, d.rebind, d.postgres)
	start := time.Now()
	var executor contextQuerier = d.DB
	if tx := writableSnapshot(ctx, d.DB); tx != nil {
		executor = tx.callerTransaction()
	}
	res, err := executor.ExecContext(ctx, query, args...)
	elapsed := time.Since(start)
	rowsAffected := int64(-1)
	if err == nil && res != nil {
		if n, rerr := res.RowsAffected(); rerr == nil {
			rowsAffected = n
		}
	}
	sqltrace.FromContext(ctx).Statement("exec", query, args, err, elapsed,
		slog.Int64("rows_affected", rowsAffected),
	)
	return res, err
}

// Begin returns a *loggedTx that inherits the rebind function, so
// statements issued inside the transaction are also rebound before
// reaching the driver. Wrapping Begin (not just Exec/Query) is what
// keeps the auto-rebind promise intact across transactional code.
func (d *loggedDB) Begin() (*loggedTx, error) {
	return d.BeginTx(context.Background(), nil)
}

// BeginTx matches the sql.DB signature but returns *loggedTx.
func (d *loggedDB) BeginTx(
	ctx context.Context, opts *sql.TxOptions,
) (*loggedTx, error) {
	tx, err := d.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &loggedTx{Tx: tx, rebind: d.rebind, postgres: d.postgres, ctx: ctx}, nil
}

// BeginManualTx pins a connection for SQLite BEGIN IMMEDIATE or PostgreSQL
// callers that pipeline statements via pgx.Batch.
func (d *loggedDB) BeginManualTx(ctx context.Context, begin string) (*loggedTx, error) {
	conn, err := d.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, begin); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &loggedTx{
		manualConn:     conn,
		ownsManualConn: true,
		rebind:         d.rebind,
		postgres:       d.postgres,
		ctx:            ctx,
	}, nil
}

// loggedTx mirrors loggedDB for *sql.Tx: it embeds the raw
// transaction and rebinds every query before dispatching. Store
// code that previously took *sql.Tx takes *loggedTx instead.
type loggedTx struct {
	*sql.Tx

	// manualConn is set only for a genuine manual-BEGIN transaction. When
	// ownsManualConn is true, Commit and Rollback finalize and close it.
	manualConn     *sql.Conn
	ownsManualConn bool

	rebind   func(string) string
	postgres bool
	// ctx is the context BeginTx received; Commit does its own database work
	// under it.
	ctx context.Context
	// attribution records the locks withAttributionTxContext took before the
	// sync fence; nil for every other transaction.
	attribution *attributionLockState
	// evidenceErasePending records whether deleted-message evidence erasure was
	// still pending before this transaction opened its snapshot.
	evidenceErasePending bool
	// accountCatalogChanged is set when this transaction wrote account
	// attribution; Commit then bumps the catalog revision once.
	accountCatalogChanged bool

	// Set only after this transaction successfully fences a running sync run.
	syncGenerationFenced bool

	// conversationPolicyShared is set when this transaction holds the shared or
	// exclusive conversation policy fence until it ends, so nested writes reuse it.
	conversationPolicyShared bool
	// conversationPolicyExclusive is set when this transaction holds the
	// exclusive conversation policy fence and exclusive identity lock.
	conversationPolicyExclusive bool
	// insertedMessages counts newly inserted message rows within this
	// transaction so post-commit ingest maintenance can refresh SQLite
	// planner statistics once the table grows substantially.
	insertedMessages int
}

// callerTransaction never opens a connection or changes transaction ownership.
func (t *loggedTx) callerTransaction() ConversationPolicyTx {
	if t.manualConn != nil {
		return t.manualConn
	}
	return t.Tx
}

// Rollback aborts the transaction and releases any owned manual connection.
func (t *loggedTx) Rollback() error {
	if t.manualConn != nil {
		if !t.ownsManualConn {
			return nil
		}
		t.ownsManualConn = false
		_, rbErr := t.manualConn.ExecContext(context.WithoutCancel(t.ctx), "ROLLBACK")
		closeErr := t.manualConn.Close()
		return errors.Join(rbErr, closeErr)
	}
	return t.Tx.Rollback()
}

// withPGXConn exposes the underlying *pgx.Conn for a manual PostgreSQL
// transaction so callers can send pipelined pgx.Batch requests on it.
func (t *loggedTx) withPGXConn(fn func(*pgx.Conn) error) error {
	if t.manualConn == nil {
		return errors.New("pgx pipeline requires manual connection")
	}
	return t.manualConn.Raw(func(driverConn any) error {
		sc, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return errors.New("expected pgx stdlib connection")
		}
		return fn(sc.Conn())
	})
}

// Exec rebinds before delegating. Transaction-scoped queries are
// not individually logged — the per-tx duration from Store.withTx
// gives enough signal.
func (t *loggedTx) Exec(
	query string, args ...any,
) (sql.Result, error) {
	return t.ExecContext(context.Background(), query, args...)
}

// ExecContext rebinds before delegating.
func (t *loggedTx) ExecContext(
	ctx context.Context, query string, args ...any,
) (sql.Result, error) {
	query, args = dbcore.Bind(query, args, t.rebind, t.postgres)
	return t.callerTransaction().ExecContext(ctx, query, args...)
}

// Query rebinds and returns *sqltrace.Rows so transactional
// queries also get accurate scan-close timing. The wrapper
// only logs on Close; if Query itself fails we surface the
// error without a wrapper since there are no rows to scan.
func (t *loggedTx) Query(
	query string, args ...any,
) (*sqltrace.Rows, error) {
	return t.QueryContext(context.Background(), query, args...)
}

// QueryContext rebinds and returns *sqltrace.Rows.
func (t *loggedTx) QueryContext(
	ctx context.Context, query string, args ...any,
) (*sqltrace.Rows, error) {
	query, args = dbcore.Bind(query, args, t.rebind, t.postgres)
	return sqltrace.Query(ctx, t.callerTransaction(), query, args...)
}

// QueryRow rebinds before delegating.
func (t *loggedTx) QueryRow(
	query string, args ...any,
) *sql.Row {
	return t.QueryRowContext(context.Background(), query, args...)
}

// QueryRowContext rebinds before delegating.
func (t *loggedTx) QueryRowContext(
	ctx context.Context, query string, args ...any,
) *sql.Row {
	query, args = dbcore.Bind(query, args, t.rebind, t.postgres)
	return t.callerTransaction().QueryRowContext(ctx, query, args...)
}
