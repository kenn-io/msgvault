package scheduler

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCooperativeJobContextStopsWithCallerOrScheduler(t *testing.T) {
	for _, stopCaller := range []bool{true, false} {
		t.Run(map[bool]string{true: "caller", false: "scheduler"}[stopCaller], func(t *testing.T) {
			s := New(nil)
			caller, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx, stop := s.CooperativeJobContext(caller, "test build")
			defer stop()
			if stopCaller {
				cancel()
			} else {
				<-s.Stop().Done()
			}
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				require.FailNow(t, "context did not stop")
			}
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			if stopCaller {
				<-s.Stop().Done()
			}
		})
	}
}

type blockingYieldChecker struct {
	entered chan struct{}
	release chan struct{}
	exited  atomic.Bool
}

func (c *blockingYieldChecker) BeginWork() (func(), bool) { return func() {}, true }
func (c *blockingYieldChecker) BeginWorkContext(context.Context) (func(), bool) {
	return func() {}, true
}

func (c *blockingYieldChecker) ShouldYield() bool {
	close(c.entered)
	<-c.release
	c.exited.Store(true)
	return false
}

func TestCooperativeJobContextStopWaitsForPollerExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		checker := &blockingYieldChecker{
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		s := New(nil).WithWorkTracker(checker)
		s.yieldPollInterval = time.Second
		defer func() { <-s.Stop().Done() }()

		ctx, stop := s.CooperativeJobContext(t.Context(), "test poller exit")
		time.Sleep(s.yieldPollInterval)
		<-checker.entered

		stopDone := make(chan struct{})
		go func() {
			stop()
			close(stopDone)
		}()
		synctest.Wait()
		select {
		case <-stopDone:
			require.FailNow(t, "stop returned while yield poller was still running")
		default:
		}

		close(checker.release)
		<-stopDone
		assert.True(t, checker.exited.Load())
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		stop()
	})
}
