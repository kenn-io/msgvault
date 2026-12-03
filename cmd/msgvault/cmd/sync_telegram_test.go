package cmd

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	prev := telegramSyncAccount
	t.Cleanup(func() { telegramSyncAccount = prev })
	var synced []int64
	telegramSyncAccount = func(_ context.Context, _ string, userID int64, _ *store.Store, _ int64, opts telegramsync.SyncOptions) (*telegramsync.SyncSummary, error) {
		synced = append(synced, userID)
		assert.Equal(t, []string{"channel1"}, opts.Chats)
		assert.True(t, opts.Channels)
		assert.Equal(t, 5, opts.Limit)
		return &telegramsync.SyncSummary{Chats: 1, MessagesAdded: 2}, nil
	}

	var out bytes.Buffer
	require.NoError(t, runTelegramSync(t.Context(), s, cfg, "", time.Time{}, 5, &out))
	assert.ElementsMatch(t, []int64{42, 43}, synced)
	assert.Contains(t, out.String(), "Telegram user42: 1 chat, 2 new messages\n")
	assert.Contains(t, out.String(), "Telegram Ada Example (user43): 1 chat, 2 new messages\n")

	synced = nil
	require.NoError(t, runTelegramSync(t.Context(), s, cfg, "user43", time.Time{}, 5, &out))
	assert.Equal(t, []int64{43}, synced)

	err = runTelegramSync(t.Context(), s, cfg, "user99", time.Time{}, 5, &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not registered")
}

func TestSyncTelegramPauseRepeatsFlags(t *testing.T) {
	tests := []struct {
		name    string
		account string
		after   time.Time
		limit   int
		summary telegramsync.SyncSummary
		want    string
	}{
		{name: "no flags", summary: telegramsync.SyncSummary{Paused: &telegramsync.FloodWaitError{Wait: 10 * time.Minute}}, want: "Run msgvault sync-telegram to continue.\n"},
		{name: "account and limit", account: "user42", limit: 5, summary: telegramsync.SyncSummary{LimitReached: true}, want: "Paused at --limit. Run msgvault sync-telegram --account user42 --limit 5 to continue.\n"},
		{name: "date", after: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), limit: 5, summary: telegramsync.SyncSummary{LimitReached: true}, want: "Run msgvault sync-telegram --after 2026-11-01 --limit 5 to continue.\n"},
		{name: "time", after: time.Date(2026, 11, 1, 9, 30, 0, 0, time.UTC), summary: telegramsync.SyncSummary{Paused: &telegramsync.FloodWaitError{Wait: 10 * time.Minute}}, want: "Run msgvault sync-telegram --after 2026-11-01T09:30:00Z to continue.\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, s := newAddTelegramTestConfig(t)
			_, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
			require.NoError(t, err)
			prev := telegramSyncAccount
			t.Cleanup(func() { telegramSyncAccount = prev })
			telegramSyncAccount = func(context.Context, string, int64, *store.Store, int64, telegramsync.SyncOptions) (*telegramsync.SyncSummary, error) {
				summary := tt.summary
				return &summary, nil
			}

			var out bytes.Buffer
			require.NoError(t, runTelegramSync(t.Context(), s, cfg, tt.account, tt.after, tt.limit, &out))
			assert.Contains(t, out.String(), tt.want)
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
