package duckdbutil

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
)

// DB runs statements that have no arguments in one step, so DuckDB plans each
// of them once. Other calls behave as on the embedded database.
type DB struct{ *sql.DB }

// ExecContext runs query, which can hold several statements.
func (db DB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if len(args) > 0 {
		return db.DB.ExecContext(ctx, query, args...)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return execOnce(ctx, conn, query, func() bool { return false })
}

// txRunner is what Tx offers of its transaction. It leaves out Commit, which
// would keep the connection of Tx reserved.
type txRunner interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Tx is a transaction that runs statements as DB does. It can only be rolled
// back.
type Tx struct {
	txRunner

	tx   *sql.Tx
	conn *sql.Conn
	// canceled closes when the context of BeginTx ends. database/sql then rolls
	// the transaction back, and the connection must run nothing more for it.
	canceled <-chan struct{}
	// rolledBack is set before Rollback starts, for a concurrent ExecContext.
	rolledBack atomic.Bool
}

// BeginTx starts a transaction on db.
func BeginTx(ctx context.Context, db *sql.DB) (*Tx, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("open transaction connection: %w", err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return &Tx{txRunner: tx, tx: tx, conn: conn, canceled: ctx.Done()}, nil
}

// ExecContext runs query, which can hold several statements.
func (tx *Tx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if len(args) > 0 {
		return tx.tx.ExecContext(ctx, query, args...)
	}
	return execOnce(ctx, tx.conn, query, tx.ended)
}

func (tx *Tx) ended() bool {
	select {
	case <-tx.canceled:
		return true
	default:
		return tx.rolledBack.Load()
	}
}

// Rollback ends the transaction and returns its connection to the pool.
func (tx *Tx) Rollback() error {
	tx.rolledBack.Store(true)
	return errors.Join(tx.tx.Rollback(), tx.conn.Close())
}
