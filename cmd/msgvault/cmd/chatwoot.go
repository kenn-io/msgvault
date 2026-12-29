package cmd

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/chatwoot"
	"go.kenn.io/msgvault/internal/chatwoot/profile"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store"
)

var (
	chatwootProfile                        = profile.Runtime{NewClient: chatwoot.NewClient, RecordAttempt: recordSyncAttempt}
	rebuildChatwootCacheAfterWrite         = rebuildCacheAfterManualSync
	rebuildChatwootCacheAfterScheduledSync = rebuildCacheAfterScheduledSync
)

func runConfiguredChatwootSync(ctx context.Context, st *store.Store, src config.ChatwootSource) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	sum, err := chatwootProfile.Import(ctx, st, src, profile.RunOptions{}, state.cfg)
	if sum == nil {
		return err
	}
	job, ok := api.ChatwootJobNameForAccount(src.URL, src.AccountID)
	if !ok {
		return errors.Join(err, errors.New("invalid Chatwoot scheduler identity"))
	}
	return errors.Join(err, rebuildChatwootCacheAfterScheduledSync(context.WithoutCancel(ctx), job))
}

func registerScheduledChatwootJob(sched *scheduler.Scheduler, src config.ChatwootSource, maintenance *attachmentjobs.Maintenance, run func(context.Context) error) error {
	job, ok := api.ChatwootJobNameForAccount(src.URL, src.AccountID)
	if !ok {
		return errors.New("invalid Chatwoot scheduler identity")
	}
	return sched.AddJob(scheduler.Job{Name: job, Schedule: src.Schedule, Run: func(ctx context.Context) error {
		return attachmentjobs.RunScheduledSource(ctx, maintenance, true, run)
	}})
}

func newAddChatwootCmd() *cobra.Command {
	return &cobra.Command{
		Use: "add-chatwoot [identifier]", Short: "Register Chatwoot inboxes",
		Long: "Register inboxes selected by configured [[chatwoot]] profiles. With no identifier, process all profiles. Tokens are read from the daemon environment.",
		Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			cfg := state.cfg
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			profiles, err := profile.Resolve(args, cfg, false)
			if err != nil {
				return err
			}
			st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
			if err != nil {
				return err
			}
			defer cleanup()
			var errs []error
			for _, src := range profiles {
				if cmd.Context().Err() != nil {
					errs = append(errs, cmd.Context().Err())
					break
				}
				sources, err := chatwootProfile.Register(cmd.Context(), st, src)
				if err != nil {
					errs = append(errs, fmt.Errorf("chatwoot profile %s: %w", src.Identifier, err))
					continue
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Registered %d Chatwoot inbox(es) for %s\n", len(sources), src.Identifier)
			}
			if err := runPostSourceCreateMigrationsForInvocation(cmd.Context(), st, state); err != nil {
				errs = append(errs, fmt.Errorf("post-source-create migrations: %w", err))
			}
			return errors.Join(errs...)
		}}
}

func parseChatwootInboxIDs(inboxes []string) ([]int64, error) {
	var ids []int64
	for _, text := range inboxes {
		id, err := strconv.ParseInt(text, 10, 64)
		if err != nil || id <= 0 {
			return nil, errors.New("--inbox IDs must be positive decimal integers")
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func newSyncChatwootCmd() *cobra.Command {
	run := profile.RunOptions{}
	var inboxes []string
	cmd := &cobra.Command{
		Use: "sync-chatwoot [identifier]", Short: "Sync Chatwoot inboxes",
		Long: "Sync selected registered inboxes, or all configured profiles with no identifier. With several profiles, --inbox requires an identifier. Discover new messages through activity scans, resume unfinished history, and recheck recent files and calls for seven days. Daily reconciliation recovers messages committed out of order. --limit bounds history; artifact refreshes run additionally.",
		Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			if run.Limit < 0 {
				return usageErr(cmd, errors.New("--limit must be nonnegative"))
			}
			var err error
			if cmd.Flags().Changed("inbox") && len(inboxes) == 0 {
				return usageErr(cmd, errors.New("--inbox IDs must be positive decimal integers"))
			}
			run.Inboxes, err = parseChatwootInboxIDs(inboxes)
			if err != nil {
				return usageErr(cmd, err)
			}
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			cfg := state.cfg
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			profiles, err := profile.Resolve(args, cfg, len(run.Inboxes) > 0)
			if err != nil {
				return err
			}
			st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
			if err != nil {
				return err
			}
			defer cleanup()
			ctx, stop := withInterruptCancel(cmd, "\nInterrupted. Saving Chatwoot checkpoints...")
			defer stop()
			var errs []error
			for _, src := range profiles {
				if err := ctx.Err(); err != nil {
					errs = append(errs, err)
					break
				}
				sum, err := chatwootProfile.Import(ctx, st, src, run, cfg)
				if sum != nil {
					profile.PrintSummary(cmd.OutOrStdout(), src.Identifier, sum)
				}
				if err != nil {
					errs = append(errs, fmt.Errorf("chatwoot profile %s: %w", src.Identifier, err))
				}
			}
			// Refresh successful partial writes even after cancellation or another profile fails.
			if err := rebuildChatwootCacheAfterWrite(cfg.DatabaseDSN(), state); err != nil {
				errs = append(errs, err)
			}
			return errors.Join(errs...)
		}}
	cmd.Flags().StringSliceVar(&inboxes, "inbox", nil, "inbox ID to sync (repeatable; requires identifier with several profiles; default: included registered inboxes)")
	cmd.Flags().IntVar(&run.Limit, "limit", 0, "max history messages per conversation this run; artifact refreshes are additional (0 = no limit)")
	cmd.Flags().BoolVar(&run.Full, "full", false, "reread all history and update existing rows in place")
	cmd.Flags().BoolVar(&run.NoMedia, "no-media", false, "defer attachment downloads this run; recent files retry on later syncs")
	return cmd
}

func init() {
	rootCmd.AddCommand(newAddChatwootCmd(), addManualSyncCacheFlags(newSyncChatwootCmd()))
}
