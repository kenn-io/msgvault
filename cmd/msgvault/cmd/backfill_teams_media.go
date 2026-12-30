package cmd

import (
	"github.com/spf13/cobra"
)

func newBackfillTeamsMediaCmd(run func(cmd *cobra.Command, email string, onlyIncomplete bool) error) *cobra.Command {
	var onlyIncomplete bool
	cmd := &cobra.Command{
		Use:   "backfill-teams-media <email>",
		Short: "Re-fetch missing Teams inline images for imported messages",
		Long: `Re-fetch Microsoft Teams inline media (hostedContents) for messages that
were already imported but whose inline images were never downloaded.

This targets ONLY messages whose stored HTML body contains a hostedContents
URL, instead of re-walking every message. It is idempotent: content-addressed
storage dedupes, so it is safe to re-run.

Use --only-incomplete to retry just the messages whose inline media is still
missing (e.g. after transient fetch failures), instead of re-fetching all.

Examples:
  msgvault backfill-teams-media user@company.com
  msgvault backfill-teams-media user@company.com --only-incomplete`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if run == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			return run(cmd, args[0], onlyIncomplete)
		},
	}
	cmd.Flags().BoolVar(&onlyIncomplete, "only-incomplete", false,
		"retry only messages whose inline media is still missing (e.g. after transient failures)")
	return cmd
}

func init() {
	rootCmd.AddCommand(newBackfillTeamsMediaCmd(nil))
}
