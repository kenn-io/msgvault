package cmd

import (
	"context"
	"log/slog"
	"sync/atomic"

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

func startArchiveUpgrade(ctx context.Context, finish func(context.Context) error, release func(), idle *api.IdleTracker, pending, failed *atomic.Bool, ready chan<- struct{}, logger *slog.Logger) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer release()
		idleDone, ok := idle.BeginMaintenanceWorkContext(ctx)
		if !ok {
			return
		}
		defer idleDone()
		if err := finish(ctx); err != nil {
			if ctx.Err() == nil {
				failed.Store(true)
				logger.Error("archive upgrade incomplete", "error", err)
			}
			return
		}
		pending.Store(false)
		close(ready)
	}()
	return done
}
