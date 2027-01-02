package cmd

import (
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/chatsync"
)

func newSyncTeamsCmd(run func(*cobra.Command, chatsync.TeamsOptions) error) *cobra.Command {
	var opts chatsync.TeamsOptions
	cmd := &cobra.Command{
		Use:   "sync-teams <email>",
		Short: "Sync Microsoft Teams chats and channels",
		Long: `Sync Microsoft Teams chats and channels for a configured account.

Full or incremental sync is auto-detected based on what has already been
imported. Re-run to resume after an interruption.

Use --full to ignore the stored cursor and re-fetch every message (e.g. to
backfill fields added by an importer upgrade). Re-fetched messages are
upserted in place, so this repairs existing rows without creating duplicates.

Examples:
  msgvault sync-teams user@company.com
  msgvault sync-teams user@company.com --no-channels
  msgvault sync-teams user@company.com --limit 100
  msgvault sync-teams user@company.com --full`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if run == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			opts.Email = args[0]
			return run(cmd, opts)
		},
	}
	cmd.Flags().BoolVar(&opts.NoChannels, "no-channels", false, "sync chats only (skip team channels)")
	cmd.Flags().IntVar(&opts.Limit, "limit", 0, "max messages per conversation (0 = no limit)")
	cmd.Flags().BoolVar(&opts.Full, "full", false, "ignore stored cursor and re-fetch every message (repairs/backfills existing rows in place)")
	return addManualSyncCacheFlags(cmd)
}

func init() {
	rootCmd.AddCommand(newSyncTeamsCmd(nil))
}
