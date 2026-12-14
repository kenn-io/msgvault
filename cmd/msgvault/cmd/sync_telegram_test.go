package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegramsync"
)

func TestSyncTelegramUsesConfigForEveryAccount(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	cfg.Telegram.Chats = []string{"channel1"}
	cfg.Telegram.Channels = true
	for _, id := range []string{"user42", "user43"} {
		_, err := s.GetOrCreateSource(telegramsync.SourceType, id)
		require.NoError(t, err)
	}
	src, err := s.GetOrCreateSource(telegramsync.SourceType, "user43")
	require.NoError(t, err)
	require.NoError(t, s.UpdateSourceDisplayName(src.ID, "Telegram Ada Example"))
	var synced []int64
	syncer := func(_ context.Context, _ string, userID int64, _ *store.Store, _ int64, opts telegramsync.SyncOptions) (*telegramsync.SyncSummary, error) {
		synced = append(synced, userID)
		assert.Equal(t, []string{"channel1"}, opts.Chats)
		assert.True(t, opts.Channels)
		assert.Equal(t, 5, opts.Limit)
		assert.False(t, opts.NoMedia)
		assert.Equal(t, cfg.AttachmentsDir(), opts.AttachmentsDir)
		assert.Equal(t, cfg.Telegram.MediaPolicy(), opts.MediaPolicy)
		return &telegramsync.SyncSummary{Chats: 1, MessagesAdded: 2, MediaDownloaded: 1, MediaFailed: 2}, nil
	}

	var out bytes.Buffer
	paused, err := runTelegramSync(t.Context(), s, cfg, telegramSyncFlags{limit: 5}, &out, syncer)
	require.NoError(t, err)
	assert.False(t, paused)
	assert.ElementsMatch(t, []int64{42, 43}, synced)
	assert.Contains(t, out.String(), "Telegram user42: 1 chat, 2 new messages, 1 media file\n2 media files failed to download.\n")
	assert.Contains(t, out.String(), "Telegram Ada Example (user43): 1 chat, 2 new messages, 1 media file\n")

	synced = nil
	paused, err = runTelegramSync(t.Context(), s, cfg, telegramSyncFlags{account: "user43", limit: 5}, &out, syncer)
	require.NoError(t, err)
	assert.False(t, paused)
	assert.Equal(t, []int64{43}, synced)

	_, err = runTelegramSync(t.Context(), s, cfg, telegramSyncFlags{account: "user99", limit: 5}, &out, syncer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not registered")
}

func TestSyncTelegramPauseRepeatsFlagsAndSignalsDaemonPaused(t *testing.T) {
	tests := []struct {
		name    string
		flags   telegramSyncFlags
		summary telegramsync.SyncSummary
		want    string
	}{
		{name: "no flags", summary: telegramsync.SyncSummary{Paused: &telegramsync.FloodWaitError{Wait: 10 * time.Minute}}, want: "Run msgvault sync-telegram to continue.\n"},
		{name: "account and limit", flags: telegramSyncFlags{account: "user42", limit: 5}, summary: telegramsync.SyncSummary{LimitReached: true}, want: "Paused at --limit. Run msgvault sync-telegram --account user42 --limit 5 to continue.\n"},
		{name: "date", flags: telegramSyncFlags{after: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), limit: 5}, summary: telegramsync.SyncSummary{LimitReached: true}, want: "Run msgvault sync-telegram --after 2026-11-01 --limit 5 to continue.\n"},
		{name: "time", flags: telegramSyncFlags{after: time.Date(2026, 11, 1, 9, 30, 0, 0, time.UTC)}, summary: telegramsync.SyncSummary{Paused: &telegramsync.FloodWaitError{Wait: 10 * time.Minute}}, want: "Run msgvault sync-telegram --after 2026-11-01T09:30:00Z to continue.\n"},
		{name: "no media", flags: telegramSyncFlags{noMedia: true}, summary: telegramsync.SyncSummary{Paused: &telegramsync.FloodWaitError{Wait: 10 * time.Minute}}, want: "Run msgvault sync-telegram --no-media to continue.\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, s := newAddTelegramTestConfig(t)
			_, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
			require.NoError(t, err)
			syncer := func(context.Context, string, int64, *store.Store, int64, telegramsync.SyncOptions) (*telegramsync.SyncSummary, error) {
				summary := tt.summary
				return &summary, nil
			}

			var out bytes.Buffer
			paused, err := runTelegramSync(t.Context(), s, cfg, tt.flags, &out, syncer)
			require.NoError(t, err)
			assert.True(t, paused)
			assert.Contains(t, out.String(), tt.want)
		})
	}

	// Subprocess invocation returns ErrSyncPaused when paused without failures.
	cfg, s := newAddTelegramTestConfig(t)
	_, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(t, err)
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	syncer := func(context.Context, string, int64, *store.Store, int64, telegramsync.SyncOptions) (*telegramsync.SyncSummary, error) {
		return &telegramsync.SyncSummary{LimitReached: true}, nil
	}
	var out bytes.Buffer
	root := newTestRootCmd()
	root.AddCommand(newSyncTelegramCmdWithDeps(syncer))
	root.SetArgs([]string{"sync-telegram", "--limit", "5", "--no-build-cache"})
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	root.SetOut(&out)
	root.SetErr(io.Discard)
	err = root.Execute()
	require.ErrorIs(t, err, ErrSyncPaused)
	assert.Contains(t, out.String(), "Paused at --limit.")
}

func TestParseTelegramAfter(t *testing.T) {
	tests := []struct {
		value   string
		want    time.Time
		wantErr string
	}{
		{value: "2026-11-01", want: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)},
		{value: "2026-11-01T09:30:00Z", want: time.Date(2026, 11, 1, 9, 30, 0, 0, time.UTC)},
		{value: "yesterday", wantErr: "invalid --after"},
		{value: time.Now().AddDate(1, 0, 0).Format(time.DateOnly), wantErr: "in the future"},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			got, err := parseTelegramAfter(tt.value)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.True(t, tt.want.Equal(got))
		})
	}
}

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

func TestRunConfiguredTelegramSyncContinuesAfterYieldDespitePause(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	for _, id := range []string{"user42", "user43"} {
		_, err := s.GetOrCreateSource(telegramsync.SourceType, id)
		require.NoError(t, err)
	}
	ctx, preempt := jobctx.WithPreemption(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	original := rebuildTelegramCacheAfterScheduledSync
	t.Cleanup(func() { rebuildTelegramCacheAfterScheduledSync = original })
	rebuildTelegramCacheAfterScheduledSync = func(context.Context, string) error { return nil }
	var synced []int64
	syncer := func(_ context.Context, _ string, userID int64, _ *store.Store, _ int64, _ telegramsync.SyncOptions) (*telegramsync.SyncSummary, error) {
		synced = append(synced, userID)
		preempt()
		return &telegramsync.SyncSummary{Paused: &telegramsync.FloodWaitError{Wait: 10 * time.Minute}}, nil
	}

	require.NoError(t, runConfiguredTelegramSync(ctx, s, syncer))
	assert.Len(t, synced, 1)
}

func TestRunTelegramSyncStopsAccountsOnMediaStorageError(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	for _, id := range []string{"user42", "user43"} {
		_, err := s.GetOrCreateSource(telegramsync.SourceType, id)
		require.NoError(t, err)
	}
	var synced []int64
	syncer := func(_ context.Context, _ string, userID int64, _ *store.Store, _ int64, _ telegramsync.SyncOptions) (*telegramsync.SyncSummary, error) {
		synced = append(synced, userID)
		return &telegramsync.SyncSummary{}, fmt.Errorf("%w: disk full", telegramsync.ErrMediaStorage)
	}

	_, err := runTelegramSync(t.Context(), s, cfg, telegramSyncFlags{}, io.Discard, syncer)
	require.ErrorIs(t, err, telegramsync.ErrMediaStorage)
	assert.Len(t, synced, 1)
}
