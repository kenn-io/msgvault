package chatsync

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegramsync"
	"go.kenn.io/msgvault/internal/testutil"
)

func newTelegramTestArchive(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	home := t.TempDir()
	return &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}}, testutil.NewTestStore(t)
}

func telegramRunner(s *store.Store, cfg *config.Config, out io.Writer, syncAccount TelegramAccountSyncer) Runner {
	runner := testRunner(s, cfg, out)
	runner.SyncTelegramAccount = syncAccount
	return runner
}

func TestSyncTelegramUsesConfigForEveryAccount(t *testing.T) {
	cfg, s := newTelegramTestArchive(t)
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
	paused, err := telegramRunner(s, cfg, &out, syncer).SyncTelegram(t.Context(), TelegramOptions{Limit: 5})
	require.NoError(t, err)
	assert.False(t, paused)
	assert.ElementsMatch(t, []int64{42, 43}, synced)
	assert.Contains(t, out.String(), "Telegram user42: 1 chat, 2 new messages, 1 media file\n2 media files failed to download. Failed downloads are not retried.\n")
	assert.Contains(t, out.String(), "Telegram Ada Example (user43): 1 chat, 2 new messages, 1 media file\n")

	synced = nil
	paused, err = telegramRunner(s, cfg, &out, syncer).SyncTelegram(t.Context(), TelegramOptions{Account: "user43", Limit: 5})
	require.NoError(t, err)
	assert.False(t, paused)
	assert.Equal(t, []int64{43}, synced)

	_, err = telegramRunner(s, cfg, &out, syncer).SyncTelegram(t.Context(), TelegramOptions{Account: "user99", Limit: 5})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not registered")
}

func TestSyncTelegramPauseRepeatsFlags(t *testing.T) {
	tests := []struct {
		name    string
		flags   TelegramOptions
		summary telegramsync.SyncSummary
		want    string
	}{
		{name: "failed download", summary: telegramsync.SyncSummary{MediaFailed: 1, Paused: &telegramsync.FloodWaitError{Wait: 10 * time.Minute}}, want: "Run msgvault sync-telegram to continue.\n"},
		{name: "no flags", summary: telegramsync.SyncSummary{Paused: &telegramsync.FloodWaitError{Wait: 10 * time.Minute}}, want: "Run msgvault sync-telegram to continue.\n"},
		{name: "account and limit", flags: TelegramOptions{Account: "user42", Limit: 5}, summary: telegramsync.SyncSummary{LimitReached: true}, want: "Paused at --limit. Run msgvault sync-telegram --account user42 --limit 5 to continue.\n"},
		{name: "date", flags: TelegramOptions{After: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), Limit: 5}, summary: telegramsync.SyncSummary{LimitReached: true}, want: "Run msgvault sync-telegram --after 2026-11-01 --limit 5 to continue.\n"},
		{name: "time", flags: TelegramOptions{After: time.Date(2026, 11, 1, 9, 30, 0, 0, time.UTC)}, summary: telegramsync.SyncSummary{Paused: &telegramsync.FloodWaitError{Wait: 10 * time.Minute}}, want: "Run msgvault sync-telegram --after 2026-11-01T09:30:00Z to continue.\n"},
		{name: "no media", flags: TelegramOptions{NoMedia: true}, summary: telegramsync.SyncSummary{Paused: &telegramsync.FloodWaitError{Wait: 10 * time.Minute}}, want: "Run msgvault sync-telegram --no-media to continue.\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, s := newTelegramTestArchive(t)
			_, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
			require.NoError(t, err)
			syncer := func(context.Context, string, int64, *store.Store, int64, telegramsync.SyncOptions) (*telegramsync.SyncSummary, error) {
				summary := tt.summary
				return &summary, nil
			}

			var out bytes.Buffer
			paused, err := telegramRunner(s, cfg, &out, syncer).SyncTelegram(t.Context(), tt.flags)
			require.NoError(t, err)
			assert.True(t, paused)
			assert.Contains(t, out.String(), tt.want)
			if tt.summary.MediaFailed > 0 {
				assert.Contains(t, out.String(), "1 media file failed to download. Failed downloads are not retried.\n")
			}
		})
	}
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
			got, err := ParseTelegramAfter(tt.value)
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
