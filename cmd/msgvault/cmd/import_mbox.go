package cmd

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

type mailImportInterruptedError struct{}

func (*mailImportInterruptedError) Error() string { return context.Canceled.Error() }
func (*mailImportInterruptedError) Unwrap() error { return context.Canceled }

func newImportMboxCmd(run importRunner) *cobra.Command {
	var opts importcmd.MboxOptions
	command := &cobra.Command{
		Use:   "import-mbox <identifier> <export-file>",
		Short: "Import an MBOX export into msgvault",
		Long: `Import an MBOX export into msgvault.

The export file may be a plain mbox file (any extension) or a .zip containing
one or more .mbox files.

This is useful for email providers that offer an export but no IMAP/POP access.
The importer stores raw MIME, bodies, recipients, and optional attachments.

For Google Groups Takeout exports, use --source-type google-groups. Group
labels, topic-state labels, and exported thread IDs are preserved. The identifier
names the group or archive and is not automatically treated as your identity.
Membership CSV files and group settings are not imported.

Examples:
  msgvault init-db
  msgvault import-mbox you@example.com /path/to/export.mbox
  msgvault import-mbox you@example.com /path/to/export.zip

  # Google Groups Takeout (MBOX or ZIP)
  msgvault import-mbox test-group@googlegroups.com takeout.zip --source-type google-groups

  # HEY.com export (still MBOX)
  msgvault import-mbox you@hey.com hey-export.zip --source-type hey --label hey
`,

		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Identifier, opts.Path = args[0], args[1]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.Mbox(ctx, opts) })
		},
	}
	command.Flags().StringVar(&opts.SourceType, "source-type", "mbox", "Source type to record in the database (e.g. mbox, hey, google-groups)")
	command.Flags().StringSliceVar(&opts.Labels, "label", nil, "Label(s) to apply to imported messages (repeatable, or comma-separated)")
	command.Flags().BoolVar(&opts.NoResume, "no-resume", false, "Do not resume from an interrupted import")
	command.Flags().IntVar(&opts.CheckpointInterval, "checkpoint-interval", 200, "Save progress every N messages")
	command.Flags().BoolVar(&opts.NoAttachments, "no-attachments", false, "Do not store attachments (disk or database). Messages will still be marked as having attachments. Note: rerunning later without --no-attachments will not backfill attachments for already-imported messages.")
	command.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	return command
}

func init() { rootCmd.AddCommand(newImportMboxCmd(forwardImport)) }
