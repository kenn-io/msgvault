package cmd

import (
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/chatsync"
)

func newSyncDiscordCmd(run func(*cobra.Command, chatsync.DiscordOptions) error) *cobra.Command {
	var opts chatsync.DiscordOptions
	var after string
	cmd := &cobra.Command{
		Use:     "sync-discord [guild-id-or-name]",
		PreRunE: refuseBlankSelector("guild", "after"),
		Short:   "Sync registered Discord guild history",
		Long: `Sync one registered Discord guild, or every registered guild when no
argument is supplied. Guilds run sequentially in stable source order, and one
guild failure does not prevent later guilds from running.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if run == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			var err error
			if opts.After, err = chatsync.ParseDiscordAfter(after); err != nil {
				return usageErr(cmd, err)
			}
			if len(args) == 1 {
				opts.Guild = args[0]
			}
			return run(cmd, opts)
		},
	}
	cmd.Flags().BoolVar(&opts.Full, "full", false, "ignore stored cursors and re-fetch all available history")
	cmd.Flags().StringVar(&after, "after", "", "exclusive lower bound (YYYY-MM-DD or RFC3339)")
	return addManualSyncCacheFlags(cmd)
}

func init() {
	rootCmd.AddCommand(newSyncDiscordCmd(nil))
}
