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

var archiveUpgradeRetryDelay = time.Minute

func (w afterArchiveUpgrade) BeginWork() (func(), bool) {
	return w.BeginWorkContext(context.Background())
}

func (w afterArchiveUpgrade) BeginWorkContext(ctx context.Context) (func(), bool) {
	select {
	case <-ctx.Done():
		return nil, false
	case <-w.ready:
	}
	if w.work == nil {
		return func() {}, true
	}
	return w.work.BeginWorkContext(ctx)
}

func startArchiveUpgrade(ctx context.Context, finish func(context.Context) error, gate *api.SerialOperationGate, release func(), idle *api.IdleTracker, pending *atomic.Bool, ready chan<- struct{}, logger *slog.Logger) <-chan struct{} {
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
			release()
			release = nil
			if err == nil {
				pending.Store(false)
				close(ready)
				return
			}
			if ctx.Err() != nil {
				return
			}
			logger.Error("archive upgrade incomplete; retrying", "error", err)
			timer := time.NewTimer(archiveUpgradeRetryDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			release, ok = gate.BeginLabeledWorkContext(ctx, "archive upgrade")
			if !ok {
				return
			}
		}
	}()
	return done
}
