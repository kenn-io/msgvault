// Package readgate coordinates API reads and snapshot refreshes during backup freezes.
package readgate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

// maxReportedBlockingReaders bounds how many blocking API reads are listed in
// one backup_readers_busy error message.
const maxReportedBlockingReaders = 5

// errBackupFreezeCanceled is the cancellation cause supplied when a backup
// freeze interrupts an in-flight API read or background snapshot refresh so it
// releases its SQLite read mark before the WAL checkpoint starts.
var errBackupFreezeCanceled = errors.New("canceled by backup freeze")

// Gate tracks in-flight HTTP API reads that bypass the serial
// operation gate and holds new ones while a backup freeze is active.
// Its zero value is ready for use.
type Gate struct {
	mu          sync.Mutex
	frozen      bool
	frozenSince time.Time
	unfrozen    chan struct{}
	drained     chan struct{}
	nextID      uint64
	active      map[uint64]*activeAPIRead
}

type activeAPIRead struct {
	id        uint64
	method    string
	path      string
	startedAt time.Time
	cancel    context.CancelCauseFunc
}

// Enter admits one API read, waiting up to waitLimit while a backup freeze is
// active. On admission it returns a cancellable child context and a finish
// function that must be deferred so the reader is untracked on return or panic.
func (g *Gate) Enter(
	ctx context.Context,
	method string,
	path string,
	waitLimit time.Duration,
	now func() time.Time,
) (readCtx context.Context, finish func(), busy bool, ctxErr error) {
	var waitTimer *time.Timer
	var waitCh <-chan time.Time
	defer func() {
		if waitTimer != nil {
			waitTimer.Stop()
		}
	}()

	for {
		g.mu.Lock()
		if !g.frozen {
			g.nextID++
			id := g.nextID
			readCtx, cancel := context.WithCancelCause(ctx)
			if g.active == nil {
				g.active = make(map[uint64]*activeAPIRead)
			}
			g.active[id] = &activeAPIRead{
				id:        id,
				method:    method,
				path:      path,
				startedAt: now(),
				cancel:    cancel,
			}
			g.mu.Unlock()
			var once sync.Once
			finish := func() {
				once.Do(func() {
					cancel(nil)
					g.mu.Lock()
					delete(g.active, id)
					if g.frozen && len(g.active) == 0 && g.drained != nil {
						close(g.drained)
						g.drained = nil
					}
					g.mu.Unlock()
				})
			}
			return readCtx, finish, false, nil
		}
		unfrozen := g.unfrozen
		g.mu.Unlock()

		if err := ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		if waitTimer == nil {
			if waitLimit <= 0 {
				return nil, nil, true, nil
			}
			waitTimer = time.NewTimer(waitLimit)
			waitCh = waitTimer.C
		}
		select {
		case <-unfrozen:
			if err := ctx.Err(); err != nil {
				return nil, nil, false, err
			}
		case <-waitCh:
			return nil, nil, true, nil
		case <-ctx.Done():
			return nil, nil, false, ctx.Err()
		}
	}
}

// Pause blocks new API reads, waits up to grace for in-flight reads to finish
// cleanly, then cancels any remaining in-flight reads and waits for them to
// exit within ctx. If any reader is still active when ctx ends, Pause unblocks
// waiting reads and returns an error naming the blocking request path(s) and age.
func (g *Gate) Pause(
	ctx context.Context,
	grace time.Duration,
	now func() time.Time,
	logger *slog.Logger,
) (func(), error) {
	g.mu.Lock()
	g.frozen = true
	g.frozenSince = now()
	g.unfrozen = make(chan struct{})
	var drained chan struct{}
	if len(g.active) > 0 {
		drained = make(chan struct{})
		g.drained = drained
	}
	g.mu.Unlock()

	var once sync.Once
	unfreeze := func() {
		once.Do(func() {
			g.mu.Lock()
			if g.frozen {
				g.frozen = false
				g.frozenSince = time.Time{}
				if g.unfrozen != nil {
					close(g.unfrozen)
					g.unfrozen = nil
				}
				g.drained = nil
			}
			g.mu.Unlock()
		})
	}

	if drained == nil {
		return unfreeze, nil
	}

	if deadline, ok := ctx.Deadline(); ok && grace > 0 {
		if remaining := time.Until(deadline); remaining <= 0 {
			err := g.blockingReadersError(now(), ctx.Err())
			unfreeze()
			return nil, err
		} else if half := remaining / 2; half < grace {
			grace = half
		}
	}

	if grace > 0 {
		graceTimer := time.NewTimer(grace)
		select {
		case <-drained:
			graceTimer.Stop()
			return unfreeze, nil
		case <-ctx.Done():
			graceTimer.Stop()
			if g.isDrained() {
				return unfreeze, nil
			}
			err := g.blockingReadersError(now(), ctx.Err())
			unfreeze()
			return nil, err
		case <-graceTimer.C:
		}
	}

	if g.cancelActive(now(), logger) {
		return unfreeze, nil
	}

	select {
	case <-drained:
		return unfreeze, nil
	default:
	}

	select {
	case <-drained:
		return unfreeze, nil
	case <-ctx.Done():
		if g.isDrained() {
			return unfreeze, nil
		}
		err := g.blockingReadersError(now(), ctx.Err())
		unfreeze()
		return nil, err
	}
}

func (g *Gate) isDrained() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.active) == 0
}

// cancelActive cancels every currently active API read and reports whether no
// active reads remain.
func (g *Gate) cancelActive(now time.Time, logger *slog.Logger) bool {
	g.mu.Lock()
	if len(g.active) == 0 {
		g.mu.Unlock()
		return true
	}
	readers := make([]*activeAPIRead, 0, len(g.active))
	for _, r := range g.active {
		readers = append(readers, r)
	}
	g.mu.Unlock()

	for _, r := range readers {
		if logger != nil {
			logger.Warn("canceling in-flight API read for backup freeze",
				"method", r.method,
				"path", r.path,
				"age", formatReaderAge(now.Sub(r.startedAt)),
			)
		}
		r.cancel(errBackupFreezeCanceled)
	}
	return false
}

func (g *Gate) blockingReadersError(now time.Time, cause error) error {
	g.mu.Lock()
	readers := make([]*activeAPIRead, 0, len(g.active))
	for _, r := range g.active {
		readers = append(readers, r)
	}
	g.mu.Unlock()

	if len(readers) == 0 {
		return fmt.Errorf("in-flight API reads did not stop: %w", cause)
	}
	slices.SortFunc(readers, func(a, b *activeAPIRead) int {
		if c := a.startedAt.Compare(b.startedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})

	shown := min(len(readers), maxReportedBlockingReaders)
	parts := make([]string, 0, shown)
	for _, r := range readers[:shown] {
		parts = append(parts, fmt.Sprintf("%s %s (running for %s)",
			r.method, r.path, formatReaderAge(now.Sub(r.startedAt))))
	}
	extra := ""
	if len(readers) > shown {
		extra = fmt.Sprintf(" (+%d more)", len(readers)-shown)
	}
	noun := "read"
	if len(readers) > 1 {
		noun = "reads"
	}
	return fmt.Errorf("in-flight API %s did not stop: %s%s: %w",
		noun, strings.Join(parts, ", "), extra, cause)
}

func (g *Gate) FrozenSince() (time.Time, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.frozen {
		return time.Time{}, false
	}
	return g.frozenSince, true
}

func formatReaderAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d >= time.Second {
		return d.Round(time.Second).String()
	}
	return d.Round(time.Millisecond).String()
}
