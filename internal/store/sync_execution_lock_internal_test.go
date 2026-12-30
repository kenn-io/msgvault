package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

type panicSyncLogWriter struct{ skip int }

func (w *panicSyncLogWriter) Write(p []byte) (int, error) {
	if w.skip == 0 {
		panic("log failed")
	}
	w.skip--
	return len(p), nil
}

func TestSyncExecutionRetryAfterPanic(t *testing.T) {
	for _, stage := range []string{"availability", "recovery", "removal"} {
		t.Run(stage, func(t *testing.T) {
			st := openTransactionTestStore(t)
			source, err := st.GetOrCreateSource("beeper", "test-account")
			require.NoError(t, err)
			writer := &panicSyncLogWriter{}
			if stage != "availability" {
				writer.skip = 1 // Let the availability check finish.
			}
			logger := slog.New(slog.NewTextHandler(writer, &slog.HandlerOptions{Level: slog.LevelDebug}))
			ctx := sqltrace.WithLogger(t.Context(), logger, sqltrace.Options{FullTrace: true})
			require.PanicsWithValue(t, "log failed", func() {
				switch stage {
				case "availability":
					_, _ = st.StartSyncContext(ctx, source.ID, "beeper")
				case "recovery":
					_, _ = st.AcquireSyncExecutionContext(ctx, source.ID)
				case "removal":
					_, _ = st.AcquireSourceRemovalLockContext(ctx, source.ID)
				}
			})
			// The failed check must release both its row and the source
			// reservation before the request ends.
			assert.Zero(t, st.DB().Stats().InUse)
			id, err := st.StartSyncContext(t.Context(), source.ID, "beeper")
			require.NoError(t, err)
			require.NoError(t, st.CompleteSyncContext(t.Context(), id, ""))
		})
	}
}

type failingSyncExecutionLock struct {
	released bool
	err      error
}

func (l *failingSyncExecutionLock) release() (bool, error) { return l.released, l.err }

func TestSyncExecutionReleaseRetriesFailedCleanup(t *testing.T) {
	require := require.New(t)
	st := openTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	// Model a backend that still owns its lock after an unsuccessful unlock.
	cleanupErr := errors.New("backend unlock failed")
	lock := &failingSyncExecutionLock{err: cleanupErr}
	st.syncExecutionLocks.bySource[source.ID] = lock
	execution := &SyncExecution{store: st, sourceID: source.ID, lock: lock}
	require.ErrorIs(execution.Release(), cleanupErr)
	_, err = st.AcquireSyncExecutionContext(t.Context(), source.ID)
	require.ErrorIs(err, ErrSyncAlreadyActive)

	lock.released = true
	require.ErrorIs(execution.Release(), cleanupErr)
	require.NoError(execution.Release(), "completed cleanup must be idempotent")
	next, err := st.AcquireSyncExecutionContext(t.Context(), source.ID)
	require.NoError(err, "retrying cleanup must release the source")
	require.NoError(next.Release())
}

func TestSyncExecutionCleanupRetainsOnlyUnreleasedSources(t *testing.T) {
	st := openTestStore(t)
	for _, cleanup := range []string{"run", "abandon", "all"} {
		t.Run(cleanup, func(t *testing.T) {
			require := require.New(t)
			source, err := st.GetOrCreateSource("gmail", cleanup+"@example.test")
			require.NoError(err)
			cleanupErr := errors.New("backend cleanup failed")
			lock := &failingSyncExecutionLock{err: cleanupErr}
			st.registerSyncExecutionLock(t.Context(), source.ID, 101, lock, true)
			release := func() error {
				switch cleanup {
				case "run":
					return st.releaseSyncExecutionLock(101)
				case "abandon":
					return st.abandonSyncExecutionLock(source.ID, lock)
				default:
					return st.releaseAllSyncExecutionLocks()
				}
			}
			require.ErrorIs(release(), cleanupErr)
			_, err = st.AcquireSyncExecutionContext(t.Context(), source.ID)
			require.ErrorIs(err, ErrSyncAlreadyActive)

			lock.released = true
			require.ErrorIs(release(), cleanupErr)
			next, err := st.AcquireSyncExecutionContext(t.Context(), source.ID)
			require.NoError(err, "completed cleanup must release ownership despite its diagnostic error")
			require.NoError(next.Release())
			require.NoError(st.releaseSyncExecutionLock(101), "completed cleanup must also remove the run")
		})
	}
}

func TestReleaseOwnedNoOpSyncExecutionLockPreservesOtherSource(t *testing.T) {
	requirements := require.New(t)
	st, err := OpenForTest(t.Context(), ":memory:")
	requirements.NoError(err)
	t.Cleanup(func() { _ = st.Close() })

	firstLock, err := st.acquireBackendSyncExecutionLock(t.Context(), 1)
	requirements.NoError(err)
	secondLock, err := st.acquireBackendSyncExecutionLock(t.Context(), 2)
	requirements.NoError(err)

	st.syncExecutionLocks.bySource[1] = firstLock
	st.syncExecutionLocks.bySource[2] = secondLock
	st.registerSyncExecutionLock(t.Context(), 1, 101, firstLock, false)
	st.registerSyncExecutionLock(t.Context(), 2, 202, secondLock, false)

	released, err := st.releaseOwnedSyncExecutionLock(1, firstLock)
	requirements.NoError(err)
	requirements.True(released)

	st.syncExecutionLocks.mu.Lock()
	defer st.syncExecutionLocks.mu.Unlock()
	_, firstSourceExists := st.syncExecutionLocks.bySource[1]
	_, secondSourceExists := st.syncExecutionLocks.bySource[2]
	_, firstRunExists := st.syncExecutionLocks.byRun[101]
	_, secondRunExists := st.syncExecutionLocks.byRun[202]
	requirements.False(firstSourceExists)
	requirements.True(secondSourceExists)
	requirements.False(firstRunExists)
	requirements.True(secondRunExists)
}

func TestAcquireSyncExecutionReservesSQLiteWriterBeforeReadingSource(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	path := filepath.Join(t.TempDir(), "sync-recovery-writer.db")
	seed := sqliteTestStoreAt(t, path)

	source, err := seed.GetOrCreateSource("meeting_import", "recovery-writer@example.test")
	requirements.NoError(err)
	_, err = seed.CreateSyncOperation(source.ID, "abandoned-op")
	requirements.NoError(err)
	seedExec, err := seed.AcquireSyncExecutionContext(t.Context(), source.ID)
	requirements.NoError(err)
	abandonedRunID, err := seedExec.StartSyncContext(t.Context(), "meeting_import", "abandoned-op")
	requirements.NoError(err)
	requirements.NoError(seedExec.Release())
	requirements.NoError(seed.Close())

	// Open a fresh single-connection Store so the authorizer observes
	// recovery's UPDATE sync_operations compilation right after SELECT sources.
	st, err := OpenForTest(t.Context(), path)
	requirements.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	st.db.SetMaxOpenConns(1)
	st.db.SetMaxIdleConns(1)

	// Use an independent SQLite handle with zero busy timeout so a writer lock
	// probe immediately observes whether recovery reserved the writer slot.
	other, err := sql.Open(sqliteutil.DriverName(), path+"?_busy_timeout=0")
	requirements.NoError(err)
	t.Cleanup(func() { _ = other.Close() })
	contender, err := other.Conn(t.Context())
	requirements.NoError(err)
	t.Cleanup(func() { _ = contender.Close() })

	assertWriterAvailable := func() {
		t.Helper()
		_, beginErr := contender.ExecContext(t.Context(), "BEGIN IMMEDIATE")
		requirements.NoError(beginErr, "independent writer must acquire slot when recovery is not running")
		_, endErr := contender.ExecContext(t.Context(), "ROLLBACK")
		requirements.NoError(endErr)
	}
	assertWriterAvailable()

	authorizerFired := false
	contenderBlocked := false
	var contenderWriteErr error
	conn, err := st.db.Conn(t.Context())
	requirements.NoError(err)
	err = conn.Raw(func(driverConn any) error {
		sqliteConn, ok := sqliteutil.SQLiteConnection(driverConn)
		if !ok {
			return fmt.Errorf("expected SQLite connection, got %T", driverConn)
		}
		sqliteConn.RegisterAuthorizer(func(action int, table, _, _ string) int {
			if authorizerFired || action != sqlite3.SQLITE_UPDATE || table != "sync_operations" {
				return sqlite3.SQLITE_OK
			}
			authorizerFired = true
			_, beginErr := contender.ExecContext(t.Context(), "BEGIN IMMEDIATE")
			if st.dialect.IsBusyError(beginErr) {
				contenderBlocked = true
				return sqlite3.SQLITE_OK
			}
			if beginErr != nil {
				contenderWriteErr = beginErr
				return sqlite3.SQLITE_OK
			}
			// If recovery opened a deferred read transaction instead of reserving
			// the writer lock, committing a write here advances the WAL snapshot
			// and forces recovery's subsequent UPDATE to fail with SQLITE_BUSY.
			if _, err := contender.ExecContext(t.Context(),
				`INSERT OR REPLACE INTO archive_metadata (key, value) VALUES ('test.sync_recovery_race', '1')`); err != nil {
				_, _ = contender.ExecContext(context.WithoutCancel(t.Context()), "ROLLBACK")
				contenderWriteErr = err
				return sqlite3.SQLITE_OK
			}
			_, contenderWriteErr = contender.ExecContext(t.Context(), "COMMIT")
			if contenderWriteErr != nil {
				_, _ = contender.ExecContext(context.WithoutCancel(t.Context()), "ROLLBACK")
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	})
	requirements.NoError(err)
	requirements.NoError(conn.Close())

	exec, err := st.AcquireSyncExecutionContext(t.Context(), source.ID)
	requirements.NoError(err)
	t.Cleanup(func() { _ = exec.Release() })

	requirements.True(authorizerFired, "authorizer must fire before recovery updates sync_operations")
	requirements.NoError(contenderWriteErr)
	assertions.True(contenderBlocked, "abandoned sync recovery must hold SQLite's writer lock before reading sources")
	assertWriterAvailable()

	op, err := st.GetSyncOperation("abandoned-op")
	requirements.NoError(err)
	assertions.Equal(SyncStatusFailed, op.Status)
	requirements.Len(op.Runs, 1)
	assertions.Equal(abandonedRunID, op.Runs[0].ID)
	assertions.Equal(SyncStatusFailed, op.Runs[0].Status)

	// Verify rollback releases the SQLite writer lock cleanly on missing source.
	_, err = st.AcquireSyncExecutionContext(t.Context(), source.ID+99999)
	requirements.ErrorIs(err, ErrSourceNotFound)
	assertWriterAvailable()
}

// A daemon request keeps the daemon running after a panic, so a run it leaves
// open must not keep its source.
func TestOwnSyncRunsEndsRunsLeftOpen(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
		finish func(*Store, int64) error
		want   string
	}{
		{name: "returns without an outcome", want: SyncStatusFailed},
		{name: "canceled", cancel: true, want: SyncStatusFailed},
		{name: "panics", finish: func(*Store, int64) error { panic("synthetic failure") }, want: SyncStatusFailed},
		{name: "marks the run completed while it panics", finish: func(st *Store, id int64) error {
			defer func() { _ = st.CompleteSyncContext(t.Context(), id, "") }()
			panic("synthetic failure")
		}, want: SyncStatusFailed},
		{name: "completes", finish: func(st *Store, id int64) error { return st.CompleteSyncContext(t.Context(), id, "") }, want: SyncStatusCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			st := openTransactionTestStore(t)
			source, err := st.GetOrCreateSourceContext(t.Context(), "mbox", "owned@example.com")
			require.NoError(err)
			other, err := st.GetOrCreateSourceContext(t.Context(), "mbox", "other@example.com")
			require.NoError(err)
			otherRun, err := st.StartSyncContext(t.Context(), other.ID, "full")
			require.NoError(err)

			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			var runID int64
			func() {
				defer func() {
					if recovered := recover(); recovered != nil {
						assert.Equal(t, "synthetic failure", recovered)
					}
				}()
				err := st.OwnImport(ctx, func(ctx context.Context) error {
					var err error
					if runID, err = st.StartSyncContext(ctx, source.ID, "full"); err != nil {
						return err
					}
					if tc.cancel {
						cancel()
					}
					if tc.finish != nil {
						return tc.finish(st, runID)
					}
					return nil
				})
				require.NoError(err)
			}()

			var status string
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT status FROM sync_runs WHERE id = ?`), runID).Scan(&status))
			assert.Equal(t, tc.want, status)
			next, err := st.StartSyncContext(t.Context(), source.ID, "full")
			require.NoError(err, "the source must be free for the next run")
			require.NoError(st.CompleteSyncContext(t.Context(), next, ""))

			_, err = st.StartSyncContext(t.Context(), other.ID, "full")
			require.ErrorIs(err, ErrSyncAlreadyActive, "another caller's run keeps its source")
			require.NoError(st.CompleteSyncContext(t.Context(), otherRun, ""))
		})
	}
}

// A WeeChat import runs once per network. A panic after a network was imported
// must not change that network's outcome.
func TestOwnSyncRunsKeepsEarlierCompletedRun(t *testing.T) {
	for _, stage := range []string{"before the next run starts", "during the next run"} {
		t.Run(stage, func(t *testing.T) {
			require := require.New(t)
			st := openTransactionTestStore(t)
			var runs []int64
			network := func(ctx context.Context, name string, fail bool) {
				source, err := st.GetOrCreateSourceContext(ctx, "weechat", name)
				require.NoError(err)
				runID, err := st.StartSyncContext(ctx, source.ID, "full")
				require.NoError(err)
				runs = append(runs, runID)
				defer func() { _ = st.CompleteSyncContext(ctx, runID, "") }()
				if fail {
					panic("synthetic failure")
				}
			}
			require.Panics(func() {
				_ = st.OwnSyncRuns(t.Context(), func(ctx context.Context) error {
					own := func(name string, fail bool) error {
						return st.OwnImport(ctx, func(ctx context.Context) error {
							network(ctx, name, fail)
							return nil
						})
					}
					if err := own("first", false); err != nil {
						return err
					}
					if stage == "before the next run starts" {
						panic("synthetic failure")
					}
					return own("second", true)
				})
			})
			want := []string{SyncStatusCompleted, SyncStatusFailed}
			for i, runID := range runs {
				var status string
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT status FROM sync_runs WHERE id = ?`), runID).Scan(&status))
				require.Equal(want[i], status)
			}
		})
	}
}

// An importer that completes its run while it panics must not erase the
// checkpoint of the run before it, or the next import starts over.
func TestOwnImportKeepsOlderCheckpointAfterPanic(t *testing.T) {
	for _, tc := range []struct {
		name  string
		panic bool
	}{{"panics", true}, {"returns", false}} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			st := openTransactionTestStore(t)
			source, err := st.GetOrCreateSourceContext(t.Context(), "facebook_messenger", "owned@example.com")
			require.NoError(err)
			stopped, err := st.StartSyncContext(t.Context(), source.ID, "import-messenger")
			require.NoError(err)
			require.NoError(st.UpdateSyncCheckpointContext(t.Context(), stopped, &Checkpoint{PageToken: "thread-7"}))
			require.NoError(st.FailSyncContext(t.Context(), stopped, "stopped"))

			run := func() {
				_ = st.OwnImport(t.Context(), func(ctx context.Context) error {
					runID, err := st.StartSyncContext(ctx, source.ID, "import-messenger")
					require.NoError(err)
					defer func() { _ = st.CompleteSyncContext(ctx, runID, "") }()
					if tc.panic {
						panic("synthetic failure")
					}
					return nil
				})
			}
			if !tc.panic {
				run()
				var cursor sql.NullString
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT cursor_before FROM sync_runs WHERE id = ?`), stopped).Scan(&cursor))
				require.False(cursor.Valid, "a completed import replaces the older checkpoint")
				return
			}
			require.Panics(run)
			resumable, err := st.GetLatestCheckpointedSyncContext(t.Context(), source.ID)
			require.NoError(err)
			require.Equal("thread-7", resumable.CursorBefore.String)
		})
	}
}

// An importer that holds a SyncExecution frees its source on the way out, and
// its caller can turn the panic into an error. The run must still end.
func TestOwnSyncRunsEndsRunWhoseSourceIsFree(t *testing.T) {
	require := require.New(t)
	st := openTransactionTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "slack", "T01:U01")
	require.NoError(err)
	account := func(ctx context.Context, fail bool) (runID int64, err error) {
		defer func() {
			if recover() != nil {
				err = ErrSyncPanicked
			}
		}()
		execution, err := st.AcquireSyncExecutionContext(ctx, source.ID)
		require.NoError(err)
		defer func() { _ = execution.Release() }()
		runID, err = execution.StartSyncContext(ctx, "slack", "")
		require.NoError(err)
		if fail {
			panic("synthetic failure")
		}
		return runID, st.CompleteSyncContext(ctx, runID, "")
	}
	var finished, crashed int64
	require.NoError(st.OwnSyncRuns(t.Context(), func(ctx context.Context) error {
		var err error
		finished, err = account(ctx, false)
		require.NoError(err)
		crashed, err = account(ctx, true)
		require.ErrorIs(err, ErrSyncPanicked)
		return nil
	}))
	for runID, want := range map[int64]string{finished: SyncStatusCompleted, crashed: SyncStatusFailed} {
		var status string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT status FROM sync_runs WHERE id = ?`), runID).Scan(&status))
		require.Equal(want, status)
	}
}
