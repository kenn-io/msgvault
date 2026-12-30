package cmd

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportRedditCmd(run importRunner) *cobra.Command {
	var opts importcmd.RedditOptions
	cmd := &cobra.Command{
		Use: "import-reddit <export-dir>", Short: "Import a Reddit account-data export",
		Long: `Import Chat, legacy private messages, and your own posts and comments from
an extracted Reddit account-data export directory. Conflicting accounts are refused.

Reads top-level CSVs, including numbered splits. Links are preserved; media are not downloaded.
Coverage depends on what Reddit supplied; complete lifetime history is not guaranteed.

Errors stop the run; completed rows remain archived. Empty and header-only CSVs
are valid. Fix the named file and re-run to add missing records while
retaining originals. No records are deleted. Direct or group chat kinds, missing
dates, and missing senders stay unknown. Undated records remain in live search and
details; dated lists and totals omit them. Set [analytics].engine = "sql" for live browsing.

Supported files, failure policy and coverage details:
https://msgvault.io/docs/usage/text-messages/#import-reddit

Example:
  msgvault import-reddit --me fictional_owner ./reddit-export`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Dir = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.Reddit(ctx, opts) })
		},
	}
	cmd.Flags().StringVar(&opts.Me, "me", "", "your Reddit handle (fallback when statistics.csv has no account name)")
	cmd.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	return cmd
}

func init() { rootCmd.AddCommand(newImportRedditCmd(forwardImport)) }
