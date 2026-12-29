package cmd

import (
	"context"
	"time"

	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/daemonjobs"
	"go.kenn.io/msgvault/internal/store"
)

func registerEmailTextRepairJob(sched *scheduler.Scheduler, st *store.Store, state *invocation) error {
	return sched.AddJob(scheduler.Job{
		Name:       daemonjobs.EmailTextRepairJobName,
		Interval:   5 * time.Minute,
		Background: true,
		MaxRuntime: time.Second,
		Run: invocationBoundJobRun(state, func(ctx context.Context) error {
			sources, err := st.ListSourcesContext(ctx, "")
			if err != nil {
				return err
			}
			for _, src := range sources {
				if !rederive.HealEmailText(ctx, state.logger, st, src) {
					continue
				}
				// Request refresh even if the budget expired during the last read.
				if err := rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), daemonjobs.EmailTextRepairJobName); err != nil {
					state.logger.Error("email text cache refresh failed", "error", err)
				}
			}
			return ctx.Err()
		}),
	})
}
