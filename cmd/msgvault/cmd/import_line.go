package cmd

import (
	"context"
	"errors"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportLineCmd(run importRunner) *cobra.Command {
	var opts importcmd.LineOptions
	cmd := &cobra.Command{
		Use:   "import-line <path>",
		Short: "Import LINE chats from iPhone backups",
		Long: `Import LINE chats from the message store the LINE iOS app keeps, as
found in an unencrypted iPhone backup.

<path> is the backup directory (the one holding Manifest.db), the Messages
directory copied out of it, or its Line.sqlite file. UnifiedGroup.sqlite
beside the store supplies group names and members when present, and a
Line.sqlite-wal file beside it is read together with the store. A backup
that holds the stores of several LINE accounts is refused; copy the one
Messages directory you want out of it instead.

Text messages, their senders, and replies are archived for direct chats,
groups, and rooms. The owner is read from the store's Keep Memo chat; pass
--me <id> when the store has none. Photos, videos, files, stickers, calls,
and system notices are counted and skipped: the store holds no media bytes.

Re-running an import adds messages the archive lacks and leaves archived
messages as they were. Messages are keyed by chat and LINE message id. An
interrupted run resumes chat by chat from the same store file.

Examples:
  msgvault import-line "$HOME/Library/Application Support/MobileSync/Backup/<device>"
  msgvault import-line ~/line-backup/Messages
  msgvault import-line --me u0123456789abcdef0123456789abcdef --limit 100 ./Line.sqlite
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Limit < 0 {
				return errors.New("--limit must be non-negative")
			}
			opts.Path = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.Line(ctx, opts) })
		},
	}
	cmd.Flags().StringVar(&opts.Me, "me", "", "your LINE user ID (overrides the store's Keep Memo chat)")
	cmd.Flags().IntVar(&opts.Limit, "limit", 0, "maximum messages to add (0 imports all)")
	cmd.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	cmd.Flags().BoolVar(&opts.NoResume, "no-resume", false, "ignore any existing checkpoint and start fresh")
	return cmd
}

func init() {
	rootCmd.AddCommand(newImportLineCmd(forwardImport))
}
