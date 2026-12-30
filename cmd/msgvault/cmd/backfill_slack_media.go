package cmd

import (
	"github.com/spf13/cobra"
)

func newBackfillSlackMediaCmd(run func(cmd *cobra.Command, team string) error) *cobra.Command {
	return &cobra.Command{
		Use:     "backfill-slack-media [team-id]",
		PreRunE: refuseBlankSelector("team ID"),
		Short:   "Retry pending Slack file downloads",
		Long: `Retry eligible Slack file downloads.

This command retries unfinished downloads and policy exclusions that are now
allowed, such as files whose configured size cap was raised. It re-reads the
archived message JSON and retries eligible downloads. Already-downloaded files
are never re-fetched.

Examples:
  msgvault backfill-slack-media
  msgvault backfill-slack-media T0123456789`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if run == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			team := ""
			if len(args) > 0 {
				team = args[0]
			}
			return run(cmd, team)
		},
	}
}

func init() {
	rootCmd.AddCommand(newBackfillSlackMediaCmd(nil))
}
