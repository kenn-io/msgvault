package readgate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// snapshotComputeTimeout bounds one background snapshot computation, which
// runs on the server's lifetime context rather than a request's.
const snapshotComputeTimeout = 2 * time.Minute

// errSnapshotWaitTimeout distinguishes a caller wait budget from a failed computation.
var errSnapshotWaitTimeout = fmt.Errorf("snapshot wait budget exceeded: %w", context.DeadlineExceeded)

// SnapshotCache serves an expensive read with bounded latency. Each Get
// starts (or joins) a fresh computation and waits up to a budget; when the
// computation is slower than that and an earlier result exists, the earlier
// result is returned as stale while the computation finishes in the
// background and replaces it. With no earlier result the caller waits.
type SnapshotCache[T any] struct {
	// Logger records refreshes that fail while an earlier value is served;
	// nil uses the default logger.
	Logger *slog.Logger
	// FreshFor, when positive, serves a value younger than it and read at
	// the caller's version as current without waiting, so a caller that
	// retries after a slow computation gets the result it started. Past half
	// its age a background refresh keeps the value warm. A value from another
	// version, or an older one, still serves as the stale fallback. Zero
	// waits on a fresh computation every time.
	FreshFor time.Duration

	mu            sync.Mutex
	paused        bool
	entries       map[string]*snapshotEntry[T]
	activeFlights map[*snapshotFlight[T]]struct{}
}

type snapshotEntry[T any] struct {
	value   T
	asOf    time.Time
	version string
	has     bool
	flight  *snapshotFlight[T]
}

type snapshotFlight[T any] struct {
	done      chan struct{}
	startedAt time.Time
	cancel    context.CancelCauseFunc
	value     T
	asOf      time.Time
	version   string
	err       error
}

func (c *SnapshotCache[T]) Get(
	reqCtx context.Context,
	lifetimeCtx context.Context,
	key string,
	wait time.Duration,
	compute func(context.Context) (T, error),
) (T, time.Time, bool, error) {
	return c.GetVersion(reqCtx, lifetimeCtx, key, "", wait, false, compute)
}

// GetVersion is Get for a value that version identifies, such as a revision
// the computation depends on; only a value read at the same version is
// served as fresh. An optional read at the version of the earlier value
// returns that value at once instead of waiting for the refresh.
func (c *SnapshotCache[T]) GetVersion(
	reqCtx context.Context,
	lifetimeCtx context.Context,
	key, version string,
	wait time.Duration,
	optional bool,
	compute func(context.Context) (T, error),
) (T, time.Time, bool, error) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]*snapshotEntry[T])
	}
	entry := c.entries[key]
	if entry == nil {
		entry = &snapshotEntry[T]{}
		c.entries[key] = entry
	}
	if c.FreshFor > 0 && entry.has && entry.version == version {
		if age := time.Since(entry.asOf); age < c.FreshFor {
			if !c.paused && age >= c.FreshFor/2 && entry.flight == nil {
				c.startLocked(reqCtx, lifetimeCtx, key, version, entry, compute)
			}
			value, asOf := entry.value, entry.asOf
			c.mu.Unlock()
			return value, asOf, false, nil
		}
	}
	if c.paused {
		hasPrevious, previous, previousAsOf := entry.has, entry.value, entry.asOf
		c.mu.Unlock()
		var zero T
		if hasPrevious {
			return previous, previousAsOf, true, nil
		}
		return zero, time.Time{}, false, errBackupFreezeCanceled
	}
	flight := entry.flight
	if flight == nil || flight.version != version {
		// A computation for an older version cannot answer this caller.
		flight = c.startLocked(reqCtx, lifetimeCtx, key, version, entry, compute)
	}
	hasPrevious, previous, previousAsOf, sameVersion := entry.has, entry.value, entry.asOf, entry.version == version
	c.mu.Unlock()

	var zero T
	if !hasPrevious {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-flight.done:
			return flight.value, flight.asOf, false, flight.err
		case <-timer.C:
			if err := reqCtx.Err(); err != nil {
				return zero, time.Time{}, false, err
			}
			return zero, time.Time{}, false, errSnapshotWaitTimeout
		case <-reqCtx.Done():
			return zero, time.Time{}, false, reqCtx.Err()
		}
	}
	if optional && sameVersion {
		wait = 0
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-flight.done:
		if flight.err == nil {
			return flight.value, flight.asOf, false, nil
		}
	case <-timer.C:
	case <-reqCtx.Done():
		return zero, time.Time{}, false, reqCtx.Err()
	}
	if err := reqCtx.Err(); err != nil {
		return zero, time.Time{}, false, err
	}
	return previous, previousAsOf, true, nil
}

// startLocked starts a computation for entry at version; c.mu must be held.
func (c *SnapshotCache[T]) startLocked(
	reqCtx context.Context,
	lifetimeCtx context.Context,
	key string,
	version string,
	entry *snapshotEntry[T],
	compute func(context.Context) (T, error),
) *snapshotFlight[T] {
	// Correlate a shared refresh with the request that started it, while
	// keeping cancellation tied to the server's lifetime (or a backup freeze).
	baseCtx := sqltrace.WithRequestID(lifetimeCtx, sqltrace.RequestIDFromContext(reqCtx))
	flightCtx, cancelFlight := context.WithCancelCause(baseCtx)
	flight := &snapshotFlight[T]{
		done:      make(chan struct{}),
		startedAt: time.Now(),
		cancel:    cancelFlight,
		version:   version,
	}
	entry.flight = flight
	if c.activeFlights == nil {
		c.activeFlights = make(map[*snapshotFlight[T]]struct{})
	}
	c.activeFlights[flight] = struct{}{}
	go c.run(lifetimeCtx, flightCtx, cancelFlight, key, entry, flight, compute)
	return flight
}

func (c *SnapshotCache[T]) run(
	lifetimeCtx context.Context,
	flightCtx context.Context,
	cancelFlight context.CancelCauseFunc,
	key string,
	entry *snapshotEntry[T],
	flight *snapshotFlight[T],
	compute func(context.Context) (T, error),
) {
	defer cancelFlight(nil)
	ctx, cancel := context.WithTimeout(flightCtx, snapshotComputeTimeout)
	defer cancel()
	asOf := time.Now()
	value, err := compute(ctx)
	interrupted := errors.Is(context.Cause(flightCtx), errBackupFreezeCanceled)
	c.mu.Lock()
	delete(c.activeFlights, flight)
	// A computation that a newer version superseded must not replace its
	// result; it still fills an empty entry.
	if err == nil && (entry.flight == flight || !entry.has) {
		entry.value, entry.asOf, entry.version, entry.has = value, asOf, flight.version, true
	} else if entry.has && lifetimeCtx.Err() == nil && !interrupted {
		// Callers are being served the earlier value as stale; without this
		// log a persistent failure would stay invisible.
		logger := c.Logger
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("snapshot refresh failed; serving the previous value",
			"key", key, "as_of", entry.asOf, "error", err)
	}
	flight.value, flight.asOf, flight.err = value, asOf, err
	close(flight.done)
	if entry.flight == flight {
		entry.flight = nil
	}
	c.mu.Unlock()
}

// Pause cancels any running background snapshot computations, prevents new
// ones from starting while paused, and waits for active computations to exit
// within ctx.
func (c *SnapshotCache[T]) Pause(ctx context.Context, label string) (func(), error) {
	c.mu.Lock()
	c.paused = true
	flights := make([]*snapshotFlight[T], 0, len(c.activeFlights))
	for flight := range c.activeFlights {
		flights = append(flights, flight)
	}
	c.mu.Unlock()

	for _, flight := range flights {
		flight.cancel(errBackupFreezeCanceled)
	}

	var once sync.Once
	resume := func() {
		once.Do(func() {
			c.mu.Lock()
			c.paused = false
			c.mu.Unlock()
		})
	}

	for _, flight := range flights {
		select {
		case <-flight.done:
		case <-ctx.Done():
			c.mu.Lock()
			var oldest time.Time
			for active := range c.activeFlights {
				if oldest.IsZero() || active.startedAt.Before(oldest) {
					oldest = active.startedAt
				}
			}
			c.paused = false
			c.mu.Unlock()
			if !oldest.IsZero() {
				return nil, fmt.Errorf("the background %s did not stop (running for %s): %w",
					label, formatReaderAge(time.Since(oldest)), ctx.Err())
			}
			return nil, fmt.Errorf("the background %s did not stop: %w", label, ctx.Err())
		}
	}
	return resume, nil
}
