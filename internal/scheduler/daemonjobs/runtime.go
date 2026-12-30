// Package daemonjobs coordinates the daemon schedulers, their operation gate and shutdown.
package daemonjobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/telemetry"
)

const (
	APIShutdownTimeout   = 10 * time.Second
	SchedulerStopTimeout = 30 * time.Second
)

type APIServer interface {
	Shutdown(ctx context.Context) error
}

type Stoppable interface {
	Stop() context.Context
}

// Group stops every daemon scheduler and reports when all have drained.
type Group []Stoppable

func (s Group) Stop() context.Context {
	stopped := make([]context.Context, 0, len(s))
	for _, sched := range s {
		stopped = append(stopped, sched.Stop())
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for _, done := range stopped {
			<-done.Done()
		}
		cancel()
	}()
	return ctx
}

// New returns the daemon scheduler, whose jobs hold the
// operation gate, and one for Beeper media delivery. A media upload can run
// for minutes, so that job takes the gate only around its Store writes.
// Media passes do not count as activity; shutdown cancels and drains them.
func New(
	syncFunc scheduler.SyncFunc, logger *slog.Logger, idle scheduler.WorkTracker, gate api.LabeledOperationGate,
	capture func(string, map[string]any) error,
) (*scheduler.Scheduler, *scheduler.Scheduler) {
	sched := scheduler.New(syncFunc).WithLogger(logger).
		WithWorkTracker(Combine(scheduleIdleWorkTracker(idle), Label(gate, "a scheduled sync")))
	media := scheduler.New(nil).WithLogger(logger)
	if capture != nil {
		for _, target := range []*scheduler.Scheduler{sched, media} {
			target.WithCompletion(func() { _ = capture(telemetry.EventSyncFinished, map[string]any{"surface": "web"}) })
		}
	}
	return sched, media
}

type OperationGate interface {
	Holder() (string, time.Time, bool)
	StartDrain()
	Wait(ctx context.Context) error
}

// withStopCause adds why ctx was canceled to err and keeps err.
func withStopCause(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); err != nil && !errors.Is(err, cause) {
		return errors.Join(cause, err)
	}
	return err
}

func serveStopContext(ctx context.Context, gate OperationGate) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(APIShutdownTimeout)
	var active bool
	if gate != nil {
		_, _, active = gate.Holder()
	}
	if !active {
		return context.WithTimeout(ctx, APIShutdownTimeout)
	}

	// Close the listener now, but give the active operation's HTTP
	// handler time to send its response after it releases the gate.
	stopCtx, cancel := context.WithCancelCause(ctx)
	go func() {
		if gate.Wait(stopCtx) != nil {
			return
		}
		select {
		case <-stopCtx.Done():
		case <-time.After(max(time.Until(deadline), time.Second)):
			cancel(context.DeadlineExceeded)
		}
	}()
	return stopCtx, func() { cancel(nil) }
}

// Shutdown drains archive work and stops the API and schedulers.
func Shutdown(
	ctx context.Context,
	out io.Writer,
	apiServer APIServer,
	sched Stoppable,
	gate OperationGate,
	restarting bool,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if out == nil {
		out = io.Discard
	}
	if gate != nil {
		gate.StartDrain()
	}
	_, _ = fmt.Fprintln(out, "Shutting down API server...")
	shutdownCtx := ctx
	if !restarting {
		var shutdownCancel context.CancelFunc
		shutdownCtx, shutdownCancel = serveStopContext(ctx, gate)
		defer shutdownCancel()
	}
	var schedCtx context.Context
	if sched != nil {
		schedCtx = sched.Stop()
	}
	if gate != nil {
		if _, _, active := gate.Holder(); active {
			_, _ = fmt.Fprintln(out, "Waiting for active archive operations to complete...")
		}
	}
	var shutdownErr error
	if apiServer != nil {
		shutdownErr = withStopCause(shutdownCtx, apiServer.Shutdown(shutdownCtx))
		if shutdownErr != nil {
			shutdownErr = fmt.Errorf("API server shutdown: %w", shutdownErr)
		}
	}

	_, _ = fmt.Fprintln(out, "Waiting for running syncs to complete...")
	if schedCtx != nil {
		select {
		case <-schedCtx.Done():
		case <-ctx.Done():
			return errors.Join(shutdownErr, fmt.Errorf("wait for schedulers: %w", ctx.Err()))
		case <-time.After(SchedulerStopTimeout):
			_, _ = fmt.Fprintln(out, "Shutdown timed out after 30 seconds.")
		}
	}

	if gate != nil {
		if err := gate.Wait(ctx); err != nil {
			return errors.Join(shutdownErr, fmt.Errorf("wait for active archive operations: %w", err))
		}
	}
	// Media jobs can still use attachment readers outside the operation gate.
	// Only release archive resources if both schedulers have finished.
	if schedCtx != nil && schedCtx.Err() == nil {
		return errors.Join(shutdownErr, fmt.Errorf("wait for schedulers: %w", context.DeadlineExceeded))
	}
	_, _ = fmt.Fprintln(out, "Shutdown complete.")
	return shutdownErr
}
