//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package scheduler

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

// Bounded bursts before and during provider work have different admission
// meanings: queued hints share the current pass, executing hints share one next
// pass. Holding each boundary makes the invariant independent of runner speed.
func TestWakeAccountBurstProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		assertions := assert.New(ht)
		requirements := require.New(ht)
		// Bound materialized work, not the generator's count domain.
		queued := hegel.Draw(ht, hegel.Integers(0, 50))
		running := hegel.Draw(ht, hegel.Integers(1, 50))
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

// Coalescing is an outstanding-work invariant, not a lifetime run-count limit.
// Multiple completed passes may each admit a fresh follow-up without losing the
// origin callback or issuing an automatic manual-completion notification.
func TestWakeAcrossPassesProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		assertions := assert.New(ht)
		requirements := require.New(ht)
		rounds := hegel.Draw(ht, hegel.Integers(1, 5))
		strict := hegel.Draw(ht, hegel.Booleans())
		trackerKind := hegel.Draw(ht, hegel.Integers(0, 2))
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
			hints := hegel.Draw(ht, hegel.Integers(1, 20))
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
