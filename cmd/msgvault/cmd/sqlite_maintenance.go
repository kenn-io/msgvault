package cmd

import (
	"context"
	"log/slog"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
)

// The daily SQLite maintenance job refreshes planner statistics and truncates
// the WAL off-peak, instead of after every sync, where a loaded archive keeps
// both from finishing. sqliteWALCheckInterval polls the -wal file size with
// stat so oversized WALs are truncated promptly instead of waiting all day.
const (
	sqliteMaintenanceJob   = "sqlite-maintenance"
	sqliteMaintenanceCron  = "29 4 * * *"
	sqliteWALCheckInterval = 15 * time.Minute
)

func registerSQLiteMaintenanceJob(sched *scheduler.Scheduler, s *store.Store) error {
	if s.IsPostgreSQL() {
		return nil
	}
	return sched.AddJob(scheduler.Job{
		Name:     sqliteMaintenanceJob,
		Schedule: sqliteMaintenanceCron,
		Run: func(ctx context.Context) error {
			_, err := s.RunDailyMaintenance(ctx)
			return err
		},
	})
}

// startSQLiteMaintenanceJob runs the maintenance job once at daemon startup.
// PostgreSQL archives never register the job, so there is nothing to start.
func startSQLiteMaintenanceJob(sched *scheduler.Scheduler, s *store.Store, logger *slog.Logger) {
	if s.IsPostgreSQL() {
		return
	}
	if _, err := sched.StartJob(sqliteMaintenanceJob, false); err != nil {
		logger.Error("failed to start SQLite maintenance", "error", err)
	}
}

// runSQLiteWALWatcher checks the SQLite WAL file size every interval and, when
// it passes the store's threshold, takes its turn through the operation gate
// to run a truncating checkpoint. Checking the size uses stat alone, so an
// archive under threshold acquires neither a database connection nor the gate.
func runSQLiteWALWatcher(
	ctx context.Context,
	s *store.Store,
	gate api.LabeledOperationGate,
	interval time.Duration,
) {
	if s.IsPostgreSQL() || interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !s.WALOversized() {
				continue
			}
			release := func() {}
			if gate != nil {
				var ok bool
				release, ok = gate.BeginLabeledWorkContext(ctx, "SQLite WAL checkpoint")
				if !ok {
					return
				}
			}
			_, _ = s.CheckpointWALIfOversized(ctx)
			release()
		}
	}
}
