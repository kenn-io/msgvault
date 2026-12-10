// Package syncalert watches for sources whose syncs keep failing and reports
// when one starts or stops failing.
package syncalert

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

// FailingThreshold is the number of failed sync attempts in a row after
// which a source counts as failing. One failure is often a network blip;
// three in a row is a source that needs attention.
const FailingThreshold = 3

const (
	// commandTimeout bounds one run of the configured alert command.
	commandTimeout = 30 * time.Second
	// commandWaitDelay bounds the wait for output after the command is
	// stopped, in case a child it started still holds stdout open.
	commandWaitDelay = 5 * time.Second
)

// Source is one source's run of failed sync attempts since its last success.
type Source struct {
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

// Transition reports a source entering or leaving the failing state.
type Transition struct {
	Source

	// Failing is true when the source started failing. False means it is no
	// longer failing: it synced successfully, or it was retired or removed.
	Failing bool
}

type key struct{ sourceType, identifier string }

// Monitor keeps the current list of failing sources, read from sync
// history, and reports each change. It is safe for concurrent use.
type Monitor struct {
	list    func(context.Context) ([]Source, error)
	notify  func(Transition)
	logger  *slog.Logger
	refresh chan struct{}

	refreshMu sync.Mutex // serializes Refresh
	// baseline closes when the first Refresh ends, whether or not it loaded.
	baseline     chan struct{}
	baselineOnce sync.Once

	mu      sync.Mutex
	failing []Source
	loaded  bool
}

// NewMonitor returns a monitor that reads failing sources with list and
// calls notify, when non-nil, for each source that starts or stops failing.
func NewMonitor(list func(context.Context) ([]Source, error), notify func(Transition), logger *slog.Logger) *Monitor {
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

// Refresh reloads the failing sources and reports changes since the last
// load. The first load is the baseline and reports nothing, so a restart
// does not announce sources that were already failing.
func (m *Monitor) Refresh(ctx context.Context) error {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	defer m.baselineOnce.Do(func() { close(m.baseline) })
	current, err := m.list(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	previous, loaded := m.failing, m.loaded
	m.failing, m.loaded = current, true
	m.mu.Unlock()
	if !loaded || m.notify == nil {
		return nil
	}
	before := make(map[key]bool, len(previous))
	for _, src := range previous {
		before[key{src.SourceType, src.Identifier}] = true
	}
	now := make(map[key]bool, len(current))
	for _, src := range current {
		k := key{src.SourceType, src.Identifier}
		now[k] = true
		if !before[k] {
			m.notify(Transition{Source: src, Failing: true})
		}
	}
	for _, src := range previous {
		if !now[key{src.SourceType, src.Identifier}] {
			m.notify(Transition{Source: src, Failing: false})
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

// Failing returns the sources failing at the last refresh.
func (m *Monitor) Failing() []Source {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Source(nil), m.failing...)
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
			if out, err := cmd.CombinedOutput(); err != nil {
				logger.Warn("sync alert command failed",
					"source_type", tr.SourceType,
					"identifier", tr.Identifier,
					"error", err,
					"output", string(out))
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
