package pushsync

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/httpretry"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
)

type InboxWatcher interface {
	WatchInbox(ctx context.Context, wake func()) error
	Close() error
}

// Clients opens provider connections with the daemon's account credentials.
type Clients struct {
	ResolveCredentialPath func(string) string
	OpenIMAP              func(context.Context, *store.Source) (InboxWatcher, error)
	OpenGmail             func(context.Context, *store.Source) (gmail.API, bool, error)
}

type Runtime struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func (r *Runtime) Stop() {
	if r == nil {
		return
	}
	r.cancel()
	r.wg.Wait()
}

// Start installs the wake callback and starts listeners for the bound sources.
func (bindings Bindings) Start(ctx context.Context, entries []config.GmailPushConfig, st *store.Store, sched *scheduler.Scheduler, logger *slog.Logger, clients Clients, run SourceRun) *Runtime {
	listenerCtx, cancel := context.WithCancel(ctx)
	runtime := &Runtime{cancel: cancel}
	if len(bindings) == 0 {
		return runtime
	}
	sched.WithAccountWakeSyncFunc(bindings.WakeSync(st, run))
	for _, binding := range bindings {
		if binding.sourceType == sourceTypeIMAP {
			runtime.wg.Go(func() {
				runIMAPPushListener(listenerCtx, binding, st, sched, logger, clients.OpenIMAP, imapPushRetryDelay)
			})
		}
	}
	for _, entry := range entries {
		for _, binding := range bindings {
			if binding.sourceID == entry.SourceID && binding.sourceType == sourceTypeGmail {
				runtime.wg.Go(func() {
					clients.runGmailPushListener(listenerCtx, entry, binding, st, sched, logger)
				})
				break
			}
		}
	}
	return runtime
}

func runIMAPPushListener(ctx context.Context, binding emailPushBinding, st *store.Store, sched *scheduler.Scheduler, logger *slog.Logger, openIMAP func(context.Context, *store.Source) (InboxWatcher, error), retryDelay func(int) time.Duration) {
	if retryDelay == nil {
		retryDelay = imapPushRetryDelay
	}
	listenerCtx, stop := context.WithCancel(ctx)
	defer stop()
	retry := func(attempt int) bool {
		delay := retryDelay(attempt)
		logger.Warn("email push IMAP reconnecting; polling fallback retained", "source_id", binding.sourceID, "retry_in", delay)
		return httpretry.Wait(listenerCtx, delay)
	}
	for attempt := 0; listenerCtx.Err() == nil; attempt++ {
		src, err := binding.current(listenerCtx, st)
		if err != nil {
			if errors.Is(err, ErrBinding) {
				logger.Info("email push source unavailable; polling fallback retained", "source_id", binding.sourceID)
				return
			}
			if listenerCtx.Err() != nil {
				return
			}
			if !retry(attempt) {
				return
			}
			continue
		}
		watcher, err := openIMAP(listenerCtx, src)
		if err == nil {
			sessionCtx, cancelSession := context.WithCancelCause(listenerCtx)
			admit := func() {
				if _, err := binding.current(sessionCtx, st); err != nil {
					if errors.Is(err, ErrBinding) {
						stop()
					}
					cancelSession(err)
					return
				}
				if _, err := sched.WakeAccount(binding.identifier); err != nil {
					stop()
				}
			}
			connected := false
			err = watcher.WatchInbox(sessionCtx, func() {
				if !connected {
					connected = true
					attempt = 0
					logger.Info("email push IMAP listener connected", "source_id", binding.sourceID)
				}
				admit()
			})
			// Capture before cleanup: only a failed source check should force
			// a reconnect, not cancelSession's ordinary cancellation below.
			cause := context.Cause(sessionCtx)
			cancelSession(nil)
			_ = watcher.Close()
			if cause != nil && listenerCtx.Err() == nil {
				err = imaplib.ErrIdleDisconnected
			}
		}
		if listenerCtx.Err() != nil {
			return
		}
		if !errors.Is(err, imaplib.ErrIdleDisconnected) {
			reason := "authentication or configuration failure"
			if errors.Is(err, imaplib.ErrIdleUnsupported) {
				reason = "IDLE unsupported"
			}
			logger.Warn("email push IMAP listener stopped; polling fallback retained", "source_id", binding.sourceID, "reason", reason)
			return
		}
		if !retry(attempt) {
			return
		}
	}
}

func imapPushRetryDelay(attempt int) time.Duration {
	base := time.Second * time.Duration(1<<min(attempt, 5))
	return base + time.Duration(rand.Int64N(int64(base))) //nolint:gosec // Retry jitter is not a security primitive.
}
