package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/jackc/pgx/v5/stdlib"
)

const syncExecutionLockCleanupTimeout = 5 * time.Second

type syncExecutionLock interface {
	// The bool reports whether ownership ended, independently of cleanup errors.
	release() (bool, error)
}

type syncRunExecutionLock struct {
	lock            syncExecutionLock
	releaseWhenDone bool
	owner           *syncRunOwner
}

// syncRunOwner lists the runs one OwnSyncRuns call started. The lock state's
// mutex guards it.
type syncRunOwner struct {
	oneImport bool
	runs      []int64
	completed []int64 // their older checkpoints are still there
}

type syncRunOwnerKey struct{}

// OwnSyncRuns calls fn and ends the sync runs that fn started through its
// context and left open. Each is recorded as failed and gives up its source,
// however fn returns.
//
// The daemon keeps running after a request panics. A child process used to die
// there, so these runs are recorded as those of an exited worker, and the next
// import resumes from the last checkpoint. Call it inside the function that
// recovers the panic.
func (s *Store) OwnSyncRuns(ctx context.Context, fn func(context.Context) error) error {
	return s.ownSyncRuns(ctx, false, fn)
}

// OwnImport is OwnSyncRuns for one importer call, which starts one run. If fn
// does not return, the import did not finish, so its run is recorded as failed
// even if it says completed: an importer that ends its run in a deferred
// function sees no error while it panics.
func (s *Store) OwnImport(ctx context.Context, fn func(context.Context) error) error {
	return s.ownSyncRuns(ctx, true, fn)
}

func (s *Store) ownSyncRuns(ctx context.Context, oneImport bool, fn func(context.Context) error) (err error) {
	owner := &syncRunOwner{oneImport: oneImport}
	returned := false
	defer func() {
		// Callers compare some errors directly, so join only a real failure.
		if endErr := s.endOwnedSyncRuns(ctx, owner, returned); endErr != nil {
			err = errors.Join(err, endErr)
		}
	}()
	err = fn(context.WithValue(ctx, syncRunOwnerKey{}, owner))
	returned = true
	return err
}

func (s *Store) endOwnedSyncRuns(ctx context.Context, owner *syncRunOwner, returned bool) error {
	base := s.withoutSyncScope()
	state := base.syncExecutionLocks
	if state == nil {
		return nil
	}
	state.mu.Lock()
	runs := slices.Clone(owner.runs)
	state.mu.Unlock()
	var err error
	for _, runID := range runs {
		// Look at every run, also one whose source is already free: an importer
		// can release it before the daemon recovers its panic. Finished runs
		// keep their outcome. A canceled request must still end its runs.
		runErr := base.recordExitedSyncRun(context.WithoutCancel(ctx), runID, owner.oneImport && !returned)
		err = errors.Join(err, base.finalizeSyncExecution(runID, runErr))
	}
	if returned {
		for _, runID := range owner.completed {
			base.clearSupersededSyncCursors(context.WithoutCancel(ctx), runID, false)
		}
	}
	return err
}

// recordExitedSyncRun fails a run that has no outcome yet, or, with completed,
// one that was completed too early.
func (s *Store) recordExitedSyncRun(ctx context.Context, runID int64, completed bool) error {
	statuses := `'running'`
	if completed {
		statuses = `'running', 'completed'`
	}
	_, err := s.db.ExecContext(ctx, fmt.Sprintf(`
		UPDATE sync_runs SET status = 'failed', completed_at = %s, error_message = ?
		WHERE id = ? AND status IN (%s)`, s.dialect.Now(), statuses), syncWorkerExitedMessage, runID)
	return err
}

type syncExecutionLockState struct {
	mu       sync.Mutex
	byRun    map[int64]syncRunExecutionLock
	bySource map[int64]syncExecutionLock
}

func newSyncExecutionLockState() *syncExecutionLockState {
	return &syncExecutionLockState{
		byRun:    make(map[int64]syncRunExecutionLock),
		bySource: make(map[int64]syncExecutionLock),
	}
}

func (state *syncExecutionLockState) clearReservations(sourceIDs []int64) {
	state.mu.Lock()
	defer state.mu.Unlock()
	for _, sourceID := range sourceIDs {
		delete(state.bySource, sourceID)
	}
}

// SyncExecution owns the process-level execution lock for one source. A
// caller can create more than one durable sync run while retaining the same
// ownership, as Gmail history recovery does for its full and catch-up phases.
type SyncExecution struct {
	store    *Store
	sourceID int64
	lock     syncExecutionLock

	mu       sync.Mutex
	released bool
}

// AcquireSyncExecutionContext takes exclusive ownership of one source and
// recovers rows left running by a worker that no longer owns the lock.
func (s *Store) AcquireSyncExecutionContext(
	ctx context.Context, sourceID int64,
) (execution *SyncExecution, retErr error) {
	lock, err := s.acquireSyncExecutionLock(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if execution == nil {
			retErr = errors.Join(retErr, s.abandonSyncExecutionLock(sourceID, lock))
		}
	}()
	if err := s.recoverAbandonedSyncSource(ctx, sourceID); err != nil {
		return nil, err
	}
	return &SyncExecution{store: s.withoutSyncScope(), sourceID: sourceID, lock: lock}, nil
}

// RejectConflictingOperation checks for a reserved operation while ownership is held.
func (e *SyncExecution) RejectConflictingOperation(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.released {
		return errors.New("sync execution already released")
	}
	return e.store.rejectConflictingSyncOperation(ctx, e.store.db, e.sourceID, "")
}

// StartSyncContext creates a durable run under this execution's existing
// source ownership. Completing the run does not release the source lock.
func (e *SyncExecution) StartSyncContext(
	ctx context.Context, syncType, operationID string,
) (int64, error) {
	return e.StartSyncWithRequestContext(ctx, syncType, operationID, "")
}

// StartSyncWithRequestContext creates a durable run and records the request
// identity that controls whether its checkpoint can be resumed.
func (e *SyncExecution) StartSyncWithRequestContext(
	ctx context.Context, syncType, operationID, requestFingerprint string,
) (int64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.released {
		return 0, errors.New("sync execution already released")
	}
	return e.store.startSyncContextWithLock(
		ctx, e.sourceID, syncType, operationID, requestFingerprint, e.lock,
	)
}

// Release gives up source ownership after every phase has stopped.
func (e *SyncExecution) Release() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.released {
		return nil
	}
	var err error
	e.released, err = e.store.releaseOwnedSyncExecutionLock(e.sourceID, e.lock)
	return err
}

func (s *Store) acquireSyncExecutionLock(
	ctx context.Context, sourceID int64,
) (syncExecutionLock, error) {
	return s.acquireSyncExecutionLocks(ctx, []int64{sourceID})
}

// acquireSyncExecutionLocks reserves every source before taking backend locks.
// PostgreSQL keeps all keys on one session, leaving a connection available for
// lifecycle checks and the caller's transaction even with a two-connection pool.
func (s *Store) acquireSyncExecutionLocks(
	ctx context.Context, sourceIDs []int64,
) (acquired syncExecutionLock, retErr error) {
	base := s.withoutSyncScope()
	state := base.syncExecutionLocks
	if state == nil {
		return &noOpSyncExecutionLock{}, nil
	}

	state.mu.Lock()
	for _, sourceID := range sourceIDs {
		if _, exists := state.bySource[sourceID]; exists {
			state.mu.Unlock()
			return nil, ErrSyncAlreadyActive
		}
	}
	for _, sourceID := range sourceIDs {
		state.bySource[sourceID] = nil
	}
	state.mu.Unlock()

	// Clear the reservations even if backend acquisition panics. An
	// unreleased lock returned with an error must remain owned for Close.
	var lock syncExecutionLock
	defer func() {
		if lock == nil {
			state.clearReservations(sourceIDs)
		}
	}()
	lock, err := base.acquireBackendSyncExecutionLocks(ctx, sourceIDs)
	if lock != nil {
		state.mu.Lock()
		for _, sourceID := range sourceIDs {
			state.bySource[sourceID] = lock
		}
		state.mu.Unlock()
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if acquired == nil {
			retErr = errors.Join(retErr, base.abandonSyncExecutionLocks(sourceIDs, lock))
		}
	}()
	for _, sourceID := range sourceIDs {
		if err := requireSourceWritableWith(boundQuerier{ctx: ctx, q: base.db}, sourceID); err != nil {
			return nil, err
		}
	}
	return lock, nil
}

func (s *Store) acquireBackendSyncExecutionLocks(ctx context.Context, sourceIDs []int64) (syncExecutionLock, error) {
	if s.IsPostgreSQL() {
		return s.acquirePostgresSyncExecutionLocks(ctx, sourceIDs)
	}
	if len(sourceIDs) == 1 {
		return s.acquireBackendSyncExecutionLock(ctx, sourceIDs[0])
	}
	group := &syncExecutionLockGroup{}
	for _, sourceID := range sourceIDs {
		lock, err := s.acquireBackendSyncExecutionLock(ctx, sourceID)
		if err != nil {
			released, releaseErr := group.release()
			if !released {
				return group, errors.Join(err, releaseErr)
			}
			return nil, errors.Join(err, releaseErr)
		}
		group.locks = append(group.locks, lock)
	}
	return group, nil
}

func (s *Store) acquireBackendSyncExecutionLock(
	ctx context.Context, sourceID int64,
) (syncExecutionLock, error) {
	if s.IsPostgreSQL() {
		return s.acquirePostgresSyncExecutionLocks(ctx, []int64{sourceID})
	}

	dbPath := s.sqliteFilesystemPath
	if dbPath == ":memory:" || strings.Contains(dbPath, ":memory:") {
		return &noOpSyncExecutionLock{}, nil
	}

	dbPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve sync lock database path: %w", err)
	}
	if resolved, resolveErr := filepath.EvalSymlinks(dbPath); resolveErr == nil {
		dbPath = resolved
	}
	lockPath := dbPath + ".sync-" + strconv.FormatInt(sourceID, 10) + ".lock"

	sqliteSyncLockRegistry.mu.Lock()
	if _, exists := sqliteSyncLockRegistry.paths[lockPath]; exists {
		sqliteSyncLockRegistry.mu.Unlock()
		return nil, ErrSyncAlreadyActive
	}
	sqliteSyncLockRegistry.paths[lockPath] = struct{}{}
	sqliteSyncLockRegistry.mu.Unlock()

	fileLock := flock.New(lockPath)
	acquired, err := fileLock.TryLock()
	if err != nil || !acquired {
		sqliteSyncLockRegistry.mu.Lock()
		delete(sqliteSyncLockRegistry.paths, lockPath)
		sqliteSyncLockRegistry.mu.Unlock()
		if err != nil {
			return nil, fmt.Errorf("acquire SQLite sync lock: %w", err)
		}
		return nil, ErrSyncAlreadyActive
	}
	return &sqliteSyncExecutionLock{lock: fileLock, path: lockPath}, nil
}

func (s *Store) registerSyncExecutionLock(
	ctx context.Context, sourceID, runID int64, lock syncExecutionLock, releaseWhenDone bool,
) {
	if lock == nil {
		return
	}
	state := s.withoutSyncScope().syncExecutionLocks
	if state == nil {
		return
	}
	owner, _ := ctx.Value(syncRunOwnerKey{}).(*syncRunOwner)
	state.mu.Lock()
	if owner != nil {
		owner.runs = append(owner.runs, runID)
	}
	state.byRun[runID] = syncRunExecutionLock{
		lock:            lock,
		releaseWhenDone: releaseWhenDone,
		owner:           owner,
	}
	if releaseWhenDone {
		state.bySource[sourceID] = lock
	}
	state.mu.Unlock()
}

func (s *Store) abandonSyncExecutionLock(sourceID int64, lock syncExecutionLock) error {
	return s.abandonSyncExecutionLocks([]int64{sourceID}, lock)
}

func (s *Store) abandonSyncExecutionLocks(sourceIDs []int64, lock syncExecutionLock) error {
	if lock == nil {
		return nil
	}
	_, err := s.releaseOwnedSyncExecutionLocks(sourceIDs, lock)
	return err
}

func (s *Store) releaseSyncExecutionLock(runID int64) error {
	state := s.withoutSyncScope().syncExecutionLocks
	if state == nil {
		return nil
	}
	state.mu.Lock()
	runLock, exists := state.byRun[runID]
	state.mu.Unlock()
	if !exists {
		return nil
	}
	if !runLock.releaseWhenDone {
		state.mu.Lock()
		delete(state.byRun, runID)
		state.mu.Unlock()
		return nil
	}
	released, err := runLock.lock.release()
	if err != nil {
		err = fmt.Errorf("release sync %d execution lock: %w", runID, err)
	}
	if !released {
		return err
	}
	state.mu.Lock()
	delete(state.byRun, runID)
	for sourceID, sourceLock := range state.bySource {
		if sourceLock == runLock.lock {
			delete(state.bySource, sourceID)
		}
	}
	state.mu.Unlock()
	return err
}

func (s *Store) releaseOwnedSyncExecutionLock(sourceID int64, lock syncExecutionLock) (bool, error) {
	return s.releaseOwnedSyncExecutionLocks([]int64{sourceID}, lock)
}

func syncExecutionReleaseError(sourceIDs []int64, err error) error {
	if len(sourceIDs) == 1 {
		return fmt.Errorf("release source %d sync execution lock: %w", sourceIDs[0], err)
	}
	return fmt.Errorf("release sources %v sync execution lock: %w", sourceIDs, err)
}

func (s *Store) releaseOwnedSyncExecutionLocks(sourceIDs []int64, lock syncExecutionLock) (bool, error) {
	state := s.withoutSyncScope().syncExecutionLocks
	if state == nil {
		return lock.release()
	}
	state.mu.Lock()
	owned := false
	for _, sourceID := range sourceIDs {
		if state.bySource[sourceID] == lock {
			owned = true
			break
		}
	}
	state.mu.Unlock()
	if !owned {
		return true, nil
	}
	released, err := lock.release()
	if err != nil {
		err = syncExecutionReleaseError(sourceIDs, err)
	}
	if !released {
		return false, err
	}
	state.mu.Lock()
	for sourceID, sourceLock := range state.bySource {
		if sourceLock == lock {
			delete(state.bySource, sourceID)
		}
	}
	for runID, runLock := range state.byRun {
		if runLock.lock == lock {
			delete(state.byRun, runID)
		}
	}
	state.mu.Unlock()
	return true, err
}

func (s *Store) releaseAllSyncExecutionLocks() error {
	state := s.withoutSyncScope().syncExecutionLocks
	if state == nil {
		return nil
	}
	state.mu.Lock()
	locks := make(map[int64]syncExecutionLock, len(state.bySource))
	for sourceID, lock := range state.bySource {
		if lock != nil {
			locks[sourceID] = lock
		}
	}
	state.mu.Unlock()

	var releaseErr error
	for sourceID, lock := range locks {
		if _, err := s.releaseOwnedSyncExecutionLock(sourceID, lock); err != nil {
			releaseErr = errors.Join(releaseErr, err)
		}
	}
	if releaseErr != nil {
		return fmt.Errorf("release sync execution locks: %w", releaseErr)
	}
	return nil
}

type noOpSyncExecutionLock struct {
	_ byte
}

func (*noOpSyncExecutionLock) release() (bool, error) { return true, nil }

var sqliteSyncLockRegistry = struct {
	mu    sync.Mutex
	paths map[string]struct{}
}{paths: make(map[string]struct{})}

type sqliteSyncExecutionLock struct {
	lock *flock.Flock
	path string
}

func (l *sqliteSyncExecutionLock) release() (bool, error) {
	if err := l.lock.Unlock(); err != nil {
		return false, fmt.Errorf("unlock SQLite sync lock: %w", err)
	}
	sqliteSyncLockRegistry.mu.Lock()
	delete(sqliteSyncLockRegistry.paths, l.path)
	sqliteSyncLockRegistry.mu.Unlock()
	return true, nil
}

type postgresSyncExecutionLock struct {
	conn      *sql.Conn
	sourceIDs []int64
	rebind    func(string) string
	mu        sync.Mutex
	released  bool
	discard   bool
}

func (s *Store) acquirePostgresSyncExecutionLocks(ctx context.Context, sourceIDs []int64) (syncExecutionLock, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire PostgreSQL sync lock connection: %w", err)
	}
	lock := &postgresSyncExecutionLock{conn: conn, rebind: s.Rebind}
	for _, sourceID := range sourceIDs {
		var acquired bool
		var acquireErr error
		rawErr := conn.Raw(func(driverConn any) error {
			postgresConn, ok := driverConn.(*stdlib.Conn)
			if !ok {
				return fmt.Errorf("unexpected PostgreSQL sync lock driver %T", driverConn)
			}
			acquireErr = postgresConn.Conn().QueryRow(ctx, s.Rebind(`SELECT pg_try_advisory_lock(
				hashtextextended(
					current_schema() || ':msgvault-sync:' || CAST(CAST(? AS BIGINT) AS TEXT), 0
				)
			)`), sourceID).Scan(&acquired)
			// Retain the session for confirmed cleanup even if the query failed.
			return nil
		})
		if err := errors.Join(acquireErr, rawErr); err != nil || !acquired {
			if err != nil {
				// Cancellation may lose the response after the key was acquired.
				// Close the physical session and wait for all its keys to go away.
				lock.discard = true
				err = fmt.Errorf("acquire PostgreSQL sync lock: %w", err)
			} else {
				err = ErrSyncAlreadyActive
			}
			released, releaseErr := lock.release()
			if !released {
				return lock, errors.Join(err, releaseErr)
			}
			return nil, errors.Join(err, releaseErr)
		}
		lock.sourceIDs = append(lock.sourceIDs, sourceID)
	}
	return lock, nil
}

func (l *postgresSyncExecutionLock) release() (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return true, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), syncExecutionLockCleanupTimeout)
	defer cancel()
	var unlockErr, closeErr error
	// Keep access to the session until cleanup finishes; database/sql can discard
	// a failed connection before pgx's asynchronous socket cleanup has finished.
	rawErr := l.conn.Raw(func(driverConn any) error {
		postgresConn, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("unexpected PostgreSQL sync lock driver %T", driverConn)
		}
		conn := postgresConn.Conn()
		if !l.discard {
			for len(l.sourceIDs) > 0 {
				sourceID := l.sourceIDs[0]
				var unlocked bool
				err := conn.QueryRow(ctx, l.rebind(`
					SELECT pg_advisory_unlock(
						hashtextextended(
							current_schema() || ':msgvault-sync:' || CAST(CAST(? AS BIGINT) AS TEXT), 0
						)
					)`), sourceID).Scan(&unlocked)
				if err != nil {
					unlockErr = errors.Join(unlockErr, fmt.Errorf("unlock PostgreSQL sync lock: %w", err))
					l.discard = true
					break
				}
				l.sourceIDs = l.sourceIDs[1:]
				if !unlocked {
					unlockErr = errors.Join(unlockErr, errors.New("PostgreSQL sync lock was not held"))
				}
			}
			if !l.discard {
				l.released = true
				return nil
			}
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), syncExecutionLockCleanupTimeout)
		defer cleanupCancel()
		closeErr = conn.Close(cleanupCtx)
		select {
		case <-conn.PgConn().CleanupDone():
			l.released = true
			return driver.ErrBadConn // Discard the closed session instead of pooling it.
		case <-cleanupCtx.Done():
			closeErr = errors.Join(closeErr, cleanupCtx.Err())
			return nil // Retain the connection so cleanup can be retried.
		}
	})
	if l.released && errors.Is(rawErr, driver.ErrBadConn) {
		rawErr = nil
	} else if l.released {
		closeErr = errors.Join(closeErr, l.conn.Close())
	}
	return l.released, errors.Join(unlockErr, closeErr, rawErr)
}

type syncExecutionLockGroup struct {
	mu    sync.Mutex
	locks []syncExecutionLock
}

func (g *syncExecutionLockGroup) release() (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var releaseErr error
	released := true
	for i := len(g.locks) - 1; i >= 0; i-- {
		if g.locks[i] == nil {
			continue
		}
		done, err := g.locks[i].release()
		releaseErr = errors.Join(releaseErr, err)
		if done {
			g.locks[i] = nil
		} else {
			released = false
		}
	}
	return released, releaseErr
}
