package cmd

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportPstCmd(run importRunner) *cobra.Command {
	var opts importcmd.PstOptions
	command := &cobra.Command{
		Use:     "import-pst <identifier> <pst-file>",
		PreRunE: refuseBlankFlags("skip-folder"),
		Short:   "Import a PST (Outlook) archive into msgvault",
		Long: `Import a Microsoft Outlook PST file into msgvault.

All email messages are imported. Calendar items, contacts, tasks, and notes
are skipped automatically. The PST folder structure is preserved as labels
(e.g. the Inbox folder becomes the "Inbox" label).

The import is resumable: if interrupted with Ctrl+C, rerunning with the same
arguments will continue from where it left off. Use --no-resume to start fresh.

Examples:
  msgvault init-db
  msgvault import-pst you@company.com /path/to/archive.pst
  msgvault import-pst you@outlook.com backup.pst --skip-folder "Deleted Items"
  msgvault import-pst you@outlook.com backup.pst --no-resume
`,

		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Identifier, opts.Path = args[0], args[1]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.Pst(ctx, opts) })
		},
	}
	command.Flags().StringVar(&opts.SourceType, "source-type", "pst", "Source type recorded in the database")
	command.Flags().StringArrayVar(&opts.SkipFolders, "skip-folder", nil, "Folder name to skip (repeatable, case-insensitive)")
	command.Flags().BoolVar(&opts.NoResume, "no-resume", false, "Do not resume from an interrupted import")
	command.Flags().IntVar(&opts.CheckpointInterval, "checkpoint-interval", 200, "Save progress every N messages")
	command.Flags().BoolVar(&opts.NoAttachments, "no-attachments", false, "Do not store attachments to disk (messages are still imported)")
	return command
}

func init() { rootCmd.AddCommand(newImportPstCmd(forwardImport)) }
