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

var (
	rebuildFacebookCommentsCacheAfterScheduledSync = rebuildCacheAfterScheduledSync
)

func registerFacebookCommentsProfile(ctx context.Context, st *store.Store, source config.FacebookCommentsSource) (*store.Source, error) {
	client, err := chatsync.FacebookCommentsClient(source)
	if err != nil {
		return nil, err
	}
	registered, err := meta.NewImporter(st, client).Register(ctx, source.AppID, source.PageID)
	return registered, sourceops.StateError(err, "facebook-comments")
}

func runConfiguredFacebookCommentsSync(ctx context.Context, st *store.Store, source config.FacebookCommentsSource) error {
	sum, err := newChatRunner(invocationFromContext(ctx), st, io.Discard).ImportFacebookComments(ctx, source, meta.ImportOptions{})
	if sum == nil {
		return err
	}
	job, _ := api.SchedulerJobNameForSource(meta.SourceType, meta.SourceIdentifier(source.AppID, source.PageID))
	return errors.Join(err, rebuildFacebookCommentsCacheAfterScheduledSync(context.WithoutCancel(ctx), job))
}

func registerScheduledFacebookCommentsJob(sched *scheduler.Scheduler, source config.FacebookCommentsSource, maintenance *attachmentjobs.Maintenance, run func(context.Context) error) error {
	job, _ := api.SchedulerJobNameForSource(meta.SourceType, meta.SourceIdentifier(source.AppID, source.PageID))
	return sched.AddJob(scheduler.Job{Name: job, Schedule: source.Schedule, Run: func(ctx context.Context) error {
		return attachmentjobs.RunScheduledSource(ctx, maintenance, false, run)
	}})
}

func newAddFacebookCommentsCmd() *cobra.Command {
	return &cobra.Command{
		Use: "add [identifier]", Short: "Register a configured Facebook Page for comment sync",
		Long: "Verify Page identity and register selected [[facebook_comments]] profiles. With no identifier, register all configured profiles. The Page token is read only from the named daemon environment variable.",
		Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			profiles, err := chatsync.FacebookCommentsProfiles(args, state.cfg)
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
				source, err := registerFacebookCommentsProfile(cmd.Context(), st, profile)
				if err != nil {
					errs = append(errs, fmt.Errorf("facebook profile %s: %w", profile.Identifier, err))
					continue
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Registered Facebook Page %s for %s (source %d)\n", profile.PageID, profile.Identifier, source.ID)
			}
			return errors.Join(errors.Join(errs...), runPostSourceCreateMigrationsForInvocation(cmd.Context(), st, state))
		},
	}
}

func newSyncFacebookCommentsCmd(run func(*cobra.Command, chatsync.MetaOptions) error) *cobra.Command {
	options := chatsync.MetaOptions{MaxRequests: meta.DefaultMaxRequests}
	cmd := &cobra.Command{
		Use: "sync [identifier]", Short: "Archive Facebook Page comments and nested replies",
		Long: "Sync Facebook Page comments for registered [[facebook_comments]] profiles. Scan returned organic, visitor and ad posts, retaining independent resumable progress for each surface. Tokens come from the daemon environment. Partial writes stay searchable; missing or inaccessible objects never delete archived history.",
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
	cmd.Flags().IntVar(&options.MaxRequests, "max-requests", meta.DefaultMaxRequests, "maximum API reads per Page, including identity checks")
	cmd.Flags().BoolVar(&options.Full, "full", false, "restart selected source scans with fresh cursors; preserve and update archived rows")
	return addManualSyncCacheFlags(cmd)
}

func init() {
	registerMetaSourceProvider("facebook-comments", "Archive comments from a configured Facebook Page", newAddFacebookCommentsCmd(), newSyncFacebookCommentsCmd(nil))
}
