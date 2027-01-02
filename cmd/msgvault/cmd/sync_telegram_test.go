package cmd

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegramsync"
)

func TestRunConfiguredTelegramSyncDefersPauseToNextTriggerAndRefreshesCache(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	cfg.Telegram.Chats = []string{"chat7"}
	for _, id := range []string{"user42", "user43"} {
		_, err := s.GetOrCreateSource(telegramsync.SourceType, id)
		require.NoError(t, err)
	}
	ctx, cancel := context.WithCancel(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	original := rebuildTelegramCacheAfterScheduledSync
	t.Cleanup(func() { rebuildTelegramCacheAfterScheduledSync = original })
	var refreshes int
	rebuildTelegramCacheAfterScheduledSync = func(gotCtx context.Context, label string) error {
		refreshes++
		assert.Equal(t, telegramsync.SourceType, label)
		assert.NoError(t, gotCtx.Err())
		return nil
	}
	var synced []int64
	syncer := func(_ context.Context, _ string, userID int64, _ *store.Store, _ int64, opts telegramsync.SyncOptions) (*telegramsync.SyncSummary, error) {
		synced = append(synced, userID)
		assert.Equal(t, []string{"chat7"}, opts.Chats)
		assert.Zero(t, opts.Limit)
		assert.True(t, opts.After.IsZero())
		if userID == 43 {
			cancel()
			return &telegramsync.SyncSummary{Paused: &telegramsync.FloodWaitError{Wait: 10 * time.Minute}}, nil
		}
		return &telegramsync.SyncSummary{Chats: 1, MessagesAdded: 3}, nil
	}

	err := runConfiguredTelegramSync(ctx, s, syncer)
	assert.Equal(t, scheduler.ErrDeferUntilNextTrigger, err)
	assert.ElementsMatch(t, []int64{42, 43}, synced)
	assert.Equal(t, 1, refreshes)
}

func TestRunConfiguredTelegramSyncReportsFailureAfterCacheRefresh(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	_, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(t, err)
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	original := rebuildTelegramCacheAfterScheduledSync
	t.Cleanup(func() { rebuildTelegramCacheAfterScheduledSync = original })
	refreshErr := errors.New("synthetic cache refresh failure")
	rebuildTelegramCacheAfterScheduledSync = func(context.Context, string) error { return refreshErr }
	syncErr := errors.New("synthetic sync failure")
	syncer := func(context.Context, string, int64, *store.Store, int64, telegramsync.SyncOptions) (*telegramsync.SyncSummary, error) {
		return &telegramsync.SyncSummary{Chats: 1, MessagesAdded: 1}, syncErr
	}

	err = runConfiguredTelegramSync(ctx, s, syncer)
	require.ErrorIs(t, err, refreshErr)
	assert.ErrorContains(t, err, "synthetic sync failure")
}

func TestRunConfiguredTelegramSyncStopsAtYieldAndKeepsCancellation(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	for _, id := range []string{"user42", "user43"} {
		_, err := s.GetOrCreateSource(telegramsync.SourceType, id)
		require.NoError(t, err)
	}
	ctx, cancel := context.WithCancelCause(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	defer cancel(nil)
	original := rebuildTelegramCacheAfterScheduledSync
	t.Cleanup(func() { rebuildTelegramCacheAfterScheduledSync = original })
	rebuildTelegramCacheAfterScheduledSync = func(context.Context, string) error { return nil }
	calls := 0
	syncer := func(context.Context, string, int64, *store.Store, int64, telegramsync.SyncOptions) (*telegramsync.SyncSummary, error) {
		calls++
		cancel(jobctx.ErrYieldedToWaiter)
		return &telegramsync.SyncSummary{}, context.Canceled
	}

	err := runConfiguredTelegramSync(ctx, s, syncer)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, jobctx.ErrorAfterYield(ctx, err))
	assert.Equal(t, 1, calls)
}
