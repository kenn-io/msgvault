package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/parcelsync"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
)

func registerScheduledParcelJob(sched *scheduler.Scheduler, st *store.Store, state *invocation) error {
	cfg := state.cfg.Parcel
	if !cfg.Enabled {
		return nil
	}
	if cfg.Schedule == "" {
		state.logger.Warn("Parcel is enabled but has no schedule. Set [parcel].schedule to sync automatically.")
		return nil
	}
	job, _ := api.SchedulerJobNameForSource(parcelsync.SourceType, cfg.AccountEmail)
	return sched.AddJob(scheduler.Job{
		Name: job, Schedule: cfg.Schedule, Preemptible: true,
		CooperativePreemption: true,
		Run: projectionAfterScheduledSource(sched, invocationBoundJobRun(state, func(ctx context.Context) error {
			env, err := sourceEnv(ctx, st)
			if err != nil {
				return err
			}
			summary, err := env.Parcel(ctx)
			if errors.Is(err, store.ErrSyncAlreadyActive) {
				return err
			}
			if summary.SourceID == 0 {
				return recordSyncAttempt(ctx, parcelsync.SourceType, cfg.AccountEmail, err)
			}
			// A cancelled run can leave archived updates that the cache needs to pick up.
			return errors.Join(err, rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), job))
		})),
	})
}

func newSyncParcelCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use: "sync", Short: "Archive recent Parcel deliveries and carrier scans",
		Long: "Archive recent deliveries from the account configured in [parcel]. The daemon reads the API key.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			request := sourceRequestFrom(cmd)
			if request == nil {
				if os.Getenv(config.DefaultParcelAPIKeyEnv) != "" {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Note: %s in this shell is not sent to the daemon; the daemon reads [parcel] api_key_file or its own environment.\n", config.DefaultParcelAPIKeyEnv)
				}
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			env, cleanup, err := request.open(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer request.noteInterrupt(cmd, "\nInterrupted. Saving Parcel progress...")()
			summary, err := env.Parcel(cmd.Context())
			if errors.Is(err, store.ErrSyncAlreadyActive) {
				return sourceops.StateError(err, parcelsync.SourceType)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Archived %d new Parcel messages. Updated: %d. Skipped: %d. Failed: %d.\n",
				summary.Added, summary.Updated, summary.Skipped, summary.Failed)
			return err
		},
	}
	return addManualSyncCacheFlags(cmd)
}

func init() { registerMetaSourceProvider("parcel", "Archive Parcel deliveries", newSyncParcelCmd()) }
