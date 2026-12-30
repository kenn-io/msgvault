package cmd

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportMessagesCmd(run importRunner) *cobra.Command {
	var opts importcmd.MessagesOptions
	cmd := &cobra.Command{
		Use:   "import-messages <file.jsonl>",
		Short: "Import messages from a file of message import API requests",
		Long: `Import messages from a JSON Lines file. Each line is one request body of
POST /api/v1/import/message ({"source": {...}, "message": {...}}) and is
validated and stored as that request would be, so re-running a file is safe
and unchanged messages are not rewritten. Source setup and the sync run
happen once per source instead of once per message.

A line may also list local files to store with its message:
  "attachments": [{"path": "files/photo.jpg", "filename": "photo.jpg",
                   "mime_type": "image/jpeg", "id": "F0123"}]
Only "path" is required. The type defaults from the file name. "id" names
the file within its message so that a re-import replaces it; without one, a
changed file is added beside the old one. Attachments are never removed.

Files are read only from the attachments root: the directory holding the
messages file, or the one named by --attachments-root. A path is relative to
that directory, or absolute and inside it. A line naming a file outside it is
invalid, so a messages file from someone else cannot copy other files on this
machine into the archive.

A line that is malformed or invalid is reported and skipped, and the command
fails after importing the rest. A file that cannot be read is reported and
its message is still stored. Run on the daemon host.

Examples:
  msgvault import-messages irc-lines.jsonl
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Path = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.Messages(ctx, opts) })
		},
	}
	cmd.Flags().StringVar(&opts.AttachmentsRoot, "attachments-root", "",
		"directory attachment files are read from (default: the messages file's directory)")
	return cmd
}

func init() { rootCmd.AddCommand(newImportMessagesCmd(forwardImport)) }
