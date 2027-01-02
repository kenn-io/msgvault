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

// scheduleJobs adds a sync job for each enabled profile with a schedule.
func scheduleInboxJobs(p chatsync.InboxProvider, sched *scheduler.Scheduler, cfg *config.Config, st *store.Store, maintenance *attachmentjobs.Maintenance, inv *invocation) []error {
	var errs []error
	for _, profile := range p.Profiles(cfg) {
		if !profile.Enabled || profile.Schedule == "" {
			continue
		}
		job, _ := api.SchedulerJobNameForSource(profile.Inbox.SourceType(), profile.Inbox.Identifier())
		run := invocationBoundJobRun(inv, func(ctx context.Context) error {
			sum, err := newChatRunner(invocationFromContext(ctx), st, io.Discard).ImportInbox(ctx, p, profile, meta.ImportOptions{})
			if sum == nil {
				return err
			}
			return errors.Join(err, rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), job))
		})
		err := sched.AddJob(scheduler.Job{Name: job, Schedule: profile.Schedule, Run: projectionAfterScheduledSource(sched, func(ctx context.Context) error {
			return attachmentjobs.RunScheduledSource(ctx, maintenance, false, run)
		})})
		if err != nil {
			errs = append(errs, fmt.Errorf("schedule %s profile %s: %w", p.Section, profile.Identifier, err))
		}
	}
	return errs
}

func newAddInboxCmd(p chatsync.InboxProvider, short, long string) *cobra.Command {
	return &cobra.Command{
		Use: "add [identifier]", Short: short, Long: long,
		Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			if sourceRequestFrom(cmd) == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			profiles, err := p.Resolve(args, state.cfg)
			if err != nil {
				return err
			}
			st, cleanup, err := registrationStore(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			var errs []error
			for _, profile := range profiles {
				client, err := profile.Client()
				var source *store.Source
				if err == nil {
					source, err = meta.NewInboxImporter(st, client).Register(cmd.Context(), profile.Inbox)
				}
				if err != nil {
					errs = append(errs, fmt.Errorf("profile %s: %w", profile.Identifier, sourceops.StateError(err, p.Name)))
					continue
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Registered %s inbox for %s (source %d)\n", source.DisplayName.String, profile.Identifier, source.ID)
			}
			return errors.Join(errors.Join(errs...), runPostSourceCreateMigrationsForInvocation(cmd.Context(), st, state))
		},
	}
}

func newSyncInboxCmd(short, long string, run func(*cobra.Command, chatsync.MetaOptions) error) *cobra.Command {
	options := chatsync.MetaOptions{MaxRequests: meta.DefaultMaxRequests}
	cmd := &cobra.Command{
		Use: "sync [identifier]", Short: short, Long: long,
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
	cmd.Flags().IntVar(&options.MaxRequests, "max-requests", meta.DefaultMaxRequests, "maximum API reads per inbox; each reads up to 25 conversations")
	cmd.Flags().BoolVar(&options.Full, "full", false, "restart from the most recent conversations; preserve and update archived rows")
	return addManualSyncCacheFlags(cmd)
}

func newSyncFacebookInboxCmd(run func(*cobra.Command, chatsync.MetaOptions) error) *cobra.Command {
	return newSyncInboxCmd("Archive Messenger conversations with the Page",
		"Archive the Page's Messenger conversations as chats, with up to the 20 most recent messages of each. Progress resumes on the next sync. Tokens come from the daemon environment.", run)
}

func newSyncInstagramInboxCmd(run func(*cobra.Command, chatsync.MetaOptions) error) *cobra.Command {
	return newSyncInboxCmd("Archive Instagram direct messages",
		"Archive the linked account's Instagram conversations as chats, with up to the 20 most recent messages of each. Progress resumes on the next sync. Tokens come from the daemon environment.", run)
}

func newAddFacebookInboxCmd() *cobra.Command {
	return newAddInboxCmd(chatsync.FacebookInbox, "Register a Facebook Page inbox",
		"Verify the Page token, then register [[facebook_messages]] profiles. With no identifier, register every profile. The Page token is read only from the named daemon environment variable.")
}

func newAddInstagramInboxCmd() *cobra.Command {
	return newAddInboxCmd(chatsync.InstagramInbox, "Register an Instagram account inbox",
		"Verify the Page and its linked professional account, then register [[instagram_messages]] profiles. With no identifier, register every profile. The Page token is read only from the named daemon environment variable.")
}

func init() {
	registerMetaSourceProvider(chatsync.FacebookInbox.Name, "Archive a Facebook Page's Messenger inbox",
		newAddFacebookInboxCmd(),
		newSyncFacebookInboxCmd(nil))
	registerMetaSourceProvider(chatsync.InstagramInbox.Name, "Archive a linked Instagram account's inbox",
		newAddInstagramInboxCmd(),
		newSyncInstagramInboxCmd(nil))
}
