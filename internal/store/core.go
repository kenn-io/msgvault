package store

import (
	"context"
	"database/sql"

	"go.kenn.io/msgvault/internal/store/dbcore"
)

// Core exposes this Store's connection and transaction rules to repository
// packages. A sync-scoped view returns a Core with the same scope.
func (s *Store) Core() dbcore.Core {
	return storeCore{loggedDB: s.db, store: s}
}

type storeCore struct {
	*loggedDB

	store *Store
}

type storeCoreTx struct {
	*loggedTx

	store *Store
}

func (c storeCore) DB() *sql.DB                    { return c.store.DB() }
func (c storeCore) Rebind(query string) string     { return c.store.Rebind(query) }
func (c storeCore) IsPostgreSQL() bool             { return c.store.IsPostgreSQL() }
func (c storeCore) IsConflictError(err error) bool { return c.store.dialect.IsConflictError(err) }
func (c storeCore) IsBusyError(err error) bool     { return c.store.dialect.IsBusyError(err) }
func (c storeCore) Now() string                    { return c.store.dialect.Now() }
func (c storeCore) SelectForUpdate() string        { return c.store.dialect.SelectForUpdate() }

func (c storeCore) Write(ctx context.Context, operation string, fn func(dbcore.Tx) error) error {
	return c.RetryBusy(ctx, operation, func() error {
		return c.store.withTxContext(ctx, func(tx *loggedTx) error {
			return fn(storeCoreTx{loggedTx: tx, store: c.store})
		})
	})
}

func (c storeCore) Maintenance(ctx context.Context, fn func(dbcore.Tx) error) error {
	return c.store.runMaintenance(ctx, func(_ context.Context, tx *loggedTx) error {
		return fn(storeCoreTx{loggedTx: tx, store: c.store})
	})
}

func (c storeCore) ReadSnapshot(ctx context.Context, fn func(dbcore.Querier) error) error {
	return c.store.withReadSnapshotContext(ctx, func(tx *loggedTx) error { return fn(tx) })
}

func (c storeCore) RetryBusy(ctx context.Context, operation string, attempt func() error) error {
	return retryBusyWriteErr(ctx, c.store, operation, attempt)
}

func (t storeCoreTx) LockIdentityMutation(ctx context.Context) error {
	return t.store.lockIdentityMutationTxContext(ctx, t.loggedTx)
}

func (c storeCore) JSONBindExpr() string { return c.store.dialect.JSONBindExpr() }

func (t storeCoreTx) LockProfileIdentityKey(ctx context.Context, namespace string, parts ...any) error {
	return t.store.lockProfileIdentityKeyTxContext(ctx, t.loggedTx, namespace, parts...)
}

// RetryContended repeats the operation on a busy database or a conflicting write.
func (s *Store) RetryContended(ctx context.Context, operation string, attempt func() error) error {
	return retryContendedWriteErr(ctx, s, operation, attempt)
}
