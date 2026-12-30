package cmd

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/googlechat"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportGoogleChatCmd(run importRunner) *cobra.Command {
	var opts importcmd.GoogleChatOptions
	command := &cobra.Command{
		Use:   "google-chat --me <email> <part-dir>...",
		Short: "Import extracted Google Chat Takeout parts",
		Long: `Import retained Google Chat messages and available attachments from explicitly
supplied, locally extracted Takeout parts. Tested variants use English dates
with a UTC suffix; other date forms remain unknown and are preserved raw.

Supply all parts together. --me selects the exporting account; supplied owner
profiles must agree. Accepted roots contain Takeout/Google Chat, Google Chat,
or Groups, or are Groups themselves. ZIP/TGZ files must be extracted first.

Run the command again to add new messages and missing attachments. Archived
messages and attachments stay unchanged, even if edited or deleted in Google Chat.
Attachment filenames must match exactly. The summary reports missing attachments,
unsupported records, unknown dates, and incomplete group membership. Takeout may
not include your full history. Group members aren't treated as message recipients.
Conflicting message IDs are counted and skipped; later messages are still imported.
Invalid export structure or storage errors stop the import. Messages saved before
the error remain in the archive; run the command again to continue.

Examples:
  msgvault import google-chat --me owner@example.com ./part-001 ./part-002
`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := googlechat.NormalizeOwner(opts.Me); err != nil {
				return err
			}
			opts.Dirs = args
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.GoogleChat(ctx, opts) })
		},
	}
	command.Flags().StringVar(&opts.Me, "me", "", "exporting account email (required)")
	command.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	return command
}

func init() { importCmd.AddCommand(newImportGoogleChatCmd(forwardImport)) }
