package cmd

import (
	"context"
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

// runArchiveUpgrade finishes an archive upgrade, retrying each minute until it
// succeeds or ctx ends. It is called holding the operation gate through
// release, and gives the gate up as soon as writers can proceed.
func runArchiveUpgrade(ctx context.Context, finish func(context.Context) error, writeReady func() bool, gate *api.SerialOperationGate, release func(), idle *api.IdleTracker, pending, failed *atomic.Bool, ready chan<- struct{}, logger *slog.Logger) {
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
}
