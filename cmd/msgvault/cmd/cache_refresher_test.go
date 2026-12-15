package cmd

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRefresherCoalescesRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		var runs atomic.Int32
		release := make(chan struct{})
		var mu sync.Mutex
		var seen []string
		r := newBackgroundCacheRefresher(t.Context(), func(ctx context.Context, id string) error {
			mu.Lock()
			seen = append(seen, id)
			mu.Unlock()
			if runs.Add(1) == 1 {
				<-release
			}
			return nil
		}, nil)

		require.True(r.Request("first"))
		synctest.Wait()
		require.True(r.Request("second"))
		require.True(r.Request("third"))
		require.True(r.Request("fourth"))
		close(release)
		synctest.Wait()

		assert.Equal(int32(2), runs.Load(), "requests during a run collapse into one follow-up")
		assert.Equal([]string{"first", "fourth"}, seen)
		require.NoError(r.Shutdown(t.Context()))
	})
}

func TestRefresherShutdownCancelsAndWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		started := make(chan struct{})
		var finished atomic.Bool
		r := newBackgroundCacheRefresher(t.Context(), func(ctx context.Context, id string) error {
			close(started)
			<-ctx.Done()
			time.Sleep(time.Second)
			finished.Store(true)
			return ctx.Err()
		}, nil)

		require.True(r.Request("sync"))
		<-started
		require.NoError(r.Shutdown(t.Context()))
		assert.True(finished.Load(), "Shutdown returns only after the running build stops")
		assert.False(r.Request("late"), "requests after shutdown are refused")
	})
}

func TestRefresherShutdownStopsDelayedRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		var runs atomic.Int32
		r := newBackgroundCacheRefresher(t.Context(), func(context.Context, string) error {
			runs.Add(1)
			return nil
		}, nil)
		r.RequestAfter(time.Hour, "startup")
		time.Sleep(30 * time.Minute)
		require.NoError(r.Shutdown(t.Context()))
		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Equal(int32(0), runs.Load())

		r2 := newBackgroundCacheRefresher(t.Context(), func(context.Context, string) error {
			runs.Add(1)
			return nil
		}, nil)
		r2.RequestAfter(time.Hour, "startup")
		time.Sleep(time.Hour + time.Second)
		synctest.Wait()
		assert.Equal(int32(1), runs.Load(), "delayed request fires after its delay")
		require.NoError(r2.Shutdown(t.Context()))
	})
}

func TestShutdownBackgroundCacheRefresherStopsDelayedRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		var runs atomic.Int32
		r := newBackgroundCacheRefresher(t.Context(), func(context.Context, string) error {
			runs.Add(1)
			return nil
		}, nil)
		r.RequestAfter(time.Hour, "startup")

		require.NoError(shutdownBackgroundCacheRefresher(r))
		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Zero(runs.Load(), "early startup cleanup cancels the delayed rebuild")
	})
}

func TestBuildCacheSubprocessWaitHonorsCancellation(t *testing.T) {
	require := require.New(t)
	buildCacheMu.Lock()
	locked := true
	unlock := func() {
		if locked {
			buildCacheMu.Unlock()
			locked = false
		}
	}
	t.Cleanup(unlock)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan error, 1)
	go func() {
		done <- buildCacheSubprocessMode(ctx, buildCacheModeAuto)
	}()

	select {
	case err := <-done:
		require.ErrorIs(err, context.Canceled)
	case <-time.After(5 * time.Second):
		unlock()
		<-done
		require.FailNow("canceled cache build must stop waiting for the in-process build lock")
	}
	unlock()
}

func TestRefresherRequestAfterKeepsOnlyEarliestTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		var runs atomic.Int32
		r := newBackgroundCacheRefresher(t.Context(), func(context.Context, string) error {
			runs.Add(1)
			return nil
		}, nil)

		r.RequestAfter(2*time.Hour, "later")
		r.RequestAfter(time.Hour, "sooner")
		r.RequestAfter(3*time.Hour, "latest")
		time.Sleep(time.Hour + time.Second)
		synctest.Wait()
		assert.Equal(int32(1), runs.Load(), "the earliest delayed request fires")

		time.Sleep(3 * time.Hour)
		synctest.Wait()
		assert.Equal(int32(1), runs.Load(), "later delayed requests were folded into the earliest")
		require.NoError(r.Shutdown(t.Context()))
	})
}

func TestRefresherOutstandingCoversDelayedRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		r := newBackgroundCacheRefresher(t.Context(), func(context.Context, string) error {
			<-release
			return nil
		}, nil)
		assert.False(t, r.Outstanding())
		r.RequestAfter(time.Hour, "startup")
		assert.True(t, r.Outstanding(), "a delayed rebuild keeps the cache replaceable")
		time.Sleep(time.Hour + time.Second)
		synctest.Wait()
		assert.True(t, r.Outstanding(), "a running rebuild keeps the cache replaceable")
		close(release)
		synctest.Wait()
		assert.False(t, r.Outstanding(), "nothing outstanding once the rebuild ends")
		require.NoError(t, r.Shutdown(t.Context()))
	})
}

func TestRefresherOutstandingWhileTimerStarts(t *testing.T) {
	for range 1000 {
		started := make(chan struct{})
		release := make(chan struct{})
		r := newBackgroundCacheRefresher(t.Context(), func(context.Context, string) error {
			close(started)
			<-release
			return nil
		}, nil)
		r.RequestAfter(time.Millisecond, "startup")
		var missed atomic.Bool
		var observers sync.WaitGroup
		for range 8 {
			observers.Go(func() {
				for {
					select {
					case <-started:
						return
					default:
						if !r.Outstanding() {
							missed.Store(true)
						}
					}
				}
			})
		}
		<-started
		observers.Wait()
		close(release)
		require.NoError(t, r.Shutdown(t.Context()))
		if !assert.False(t, missed.Load(), "the delayed request remains outstanding as it starts") {
			return
		}
	}
}

func TestRefresherSupersededTimerDoesNotStart(t *testing.T) {
	var fires []func()
	var runs atomic.Int32
	r := newBackgroundCacheRefresher(t.Context(), func(context.Context, string) error {
		runs.Add(1)
		return nil
	}, nil)
	r.afterFunc = func(_ time.Duration, f func()) *time.Timer {
		fires = append(fires, f)
		timer := time.NewTimer(time.Hour)
		t.Cleanup(func() { timer.Stop() })
		return timer
	}
	r.RequestAfter(2*time.Hour, "later")
	r.RequestAfter(time.Hour, "sooner")
	fires[0]()
	r.wg.Wait()
	assert.Zero(t, runs.Load(), "a superseded timer must not start a rebuild")
	require.True(t, r.Outstanding())
	require.NoError(t, r.Shutdown(t.Context()))
}
