package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/parcelsync"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
)

func configuredParcelSync(ctx context.Context, st *store.Store, state *invocation) (parcelsync.Summary, error) {
	cfg := state.cfg
	if cfg.Parcel.AccountEmail == "" {
		return parcelsync.Summary{}, errors.New("set [parcel].account_email and configure the Parcel API key first")
	}
	key, err := cfg.ParcelAPIKey()
	if err != nil {
		return parcelsync.Summary{}, err
	}
	client, err := parcelsync.NewClient(key)
	if err != nil {
		return parcelsync.Summary{}, err
	}
	mailSourceID := cfg.Parcel.EnrollFromMailSourceID
	return parcelsync.NewSyncer(st, client, cfg.Parcel.AccountEmail, mailSourceID).
		WithTrustedMailReceivers(cfg.SenderAuth.Pins()[mailSourceID]).
		WithLogger(state.logger).
		Sync(ctx)
}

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
		// Finish an enrollment request in flight before yielding to another job.
		CooperativePreemption: true,
		Run: invocationBoundJobRun(state, func(ctx context.Context) error {
			summary, err := configuredParcelSync(ctx, st, state)
			if errors.Is(err, store.ErrSyncAlreadyActive) {
				return err
			}
			if summary.SourceID == 0 {
				return recordSyncAttempt(ctx, parcelsync.SourceType, cfg.AccountEmail, err)
			}
			migrationErr := runExportPostImportMigrations(ctx, io.Discard, st, summary.SourceID, true, state)
			// A cancelled run can leave archived updates that the cache needs to pick up.
			cacheErr := rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), job)
			return errors.Join(err, migrationErr, cacheErr)
		}),
	})
}

func newSyncParcelCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use: "sync", Short: "Archive recent Parcel deliveries and carrier scans",
		Long: "Archive recent deliveries from the account configured in [parcel]. The daemon reads the API key and applies any mail-based enrollment you enabled.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !isDaemonCLISubprocess() {
				if os.Getenv(config.DefaultParcelAPIKeyEnv) != "" {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Note: %s in this shell is not sent to the daemon; the daemon reads [parcel] api_key_file or its own environment.\n", config.DefaultParcelAPIKeyEnv)
				}
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
			if err != nil {
				return err
			}
			defer cleanup()
			ctx, stop := withInterruptCancel(cmd, "\nInterrupted. Saving Parcel progress...")
			defer stop()
			summary, err := configuredParcelSync(ctx, st, state)
			if errors.Is(err, store.ErrSyncAlreadyActive) {
				return metaSourceStateError(err, parcelsync.SourceType)
			}
			migrationErr := runExportPostImportMigrations(ctx, cmd.OutOrStdout(), st, summary.SourceID, true, state)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Archived %d new Parcel messages. Updated: %d. Skipped: %d. Failed: %d.\n",
				summary.Added, summary.Updated, summary.Skipped, summary.Failed)
			if state.cfg.Parcel.EnrollFromMailSourceID != 0 {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Enrolled %d deliveries in Parcel. Skipped: %d. Failed: %d.\n",
					summary.Enrolled, summary.EnrollmentSkipped, summary.EnrollmentFailed)
			}
			return errors.Join(err, migrationErr, rebuildCacheAfterManualSync(state.cfg.DatabaseDSN(), state))
		},
	}
	return addManualSyncCacheFlags(cmd)
}

func init() { registerMetaSourceProvider("parcel", "Archive Parcel deliveries", newSyncParcelCmd()) }
