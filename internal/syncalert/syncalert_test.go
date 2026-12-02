package syncalert_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/syncalert"
)

func TestTrackerNotifiesOnceWhenFailingAndOnRecovery(t *testing.T) {
	var got []syncalert.Transition
	tracker := syncalert.NewTracker(func(tr syncalert.Transition) { got = append(got, tr) })
	ctx := t.Context()
	unauthorized := errors.New("unauthorized (401): mint a new token")

	for range syncalert.FailingThreshold - 1 {
		tracker.Record(ctx, "beeper", "acct-1", unauthorized)
	}
	assert.Empty(t, got, "below the threshold nothing is failing yet")
	assert.Empty(t, tracker.Failing())

	for range 3 {
		tracker.Record(ctx, "beeper", "acct-1", unauthorized)
	}
	require.Len(t, got, 1, "only the crossing notifies, not every later failure")
	assert.True(t, got[0].Failing)
	assert.Equal(t, syncalert.FailingThreshold, got[0].ConsecutiveFailures)
	assert.Equal(t, unauthorized.Error(), got[0].LastError)

	failing := tracker.Failing()
	require.Len(t, failing, 1)
	assert.Equal(t, syncalert.FailingThreshold+2, failing[0].ConsecutiveFailures)
	assert.False(t, failing[0].FailingSince.IsZero())

	tracker.Record(ctx, "beeper", "acct-1", nil)
	require.Len(t, got, 2)
	assert.False(t, got[1].Failing)
	assert.Equal(t, unauthorized.Error(), got[1].LastError, "recovery reports the error it recovered from")
	assert.False(t, got[1].LastSuccessAt.IsZero())
	assert.Empty(t, tracker.Failing())

	tracker.Record(ctx, "beeper", "acct-1", nil)
	assert.Len(t, got, 2, "a success while healthy is not a transition")
}

func TestTrackerIgnoresInterruptedAttempts(t *testing.T) {
	tracker := syncalert.NewTracker(nil)
	for range syncalert.FailingThreshold {
		tracker.Record(t.Context(), "gmail", "a@example.com", errors.New("boom"))
	}
	require.Len(t, tracker.Failing(), 1)

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	tracker.Record(cancelled, "gmail", "a@example.com", nil)
	tracker.Record(t.Context(), "gmail", "a@example.com", fmt.Errorf("sync: %w", jobctx.ErrYieldedToWaiter))
	tracker.Record(t.Context(), "gmail", "a@example.com", context.Canceled)
	failing := tracker.Failing()
	require.Len(t, failing, 1, "interrupted attempts neither fail nor recover a source")
	assert.Equal(t, syncalert.FailingThreshold, failing[0].ConsecutiveFailures)
}

func TestTrackerSeedKeepsFailingSourcesWithoutNotifying(t *testing.T) {
	var got []syncalert.Transition
	tracker := syncalert.NewTracker(func(tr syncalert.Transition) { got = append(got, tr) })
	since := time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC)
	tracker.Seed([]syncalert.Source{{
		SourceType: "beeper", Identifier: "acct-1", ConsecutiveFailures: 180,
		FailingSince: since, LastError: "unauthorized",
	}})

	failing := tracker.Failing()
	require.Len(t, failing, 1)
	assert.Equal(t, since, failing[0].FailingSince)
	assert.Empty(t, got, "seeding restores state without announcing it again")

	tracker.Record(t.Context(), "beeper", "acct-1", errors.New("unauthorized"))
	assert.Empty(t, got, "a seeded failing source does not re-enter the failing state")
	tracker.Record(t.Context(), "beeper", "acct-1", nil)
	require.Len(t, got, 1)
	assert.False(t, got[0].Failing)
	assert.Equal(t, 181, got[0].ConsecutiveFailures)
}

func TestCommandNotifierPassesTransitionInEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell")
	}
	out := filepath.Join(t.TempDir(), "alert.env")
	notify := syncalert.CommandNotifier(t.Context(), []string{"sh", "-c", `env > "$0"`, out}, nil)
	require.NotNil(t, notify)
	notify(syncalert.Transition{Failing: true, Source: syncalert.Source{
		SourceType: "beeper", Identifier: "acct-1", ConsecutiveFailures: 3,
		FailingSince: time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC),
		LastError:    "unauthorized (401): mint a new token",
	}})

	var env string
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(out)
		env = string(data)
		return err == nil && strings.Contains(env, "MSGVAULT_SYNC_ALERT_LAST_SUCCESS_AT=")
	}, 10*time.Second, 20*time.Millisecond)
	for _, want := range []string{
		"MSGVAULT_SYNC_ALERT_STATE=failing",
		"MSGVAULT_SYNC_ALERT_SOURCE_TYPE=beeper",
		"MSGVAULT_SYNC_ALERT_IDENTIFIER=acct-1",
		"MSGVAULT_SYNC_ALERT_CONSECUTIVE_FAILURES=3",
		"MSGVAULT_SYNC_ALERT_LAST_ERROR=unauthorized (401): mint a new token",
		"MSGVAULT_SYNC_ALERT_FAILING_SINCE=2026-11-27T08:00:00Z",
	} {
		assert.Contains(t, env, want+"\n")
	}
}

func TestCommandNotifierDisabledWithoutCommand(t *testing.T) {
	assert.Nil(t, syncalert.CommandNotifier(t.Context(), nil, nil))
}
