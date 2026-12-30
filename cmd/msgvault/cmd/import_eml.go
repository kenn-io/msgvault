package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportEMLCommand(run importRunner) *cobra.Command {
	return newImportRawDirectoryCommand("eml", run, importcmd.Archive.EML)
}

func newImportMaildirCommand(run importRunner) *cobra.Command {
	return newImportRawDirectoryCommand("maildir", run, importcmd.Archive.Maildir)
}

func newImportRawDirectoryCommand(format string, run importRunner, operation func(importcmd.Archive, context.Context, importcmd.MailDirOptions) error) *cobra.Command {
	var opts importcmd.MailDirOptions
	cmd := &cobra.Command{
		Use:   "import-" + format + " <mail-dir>",
		Short: "Import a tree of RFC 5322 .eml files",
		Long: `Import RFC 5322 .eml files stored in MailMate-style .mailbox
directories. Nested mailbox names become slash-separated labels, and exact
duplicate messages receive every mailbox label where they appear.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return usageErr(cmd, fmt.Errorf("import-%s requires exactly 1 arg: <mail-dir>", format))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Identifier == "" {
				return usageErr(cmd, errors.New("--identifier is required"))
			}
			opts.Dir = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return operation(archive, ctx, opts) })
		},
	}

	if format == "maildir" {
		cmd.Short = "Import a Maildir or Maildir++ archive"
		cmd.Long = `Import raw MIME messages from Maildir cur and new directories.
Nested folders become slash-separated labels. Exact duplicate messages collect
all folder and flag labels. The importer never modifies mailbox files and
ignores tmp directories and symlinks. Import a stable mailbox snapshot.

Example:
  msgvault import-maildir ~/Maildir --identifier you@example.com`
	}

	cmd.Flags().StringVar(&opts.Identifier, "identifier", "", "Account identifier for imported messages (required)")
	cmd.Flags().StringVar(&opts.SourceType, "source-type", format, "Source type stored for imported messages")
	cmd.Flags().BoolVar(&opts.NoResume, "no-resume", false, "Start a new import instead of resuming an active checkpoint")
	cmd.Flags().IntVar(&opts.CheckpointInterval, "checkpoint-interval", 200, "Save progress after this many messages")
	cmd.Flags().BoolVar(&opts.NoAttachments, "no-attachments", false, "Do not write attachment files")
	cmd.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, "Do not confirm the identifier as the source's default identity")
	return cmd
}

func init() {
	rootCmd.AddCommand(newImportEMLCommand(forwardImport), newImportMaildirCommand(forwardImport))
}
