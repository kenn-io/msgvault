package cmd

import (
	"context"
	"errors"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportTelegramCmd(run importRunner) *cobra.Command {
	var opts importcmd.TelegramOptions
	cmd := &cobra.Command{
		Use:   "import-telegram <export-dir>",
		Short: "Import a Telegram export",
		Long: `Import Telegram conversations from a Telegram Desktop
"Machine-readable JSON" export directory.

Chats, plain-text messages, senders, and exported media are copied into the
local archive. The exporting user is taken from the export's
personal_information; pass --me <numeric-id> to override it (required for
single-chat exports, which do not identify the owner).

Service messages (membership changes, calls, pins) are not imported.
Re-importing adds new messages, fills missing media and updates the text of
messages marked as edited. Original senders and timestamps stay unchanged.
Messages are keyed by peer and message ID.
An interrupted run resumes chat by chat if result.json stays unchanged in the
same directory.

Examples:
  msgvault import-telegram ~/Downloads/TelegramExport
  msgvault import-telegram --me 482111 ./export
  msgvault import-telegram --limit 100 ./export
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Limit < 0 {
				return errors.New("--limit must be non-negative")
			}
			opts.Dir = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.Telegram(ctx, opts) })
		},
	}
	cmd.Flags().StringVar(&opts.Me, "me", "", "your numeric Telegram user ID (overrides the export's owner)")
	cmd.Flags().IntVar(&opts.Limit, "limit", 0, "maximum messages to add (0 imports all)")
	cmd.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	cmd.Flags().BoolVar(&opts.NoResume, "no-resume", false, "ignore any existing checkpoint and start fresh")
	return cmd
}

func init() {
	rootCmd.AddCommand(newImportTelegramCmd(forwardImport))
}
