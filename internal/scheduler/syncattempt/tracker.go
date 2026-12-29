// Package syncattempt records scheduled sync failures and refreshes source health.
package syncattempt

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/syncalert"
)

// RefreshInterval is how often the daemon rereads sync history for
// failing sources. Failed scheduled runs trigger an immediate refresh; the
// interval catches recoveries, CLI syncs, and retired sources.
const RefreshInterval = 5 * time.Minute

// syncAlertQueryTimeout bounds one read of sync history, so a slow read
// cannot hold a read transaction open across WAL checkpoints.
const syncAlertQueryTimeout = time.Minute

// Tracker connects scheduled sync attempts to the failing-source
// monitor, which reads sync history.
type Tracker struct {
	store   *store.Store
	Monitor *syncalert.Monitor
	logger  *slog.Logger
}

// syncAttemptKey carries a syncAttemptState for the active scheduled run.
type syncAttemptKey struct{}

// syncAttemptState tracks where sync history stood when a scheduled run
// started and whether any source failed during the run.
type syncAttemptState struct {
	before int64
	failed atomic.Bool
}

func isSyncAttemptFailure(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	err = jobctx.ErrorAfterYield(ctx, err,
		scheduler.ErrReschedule,
		scheduler.ErrDeferUntilNextTrigger,
		jobctx.ErrRunBudgetExceeded,
	)
	return err != nil && !errors.Is(err, context.Canceled)
}

// New builds the daemon's failing-source monitor. The monitor's
// Run loads its baseline in the background; scheduled sync attempts wait for
// it, so a source that fails again while the daemon starts is still
// reported. Each scheduled source that starts or stops failing is logged and,
// when configured, passed to the alert command; unschedulable sources (such as
// re-anchor-blocked or config-filtered sources) are separated into the
// attention list so health does not stay degraded for them.
func New(ctx context.Context, s *store.Store, cfg *config.Config, logger *slog.Logger) *Tracker {
	var alertCommand []string
	if cfg != nil {
		alertCommand = cfg.Sync.AlertCommand
	}
	command := syncalert.CommandNotifier(ctx, alertCommand, logger)
	monitor := syncalert.NewSnapshotMonitor(func(ctx context.Context) (syncalert.Snapshot, error) {
		ctx, cancel := context.WithTimeout(ctx, syncAlertQueryTimeout)
		defer cancel()
		return listSyncAlertSnapshot(ctx, s, cfg)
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
	return &Tracker{store: s, Monitor: monitor, logger: logger}
}

func listSyncAlertSnapshot(ctx context.Context, s *store.Store, cfg *config.Config) (syncalert.Snapshot, error) {
	runs, err := ListSourceFailureRuns(ctx, s.LoggedReader(), syncalert.FailingThreshold)
	if err != nil {
		return syncalert.Snapshot{}, err
	}
	blocked, err := listReanchorBlockedSources(ctx, s.LoggedReader())
	if err != nil {
		return syncalert.Snapshot{}, err
	}
	var snap syncalert.Snapshot
	for _, run := range runs {
		if reason := cfg.SourceFilterReason(run.SourceType, run.Identifier); reason != "" {
			snap.Attention = append(snap.Attention, syncalert.AttentionSource{
				SourceID:            run.SourceID,
				SourceType:          run.SourceType,
				Identifier:          run.Identifier,
				Reason:              reason,
				Hint:                syncalert.ConfigFilterHint(run.SourceID, run.SourceType, run.Identifier, reason),
				ConsecutiveFailures: run.ConsecutiveFailures,
				FailingSince:        run.FailingSince,
				LastSuccessAt:       run.LastSuccessAt,
				LastError:           run.LastError,
			})
			continue
		}
		snap.Failing = append(snap.Failing, run)
	}
	for _, src := range blocked {
		snap.Attention = append(snap.Attention, syncalert.AttentionSource{
			SourceID:            src.SourceID,
			SourceType:          src.SourceType,
			Identifier:          src.Identifier,
			Reason:              syncalert.AttentionReasonReanchorRequired,
			Hint:                syncalert.ReanchorHint(src.SourceID, src.Identifier),
			ConsecutiveFailures: src.ConsecutiveFailures,
			FailingSince:        src.FailingSince,
			LastSuccessAt:       src.LastSuccessAt,
			LastError:           cmp.Or(src.LastError, src.MarkerReason),
		})
	}
	slices.SortFunc(snap.Attention, func(a, b syncalert.AttentionSource) int {
		return cmp.Or(
			cmp.Compare(a.SourceType, b.SourceType),
			cmp.Compare(a.Identifier, b.Identifier),
		)
	})
	return snap, nil
}

// Wrap waits for the monitor's baseline, marks where sync history stood when
// a scheduled run started so Record can tell whether the attempt wrote its
// own sync run, and refreshes the monitor only when the run failed.
func (a *Tracker) Wrap(run func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		select {
		case <-a.Monitor.Baseline():
		case <-ctx.Done():
			return ctx.Err()
		}
		var attempt *syncAttemptState
		if before, err := latestSyncRunID(ctx, a.store.LoggedReader()); err == nil {
			attempt = &syncAttemptState{before: before}
			ctx = context.WithValue(ctx, syncAttemptKey{}, attempt)
		}
		err := run(ctx)
		if isSyncAttemptFailure(ctx, err) || (attempt != nil && attempt.failed.Load()) {
			a.Monitor.Poke()
		}
		return err
	}
}

// Record gives an archived source a failed run when its scheduled attempt
// failed before the importer wrote one, for example because a credential
// expired or an API key is missing. Without it the failure never reaches
// sync history and the source never counts as failing.
func (a *Tracker) Record(ctx context.Context, sourceType, identifier string, err error) {
	if a == nil || !isSyncAttemptFailure(ctx, err) {
		return
	}
	attempt, ok := ctx.Value(syncAttemptKey{}).(*syncAttemptState)
	if !ok {
		return // not a scheduled run
	}
	attempt.failed.Store(true)
	src, lookupErr := a.store.GetSourceByTypeAndIdentifier(ctx, sourceType, identifier)
	if lookupErr != nil {
		return // never archived, or not stored under this identifier
	}
	latest, latestErr := a.store.GetLatestSyncContext(ctx, src.ID, 0)
	if latestErr != nil && !errors.Is(latestErr, store.ErrSyncRunNotFound) {
		return
	}
	if latest != nil && latest.ID > attempt.before {
		return // the importer recorded this attempt
	}
	// Finish the record once begun, so a stop request cannot leave it running.
	if recErr := a.store.RecordNotStartedSync(context.WithoutCancel(ctx), src.ID, err.Error()); recErr != nil {
		a.logger.Warn("could not record failed sync attempt", "source_id", src.ID, "error", recErr)
	}
}
