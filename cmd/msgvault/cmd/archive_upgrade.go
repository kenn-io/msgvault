package cmd

import (
	"context"
	"go.kenn.io/msgvault/internal/api/idletrack"
	"log/slog"
	"sync/atomic"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/scheduler"
)

type afterArchiveUpgrade struct {
	ready <-chan struct{}
	work  scheduler.WorkTracker
}

func (w afterArchiveUpgrade) BeginWork() (func(), bool) {
	return w.BeginWorkContext(context.Background())
}

func (w afterArchiveUpgrade) BeginWorkContext(ctx context.Context) (func(), bool) {
	select {
	case <-ctx.Done():
		return nil, false
	case <-w.ready:
	}
	return w.work.BeginWorkContext(ctx)
}

func startArchiveUpgrade(ctx context.Context, finish func(context.Context) error, writeReady func() bool, gate *api.SerialOperationGate, release func(), idle *idletrack.Tracker, pending, failed *atomic.Bool, ready chan<- struct{}, logger *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if release != nil {
				release()
			}
		}()
		idleDone, ok := idle.BeginMaintenanceWorkContext(ctx)
		if !ok {
			return
		}
		defer idleDone()
		for {
			err := finish(ctx)
			if err == nil {
				release()
				release = nil
				failed.Store(false)
				pending.Store(false)
				close(ready)
				return
			}
			if ctx.Err() != nil {
				return
			}
			failed.Store(true)
			if writeReady == nil || writeReady() {
				release()
				release = nil
			}
			logger.Error("archive upgrade incomplete; retrying", "error", err)
			timer := time.NewTimer(time.Minute)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if release == nil {
				release, ok = gate.BeginLabeledWorkContext(ctx, "archive upgrade")
				if !ok {
					return
				}
			}
			failed.Store(false)
		}
	}()
	return done
}
