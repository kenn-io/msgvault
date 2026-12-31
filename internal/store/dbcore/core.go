package dbcore

import (
	"context"
	"database/sql"

	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// Querier runs portable `?` statements on a connection or inside a transaction.
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sqltrace.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Scanner is one row from QueryRowContext or a Rows cursor.
type Scanner interface {
	Scan(dest ...any) error
}

// Tx is a write transaction that Core opened.
type Tx interface {
	Querier

	// LockIdentityMutation serializes this transaction with changes to
	// participant links and people. Take it after CardDAV account and book locks.
	LockIdentityMutation(ctx context.Context) error
	// LockProfileIdentityKey serializes access even when the key has no row yet.
	LockProfileIdentityKey(ctx context.Context, namespace string, parts ...any) error
}

// RollbackUnlessDone is deferred by the transaction owner immediately after
// begin. Both sql.Tx and the store's manual transactions ignore rollback after
// commit or an explicit rollback. A panic still propagates to the caller.
func RollbackUnlessDone(tx interface{ Rollback() error }) {
	_ = tx.Rollback()
}

// Core lets a repository package own transactions on the archive database
// without importing the Store that opened it. The Store supplies the
// implementation, so these transactions keep its statement logging, sync-run
// fence and retry policy.
type Core interface {
	Querier

	// DB is the raw pool, for reads that must not join a caller's snapshot.
	DB() *sql.DB
	Rebind(query string) string
	IsPostgreSQL() bool
	IsConflictError(err error) bool
	IsBusyError(err error) bool
	// SQL fragments for this database.
	JSONBindExpr() string
	Now() string
	SelectForUpdate() string

	// Write commits fn in one transaction. It repeats the whole transaction
	// when the database reports lock contention, so fn must not have effects
	// outside it.
	Write(ctx context.Context, operation string, fn func(Tx) error) error
	// Maintenance runs once, with the statement timeout lifted for this transaction.
	Maintenance(ctx context.Context, fn func(Tx) error) error
	// ReadSnapshot gives fn one stable read-only view, joining ctx's snapshot
	// if it already has one.
	ReadSnapshot(ctx context.Context, fn func(Querier) error) error
	// RetryBusy repeats a single statement under the same contention policy.
	RetryBusy(ctx context.Context, operation string, attempt func() error) error
}

// BytewiseCollation orders text by its bytes on both databases, whatever the
// archive's own collation is.
func BytewiseCollation(postgres bool) string {
	if postgres {
		return ` COLLATE "C"`
	}
	return ` COLLATE BINARY`
}

// QueryIDs appends the single integer column of each result row to ids.
func QueryIDs(ctx context.Context, q Querier, ids []int64, query string, args ...any) ([]int64, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
