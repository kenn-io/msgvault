package cmd

import (
	"context"
	"time"

	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
)

const emailTextRepairJobName = "email-text-repair"

func registerEmailTextRepairJob(sched *scheduler.Scheduler, st *store.Store, state *invocation) error {
	return sched.AddJob(scheduler.Job{
		Name:       emailTextRepairJobName,
		Interval:   5 * time.Minute,
		Background: true,
		MaxRuntime: 30 * time.Second,
		Run: invocationBoundJobRun(state, func(ctx context.Context) error {
			sources, err := st.ListSourcesContext(ctx, "")
			if err != nil {
				return err
			}
			for _, src := range sources {
				if _, _, ok := rederive.Lookup(src.SourceType); ok {
					continue // These importers run all their own passes.
				}
				// Avoid walking chat archives that never ran a repair pass.
				key, err := st.NextMigrationKeyContext(ctx, rederive.LedgerKey(src.SourceType, src.Identifier, ""), "")
				if err != nil {
					return err
				}
				if key == "" || !rederive.HealEmailText(ctx, state.logger, st, src) {
					continue
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err := rebuildCacheAfterScheduledSync(ctx, emailTextRepairJobName); err != nil {
					state.logger.Error("email text cache refresh failed", "error", err)
				}
			}
			return ctx.Err()
		}),
	})
}
