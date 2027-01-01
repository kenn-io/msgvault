package cmd

import (
	"github.com/spf13/cobra"
)

func newBackfillBeeperMediaCmd(run func(cmd *cobra.Command, accounts []string) error) *cobra.Command {
	var accounts []string
	cmd := &cobra.Command{
		Use:   "backfill-beeper-media",
		Short: "Retry pending Beeper attachment downloads",
		Long: `Retry eligible Beeper attachment downloads.

This command retries unfinished downloads and policy exclusions that are now
allowed, such as media whose configured size cap was raised. It re-fetches
eligible messages from Beeper Desktop and downloads their media into the
attachment store. Already-downloaded attachments are content-addressed and
skipped.

Examples:
  msgvault backfill-beeper-media
  msgvault backfill-beeper-media --account signal`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if run != nil {
				return run(cmd, accounts)
			}
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		},
	}
	cmd.Flags().StringArrayVar(&accounts, "account", nil, "Beeper accountID to backfill (repeatable; default: all registered accounts)")
	return cmd
}

func init() {
	rootCmd.AddCommand(newBackfillBeeperMediaCmd(nil))
}
