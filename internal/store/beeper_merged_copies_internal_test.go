package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// PreviewBeeperMergedCopiesPageForTest exercises the scan with small pages.
func (s *Store) PreviewBeeperMergedCopiesPageForTest(ctx context.Context, pageSize int) (BeeperMergedCopies, error) {
	var report BeeperMergedCopies
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		report, err = s.beeperMergedCopies(ctx, tx, pageSize)
		return err
	})
	return report, err
}

// TestBeeperMergedCopiesLockOrderPG verifies ApplyBeeperMergedCopies locks
// attachments before messages and UndoBeeperMergedCopies locks conversations
// before messages so neither can deadlock against attachment workers, sync
// writers, or each other.
func TestBeeperMergedCopiesLockOrderPG(t *testing.T) {
	skipUnlessPostgresInternal(t)
	st := newPGStoreInternal(t)
	st.DB().SetMaxOpenConns(8)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	t.Run("apply locks attachments before messages", func(t *testing.T) {
		blocker, err := st.DB().BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = blocker.Rollback() }()
		var blockerPID int
		require.NoError(t, blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID))
		_, err = blocker.ExecContext(ctx, `LOCK TABLE attachments IN SHARE MODE`)
		require.NoError(t, err)

		applyDone := make(chan error, 1)
		go func() {
			_, _, applyErr := st.ApplyBeeperMergedCopies(ctx)
			applyDone <- applyErr
		}()

		waitForPGBlockedQuery(ctx, t, st, blockerPID, "%LOCK TABLE%")
		// If ApplyBeeperMergedCopies locked messages before attachments, acquiring
		// messages here would trigger a PostgreSQL AB-BA deadlock (40P01).
		_, err = blocker.ExecContext(ctx, `LOCK TABLE messages IN SHARE MODE`)
		require.NoError(t, err)
		require.NoError(t, blocker.Rollback())
		require.NoError(t, <-applyDone)
	})

	t.Run("undo locks conversations before messages", func(t *testing.T) {
		blocker, err := st.DB().BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = blocker.Rollback() }()
		var blockerPID int
		require.NoError(t, blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID))
		_, err = blocker.ExecContext(ctx, `LOCK TABLE conversations IN SHARE ROW EXCLUSIVE MODE`)
		require.NoError(t, err)

		undoDone := make(chan error, 1)
		go func() {
			_, undoErr := st.UndoBeeperMergedCopies(ctx, "beeper-merged-missing")
			undoDone <- undoErr
		}()

		waitForPGBlockedQuery(ctx, t, st, blockerPID, "%LOCK TABLE%")
		// If UndoBeeperMergedCopies updated messages before locking conversations,
		// acquiring messages here would trigger a PostgreSQL AB-BA deadlock (40P01).
		_, err = blocker.ExecContext(ctx, `LOCK TABLE messages IN SHARE ROW EXCLUSIVE MODE`)
		require.NoError(t, err)
		require.NoError(t, blocker.Rollback())
		require.ErrorContains(t, <-undoDone, "no hidden messages found")
	})
}
