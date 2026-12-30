package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"go.kenn.io/msgvault/internal/cliarchive"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.uber.org/fx"
)

// acquireDirectSQLiteWriteLock claims the cross-process write-owner lock on
// behalf of a direct (non-daemon) CLI writer using the local SQLite archive.
// PostgreSQL deployments do not use this local filesystem lock. On success it
// returns a release func that the caller must defer. When the SQLite archive is
// already owned it returns an actionable error instead of silently contending on
// the database file.
//
// The lock is taken non-blocking: a writer either claims the free SQLite
// archive immediately or is told who holds it. ctx bounds only the daemon
// lookup that names the current owner.
func acquireDirectSQLiteWriteLock(ctx context.Context, cfg *config.Config, state *invocation) (func(), error) {
	if cfg == nil {
		return nil, errors.New("nil config")
	}
	if isDaemonCLISubprocess() {
		return func() {}, nil
	}
	if store.IsPostgresURL(cfg.DatabaseDSN()) {
		return func() {}, nil
	}
	lock, err := cliarchive.TryAcquireWriteOwnerLock(cfg.Data.DataDir)
	if err != nil {
		if errors.As(err, &cliarchive.WriteOwnerLockHeldError{}) {
			return nil, archiveOwnedError(ctx, cfg.Data.DataDir)
		}
		return nil, err
	}
	return func() {
		if cerr := lock.Close(); cerr != nil {
			_, currentLogger := invocationConfigLogger(state)
			currentLogger.Warn("release write-owner lock", "error", cerr)
		}
	}, nil
}

// archiveOwnedError explains that the SQLite archive is owned by another
// msgvault process and how to proceed. When a local daemon is discoverable the
// message names it so the remedy ("msgvault daemon stop") is concrete.
func archiveOwnedError(ctx context.Context, dataDir string) error {
	if rt := findDaemonRuntime(ctx, dataDir); rt != nil {
		return fmt.Errorf(
			"the msgvault archive is owned by the running daemon at %s; "+
				"stop it with `msgvault daemon stop` (or wait for the active "+
				"operation to finish), then retry",
			urlFromDaemonRuntime(rt),
		)
	}
	return errors.New(
		"the msgvault archive is owned by another msgvault process; wait for " +
			"that operation to finish — or run `msgvault daemon stop` if a daemon " +
			"is running — then retry",
	)
}

// directSQLiteWriterOwnsArchive reports whether a direct CLI writer currently
// owns the local SQLite archive: the write-owner lock is held while no daemon
// advertises a runtime record. PostgreSQL deployments do not use this lock. A
// live daemon legitimately owns the lock, so its presence means this is not a
// direct-writer situation.
func directSQLiteWriterOwnsArchive(ctx context.Context, cfg *config.Config) (bool, error) {
	if cfg == nil || store.IsPostgresURL(cfg.DatabaseDSN()) {
		return false, nil
	}
	records, err := listLiveDaemonRuntimeRecordsContext(ctx, cfg.Data.DataDir)
	if err != nil {
		return false, err
	}
	if len(records) > 0 {
		return false, nil
	}
	lock, err := cliarchive.TryAcquireWriteOwnerLock(cfg.Data.DataDir)
	if err != nil {
		return errors.As(err, &cliarchive.WriteOwnerLockHeldError{}), nil
	}
	_ = lock.Close()
	return false, nil
}

// daemonAutostartPreflight blocks a daemon autostart when a direct writer
// already owns the archive, returning an actionable error instead of letting
// the daemon subprocess fail opaquely on the held write-owner lock.
func daemonAutostartPreflight(ctx context.Context, cfg *config.Config) error {
	owned, err := directSQLiteWriterOwnsArchive(ctx, cfg)
	if err != nil {
		return err
	}
	if owned {
		return errors.New(
			"a local msgvault write operation is in progress; the background " +
				"daemon (needed for reads) cannot start while the archive is " +
				"being written — wait for the write to finish and retry",
		)
	}
	return nil
}

// Each direct command selects its access before opening the archive. Register
// the lock, pool and optional policy cleanup in acquisition order. A failed
// migration releases the pool before another writer can acquire the lock.
func openCommandArchive(ctx context.Context, state *invocation, opts ...fx.Option) (*store.Store, func(), error) {
	if state == nil || state.cfg == nil {
		return nil, nil, errors.New("configuration is unavailable")
	}
	var st *store.Store
	app, err := startCommandGraph(ctx, fx.Supply(state, state.cfg), fx.Options(opts...), fx.Populate(&st))
	if err != nil {
		return nil, nil, err
	}
	return st, func() {
		// Imports can be interrupted. Complete policy cleanup before releasing ownership.
		_ = app.Stop(context.WithoutCancel(ctx))
	}, nil
}

func openCommandStore(ctx context.Context, lc fx.Lifecycle, cfg *config.Config, open func(context.Context, string) (*store.Store, error)) (*store.Store, error) {
	st, err := open(ctx, cfg.DatabaseDSN())
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	lc.Append(fx.StopHook(st.Close))
	return st, nil
}

func validateCommandStore(ctx context.Context, st *store.Store) error {
	if err := st.ValidateSchemaContext(ctx); err != nil {
		return fmt.Errorf("validate archive schema: %w", err)
	}
	return nil
}

// openInitializedStoreForInvocation never creates the SQLite file or runs DDL.
func openInitializedStoreForInvocation(ctx context.Context, state *invocation) (*store.Store, func(), error) {
	return openCommandArchive(ctx, state, fx.Provide(func(ctx context.Context, lc fx.Lifecycle, cfg *config.Config) (*store.Store, error) {
		if !store.IsPostgresURL(cfg.DatabaseDSN()) {
			path, err := cfg.DatabasePath()
			if err != nil {
				return nil, err
			}
			if _, err := os.Stat(path); err != nil {
				return nil, fmt.Errorf("open initialized archive: %w", err)
			}
		}
		return openCommandStore(ctx, lc, cfg, store.OpenContext)
	}), fx.Invoke(validateCommandStore))
}

func openReadOnlyStoreForInvocation(ctx context.Context, state *invocation) (*store.Store, func(), error) {
	return openCommandArchive(ctx, state, fx.Provide(func(ctx context.Context, lc fx.Lifecycle, cfg *config.Config) (*store.Store, error) {
		return openCommandStore(ctx, lc, cfg, store.OpenReadOnlyContext)
	}), fx.Invoke(validateCommandStore))
}

func openWritableStoreAndInitForInvocation(ctx context.Context, state *invocation) (*store.Store, func(), error) {
	return openWritableStoreAndInitWithInvocation(ctx, state, func(s *store.Store) error {
		return runStartupMigrationsContext(ctx, s, state)
	})
}

func openWritableStoreAndInitForIngestInvocation(ctx context.Context, state *invocation) (*store.Store, func(), error) {
	return openWritableStoreAndInitWithInvocation(ctx, state, runStartupMigrationsForIngest, fx.Invoke(activateConversationPolicyWriter))
}

func openConversationPolicyWriterForInvocation(ctx context.Context, state *invocation) (*store.Store, func(), error) {
	return openWritableStoreAndInitWithInvocation(ctx, state, func(s *store.Store) error {
		return runStartupMigrationsContext(ctx, s, state)
	}, fx.Invoke(activateConversationPolicyWriter))
}

func openWritableStoreAndInitWithInvocation(ctx context.Context, state *invocation, migrate func(*store.Store) error, opts ...fx.Option) (*store.Store, func(), error) {
	return openCommandArchive(ctx, state, fx.Provide(newWritableStore), fx.Invoke(func(st *store.Store) error {
		if err := st.InitSchemaUnlessCurrentContext(ctx); err != nil {
			return fmt.Errorf("init schema: %w", err)
		}
		if err := migrate(st); err != nil {
			return fmt.Errorf("startup migrations: %w", err)
		}
		return nil
	}), fx.Options(opts...))
}

func newWritableStore(ctx context.Context, lc fx.Lifecycle, state *invocation, cfg *config.Config) (*store.Store, error) {
	release, err := acquireDirectSQLiteWriteLock(ctx, cfg, state)
	if err != nil {
		return nil, err
	}
	lc.Append(fx.StopHook(release))
	return openCommandStore(ctx, lc, cfg, store.OpenContext)
}

// Only authorized mutations activate the policy writer. Standalone imports
// finish their derived cleanup while the archive is still open.
func activateConversationPolicyWriter(ctx context.Context, lc fx.Lifecycle, state *invocation, st *store.Store) error {
	ctx = withInvocation(ctx, state)
	if err := initializeConversationPolicy(ctx, st, state.cfg, time.Now()); err != nil {
		return err
	}
	lc.Append(fx.StopHook(func(stopCtx context.Context) {
		cleanupCtx, cancel := context.WithTimeout(withInvocation(stopCtx, state), time.Minute)
		defer cancel()
		if err := cleanupConversationPolicyRuntime(cleanupCtx, st); err != nil {
			loggerFromContext(ctx).Warn("conversation policy derived cleanup pending", "error", err)
		}
	}))
	return nil
}
