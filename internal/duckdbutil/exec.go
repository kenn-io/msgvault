package duckdbutil

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	return execOnce(ctx, conn, query)
}

// Tx is a transaction that runs statements as DB does.
type Tx struct {
	*sql.Tx

	conn *sql.Conn
	// canceled closes when the context of BeginTx ends. database/sql then rolls
	// the transaction back, and the connection must run nothing more for it.
	canceled <-chan struct{}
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
	return &Tx{tx, conn, ctx.Done()}, nil
}

// ExecContext runs query, which can hold several statements.
func (tx *Tx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if len(args) > 0 {
		return tx.Tx.ExecContext(ctx, query, args...)
	}
	select {
	case <-tx.canceled:
		return nil, sql.ErrTxDone
	default:
		return execOnce(ctx, tx.conn, query)
	}
}

// Rollback ends the transaction and returns its connection to the pool.
func (tx *Tx) Rollback() error {
	return errors.Join(tx.Tx.Rollback(), tx.conn.Close())
}
