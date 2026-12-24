package cmd

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
)

type beeperEventScheduler interface {
	StartJob(name string, manual bool) (scheduler.JobDisposition, error)
}

type beeperEventsRuntime struct {
	cancel  context.CancelFunc
	workers sync.WaitGroup
}

func (r *beeperEventsRuntime) Stop() {
	if r == nil {
		return
	}
	r.cancel()
	r.workers.Wait()
}

func markBeeperDirty(dirty chan<- struct{}) {
	select {
	case dirty <- struct{}{}:
	default:
	}
}

// beeperWakeupWindow is how long live-event hints collect before one sync starts.
const beeperWakeupWindow = time.Second

// runBeeperWakeups uses a fixed window, not a trailing debounce: a busy source
// cannot postpone admission indefinitely. Failed admission retains dirty work.
func runBeeperWakeups(ctx context.Context, dirty <-chan struct{}, window time.Duration, start func() error) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-dirty:
		}
		timer := time.NewTimer(window)
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if ctx.Err() != nil {
				return
			}
			// Everything already signaled is covered by this admission. A hint arriving
			// during StartJob remains queued for the next fixed window.
			select {
			case <-dirty:
			default:
			}
			if start() == nil {
				break
			}
			timer.Reset(window)
		}
	}
}

// startBeeperEvents returns nil when Beeper live events are disabled or the
// scheduled job was not registered; Stop is nil-safe. The caller stops it
// before scheduler drain and before closing the archive Store.
func startBeeperEvents(ctx context.Context, cfg *config.Config, sched beeperEventScheduler, registered bool, window time.Duration, logger *slog.Logger) *beeperEventsRuntime {
	if !cfg.Beeper.Enabled || !cfg.Beeper.Events || cfg.Beeper.Schedule == "" || !registered {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	dirty := make(chan struct{}, 1)
	client := newBeeperClient(cfg.Beeper.URL, func(context.Context) (string, error) { return desktop.LoadToken(cfg.TokensDir()) }, cfg.Beeper.RateLimitQPS)
	rt := &beeperEventsRuntime{cancel: cancel}
	rt.workers.Go(func() {
		runBeeperWakeups(ctx, dirty, window, func() error { _, err := sched.StartJob(api.BeeperJobName, false); return err })
	})
	rt.workers.Go(func() {
		lastState := ""
		_ = client.WatchEvents(ctx, func() { markBeeperDirty(dirty) }, func(err error) {
			state := "subscribed"
			if err != nil {
				state = "degraded"
			}
			if state == lastState {
				return
			}
			lastState = state
			if err == nil {
				logger.Info("Beeper events subscribed; HTTP catch-up requested")
			} else {
				logger.Warn("Beeper events unavailable; polling continues", "error", err)
			}
		})
	})
	return rt
}
