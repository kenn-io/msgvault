package scheduler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"go.kenn.io/msgvault/internal/jobctx"
)

const wakeTestAccount = "mail@example.test"

// Bounded bursts before and during provider work have different admission
// meanings: queued hints share the current pass, executing hints share one next
// pass. Holding each boundary makes the invariant independent of runner speed.
func TestWakeAccountBurstProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		assertions := assert.New(rt)
		requirements := require.New(rt)
		// Bound materialized work, not the generator's count domain.
		queued := rapid.IntRange(0, 50).Draw(rt, "queued")
		running := 1 + rapid.IntRange(0, 49).Draw(rt, "running")
		gate := &wakeTestGate{entered: make(chan struct{}, 2), allow: make(chan struct{})}
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		var calls atomic.Int32
		s := New(func(context.Context, string) error {
			calls.Add(1)
			started <- struct{}{}
			<-release
			return nil
		}).WithLogger(slog.New(slog.DiscardHandler)).WithWorkTracker(gate)
		requirements.NoError(s.AddAccount(wakeTestAccount, "0 0 * * *"))
		d, err := s.WakeAccount(wakeTestAccount)
		requirements.NoError(err)
		assertions.Equal(JobStarted, d)
		<-gate.entered
		for range queued {
			d, err = s.WakeAccount(wakeTestAccount)
			requirements.NoError(err)
			assertions.Equal(JobCoalesced, d)
		}
		gate.allow <- struct{}{}
		<-started
		for i := range running {
			d, err = s.WakeAccount(wakeTestAccount)
			requirements.NoError(err)
			want := JobCoalesced
			if i == 0 {
				want = JobPending
			}
			assertions.Equal(want, d)
		}
		release <- struct{}{}
		<-gate.entered
		gate.allow <- struct{}{}
		<-started
		close(release)
		<-s.Stop().Done()
		assertions.Equal(int32(2), calls.Load())
	})
}

type wakeTestGate struct {
	entered chan struct{}
	allow   chan struct{}
}

func (g *wakeTestGate) BeginWork() (func(), bool) { return g.BeginWorkContext(context.Background()) }
func (g *wakeTestGate) BeginWorkContext(ctx context.Context) (func(), bool) {
	g.entered <- struct{}{}
	select {
	case <-g.allow:
		return func() {}, true
	case <-ctx.Done():
		return nil, false
	}
}

type wakeRefuseGate struct{}

func (wakeRefuseGate) BeginWork() (func(), bool)                       { return nil, false }
func (wakeRefuseGate) BeginWorkContext(context.Context) (func(), bool) { return nil, false }

func TestWakeRefusedGateClearsQueuedStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertions := assert.New(t)
		requirements := require.New(t)
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		s := New(func(context.Context, string) error { return nil }).WithWorkTracker(wakeRefuseGate{}).WithLogger(logger)
		requirements.NoError(s.AddAccount(wakeTestAccount, "0 0 * * *"))
		d, err := s.WakeAccount(wakeTestAccount)
		requirements.NoError(err)
		assertions.Equal(JobStarted, d)
		synctest.Wait()
		status := s.Status()
		requirements.Len(status, 1)
		assertions.False(status[0].Queued)
		assertions.False(status[0].Running)
		assertions.Contains(logs.String(), "scheduled sync skipped: daemon is draining")
		assertions.Contains(logs.String(), "email="+wakeTestAccount)
		<-s.Stop().Done()
	})
}

func TestWakeYieldContinuationRetainsWakeCallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertions := assert.New(t)
		requirements := require.New(t)
		tracker := &yieldingWorkTracker{}
		tracker.yield.Store(true)
		resumed := make(chan struct{})
		var ordinary, wakeCalls atomic.Int32
		s := New(func(context.Context, string) error { ordinary.Add(1); return nil }).WithWorkTracker(tracker)
		s.WithAccountWakeSyncFunc(func(ctx context.Context, _ string) error {
			if wakeCalls.Add(1) == 1 {
				<-jobctx.PreemptionSignal(ctx)
				tracker.yield.Store(false)
			} else {
				close(resumed)
			}
			return nil
		})
		requirements.NoError(s.AddAccount(wakeTestAccount, "0 0 * * *"))
		d, err := s.WakeAccount(wakeTestAccount)
		requirements.NoError(err)
		assertions.Equal(JobStarted, d)
		<-resumed
		synctest.Wait()
		assertions.Equal(int32(2), wakeCalls.Load())
		assertions.Zero(ordinary.Load(), "yield cannot resume through ordinary selector dispatch")
		<-s.Stop().Done()
	})
}

func TestWakeReplacementFencesExecutingFinisherAndOldCron(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertions := assert.New(t)
		requirements := require.New(t)
		started := make(chan struct{}, 2)
		oldRelease, newRelease := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		s := New(func(context.Context, string) error {
			call := calls.Add(1)
			started <- struct{}{}
			if call == 1 {
				<-oldRelease
			} else {
				<-newRelease
			}
			return nil
		})
		requirements.NoError(s.AddAccount(wakeTestAccount, "0 0 * * *"))
		oldCron := s.cron.Entry(s.jobs[wakeTestAccount]).Job
		_, err := s.WakeAccount(wakeTestAccount)
		requirements.NoError(err)
		<-started
		// Replace registration while the old pass is still executing.
		requirements.NoError(s.AddAccount(wakeTestAccount, "0 1 * * *"))
		oldCron.Run() // Stale cron closure must be ignored.
		d, err := s.WakeAccount(wakeTestAccount)
		requirements.NoError(err)
		assertions.Equal(JobStarted, d)
		<-started
		// Finishing the old pass must not clear the replacement's running state.
		close(oldRelease)
		synctest.Wait()
		status := s.Status()
		requirements.Len(status, 1)
		assertions.True(status[0].Running)
		close(newRelease)
		<-s.Stop().Done()
		assertions.Equal(int32(2), calls.Load())
	})
}

func TestWakeExactKeysRemovedAndStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requirements := require.New(t)
		s := New(func(context.Context, string) error { return nil }).WithWorkTracker(&fakeWorkTracker{})
		requirements.NoError(s.AddAccount(wakeTestAccount, "0 0 * * *"))
		for _, key := range []string{"Mail@example.test", " mail@example.test", "mail@example.test ", "other@example.test"} {
			_, err := s.WakeAccount(key)
			requirements.Error(err)
		}
		s.RemoveAccount(wakeTestAccount)
		_, err := s.WakeAccount(wakeTestAccount)
		requirements.Error(err)
		requirements.NoError(s.AddAccount(wakeTestAccount, "0 0 * * *"))
		<-s.Stop().Done()
		_, err = s.WakeAccount(wakeTestAccount)
		requirements.Error(err)
	})
}

// Coalescing is an outstanding-work invariant, not a lifetime run-count limit.
// Multiple completed passes may each admit a fresh follow-up without losing the
// origin callback or issuing an automatic manual-completion notification.
func TestWakeAcrossPassesProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		assertions := assert.New(rt)
		requirements := require.New(rt)
		rounds := 1 + rapid.IntRange(0, 4).Draw(rt, "rounds")
		strict := rapid.Bool().Draw(rt, "strict")
		trackerKind := rapid.IntRange(0, 2).Draw(rt, "trackerKind")
		started, release := make(chan struct{}, 1), make(chan struct{})
		var calls, ordinary, completions atomic.Int32
		run := func() {
			calls.Add(1)
			started <- struct{}{}
			<-release
		}
		s := New(func(context.Context, string) error { ordinary.Add(1); run(); return nil }).
			WithCompletion(func() { completions.Add(1) }).WithLogger(slog.New(slog.DiscardHandler))
		if strict {
			s.WithAccountWakeSyncFunc(func(context.Context, string) error { run(); return nil })
		}
		if trackerKind == 1 {
			s.WithWorkTracker(&fakeWorkTracker{})
		}
		if trackerKind == 2 {
			s.WithWorkTracker(&labelRecordingTracker{})
		}
		requirements.NoError(s.AddAccount(wakeTestAccount, "0 0 * * *"))
		_, err := s.WakeAccount(wakeTestAccount)
		requirements.NoError(err)
		<-started
		for range rounds {
			hints := 1 + rapid.IntRange(0, 19).Draw(rt, "hints")
			for i := range hints {
				disposition, err := s.WakeAccount(wakeTestAccount)
				requirements.NoError(err)
				want := JobCoalesced
				if i == 0 {
					want = JobPending
				}
				assertions.Equal(want, disposition)
			}
			release <- struct{}{}
			<-started
		}
		close(release)
		<-s.Stop().Done()
		assertions.Equal(int32(rounds+1), calls.Load())
		if strict {
			assertions.Zero(ordinary.Load())
		} else {
			assertions.Equal(calls.Load(), ordinary.Load())
		}
		assertions.Zero(completions.Load())
	})
}

func TestWakeQueuedOrdinaryPassKeepsItsCallbackAndManualOutcome(t *testing.T) {
	for _, origin := range []string{"manual", "ordinary", "cron"} {
		t.Run(origin, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				assertions := assert.New(t)
				requirements := require.New(t)
				gate := &wakeTestGate{entered: make(chan struct{}, 4), allow: make(chan struct{})}
				var ordinary, wakeCalls, completion atomic.Int32
				incomplete := errors.New("wake pass incomplete")
				s := New(func(context.Context, string) error { ordinary.Add(1); return nil }).WithWorkTracker(gate).
					WithCompletion(func() { completion.Add(1) }).WithAccountWakeSyncFunc(func(context.Context, string) error { wakeCalls.Add(1); return incomplete })
				requirements.NoError(s.AddAccount(wakeTestAccount, "0 0 * * *"))
				if origin == "cron" {
					go s.onAccountTick(wakeTestAccount)
				} else {
					requirements.NoError(s.TriggerSync(wakeTestAccount, origin == "manual"))
				}
				<-gate.entered
				d, err := s.WakeAccount(wakeTestAccount)
				requirements.NoError(err)
				assertions.Equal(JobPending, d)
				// A later ordinary tick coalesces with the pending follow-up.
				s.onAccountTick(wakeTestAccount)
				close(gate.allow)
				synctest.Wait()
				assertions.Equal(int32(1), ordinary.Load(), "an accepted ordinary pass must keep its callback")
				assertions.Equal(int32(1), wakeCalls.Load())
				want := int32(0)
				if origin == "manual" {
					want = 1
				}
				assertions.Equal(want, completion.Load(), "wake outcome cannot redefine the preceding manual pass")
				<-s.Stop().Done()
			})
		})
	}
}

func TestWakeHintDoesNotDropYieldedManualCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertions := assert.New(t)
		requirements := require.New(t)
		tracker := &yieldingWorkTracker{}
		started := make(chan struct{})
		completed := make(chan struct{})
		var ordinary, wakeCalls, completions, notifiedAtOrdinary atomic.Int32
		s := New(func(ctx context.Context, _ string) error {
			if ordinary.Add(1) == 1 {
				close(started)
				<-jobctx.PreemptionSignal(ctx)
				tracker.yield.Store(false)
			}
			return nil
		}).WithWorkTracker(tracker).WithAccountWakeSyncFunc(func(context.Context, string) error { wakeCalls.Add(1); return nil }).
			WithCompletion(func() { completions.Add(1); notifiedAtOrdinary.Store(ordinary.Load()); close(completed) })
		requirements.NoError(s.AddAccount(wakeTestAccount, "0 0 * * *"))
		requirements.NoError(s.TriggerSync(wakeTestAccount, true))
		<-started
		d, err := s.WakeAccount(wakeTestAccount)
		requirements.NoError(err)
		assertions.Equal(JobPending, d)
		tracker.yield.Store(true)
		<-completed
		synctest.Wait()
		assertions.Equal(int32(2), ordinary.Load(), "yielded manual sync must resume through the ordinary callback")
		assertions.Zero(wakeCalls.Load(), "resumed full manual sync covers the hint without a redundant extra pass")
		assertions.Equal(int32(1), completions.Load())
		assertions.Equal(int32(2), notifiedAtOrdinary.Load(), "manual completion must fire after resumed ordinary pass")
		<-s.Stop().Done()
	})
}
