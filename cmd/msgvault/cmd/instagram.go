package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/chatsync"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/meta"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
)

func registerInstagramCommentsProfile(ctx context.Context, st *store.Store, source config.InstagramCommentsSource) (*store.Source, error) {
	client, err := chatsync.InstagramCommentsClient(source)
	if err != nil {
		return nil, err
	}
	registered, err := meta.NewImporter(st, client).RegisterInstagram(ctx, source.AppID, source.PageID, source.InstagramAccountID)
	return registered, sourceops.StateError(err, "instagram-comments")
}

func runConfiguredInstagramCommentsSync(ctx context.Context, st *store.Store, source config.InstagramCommentsSource) error {
	sum, err := newChatRunner(invocationFromContext(ctx), st, io.Discard).ImportInstagramComments(ctx, source, meta.ImportOptions{})
	if err != nil {
		err = fmt.Errorf("instagram profile %s: %w", source.Identifier, err)
	}
	if sum == nil {
		return err
	}
	job, _ := api.SchedulerJobNameForSource(meta.InstagramSourceType, meta.InstagramSourceIdentifier(source.AppID, source.PageID, source.InstagramAccountID))
	return errors.Join(err, rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), job))
}

func registerScheduledInstagramCommentsJob(sched *scheduler.Scheduler, source config.InstagramCommentsSource, maintenance *attachmentjobs.Maintenance, run func(context.Context) error) error {
	job, _ := api.SchedulerJobNameForSource(meta.InstagramSourceType, meta.InstagramSourceIdentifier(source.AppID, source.PageID, source.InstagramAccountID))
	return sched.AddJob(scheduler.Job{Name: job, Schedule: source.Schedule, Run: func(ctx context.Context) error {
		return attachmentjobs.RunScheduledSource(ctx, maintenance, false, run)
	}})
}

func newAddInstagramCommentsCmd() *cobra.Command {
	return &cobra.Command{
		Use: "add [identifier]", Short: "Register a linked Instagram account",
		Long: "Verify Page identity and linked professional account, then register selected [[instagram_comments]] profiles. With no identifier, register all configured profiles. The Page token is read only from the named daemon environment variable.",
		Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			profiles, err := chatsync.InstagramCommentsProfiles(args, state.cfg)
			if err != nil {
				return err
			}
			st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
			if err != nil {
				return err
			}
			defer cleanup()
			var errs []error
			for _, profile := range profiles {
				source, err := registerInstagramCommentsProfile(cmd.Context(), st, profile)
				if err != nil {
					errs = append(errs, fmt.Errorf("instagram profile %s: %w", profile.Identifier, err))
					continue
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Registered Instagram professional account %s for %s (source %d)\n", profile.InstagramAccountID, profile.Identifier, source.ID)
			}
			return errors.Join(errors.Join(errs...), runPostSourceCreateMigrationsForInvocation(cmd.Context(), st, state))
		},
	}
}

func newSyncInstagramCommentsCmd(run func(*cobra.Command, chatsync.MetaOptions) error) *cobra.Command {
	options := chatsync.MetaOptions{MaxRequests: meta.DefaultMaxRequests}
	cmd := &cobra.Command{
		Use: "sync [identifier]", Short: "Archive Instagram comments and replies",
		Long: "Sync Instagram professional account comments for registered [[instagram_comments]] profiles. Read available media, comments and replies with resumable progress; profiles with ad_account_id also archive ad media that their Instagram account owns. Tokens come from the daemon environment. Partial writes stay searchable; missing or inaccessible objects never delete archived history.",
		Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			if options.MaxRequests <= 0 {
				return opserr.Invalid(errors.New("--max-requests must be positive"))
			}
			if run == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			options.Profiles = args
			return run(cmd, options)
		},
	}
	cmd.Flags().IntVar(&options.MaxRequests, "max-requests", meta.DefaultMaxRequests, "maximum API reads per account, including Page and linkage checks")
	cmd.Flags().BoolVar(&options.Full, "full", false, "restart selected source scans with fresh cursors; preserve and update archived rows")
	return addManualSyncCacheFlags(cmd)
}

func init() {
	registerMetaSourceProvider("instagram-comments", "Archive comments from a linked Instagram account", newAddInstagramCommentsCmd(), newSyncInstagramCommentsCmd(nil))
}
