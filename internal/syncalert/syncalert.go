// Package syncalert watches for sources whose syncs keep failing and reports
// when one starts or stops failing.
package syncalert

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"go.kenn.io/kit/processtree"
)

// FailingThreshold is the number of failed sync attempts in a row after
// which a source counts as failing. One failure is often a network blip;
// three in a row is a source that needs attention.
const FailingThreshold = 3

// Attention reason codes for active sources that cannot be scheduled and need
// operator action.
const (
	AttentionReasonReanchorRequired = "reanchor_required"
	AttentionReasonExcludedByConfig = "excluded_by_config"
	AttentionReasonNotInAllowlist   = "not_in_allowlist"
)

const (
	// commandTimeout bounds one run of the configured alert command.
	commandTimeout = 30 * time.Second
	// commandWaitDelay bounds the wait for output after the command is
	// stopped, in case a child it started still holds stdout open.
	commandWaitDelay = 5 * time.Second
)

// Source is one source's run of failed sync attempts since its last success.
type Source struct {
	SourceID            int64
	SourceType          string
	Identifier          string
	ConsecutiveFailures int
	// FailingSince is when the first failure of the current run started.
	FailingSince time.Time
	// LastSuccessAt is when the source last synced successfully; zero when
	// it never has.
	LastSuccessAt time.Time
	LastError     string
}

// AttentionSource is an active source that cannot be scheduled and requires
// operator action (for example, re-anchoring or marking history-only).
type AttentionSource struct {
	SourceID            int64
	SourceType          string
	Identifier          string
	Reason              string
	Hint                string
	ConsecutiveFailures int
	FailingSince        time.Time
	LastSuccessAt       time.Time
	LastError           string
}

// Snapshot holds the failing and attention-requiring sources from one refresh.
type Snapshot struct {
	Failing   []Source
	Attention []AttentionSource
}

// ReanchorHint describes both ways to clear a Beeper re-anchor hold.
func ReanchorHint(sourceID int64, accountID string) string {
	return fmt.Sprintf(
		"If the account still exists: msgvault sync-beeper reanchor --account %s. If it is gone: msgvault update-account --source-id %d --history-only.",
		accountID, sourceID,
	)
}

// ConfigFilterHint describes how to resolve a source excluded by config or
// omitted from an allowlist.
func ConfigFilterHint(sourceID int64, sourceType, identifier, reason string) string {
	switch sourceType {
	case "beeper":
		switch reason {
		case AttentionReasonExcludedByConfig:
			return fmt.Sprintf("Excluded by beeper.exclude_accounts. Remove %q from exclude_accounts and run 'msgvault daemon restart' to resume syncing, or run 'msgvault update-account --source-id %d --history-only' to keep it as history.", identifier, sourceID)
		case AttentionReasonNotInAllowlist:
			return fmt.Sprintf("Not in beeper.accounts. Add %q to beeper.accounts and run 'msgvault daemon restart' to resume syncing, or run 'msgvault update-account --source-id %d --history-only' to keep it as history.", identifier, sourceID)
		}
	case "chatwoot":
		switch reason {
		case AttentionReasonExcludedByConfig:
			return "Excluded by chatwoot.exclude_inboxes. Remove it from exclude_inboxes and run 'msgvault daemon restart' to resume syncing."
		case AttentionReasonNotInAllowlist:
			return "Not in chatwoot.inboxes. Add it to chatwoot.inboxes and run 'msgvault daemon restart' to resume syncing."
		}
	case "gcal":
		if reason == AttentionReasonNotInAllowlist {
			return "Not in gcal.calendars. Add it to gcal.calendars and run 'msgvault daemon restart' to resume syncing."
		}
	}
	return ""
}

// Transition reports a source entering or leaving the failing state.
type Transition struct {
	Source

	// Failing is true when the source started failing. False means it is no
	// longer failing: it synced successfully, or it was retired or removed.
	Failing bool
}

type key struct{ sourceType, identifier string }

// Monitor keeps the current lists of failing and attention-requiring sources,
// read from sync history, and reports each change. It is safe for concurrent
// use.
type Monitor struct {
	list    func(context.Context) (Snapshot, error)
	notify  func(Transition)
	logger  *slog.Logger
	refresh chan struct{}

	refreshMu sync.Mutex // serializes Refresh
	// baseline closes when the first Refresh ends, whether or not it loaded.
	baseline     chan struct{}
	baselineOnce sync.Once

	mu        sync.Mutex
	failing   []Source
	attention []AttentionSource
	loaded    bool
}

// NewMonitor returns a monitor that reads failing sources with list and
// calls notify, when non-nil, for each source that starts or stops failing.
func NewMonitor(list func(context.Context) ([]Source, error), notify func(Transition), logger *slog.Logger) *Monitor {
	return NewSnapshotMonitor(func(ctx context.Context) (Snapshot, error) {
		sources, err := list(ctx)
		if err != nil {
			return Snapshot{}, err
		}
		return Snapshot{Failing: sources}, nil
	}, notify, logger)
}

// NewSnapshotMonitor returns a monitor that reads both failing and
// attention-requiring sources in one snapshot, calling notify on failing-state
// transitions and logging attention-state transitions.
func NewSnapshotMonitor(list func(context.Context) (Snapshot, error), notify func(Transition), logger *slog.Logger) *Monitor {
	if logger == nil {
		logger = slog.Default()
	}
	return &Monitor{
		list: list, notify: notify, logger: logger,
		refresh: make(chan struct{}, 1), baseline: make(chan struct{}),
	}
}

// Baseline is closed once the first Refresh has ended. A sync attempt that
// waits for it is compared against the baseline instead of becoming part of
// it, so its failure is reported.
func (m *Monitor) Baseline() <-chan struct{} {
	return m.baseline
}

// Refresh reloads the failing and attention-requiring sources and reports
// changes since the last load. The first load is the baseline and reports
// nothing, so a restart does not announce sources that were already failing
// or awaiting attention.
func (m *Monitor) Refresh(ctx context.Context) error {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	defer m.baselineOnce.Do(func() { close(m.baseline) })
	current, err := m.list(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	previousFailing, previousAttention, loaded := m.failing, m.attention, m.loaded
	m.failing, m.attention, m.loaded = current.Failing, current.Attention, true
	m.mu.Unlock()
	if !loaded {
		return nil
	}
	if m.notify != nil {
		before := make(map[key]bool, len(previousFailing))
		for _, src := range previousFailing {
			before[key{src.SourceType, src.Identifier}] = true
		}
		now := make(map[key]bool, len(current.Failing))
		for _, src := range current.Failing {
			k := key{src.SourceType, src.Identifier}
			now[k] = true
			if !before[k] {
				m.notify(Transition{Source: src, Failing: true})
			}
		}
		for _, src := range previousFailing {
			if !now[key{src.SourceType, src.Identifier}] {
				m.notify(Transition{Source: src, Failing: false})
			}
		}
	}
	beforeAtt := make(map[key]string, len(previousAttention))
	for _, src := range previousAttention {
		beforeAtt[key{src.SourceType, src.Identifier}] = src.Reason
	}
	nowAtt := make(map[key]bool, len(current.Attention))
	for _, src := range current.Attention {
		k := key{src.SourceType, src.Identifier}
		nowAtt[k] = true
		if beforeAtt[k] != src.Reason {
			m.logger.Warn("source needs attention",
				"source_id", src.SourceID,
				"source_type", src.SourceType,
				"identifier", src.Identifier,
				"reason", src.Reason,
				"hint", src.Hint)
		}
	}
	for _, src := range previousAttention {
		if !nowAtt[key{src.SourceType, src.Identifier}] {
			m.logger.Info("source no longer needs attention",
				"source_id", src.SourceID,
				"source_type", src.SourceType,
				"identifier", src.Identifier,
				"reason", src.Reason)
		}
	}
	return nil
}

// Poke asks Run to refresh soon, for example after a sync attempt ends.
func (m *Monitor) Poke() {
	if m == nil {
		return
	}
	select {
	case m.refresh <- struct{}{}:
	default:
	}
}

// Run refreshes now, after each Poke, and every interval until ctx ends.
func (m *Monitor) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := m.Refresh(ctx); err != nil && ctx.Err() == nil {
			m.logger.Warn("could not check for failing sources", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-m.refresh:
		}
	}
}

// Snapshot returns the failing and attention-requiring sources from the last
// refresh.
func (m *Monitor) Snapshot() Snapshot {
	if m == nil {
		return Snapshot{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return Snapshot{
		Failing:   append([]Source(nil), m.failing...),
		Attention: append([]AttentionSource(nil), m.attention...),
	}
}

// Failing returns the sources failing at the last refresh.
func (m *Monitor) Failing() []Source {
	return m.Snapshot().Failing
}

// Attention returns the unschedulable sources needing attention at the last
// refresh.
func (m *Monitor) Attention() []AttentionSource {
	return m.Snapshot().Attention
}

// CommandNotifier runs argv once per transition, in the background, with the
// transition described in MSGVAULT_SYNC_ALERT_* environment variables. A
// failed or slow command is logged and never affects syncing.
func CommandNotifier(ctx context.Context, argv []string, logger *slog.Logger) func(Transition) {
	if len(argv) == 0 {
		return nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	return func(tr Transition) {
		go func() {
			runCtx, cancel := context.WithTimeout(ctx, commandTimeout)
			defer cancel()
			cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...) //nolint:gosec // The operator configures this command.
			cmd.Env = append(os.Environ(), commandEnv(tr)...)
			cmd.WaitDelay = commandWaitDelay
			var out bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &out
			// Stopping the command takes its helpers with it; one that
			// finishes may leave a program running.
			if err := processtree.Run(runCtx, cmd, processtree.Options{LeaveRunning: true}); err != nil {
				logger.Warn("sync alert command failed",
					"source_type", tr.SourceType,
					"identifier", tr.Identifier,
					"error", err,
					"output", out.String())
			}
		}()
	}
}

func commandEnv(tr Transition) []string {
	state := "cleared"
	if tr.Failing {
		state = "failing"
	}
	return []string{
		"MSGVAULT_SYNC_ALERT_STATE=" + state,
		"MSGVAULT_SYNC_ALERT_SOURCE_TYPE=" + tr.SourceType,
		"MSGVAULT_SYNC_ALERT_IDENTIFIER=" + tr.Identifier,
		"MSGVAULT_SYNC_ALERT_CONSECUTIVE_FAILURES=" + strconv.Itoa(tr.ConsecutiveFailures),
		"MSGVAULT_SYNC_ALERT_LAST_ERROR=" + tr.LastError,
		"MSGVAULT_SYNC_ALERT_FAILING_SINCE=" + formatTime(tr.FailingSince),
		"MSGVAULT_SYNC_ALERT_LAST_SUCCESS_AT=" + formatTime(tr.LastSuccessAt),
	}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
