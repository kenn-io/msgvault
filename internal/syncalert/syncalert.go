// Package syncalert tracks sources whose syncs keep failing and reports when
// one starts or stops failing.
package syncalert

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/jobctx"
)

// FailingThreshold is the number of consecutive failed sync attempts after
// which a source counts as failing. One failure is often a network blip;
// three in a row is a source that needs attention.
const FailingThreshold = 3

// commandTimeout bounds one run of the configured alert command.
const commandTimeout = 30 * time.Second

// Source is one source's run of consecutive failed sync attempts.
type Source struct {
	SourceType          string
	Identifier          string
	ConsecutiveFailures int
	// FailingSince is when the first failure of the current run happened.
	FailingSince time.Time
	// LastSuccessAt is when the source last synced successfully; zero when
	// no success is known.
	LastSuccessAt time.Time
	LastError     string
}

// Transition reports a source entering or leaving the failing state.
type Transition struct {
	Source
	// Failing is true when the source started failing and false when it
	// synced successfully again.
	Failing bool
}

type key struct{ sourceType, identifier string }

// Tracker counts consecutive failed sync attempts per source. It is safe for
// concurrent use. The zero value is not usable; call NewTracker.
type Tracker struct {
	notify func(Transition)

	mu      sync.Mutex
	sources map[key]*Source
}

// NewTracker returns a tracker that calls notify, when non-nil, each time a
// source crosses FailingThreshold or recovers from it. notify runs on the
// caller's goroutine and must not block.
func NewTracker(notify func(Transition)) *Tracker {
	return &Tracker{notify: notify, sources: make(map[key]*Source)}
}

// Seed loads failure runs recorded before this process started, so a daemon
// restart neither hides a failing source nor reports it as newly failing.
func (t *Tracker) Seed(sources []Source) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, src := range sources {
		k := key{src.SourceType, src.Identifier}
		if _, ok := t.sources[k]; ok {
			continue
		}
		t.sources[k] = &src
	}
}

// Record counts the outcome of one sync attempt. A nil err is a success.
// Cancellation and yielding to other work are not outcomes and are ignored.
func (t *Tracker) Record(ctx context.Context, sourceType, identifier string, err error) {
	if t == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) ||
		errors.Is(err, jobctx.ErrYieldedToWaiter) || errors.Is(err, jobctx.ErrRunBudgetExceeded) {
		return
	}
	now := time.Now().UTC()
	k := key{sourceType, identifier}

	t.mu.Lock()
	src := t.sources[k]
	if src == nil {
		src = &Source{SourceType: sourceType, Identifier: identifier}
		t.sources[k] = src
	}
	var transition *Transition
	if err == nil {
		if src.ConsecutiveFailures >= FailingThreshold {
			transition = &Transition{Source: *src, Failing: false}
		}
		src.ConsecutiveFailures = 0
		src.FailingSince = time.Time{}
		src.LastError = ""
		src.LastSuccessAt = now
		if transition != nil {
			transition.LastSuccessAt = now
		}
	} else {
		if src.ConsecutiveFailures == 0 {
			src.FailingSince = now
		}
		src.ConsecutiveFailures++
		src.LastError = err.Error()
		if src.ConsecutiveFailures == FailingThreshold {
			transition = &Transition{Source: *src, Failing: true}
		}
	}
	t.mu.Unlock()

	if transition != nil && t.notify != nil {
		t.notify(*transition)
	}
}

// Failing returns the sources at or past FailingThreshold, ordered by type
// and identifier.
func (t *Tracker) Failing() []Source {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	var out []Source
	for _, src := range t.sources {
		if src.ConsecutiveFailures >= FailingThreshold {
			out = append(out, *src)
		}
	}
	t.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].SourceType != out[j].SourceType {
			return out[i].SourceType < out[j].SourceType
		}
		return out[i].Identifier < out[j].Identifier
	})
	return out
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
	state := "recovered"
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
