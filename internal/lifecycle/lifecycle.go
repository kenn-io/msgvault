// Package lifecycle runs msgvault's long-lived processes as fx applications.
//
// fx builds the dependency graph. App runs the start and stop hooks the
// components register, because a process holding a database, a file lock and
// listeners needs guarantees fx's own hook runner does not give:
//
//   - A constructor that fails after earlier constructors acquired resources
//     still has those resources released. fx stops nothing, because no hook
//     has started.
//   - A failed or canceled start stops every registered hook. fx stops only
//     the hooks before the failed one, and none when the start was canceled.
//   - Start and Stop return only when no hook is running. fx returns when its
//     context ends and leaves the hook it was running on another goroutine.
//   - Nothing installs a signal handler. Waiting on fx for shutdown installs
//     one, which would take signal handling away from the CLI's root context.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.uber.org/dig"
	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"
)

// App is an fx application whose stop hooks run on every exit path.
type App struct {
	hooks       *hooks
	shutdown    *shutdowner
	stopTimeout time.Duration
	// running is held while hooks run, so no stop hook runs beside a start
	// hook.
	running sync.Mutex
}

// New builds the application from opts. When a constructor or invoked
// function fails, New runs the stop hooks registered so far, newest first, and
// returns the failure without fx's dependency-path wrapping. ctx supplies the
// values for that unwinding; its cancellation does not cut the unwinding
// short, the fx stop timeout does.
//
// Components register hooks through fx.Lifecycle and request shutdown through
// fx.Shutdowner. logger receives fx's build events at debug level; nil
// discards them.
func New(ctx context.Context, logger *slog.Logger, opts ...fx.Option) (*App, error) {
	a := &App{
		hooks:    &hooks{},
		shutdown: &shutdowner{requested: make(chan struct{})},
	}
	app := fx.New(
		fx.WithLogger(func() fxevent.Logger { return eventLogger(logger) }),
		fx.Decorate(func(fx.Lifecycle) fx.Lifecycle { return a.hooks }),
		fx.Decorate(func(fx.Shutdowner) fx.Shutdowner { return a.shutdown }),
		fx.Options(opts...),
	)
	a.stopTimeout = app.StopTimeout()
	if err := app.Err(); err != nil {
		return nil, withUnwind(dig.RootCause(err), a.unwind(ctx))
	}
	return a, nil
}

func eventLogger(logger *slog.Logger) fxevent.Logger {
	if logger == nil {
		return fxevent.NopLogger
	}
	events := &fxevent.SlogLogger{Logger: logger}
	// New returns every failure to the caller, which reports it once.
	events.UseLogLevel(slog.LevelDebug)
	events.UseErrorLevel(slog.LevelDebug)
	return events
}

// Start runs the start hooks in registration order. When a hook fails or ctx
// ends first, Start runs every registered stop hook before it returns.
func (a *App) Start(ctx context.Context) error {
	err := a.start(ctx)
	if err == nil {
		return nil
	}
	return withUnwind(err, a.unwind(ctx))
}

// errShutdownRequested ends a start that a component asked to stop.
var errShutdownRequested = errors.New("lifecycle: shutdown requested during startup")

func (a *App) start(ctx context.Context) error {
	a.running.Lock()
	defer a.running.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		start, ok := a.hooks.nextStart()
		if !ok {
			return nil
		}
		// Only a hook that has yet to start is refused. Once every hook has
		// started, a stop request is an ordinary shutdown.
		select {
		case <-a.shutdown.requested:
			return errShutdownRequested
		default:
		}
		if err := start(ctx); err != nil {
			return err
		}
	}
}

// withUnwind adds what the unwinding reported to the failure that caused it.
// A clean unwinding leaves the failure as its own error value.
func withUnwind(err, unwindErr error) error {
	if unwindErr == nil {
		return err
	}
	return errors.Join(err, unwindErr)
}

// Stop runs the stop hooks newest first, each at most once, until ctx ends.
// It waits for a hook that is still running when ctx ends. The hooks after it
// do not run, because they would close what the unfinished hook may still be
// using; the error says how many. No start hook runs once Stop has begun.
func (a *App) Stop(ctx context.Context) error {
	a.running.Lock()
	defer a.running.Unlock()
	a.hooks.dropStarts()
	var errs []error
	for ctx.Err() == nil {
		stop, ok := a.hooks.nextStop()
		if !ok {
			return errors.Join(errs...)
		}
		errs = append(errs, stop(ctx))
	}
	if skipped := a.hooks.pendingStops(); skipped > 0 {
		errs = append(errs, fmt.Errorf("lifecycle: %d stop hooks did not run: %w", skipped, context.Cause(ctx)))
	}
	return errors.Join(errs...)
}

// Done is closed once a component has requested shutdown.
func (a *App) Done() <-chan struct{} { return a.shutdown.requested }

// Run starts the application, waits until ctx ends or a component requests
// shutdown, and stops the application within the fx stop timeout. A stop
// requested before startup finishes is a clean exit.
func (a *App) Run(ctx context.Context) error {
	startCtx, cancelStart := context.WithCancel(ctx)
	go func() {
		select {
		case <-a.Done():
			cancelStart()
		case <-startCtx.Done():
		}
	}()
	err := a.start(startCtx)
	stoppedEarly := startCtx.Err() != nil || errors.Is(err, errShutdownRequested)
	cancelStart()
	if err != nil {
		unwindErr := a.unwind(ctx)
		if stoppedEarly {
			return unwindErr
		}
		return withUnwind(err, unwindErr)
	}

	select {
	case <-ctx.Done():
	case <-a.Done():
	}
	return a.unwind(ctx)
}

// unwind stops the application within the fx stop timeout. It keeps ctx's
// values without the cancellation that began the shutdown, which the bounded
// stop must outlive.
func (a *App) unwind(ctx context.Context) error {
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.stopTimeout)
	defer cancel()
	return a.Stop(stopCtx)
}

type shutdowner struct {
	once      sync.Once
	requested chan struct{}
}

func (s *shutdowner) Shutdown(...fx.ShutdownOption) error {
	s.once.Do(func() { close(s.requested) })
	return nil
}

// hooks is the fx.Lifecycle the components see. It only records; App runs
// what it holds.
type hooks struct {
	mu     sync.Mutex
	starts []func(context.Context) error
	stops  []func(context.Context) error
}

func (h *hooks) Append(hook fx.Hook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if hook.OnStart != nil {
		h.starts = append(h.starts, hook.OnStart)
	}
	if hook.OnStop != nil {
		h.stops = append(h.stops, hook.OnStop)
	}
}

// nextStart removes and returns the oldest start hook that has not run.
func (h *hooks) nextStart() (func(context.Context) error, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.starts) == 0 {
		return nil, false
	}
	start := h.starts[0]
	h.starts = h.starts[1:]
	return start, true
}

func (h *hooks) dropStarts() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.starts = nil
}

// nextStop removes and returns the newest stop hook that has not run.
func (h *hooks) nextStop() (func(context.Context) error, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	last := len(h.stops) - 1
	if last < 0 {
		return nil, false
	}
	stop := h.stops[last]
	h.stops = h.stops[:last]
	return stop, true
}

func (h *hooks) pendingStops() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.stops)
}

// OneShot builds the graph from opts, starts it, calls fn with params filled
// from the graph, and stops the graph. P is a type the graph provides or a
// struct embedding fx.In. fx builds only what P needs, so a command that asks
// for no daemon connection never dials one.
//
// OneShot returns fn's error, or the constructor failure that kept fn from
// running, as the same error value the function returned.
func OneShot[P any](ctx context.Context, fn func(context.Context, P) error, opts ...fx.Option) error {
	var params P
	app, err := New(ctx, nil, fx.Options(opts...), fx.Populate(&params))
	if err != nil {
		return err
	}
	if err := app.Start(ctx); err != nil {
		return err
	}
	runErr := fn(ctx, params)
	stopErr := app.unwind(ctx)
	if runErr == nil {
		return stopErr
	}
	return withUnwind(runErr, stopErr)
}
