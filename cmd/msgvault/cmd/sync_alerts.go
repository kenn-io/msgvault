package cmd

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/syncalert"
)

// syncAlertInterval is how often the daemon rereads sync history for
// failing sources. Scheduled runs refresh it as soon as they end; the
// interval catches syncs run by CLI commands and sources retired since.
const syncAlertInterval = 5 * time.Minute

// syncAlertQueryTimeout bounds one read of sync history, so a slow read
// cannot hold a read transaction open across WAL checkpoints.
const syncAlertQueryTimeout = time.Minute

// syncAttempts connects scheduled sync attempts to the failing-source
// monitor, which reads sync history.
type syncAttempts struct {
	store   *store.Store
	monitor *syncalert.Monitor
	logger  *slog.Logger
}

// syncAttemptKey carries the newest sync run ID when a scheduled run
// started; runs above it belong to the attempt.
type syncAttemptKey struct{}

// newSyncAttempts builds the daemon's failing-source monitor. The monitor's
// Run loads its baseline in the background; scheduled sync attempts wait for
// it, so a source that fails again while the daemon starts is still
// reported. Each source that starts or stops failing is logged and, when
// configured, passed to the alert command.
func newSyncAttempts(ctx context.Context, s *store.Store, alertCommand []string, logger *slog.Logger) *syncAttempts {
	command := syncalert.CommandNotifier(ctx, alertCommand, logger)
	monitor := syncalert.NewMonitor(func(ctx context.Context) ([]syncalert.Source, error) {
		ctx, cancel := context.WithTimeout(ctx, syncAlertQueryTimeout)
		defer cancel()
		runs, err := s.ListSourceFailureRuns(ctx, syncalert.FailingThreshold)
		if err != nil {
			return nil, err
		}
		sources := make([]syncalert.Source, 0, len(runs))
		for _, run := range runs {
			sources = append(sources, syncalert.Source(run))
		}
		return sources, nil
	}, func(tr syncalert.Transition) {
		if tr.Failing {
			logger.Warn("source sync is failing",
				"source_type", tr.SourceType,
				"identifier", tr.Identifier,
				"consecutive_failures", tr.ConsecutiveFailures,
				"error", tr.LastError)
		} else {
			logger.Info("source sync is no longer failing",
				"source_type", tr.SourceType,
				"identifier", tr.Identifier)
		}
		if command != nil {
			command(tr)
		}
	}, logger)
	return &syncAttempts{store: s, monitor: monitor, logger: logger}
}

// wrap waits for the monitor's baseline, marks where sync history stood when
// a scheduled run started, so record can tell whether the attempt wrote its
// own sync run, and refreshes the monitor when the run ends.
func (a *syncAttempts) wrap(run func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		select {
		case <-a.monitor.Baseline():
		case <-ctx.Done():
			return ctx.Err()
		}
		defer a.monitor.Poke()
		if before, err := a.store.LatestSyncRunID(ctx); err == nil {
			ctx = context.WithValue(ctx, syncAttemptKey{}, before)
		}
		return run(ctx)
	}
}

// record gives an archived source a failed run when its scheduled attempt
// failed before the importer wrote one, for example because a credential
// expired or an API key is missing. Without it the failure never reaches
// sync history and the source never counts as failing.
func (a *syncAttempts) record(ctx context.Context, sourceType, identifier string, err error) {
	if a == nil || err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) ||
		errors.Is(err, jobctx.ErrYieldedToWaiter) || errors.Is(err, jobctx.ErrRunBudgetExceeded) {
		return
	}
	before, ok := ctx.Value(syncAttemptKey{}).(int64)
	if !ok {
		return // not a scheduled run
	}
	src, lookupErr := a.store.GetSourceByTypeAndIdentifier(ctx, sourceType, identifier)
	if lookupErr != nil {
		return // never archived, or not stored under this identifier
	}
	latest, latestErr := a.store.GetLatestSyncContext(ctx, src.ID, 0)
	if latestErr != nil && !errors.Is(latestErr, store.ErrSyncRunNotFound) {
		return
	}
	if latest != nil && latest.ID > before {
		return // the importer recorded this attempt
	}
	// Finish the record once begun, so a stop request cannot leave it running.
	if recErr := a.store.RecordNotStartedSync(context.WithoutCancel(ctx), src.ID, err.Error()); recErr != nil {
		a.logger.Warn("could not record failed sync attempt", "source_id", src.ID, "error", recErr)
	}
}
