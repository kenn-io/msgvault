package cmd

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
	"go.kenn.io/msgvault/internal/linkedin"
)

func newImportLinkedInCmd(run importRunner) *cobra.Command {
	var opts importcmd.LinkedInOptions
	command := &cobra.Command{
		Use:   "import-linkedin <identifier> <archive>",
		Short: "Import a LinkedIn member data export",
		Long: `Import messages and your own comments and posts from a LinkedIn data export
ZIP or extracted folder. Connections.csv adds people without creating messages.

Use the same identifier for newer exports; repeated rows update in place.
Attachment URLs are kept as links, and no network requests are made. Repeat an
interrupted import to continue.

Examples:
  msgvault import-linkedin linkedin ~/Downloads/Basic_LinkedInDataExport.zip --me https://www.linkedin.com/in/example
  msgvault import-linkedin linkedin ./linkedin-export --me https://www.linkedin.com/in/example --json`,
		Args: cobra.ExactArgs(2),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if _, err := linkedin.ProfileURL(opts.Import.Me); err != nil {
				return usageErr(cmd, fmt.Errorf("--me: %w", err))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Import.Identifier, opts.Path = args[0], args[1]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.LinkedIn(ctx, opts) })
		},
	}
	command.Flags().StringVar(&opts.Import.Me, "me", "", "your LinkedIn member profile URL (required)")
	command.Flags().StringVar(&opts.Import.DisplayName, "display-name", "", "your display name for posts and comments")
	command.Flags().BoolVar(&opts.Import.IncludeDrafts, "include-drafts", false, "include unsent message drafts")
	command.Flags().BoolVar(&opts.JSON, flagJSON, false, "Output structured JSON")
	return command
}

func init() { rootCmd.AddCommand(newImportLinkedInCmd(forwardImport)) }
