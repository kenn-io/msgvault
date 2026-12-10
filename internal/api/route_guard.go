package api

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const (
	changeFeedConcurrency     = 2
	mediaSearchConcurrency    = 2
	visualCoverageConcurrency = 1
	defaultRouteSlotWait      = 5 * time.Second
)

// routeSlotSemaphore enforces a server-wide concurrency cap for a resource-
// intensive route, letting bursts queue briefly instead of immediately failing
// with 429 while still bounding server load.
type routeSlotSemaphore struct {
	route string
	slots chan struct{}
}

func newRouteSlotSemaphore(route string, capacity int) *routeSlotSemaphore {
	return &routeSlotSemaphore{
		route: route,
		slots: make(chan struct{}, capacity),
	}
}

func (sem *routeSlotSemaphore) acquire(
	ctx context.Context, waitLimit time.Duration,
) (release func(), waited time.Duration, acquired bool, ctxErr error) {
	select {
	case sem.slots <- struct{}{}:
		return sem.releaseFunc(), 0, true, nil
	default:
	}

	if err := ctx.Err(); err != nil {
		return nil, 0, false, err
	}

	waitStart := time.Now()
	timer := time.NewTimer(waitLimit)
	defer timer.Stop()

	select {
	case sem.slots <- struct{}{}:
		return sem.releaseFunc(), time.Since(waitStart), true, nil
	case <-ctx.Done():
		return nil, time.Since(waitStart), false, ctx.Err()
	case <-timer.C:
		return nil, time.Since(waitStart), false, nil
	}
}

func (sem *routeSlotSemaphore) releaseFunc() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			<-sem.slots
		})
	}
}

func addRouteQueueTiming(w http.ResponseWriter, route string, waited time.Duration) {
	if waited <= 0 {
		return
	}
	w.Header().Add("Server-Timing", fmt.Sprintf("route-queue;dur=%.3f;desc=%q",
		float64(waited)/float64(time.Millisecond), route))
}

// acquireRouteSlot acquires one server-wide concurrency slot for sem, waiting
// up to s.routeSlotWait. It records queue wait duration via Server-Timing and
// structured logging, and writes a 429 or 503 error response when unable to
// acquire a slot.
func (s *Server) acquireRouteSlot(
	w http.ResponseWriter,
	r *http.Request,
	sem *routeSlotSemaphore,
	busyCode string,
	busyMessage string,
) (func(), bool) {
	if sem == nil {
		return func() {}, true
	}
	waitLimit := s.routeSlotWait
	if waitLimit <= 0 {
		waitLimit = defaultRouteSlotWait
	}
	release, waited, acquired, ctxErr := sem.acquire(r.Context(), waitLimit)
	addRouteQueueTiming(w, sem.route, waited)
	if acquired {
		if waited > 0 && s.logger != nil {
			s.logger.Info("route concurrency slot queued",
				"route", sem.route,
				"wait_ms", waited.Milliseconds(),
				"request_id", requestIDFromContext(r.Context()),
			)
		}
		return release, true
	}
	if ctxErr != nil {
		if !s.writeIfContextError(w, ctxErr) {
			writeError(w, http.StatusServiceUnavailable, "query_canceled", "the request was canceled before it completed")
		}
		return nil, false
	}
	if s.logger != nil {
		s.logger.Warn("route concurrency slot saturated",
			"route", sem.route,
			"wait_ms", waited.Milliseconds(),
			"request_id", requestIDFromContext(r.Context()),
		)
	}
	if busyCode == "" {
		writeRateLimitExceededWithScope(w, sem.route, time.Second)
		return nil, false
	}
	w.Header().Set("Retry-After", "1")
	w.Header().Set(rateLimitScopeHeader, sem.route)
	writeError(w, http.StatusTooManyRequests, busyCode, busyMessage)
	return nil, false
}
