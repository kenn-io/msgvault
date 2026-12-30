package cmd

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportTikTokCmd(run importRunner) *cobra.Command {
	var opts importcmd.TikTokOptions
	command := &cobra.Command{
		Use:   "import-tiktok <identifier> <archive>",
		Short: "Import TikTok DMs and your own comments from a data export",
		Long: `Import a TikTok "Download your data" ZIP or extracted folder.

Include Profile Information in the export so your own messages count as sent
by you. JSON sections take precedence; TXT fills sections and links JSON lacks.
Shared post and media URLs are kept as links. Repeat an interrupted import to
continue. See the TikTok export guide for accepted layouts.

Examples:
  msgvault import-tiktok tiktok ./tiktok-export.zip
  msgvault import-tiktok tiktok ./tiktok-export --json`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Identifier, opts.Path = args[0], args[1]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.TikTok(ctx, opts) })
		},
	}
	command.Flags().BoolVar(&opts.JSON, flagJSON, false, "Output structured JSON")
	return command
}

func init() { rootCmd.AddCommand(newImportTikTokCmd(forwardImport)) }
