package cmd

import (
	"context"
	"log/slog"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/syncalert"
)

// newSyncAlertTracker builds the daemon's failing-source tracker, seeded from
// stored sync runs so a restart keeps sources that were already failing.
// Transitions are logged and, when configured, passed to the alert command.
func newSyncAlertTracker(ctx context.Context, s *store.Store, alertCommand []string, logger *slog.Logger) *syncalert.Tracker {
	command := syncalert.CommandNotifier(ctx, alertCommand, logger)
	tracker := syncalert.NewTracker(func(tr syncalert.Transition) {
		if tr.Failing {
			logger.Warn("source sync is failing",
				"source_type", tr.SourceType,
				"identifier", tr.Identifier,
				"consecutive_failures", tr.ConsecutiveFailures,
				"error", tr.LastError)
		} else {
			logger.Info("source sync recovered",
				"source_type", tr.SourceType,
				"identifier", tr.Identifier)
		}
		if command != nil {
			command(tr)
		}
	})
	runs, err := s.ListSourceFailureRuns(ctx, syncalert.FailingThreshold)
	if err != nil {
		logger.Warn("could not load failing sources from sync history", "error", err)
		return tracker
	}
	seed := make([]syncalert.Source, 0, len(runs))
	for _, run := range runs {
		seed = append(seed, syncalert.Source{
			SourceType:          run.SourceType,
			Identifier:          run.Identifier,
			ConsecutiveFailures: run.ConsecutiveFailures,
			FailingSince:        run.FailingSince,
			LastSuccessAt:       run.LastSuccessAt,
			LastError:           run.LastError,
		})
	}
	tracker.Seed(seed)
	return tracker
}
