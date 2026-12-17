package telegramsync

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func TestWithCooldownSavesFloodWaitAndSkipsUntilItEnds(t *testing.T) {
	tokensDir := t.TempDir()
	now := time.Date(2026, 12, 7, 21, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	calls := 0
	flood := func() error { calls++; return &FloodWaitError{Wait: 10 * time.Minute} }

	err := withCooldown(tokensDir, 42, clock, flood)
	require.ErrorAs(t, err, new(*FloodWaitError))
	assert.Equal(t, 1, calls)

	now = now.Add(4 * time.Minute)
	err = withCooldown(tokensDir, 42, clock, flood)
	pause, ok := err.(*FloodWaitError) //nolint:errorlint // withCooldown returns the pause itself.
	require.True(t, ok)
	assert.Equal(t, 6*time.Minute, pause.Wait)
	assert.Equal(t, 1, calls, "no Telegram request during the cooldown")
	require.NoError(t, withCooldown(tokensDir, 43, clock, func() error { return nil }), "other accounts are not affected")

	now = now.Add(6 * time.Minute)
	require.NoError(t, withCooldown(tokensDir, 42, clock, func() error { calls++; return nil }))
	assert.Equal(t, 2, calls)
}

func TestWithCooldownCapsTheSavedWait(t *testing.T) {
	tokensDir := t.TempDir()
	now := time.Date(2026, 12, 7, 21, 0, 0, 0, time.UTC)
	_ = withCooldown(tokensDir, 42, func() time.Time { return now }, func() error { return &FloodWaitError{Wait: 30 * 24 * time.Hour} })
	data, err := os.ReadFile(cooldownPath(tokensDir, 42))
	require.NoError(t, err)
	assert.Equal(t, now.Add(maxCooldown).Format(time.RFC3339Nano), string(data))
}

func TestSyncAccountRecordsPausedRunDuringCooldownWithoutSession(t *testing.T) {
	st, sourceID := newSyncStore(t)
	tokensDir := t.TempDir()
	until := time.Now().Add(time.Hour).UTC()
	require.NoError(t, os.WriteFile(cooldownPath(tokensDir, 42), []byte(until.Format(time.RFC3339Nano)), 0o600))

	summary, err := SyncAccount(t.Context(), tokensDir, 42, "test", st, sourceID, SyncOptions{})
	require.NoError(t, err)
	require.NotNil(t, summary.Paused)
	assert.Greater(t, summary.Paused.Wait, 59*time.Minute)
	run, err := st.GetLatestSyncContext(t.Context(), sourceID, 0)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusPaused, run.Status)
}

func TestSyncAccountSavesCooldownWhenAnotherChatFailed(t *testing.T) {
	st, sourceID := newSyncStore(t)
	tokensDir := t.TempDir()
	mock := tgmock.New(t)
	expectSelfAndTwoChats(mock)
	mock.Expect().ThenRPCErr(tgerr.New(400, "PEER_ID_INVALID"))
	mock.Expect().ThenRPCErr(tgerr.New(420, "FLOOD_WAIT_600"))
	calls := 0
	session := func(fn func(context.Context, *tg.Client) error) error {
		return withCooldown(tokensDir, 42, time.Now, func() error {
			calls++
			return fn(t.Context(), tg.NewClient(mock))
		})
	}

	summary, err := syncAccount(t.Context(), session, st, sourceID, SyncOptions{})
	require.ErrorContains(t, err, "user11")
	require.NotNil(t, summary.Paused)

	_, err = syncAccount(t.Context(), session, st, sourceID, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
}

func TestSyncAccountTreatsWrappedFloodWaitAsPause(t *testing.T) {
	st, sourceID := newSyncStore(t)
	tokensDir := t.TempDir()
	mock := tgmock.New(t)
	expectSelfAndDialogs(mock)
	mock.Expect().ThenRPCErr(tgerr.New(420, "FLOOD_WAIT_600"))
	session := func(fn func(context.Context, *tg.Client) error) error {
		return withCooldown(tokensDir, 42, time.Now, func() error {
			return fmt.Errorf("run client: %w", fn(t.Context(), tg.NewClient(mock)))
		})
	}

	summary, err := syncAccount(t.Context(), session, st, sourceID, SyncOptions{})
	require.NoError(t, err)
	require.NotNil(t, summary.Paused)
	run, err := st.GetLatestSyncContext(t.Context(), sourceID, 0)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusPaused, run.Status)
	_, err = os.Stat(cooldownPath(tokensDir, 42))
	require.NoError(t, err)
}

func TestSyncAccountReportsCooldownSaveFailure(t *testing.T) {
	st, sourceID := newSyncStore(t)
	mock := tgmock.New(t)
	expectSelfAndDialogs(mock)
	mock.Expect().ThenRPCErr(tgerr.New(420, "FLOOD_WAIT_600"))
	missingDir := t.TempDir() + "/missing"
	session := func(fn func(context.Context, *tg.Client) error) error {
		return withCooldown(missingDir, 42, time.Now, func() error { return fn(t.Context(), tg.NewClient(mock)) })
	}

	_, err := syncAccount(t.Context(), session, st, sourceID, SyncOptions{})
	require.ErrorContains(t, err, "save Telegram cooldown")
	require.ErrorIs(t, err, ErrLocalStorage)
}

func TestSyncAccountReportsCooldownSaveFailureBeforeSync(t *testing.T) {
	st, sourceID := newSyncStore(t)
	missingDir := t.TempDir() + "/missing"
	session := func(func(context.Context, *tg.Client) error) error {
		return withCooldown(missingDir, 42, time.Now, func() error { return &FloodWaitError{Wait: 10 * time.Minute} })
	}

	summary, err := syncAccount(t.Context(), session, st, sourceID, SyncOptions{})
	require.ErrorContains(t, err, "save Telegram cooldown")
	require.ErrorIs(t, err, ErrLocalStorage)
	require.NotNil(t, summary.Paused)
	run, err := st.GetLatestSyncContext(t.Context(), sourceID, 0)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusPaused, run.Status)
}

func TestSyncAccountStopsWhenPausedRunCannotBeStored(t *testing.T) {
	st, sourceID := newSyncStore(t)
	if st.IsPostgreSQL() {
		_, err := st.DB().ExecContext(t.Context(), `CREATE FUNCTION fail_sync_run() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'disk full'; END $$`)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_sync_run BEFORE INSERT ON sync_runs FOR EACH ROW EXECUTE FUNCTION fail_sync_run()`)
		require.NoError(t, err)
	} else {
		_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_sync_run BEFORE INSERT ON sync_runs BEGIN SELECT RAISE(FAIL, 'disk full'); END`)
		require.NoError(t, err)
	}
	session := func(func(context.Context, *tg.Client) error) error {
		return &FloodWaitError{Wait: 10 * time.Minute}
	}

	_, err := syncAccount(t.Context(), session, st, sourceID, SyncOptions{})
	require.ErrorIs(t, err, ErrLocalStorage)
}
