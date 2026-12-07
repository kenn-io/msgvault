package lifecycle_test

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"go.kenn.io/msgvault/internal/lifecycle"
)

func TestWorkersWaitJoinsWorkersThatStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		ctx, cancel := context.WithCancel(t.Context())
		exited := false
		require.True(t, workers.Go("sync", func() {
			<-ctx.Done()
			exited = true
		}))

		cancel()
		require.NoError(t, workers.Wait(t.Context()))
		require.True(t, exited, "Wait returned before the worker exited")
		require.False(t, workers.Go("late", func() {}), "a stopped group accepted a worker")
	})
}

func TestWorkersWaitNamesWorkersStillRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		release := make(chan struct{})
		workers.Go("federation", func() { <-release })
		workers.Go("backup", func() { <-release })
		workers.Go("sweeper", func() {})

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		err := workers.Wait(ctx)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "workers did not stop: backup, federation:")
		close(release)
	})
}

func TestHeldWorkersStartWithApplicationAndStopBeforeItsDependencies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		workers.Hold()
		ctx, cancel := context.WithCancel(t.Context())
		var mu sync.Mutex
		var events []string
		record := func(event string) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, event)
		}
		worker := func(name string) func() {
			return func() {
				record(name + " started")
				<-ctx.Done()
				record(name + " exited")
			}
		}
		require.True(t, workers.Go("held", worker("held")))

		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
			lc.Append(fx.Hook{
				OnStart: func(context.Context) error {
					record("ready")
					return nil
				},
				OnStop: func(context.Context) error {
					record("store closed")
					return nil
				},
			})
			workers.Attach(lc)
			lc.Append(fx.Hook{OnStop: func(context.Context) error {
				cancel()
				return nil
			}})
		}))
		require.NoError(t, err)
		synctest.Wait()
		require.Empty(t, events, "a held worker started before the application did")

		require.NoError(t, app.Start(t.Context()))
		synctest.Wait()
		require.True(t, workers.Go("late", worker("late")))
		synctest.Wait()
		require.Equal(t, []string{"ready", "held started", "late started"}, events)

		events = nil
		require.NoError(t, app.Stop(t.Context()))
		require.Len(t, events, 3)
		require.ElementsMatch(t, []string{"held exited", "late exited"}, events[:2])
		require.Equal(t, "store closed", events[2])
	})
}

func TestHeldWorkersNeverStartWhenGroupStopsFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		workers.Hold()
		ran := false
		require.True(t, workers.Go("held", func() { ran = true }))

		require.NoError(t, workers.Wait(t.Context()))
		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(workers.Attach))
		require.NoError(t, err)
		require.NoError(t, app.Start(t.Context()))
		synctest.Wait()

		require.False(t, ran, "a worker held before an early stop started anyway")
		require.NoError(t, app.Stop(t.Context()))
	})
}

func TestStuckWorkerIsNamedAndKeepsItsDependenciesOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workers := lifecycle.NewWorkers()
		workers.Hold()
		release := make(chan struct{})
		workers.Go("github-sync", func() { <-release })
		storeClosed := false

		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
			lc.Append(fx.Hook{OnStop: func(context.Context) error {
				storeClosed = true
				return nil
			}})
			workers.Attach(lc)
		}))
		require.NoError(t, err)
		require.NoError(t, app.Start(t.Context()))

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		err = app.Stop(ctx)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "workers did not stop: github-sync:")
		require.False(t, storeClosed, "the store closed under a worker that was still running")
		close(release)
	})
}
