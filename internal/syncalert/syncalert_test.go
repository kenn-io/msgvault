package syncalert_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/syncalert"
)

// history stands in for sync history: the test sets the failing sources the
// store would report.
type history struct {
	mu      sync.Mutex
	sources []syncalert.Source
	err     error
	reads   int
}

func (h *history) readCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reads
}

func (h *history) set(sources ...syncalert.Source) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sources = sources
}

func (h *history) list(context.Context) ([]syncalert.Source, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reads++
	return append([]syncalert.Source(nil), h.sources...), h.err
}

var beeper = syncalert.Source{
	SourceType: "beeper", Identifier: "acct-1", ConsecutiveFailures: 3,
	FailingSince: time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC),
	LastError:    "unauthorized (401): mint a new token",
}

func TestMonitorReportsEachSourceStartingAndStoppingToFail(t *testing.T) {
	h := &history{}
	var got []syncalert.Transition
	m := syncalert.NewMonitor(h.list, func(tr syncalert.Transition) { got = append(got, tr) }, nil)
	ctx := t.Context()

	require.NoError(t, m.Refresh(ctx))
	h.set(beeper)
	require.NoError(t, m.Refresh(ctx))
	require.Len(t, got, 1)
	assert.Equal(t, syncalert.Transition{Source: beeper, Failing: true}, got[0])
	assert.Equal(t, []syncalert.Source{beeper}, m.Failing())

	later := beeper
	later.ConsecutiveFailures = 4
	h.set(later)
	require.NoError(t, m.Refresh(ctx))
	assert.Len(t, got, 1, "another failure of a failing source is not a new transition")
	assert.Equal(t, 4, m.Failing()[0].ConsecutiveFailures)

	h.set()
	require.NoError(t, m.Refresh(ctx))
	require.Len(t, got, 2)
	assert.Equal(t, syncalert.Transition{Source: later, Failing: false}, got[1])
	assert.Empty(t, m.Failing())
}

func TestMonitorFirstLoadIsBaseline(t *testing.T) {
	h := &history{}
	h.set(beeper)
	var got []syncalert.Transition
	m := syncalert.NewMonitor(h.list, func(tr syncalert.Transition) { got = append(got, tr) }, nil)

	require.NoError(t, m.Refresh(t.Context()))
	assert.Equal(t, []syncalert.Source{beeper}, m.Failing(), "a restart still reports sources that were failing")
	assert.Empty(t, got, "a restart does not announce them again")
}

func TestMonitorBaselineEndsWithFirstRefreshEvenWhenItFails(t *testing.T) {
	h := &history{err: errors.New("database is locked")}
	m := syncalert.NewMonitor(h.list, nil, nil)
	select {
	case <-m.Baseline():
		require.Fail(t, "no refresh has run yet")
	default:
	}

	require.Error(t, m.Refresh(t.Context()))
	select {
	case <-m.Baseline():
	default:
		require.Fail(t, "a failed first refresh must not hold up sync attempts waiting for the baseline")
	}
}

func TestMonitorKeepsLastListWhenHistoryIsUnreadable(t *testing.T) {
	h := &history{}
	h.set(beeper)
	m := syncalert.NewMonitor(h.list, nil, nil)
	require.NoError(t, m.Refresh(t.Context()))

	h.mu.Lock()
	h.err = errors.New("database is locked")
	h.mu.Unlock()
	require.Error(t, m.Refresh(t.Context()))
	assert.Equal(t, []syncalert.Source{beeper}, m.Failing())
}

func TestMonitorRunRefreshesWhenPoked(t *testing.T) {
	h := &history{}
	m := syncalert.NewMonitor(h.list, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx, time.Hour)
	}()
	t.Cleanup(func() { cancel(); <-done })

	// Wait for the startup read so only the poke can see the new failure.
	require.Eventually(t, func() bool { return h.readCount() == 1 }, 10*time.Second, 10*time.Millisecond)
	h.set(beeper)
	m.Poke()
	require.Eventually(t, func() bool { return len(m.Failing()) == 1 }, 10*time.Second, 10*time.Millisecond)
}

func TestCommandNotifierPassesTransitionInEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell")
	}
	out := filepath.Join(t.TempDir(), "alert.env")
	notify := syncalert.CommandNotifier(t.Context(), []string{"sh", "-c", `env > "$0.tmp" && mv "$0.tmp" "$0"`, out}, nil)
	require.NotNil(t, notify)
	notify(syncalert.Transition{Source: beeper, Failing: true})

	var env string
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(out)
		env = string(data)
		return err == nil
	}, 10*time.Second, 20*time.Millisecond)
	for _, want := range []string{
		"MSGVAULT_SYNC_ALERT_STATE=failing",
		"MSGVAULT_SYNC_ALERT_SOURCE_TYPE=beeper",
		"MSGVAULT_SYNC_ALERT_IDENTIFIER=acct-1",
		"MSGVAULT_SYNC_ALERT_CONSECUTIVE_FAILURES=3",
		"MSGVAULT_SYNC_ALERT_LAST_ERROR=unauthorized (401): mint a new token",
		"MSGVAULT_SYNC_ALERT_FAILING_SINCE=2026-11-27T08:00:00Z",
		"MSGVAULT_SYNC_ALERT_LAST_SUCCESS_AT=",
	} {
		assert.True(t, strings.Contains(env, "\n"+want+"\n") || strings.HasPrefix(env, want+"\n"), "missing %s", want)
	}
}

// helperProcess reads the process ID a script wrote to path for the helper it
// started.
func helperProcess(t *testing.T, path string) *os.Process {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil
	}, 10*time.Second, 20*time.Millisecond)
	helper, err := os.FindProcess(pid)
	require.NoError(t, err)
	t.Cleanup(func() { _ = helper.Kill() })
	return helper
}

func gone(p *os.Process) bool { return p.Signal(syscall.Signal(0)) != nil }

// failureLog returns a logger and a function that waits for the line a
// notifier logs once a failed command's run has returned.
func failureLog(t *testing.T) (*slog.Logger, func() string) {
	t.Helper()
	logs, logWriter := io.Pipe()
	t.Cleanup(func() { _ = logs.Close() })
	return slog.New(slog.NewTextHandler(logWriter, nil)), func() string {
		t.Helper()
		timeout := time.AfterFunc(10*time.Second, func() { _ = logWriter.CloseWithError(errors.New("no failure logged")) })
		defer timeout.Stop()
		line, err := bufio.NewReader(logs).ReadString('\n')
		require.NoError(t, err)
		return line
	}
}

func TestCommandNotifierStopsHelpers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell")
	}
	pidFile := filepath.Join(t.TempDir(), "helper.pid")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	logger, failure := failureLog(t)
	notify := syncalert.CommandNotifier(ctx, []string{"sh", "-c", `sleep 60 & echo $! > "$0.tmp" && mv "$0.tmp" "$0"; wait`, pidFile}, logger)
	notify(syncalert.Transition{Source: beeper, Failing: true})
	helper := helperProcess(t, pidFile)

	// Canceling stops the command the same way its timeout does.
	cancel()
	assert.Contains(t, failure(), "sync alert command failed")
	require.Eventually(t, func() bool { return gone(helper) }, 10*time.Second, 20*time.Millisecond)
}

func TestCommandNotifierKeepsBackgroundHelper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell")
	}
	pidFile := filepath.Join(t.TempDir(), "helper.pid")
	logger, failure := failureLog(t)
	notify := syncalert.CommandNotifier(t.Context(),
		[]string{"sh", "-c", `sleep 60 >/dev/null 2>&1 & echo $! > "$0.tmp" && mv "$0.tmp" "$0"; exit 1`, pidFile},
		logger)
	notify(syncalert.Transition{Source: beeper, Failing: true})

	assert.Contains(t, failure(), "exit status 1")
	helper := helperProcess(t, pidFile)
	assert.Never(t, func() bool { return gone(helper) }, 500*time.Millisecond, 20*time.Millisecond)
}

func TestCommandNotifierDisabledWithoutCommand(t *testing.T) {
	assert.Nil(t, syncalert.CommandNotifier(t.Context(), nil, nil))
}

func TestSnapshotMonitorSeparatesFailingAndAttentionTransitions(t *testing.T) {
	ctx := t.Context()
	var mu sync.Mutex
	snap := syncalert.Snapshot{Failing: []syncalert.Source{beeper}}
	var transitions []syncalert.Transition
	var logs bytes.Buffer

	m := syncalert.NewSnapshotMonitor(
		func(context.Context) (syncalert.Snapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			return snap, nil
		},
		func(tr syncalert.Transition) { transitions = append(transitions, tr) },
		slog.New(slog.NewTextHandler(&logs, nil)),
	)

	// Baseline load reports nothing.
	require.NoError(t, m.Refresh(ctx))
	assert.Empty(t, transitions)
	assert.Empty(t, logs.String())
	assert.Len(t, m.Failing(), 1)
	assert.Empty(t, m.Attention())

	// Source moves from failing to attention (e.g. re-anchor marker set).
	att := syncalert.AttentionSource{
		SourceID:            7,
		SourceType:          "beeper",
		Identifier:          "acct-1",
		Reason:              syncalert.AttentionReasonReanchorRequired,
		Hint:                syncalert.ReanchorHint(7, "acct-1"),
		ConsecutiveFailures: 3,
	}
	mu.Lock()
	snap = syncalert.Snapshot{Attention: []syncalert.AttentionSource{att}}
	mu.Unlock()

	require.NoError(t, m.Refresh(ctx))
	require.Len(t, transitions, 1, "leaving failing fires a single cleared transition")
	assert.False(t, transitions[0].Failing)
	assert.Empty(t, m.Failing())
	assert.Equal(t, []syncalert.AttentionSource{att}, m.Attention())
	assert.Contains(t, logs.String(), "source needs attention")
	assert.Contains(t, logs.String(), "update-account --source-id 7 --history-only")

	// Clearing attention logs recovery without invoking failing notifier.
	mu.Lock()
	snap = syncalert.Snapshot{}
	mu.Unlock()
	require.NoError(t, m.Refresh(ctx))
	assert.Len(t, transitions, 1)
	assert.Empty(t, m.Attention())
	assert.Contains(t, logs.String(), "source no longer needs attention")
}

func TestConfigFilterHintMentionsDaemonRestart(t *testing.T) {
	tests := []struct {
		sourceType string
		identifier string
		reason     string
		wantSubstr []string
	}{
		{"beeper", "whatsapp", syncalert.AttentionReasonExcludedByConfig, []string{"beeper.exclude_accounts", "msgvault daemon restart", "update-account --source-id 5 --history-only"}},
		{"beeper", "telegram", syncalert.AttentionReasonNotInAllowlist, []string{"beeper.accounts", "msgvault daemon restart", "update-account --source-id 5 --history-only"}},
		{"chatwoot", "https://chatwoot.example.com/accounts/7/inboxes/11", syncalert.AttentionReasonExcludedByConfig, []string{"chatwoot.exclude_inboxes", "msgvault daemon restart"}},
		{"chatwoot", "https://chatwoot.example.com/accounts/7/inboxes/12", syncalert.AttentionReasonNotInAllowlist, []string{"chatwoot.inboxes", "msgvault daemon restart"}},
		{"gcal", "user@example.com/holidays", syncalert.AttentionReasonNotInAllowlist, []string{"gcal.calendars", "msgvault daemon restart"}},
	}
	for _, tt := range tests {
		hint := syncalert.ConfigFilterHint(5, tt.sourceType, tt.identifier, tt.reason)
		for _, sub := range tt.wantSubstr {
			assert.Contains(t, hint, sub)
		}
	}
	assert.Empty(t, syncalert.ConfigFilterHint(5, "mscalendar", "user@example.com/holidays", syncalert.AttentionReasonNotInAllowlist))
}
