package cmd

import (
	"context"
	"log/slog"
	"time"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/syncalert"
)

// syncAlertInterval is how often the daemon rereads sync history for
// failing sources. Daemon syncs refresh it as soon as they end; the interval
// catches syncs run by CLI commands and sources retired since.
const syncAlertInterval = 5 * time.Minute

// newSyncAlertMonitor builds the daemon's failing-source monitor. It logs
// each source that starts or stops failing and, when configured, passes the
// change to the alert command.
func newSyncAlertMonitor(ctx context.Context, s *store.Store, alertCommand []string, logger *slog.Logger) *syncalert.Monitor {
	command := syncalert.CommandNotifier(ctx, alertCommand, logger)
	return syncalert.NewMonitor(func(ctx context.Context) ([]syncalert.Source, error) {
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
}
