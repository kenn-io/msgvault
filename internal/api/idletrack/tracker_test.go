package idletrack

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type trackerFixture struct {
	tracker *Tracker
	fired   chan struct{}
}

func newTrackerFixture(t *testing.T, timeout time.Duration) *trackerFixture {
	t.Helper()
	fired := make(chan struct{}, 1)
	return &trackerFixture{
		tracker: New(timeout, func() { fired <- struct{}{} }),
		fired:   fired,
	}
}

func (f *trackerFixture) run(t *testing.T) {
	t.Helper()
	go f.tracker.Run(t.Context())
}

func (f *trackerFixture) requireNotFiredWithin(t *testing.T, d time.Duration, msg string) {
	t.Helper()
	select {
	case <-f.fired:
		require.FailNow(t, msg)
	case <-time.After(d):
	}
}

func (f *trackerFixture) requireFiredWithin(t *testing.T, d time.Duration, msg string) {
	t.Helper()
	select {
	case <-f.fired:
	case <-time.After(d):
		require.FailNow(t, msg)
	}
}

func serveTrackedNoContent(t *testing.T, tracker *Tracker) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	tracker.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	return rec
}

func TestTrackerExternalRequestResetsIdle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newTrackerFixture(t, 200*time.Millisecond)
		f.run(t)
		synctest.Sleep(50 * time.Millisecond)
		rec := serveTrackedNoContent(t, f.tracker)
		require.Equal(t, http.StatusNoContent, rec.Code)
		f.requireNotFiredWithin(t, 175*time.Millisecond, "idle fired before reset timeout elapsed")
		f.requireFiredWithin(t, 50*time.Millisecond, "idle did not fire after external activity")
	})
}

func TestTrackerInternalWorkBlocksIdle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newTrackerFixture(t, 20*time.Millisecond)
		done, ok := f.tracker.BeginWork()
		require.True(t, ok, "BeginWork")
		f.run(t)

		f.requireNotFiredWithin(t, 35*time.Millisecond, "idle fired while internal work was active")

		done()
		f.requireFiredWithin(t, 80*time.Millisecond, "idle did not fire after internal work ended")
	})
}

func TestTrackerRejectsRequestsAfterDrainStarts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newTrackerFixture(t, 1*time.Millisecond)
		f.run(t)

		f.requireFiredWithin(t, time.Second, "idle did not fire")

		rec := serveTrackedNoContent(t, f.tracker)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

		done, ok := f.tracker.BeginWork()
		assert.False(t, ok, "BeginWork after draining")
		done()
	})
}
