package lifecycle_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"go.kenn.io/msgvault/internal/lifecycle"
)

type (
	first  struct{}
	second struct{}
	third  struct{}
)

// stopLog records the order stop hooks ran in.
type stopLog []string

func (l *stopLog) hook(name string) fx.Hook {
	return fx.Hook{OnStop: func(context.Context) error {
		*l = append(*l, name)
		return nil
	}}
}

func TestNewStopsBuiltComponentsWhenLaterConstructorFails(t *testing.T) {
	var stopped stopLog
	boom := errors.New("open store: disk full")

	app, err := lifecycle.New(t.Context(), nil,
		fx.Provide(
			func(lc fx.Lifecycle) *first {
				lc.Append(stopped.hook("first"))
				return &first{}
			},
			func(lc fx.Lifecycle, _ *first) *second {
				lc.Append(stopped.hook("second"))
				return &second{}
			},
			func(*second) (*third, error) { return nil, boom },
		),
		fx.Invoke(func(*third) {}),
	)

	require.Nil(t, app)
	require.Same(t, boom, err, "the failure must be the constructor.s own error, without fx.s dependency path")
	require.Equal(t, stopLog{"second", "first"}, stopped)
}

func TestStartFailureStopsEveryRegisteredHook(t *testing.T) {
	for _, tt := range []struct {
		name   string
		cancel bool
	}{
		{name: "failed_hook"},
		// fx rolls back under the start context, so a canceled start would
		// otherwise stop nothing.
		{name: "canceled_start", cancel: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stopped stopLog
			boom := errors.New("publish readiness: read-only directory")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			app, err := lifecycle.New(ctx, nil, fx.Invoke(func(lc fx.Lifecycle) {
				lc.Append(stopped.hook("before"))
				lc.Append(fx.Hook{OnStart: func(context.Context) error {
					if tt.cancel {
						cancel()
						return nil
					}
					return boom
				}})
				// fx's own rollback never reaches hooks registered after the
				// one that failed.
				lc.Append(stopped.hook("after"))
			}))
			require.NoError(t, err)

			err = app.Start(ctx)

			if tt.cancel {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorIs(t, err, boom)
			}
			require.Equal(t, stopLog{"after", "before"}, stopped)
		})
	}
}

func TestRunStopsInReverseOrderWhenContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopped stopLog
		ctx, cancel := context.WithCancel(t.Context())
		app, err := lifecycle.New(ctx, nil, fx.Invoke(func(lc fx.Lifecycle) {
			lc.Append(stopped.hook("store"))
			lc.Append(stopped.hook("server"))
		}))
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() { done <- app.Run(ctx) }()
		synctest.Wait()
		require.Empty(t, stopped, "Run must keep the application up until ctx ends")

		cancel()
		require.NoError(t, <-done)
		require.Equal(t, stopLog{"server", "store"}, stopped)
	})
}

func TestRunStopsWhenComponentRequestsShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopped stopLog
		var shutdown fx.Shutdowner
		app, err := lifecycle.New(t.Context(), nil,
			fx.Populate(&shutdown),
			fx.Invoke(func(lc fx.Lifecycle) { lc.Append(stopped.hook("server")) }),
		)
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() { done <- app.Run(t.Context()) }()
		synctest.Wait()
		require.Empty(t, stopped)

		require.NoError(t, shutdown.Shutdown())
		require.NoError(t, <-done)
		require.Equal(t, stopLog{"server"}, stopped)
	})
}

func TestRunTreatsShutdownBeforeStartupFinishesAsCleanExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopped stopLog
		ready := false
		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle, shutdown fx.Shutdowner) {
			lc.Append(stopped.hook("store"))
			lc.Append(fx.Hook{OnStart: func(ctx context.Context) error {
				_ = shutdown.Shutdown()
				<-ctx.Done()
				return ctx.Err()
			}})
			lc.Append(fx.Hook{OnStart: func(context.Context) error {
				ready = true
				return nil
			}})
		}))
		require.NoError(t, err)

		require.NoError(t, app.Run(t.Context()))
		require.False(t, ready, "a start hook ran after shutdown was requested")
		require.Equal(t, stopLog{"store"}, stopped)
	})
}

func TestStopSkipsLaterHooksOnceDeadlinePasses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopped stopLog
		unjoined := errors.New("workers did not stop")
		ctx, cancel := context.WithCancel(t.Context())
		app, err := lifecycle.New(ctx, nil,
			fx.StopTimeout(time.Minute),
			fx.Invoke(func(lc fx.Lifecycle) {
				// The store a stuck worker may still be writing to.
				lc.Append(stopped.hook("store"))
				lc.Append(fx.Hook{OnStop: func(ctx context.Context) error {
					<-ctx.Done()
					return errors.Join(unjoined, ctx.Err())
				}})
			}),
		)
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() { done <- app.Run(ctx) }()
		synctest.Wait()
		cancel()
		err = <-done
		// Nothing may run once Run has returned.
		synctest.Wait()

		require.ErrorIs(t, err, unjoined)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "1 stop hooks did not run")
		require.Empty(t, stopped, "the store closed while a worker was still running")
	})
}

type oneShotParams struct {
	fx.In

	Second *second
}

func TestOneShotRunsFunctionBetweenStartAndStop(t *testing.T) {
	var order []string
	boom := errors.New("issue not found")
	component := func(name string) fx.Hook {
		return fx.Hook{
			OnStart: func(context.Context) error { order = append(order, "start "+name); return nil },
			OnStop:  func(context.Context) error { order = append(order, "stop "+name); return nil },
		}
	}

	err := lifecycle.OneShot(t.Context(),
		func(_ context.Context, p oneShotParams) error {
			require.NotNil(t, p.Second)
			order = append(order, "run")
			return boom
		},
		fx.Provide(
			func(lc fx.Lifecycle) *first {
				lc.Append(component("first"))
				return &first{}
			},
			func(lc fx.Lifecycle, _ *first) *second {
				lc.Append(component("second"))
				return &second{}
			},
			func(lc fx.Lifecycle) *third {
				lc.Append(component("third"))
				return &third{}
			},
		),
	)

	require.Same(t, boom, err, "callers match on the function.s own error value")
	require.Equal(t, []string{"start first", "start second", "run", "stop second", "stop first"}, order,
		"a component the function does not ask for is never built")
}

func TestOneShotSkipsFunctionWhenConstructorFails(t *testing.T) {
	var stopped stopLog
	boom := errors.New("daemon unreachable")
	ran := false

	err := lifecycle.OneShot(t.Context(),
		func(context.Context, oneShotParams) error {
			ran = true
			return nil
		},
		fx.Provide(
			func(lc fx.Lifecycle) *first {
				lc.Append(stopped.hook("first"))
				return &first{}
			},
			func(*first) (*second, error) { return nil, boom },
		),
	)

	require.Same(t, boom, err)
	require.False(t, ran)
	require.Equal(t, stopLog{"first"}, stopped)
}

// fx returns from a canceled start while the start hook it was running is
// still going. Stopping must wait for that hook, or a component is stopped
// while it is still starting.
func TestRunWaitsForStartHookInFlightBeforeStopping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		events := make(chan string, 2)
		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
			lc.Append(fx.Hook{
				OnStart: func(context.Context) error {
					close(entered)
					<-release
					events <- "started"
					return nil
				},
				OnStop: func(context.Context) error {
					events <- "stopped"
					return nil
				},
			})
		}))
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- app.Run(ctx) }()
		<-entered
		cancel()
		synctest.Wait()
		require.Empty(t, events, "the stop hook ran while the start hook was still running")

		close(release)
		require.NoError(t, <-done)
		require.Equal(t, "started", <-events)
		require.Equal(t, "stopped", <-events)
	})
}

// A component can ask for shutdown from a start hook and return. The hooks
// after it must not start: in the daemon the next one launches every worker.
func TestRunStartsNoHookAfterShutdownIsRequested(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stopped stopLog
		started := false
		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle, shutdown fx.Shutdowner) {
			lc.Append(stopped.hook("store"))
			lc.Append(fx.Hook{OnStart: func(context.Context) error {
				return shutdown.Shutdown()
			}})
			lc.Append(fx.Hook{OnStart: func(context.Context) error {
				started = true
				return nil
			}})
		}))
		require.NoError(t, err)

		require.NoError(t, app.Run(t.Context()))
		require.False(t, started, "a start hook ran after shutdown was requested")
		require.Equal(t, stopLog{"store"}, stopped)
	})
}
