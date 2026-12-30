package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

// PostgreSQLRowLock names one row a blocker transaction locks FOR UPDATE.
type PostgreSQLRowLock struct {
	Table string
	ID    int64
}

// ForcePostgreSQLDeadlock closes a lock cycle around write. A blocker
// transaction holds the held row; write is started and parked behind it; then
// the blocker asks for the cycle row, which write is expected to hold by then,
// so PostgreSQL's detector has to abort one side. The blocker defers its
// deadlock detector so the write is the victim. The blocker must release
// cleanly; the write's own outcome is returned for the caller to judge.
func ForcePostgreSQLDeadlock(
	ctx context.Context, t *testing.T, st *store.Store,
	held, cycle PostgreSQLRowLock, write func(context.Context) error,
) error {
	t.Helper()
	require := require.New(t)
	blocker, err := st.DB().BeginTx(ctx, nil)
	require.NoError(err)
	t.Cleanup(func() { _ = blocker.Rollback() })
	_, err = blocker.ExecContext(ctx, `SET LOCAL deadlock_timeout = '1h'`)
	require.NoError(err)
	var lockedID int64
	require.NoError(blocker.QueryRowContext(ctx,
		`SELECT id FROM `+held.Table+` WHERE id = $1 FOR UPDATE`, held.ID).Scan(&lockedID))
	require.Equal(held.ID, lockedID)

	writeDone := make(chan error, 1)
	go func() { writeDone <- write(ctx) }()
	require.Eventually(func() bool {
		return PostgreSQLWaitingLockCount(t, st) >= 1
	}, 5*time.Second, 10*time.Millisecond, "write did not reach the held row lock")

	blockerDone := make(chan error, 1)
	go func() {
		var id int64
		lockErr := blocker.QueryRowContext(ctx,
			`SELECT id FROM `+cycle.Table+` WHERE id = $1 FOR UPDATE`, cycle.ID).Scan(&id)
		if lockErr == nil {
			lockErr = blocker.Commit()
		} else {
			_ = blocker.Rollback()
		}
		blockerDone <- lockErr
	}()

	var writeErr, blockerErr error
	select {
	case writeErr = <-writeDone:
	case <-ctx.Done():
		require.FailNow("write did not finish after the deadlock detector", ctx.Err())
	}
	select {
	case blockerErr = <-blockerDone:
	case <-ctx.Done():
		require.FailNow("blocker did not finish after the deadlock detector", ctx.Err())
	}
	require.NoError(blockerErr, "blocker must release its row lock")
	return writeErr
}

// PostgreSQLWaitingLockCount counts blocked writers touching this fixture.
// Roles without CREATEDB run each test in a separate schema of the same database.
func PostgreSQLWaitingLockCount(t *testing.T, st *store.Store) int {
	t.Helper()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM pg_stat_activity a
		WHERE a.datname = current_database() AND a.wait_event_type = 'Lock'
		  AND EXISTS (
		    SELECT 1 FROM pg_locks l JOIN pg_class c ON c.oid = l.relation
		    WHERE l.pid = a.pid AND c.relnamespace = current_schema()::regnamespace
		  )`).Scan(&count))
	return count
}

// WaitForPostgreSQLBlockedPID returns the backend waiting on blockerPID for a matching statement.
func WaitForPostgreSQLBlockedPID(
	ctx context.Context,
	t *testing.T,
	st *store.Store,
	blockerPID int,
	queryFragment string,
	message string,
) int {
	t.Helper()
	requirements := require.New(t)
	var blockedPID int
	var waitErr error
	require.Eventually(t, func() bool {
		waitErr = st.DB().QueryRowContext(ctx, `SELECT COALESCE(MIN(pid), 0)
			FROM pg_stat_activity
			WHERE $1 = ANY(pg_blocking_pids(pid))
			  AND POSITION($2 IN query) > 0`,
			blockerPID, queryFragment).Scan(&blockedPID)
		return waitErr == nil && blockedPID > 0
	}, 5*time.Second, 10*time.Millisecond, message)
	requirements.NoError(waitErr)
	return blockedPID
}

func WaitForPostgreSQLTestGoroutine(t *testing.T, finished <-chan struct{}) {
	t.Helper()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		assert.Fail(t, "PostgreSQL test goroutine did not finish during cleanup")
	}
}
