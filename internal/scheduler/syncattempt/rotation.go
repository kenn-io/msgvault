package syncattempt

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler"
)

// Rotation orders scheduled accounts starting from the
// account after the previous run's last attempt. While follow-ups resume runs
// that yielded to queued work, it also holds the accounts the current pass has
// visited. Like the rotation, this lives only in the daemon; a restart begins
// a new pass.
type Rotation struct {
	// Record reports completed and failed attempts to the daemon when set.
	Record func(context.Context, string, string, error) error

	mu      sync.Mutex
	next    string
	visited map[string]bool
	// passOpen reports that a pass has started and not yet completed.
	passOpen bool
}

func (r *Rotation) order(accountIDs []string) []string {
	r.mu.Lock()
	next := r.next
	r.mu.Unlock()
	start := slices.Index(accountIDs, next)
	if start <= 0 {
		return slices.Clone(accountIDs)
	}
	return append(slices.Clone(accountIDs[start:]), accountIDs[:start]...)
}

func (r *Rotation) resumeAt(accountID string) {
	r.mu.Lock()
	r.next = accountID
	r.mu.Unlock()
}

// remaining returns the accounts in rotation order that the current pass has
// not visited. A fresh trigger starts a new pass unless preserveOpen is set
// and a pass is unfinished. A continuation after a completed pass has no work.
func (r *Rotation) remaining(accountIDs []string, continuation, preserveOpen bool) []string {
	ordered := r.order(accountIDs)
	r.mu.Lock()
	defer r.mu.Unlock()
	if continuation && !r.passOpen {
		return nil
	}
	if !continuation && (!preserveOpen || !r.passOpen) {
		r.visited = nil
	}
	r.passOpen = true
	left := slices.DeleteFunc(slices.Clone(ordered), func(id string) bool { return r.visited[id] })
	if len(left) == 0 {
		r.visited = nil
		return ordered
	}
	return left
}

func (r *Rotation) visit(accountID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.visited == nil {
		r.visited = make(map[string]bool)
	}
	r.visited[accountID] = true
}

// completePass reports whether every account has had its turn in the current
// pass, and if so clears the progress so the next run starts a new pass.
func (r *Rotation) completePass(accountIDs []string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if slices.ContainsFunc(accountIDs, func(id string) bool { return !r.visited[id] }) {
		return false
	}
	r.visited = nil
	r.passOpen = false
	return true
}

// PreemptionPolicy determines how a scheduled sync yields to queued work.
type PreemptionPolicy bool

const (
	Cooperative PreemptionPolicy = false
	Canceling   PreemptionPolicy = true
)

// Run keeps per-account failures isolated while
// rebuilding analytics after any import attempt, since even a failed or
// canceled attempt may have committed messages from healthy chats. An
// attempt that reports it stopped early, or a spent budget (shouldStop)
// before the next account, ends the job; the rotation starts the next run
// with the next account.
//
// A pass gives every account one turn, whether the account finishes, fails, or
// stops at a boundary; stopped accounts resume from their own cursors on their
// next turn. A run asked to yield gets a follow-up from the scheduler, which
// visits only the accounts the pass has not reached. Inline also retains that
// progress when a tick or request merges into an unfinished pass. Beeper starts
// a new pass for any fresh trigger. A yielded run that completes a pass defers
// until the next trigger.
func (r *Rotation) Run(
	ctx context.Context,
	sourceType string,
	preemption PreemptionPolicy,
	accountIDs []string,
	shouldStop func() bool,
	attempt func(string) (bool, error),
	rebuild func() error,
) error {
	var errs []error
	attempted := 0
	resumeAt := ""
	canceling := preemption == Canceling
	continuation := jobctx.Continuation(ctx)
	preserveOpen := canceling
	ordered := r.remaining(accountIDs, continuation, preserveOpen)
	if len(ordered) == 0 {
		return scheduler.ErrDeferUntilNextTrigger
	}
	for idx, accountID := range ordered {
		if ctx.Err() != nil {
			// Cancelled between accounts (a yield or shutdown): start here next.
			resumeAt = accountID
			break
		}
		if attempted > 0 && shouldStop != nil && shouldStop() {
			resumeAt = accountID
			break
		}
		attempted++
		stopped, err := attempt(accountID)
		if r.Record != nil && (err != nil || !stopped) {
			_ = r.Record(ctx, sourceType, accountID, err)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", sourceType, accountID, err))
		}
		if ctx.Err() == nil || (canceling && err == nil) {
			r.visit(accountID)
		}
		if stopped || ctx.Err() != nil {
			// A large account must not consume every tick. Its own cursors
			// preserve progress while the next account gets a turn.
			resumeAt = ordered[(idx+1)%len(ordered)]
			break
		}
	}
	r.resumeAt(resumeAt)
	if attempted > 0 {
		if err := rebuild(); err != nil {
			errs = append(errs, err)
		}
	}
	if ctx.Err() != nil && (!canceling || !jobctx.YieldedToWaiter(ctx)) {
		errs = append(errs, ctx.Err())
		return errors.Join(errs...)
	}
	if r.completePass(accountIDs) && jobctx.PreemptionRequested(ctx) {
		return errors.Join(append([]error{scheduler.ErrDeferUntilNextTrigger}, errs...)...)
	}
	if canceling && ctx.Err() != nil {
		errs = append(errs, ctx.Err())
	}
	return errors.Join(errs...)
}
