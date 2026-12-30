package cmd

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/chatsync"
	"go.kenn.io/msgvault/internal/store"
)

func newSyncSlackCmd(run func(*cobra.Command, chatsync.SlackOptions) error) *cobra.Command {
	var opts chatsync.SlackOptions
	var privateChannels, dms, groupDMs bool
	cmd := &cobra.Command{
		Use:     "sync-slack [team-id]",
		PreRunE: refuseBlankSelector("team ID"),
		Short:   "Sync Slack conversations (channels, group DMs, DMs)",
		Long: `Sync Slack conversations for registered workspaces.

The first run backfills each conversation's full history; later runs are
incremental. Tokens with search:read use search plus periodic history audits
to discover late thread replies. Without it, each sync revisits conversation
history for replies on old threads. Backfills and audits are resumable:
re-run after an interruption and the sync continues where it stopped.

Requires a workspace added with 'add-slack'. Use --full to start a repair
session: every message is re-fetched and upserted in place, so existing rows
are repaired without duplicates. A repair session survives interruptions and
--limit scoping — subsequent runs of any kind continue it until complete.

Examples:
  msgvault sync-slack
  msgvault sync-slack T0123456789
  msgvault sync-slack --limit 500
  msgvault sync-slack --full`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if run == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			if len(args) > 0 {
				opts.Team = args[0]
			}
			// Only a flag the user gave replaces the configured choice.
			if cmd.Flags().Changed("private-channels") {
				opts.PrivateChannels = &privateChannels
			}
			if cmd.Flags().Changed("dms") {
				opts.DMs = &dms
			}
			if cmd.Flags().Changed("group-dms") {
				opts.GroupDMs = &groupDMs
			}
			return run(cmd, opts)
		},
	}
	cmd.Flags().IntVar(&opts.Limit, "limit", 0, "max messages of work per conversation this run, thread replies and a workspace-wide sweep budget included (0 = no limit; every phase resumes next run so standing limited schedules converge; only the maintenance rescan is skipped)")
	cmd.Flags().BoolVar(&opts.Full, "full", false, "start (or continue) a repair session: re-fetch every message, upserting in place; interrupted or --limit-scoped repairs resume across later runs until complete")
	cmd.Flags().BoolVar(&opts.NoThreads, "no-threads", false, "skip thread-reply fetching (backfill inline fetches and the reply sweep) for this run")
	cmd.Flags().BoolVar(&opts.Maintenance, "maintenance", false, "run the maintenance rescan: repair edits and reaction changes on recent messages (archives ignore post-capture mutations by default)")
	cmd.Flags().BoolVar(&opts.NoMedia, "no-media", false, "skip file downloads for this run (files are recorded as pending; backfill-slack-media fetches them later)")
	cmd.Flags().BoolVar(&dms, "dms", true, "include one-to-one DMs for this run, overriding config (true or false)")
	cmd.Flags().BoolVar(&privateChannels, "private-channels", true, "include private channels for this run, overriding config (true or false)")
	cmd.Flags().BoolVar(&groupDMs, "group-dms", true, "include group DMs for this run, overriding config (true or false)")
	return addManualSyncCacheFlags(cmd)
}

// runConfiguredSlackSync is the daemon scheduler entrypoint.
func runConfiguredSlackSync(ctx context.Context, s *store.Store) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	if err := refreshConversationPolicyForSync(ctx, s, currentConversationPolicySettingsSource(state), time.Now()); err != nil {
		return err
	}
	return newChatRunner(state, s, io.Discard).SyncScheduledSlack(ctx, scheduledSlackRotation, func() error {
		// Rebuild analytics after any import attempt: even a failed or
		// canceled attempt may have committed messages from healthy channels.
		return rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), "slack")
	})
}

var scheduledSlackRotation = &chatsync.SlackRotation{}

func init() {
	rootCmd.AddCommand(newSyncSlackCmd(nil))
}
