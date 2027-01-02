package cmd

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/applemail"
	"go.kenn.io/msgvault/internal/importcmd"
)

// refuseBlankImportEmlx also checks the legacy <identifier> <mail-dir> form. A
// blank identifier there would import every account.
func refuseBlankImportEmlx(cmd *cobra.Command, args []string) error {
	if len(args) == 2 {
		return refuseBlankSelector("identifier", "account", "identifier")(cmd, args)
	}
	return refuseBlankFlags("account", "identifier")(cmd, args)
}

func newImportEmlxCmd(run importRunner) *cobra.Command {
	var opts importcmd.EmlxOptions
	command := &cobra.Command{
		Use:     "import-emlx [mail-dir]",
		PreRunE: refuseBlankImportEmlx,
		Short:   "Import Apple Mail .emlx files into msgvault",
		Long: `Import Apple Mail .emlx files into msgvault.

By default, auto-discovers accounts from Apple Mail's V10 directory layout
by reading ~/Library/Accounts/Accounts4.sqlite to map account GUIDs to
email addresses.

If mail-dir is omitted, defaults to ~/Library/Mail.

Labels are derived from directory names. Messages that appear in
multiple mailboxes are deduplicated and given labels from each.

Examples:
  # Auto-discover accounts from default Apple Mail location
  msgvault import-emlx

  # Auto-discover accounts from explicit mail directory
  msgvault import-emlx ~/Library/Mail

  # Import only specific account(s)
  msgvault import-emlx --account me@gmail.com
  msgvault import-emlx --account me@gmail.com --account work@company.com

  # Manual fallback: import a single directory with explicit identifier
  msgvault import-emlx ~/Library/Mail/V10/SOME-GUID --identifier me@gmail.com
  msgvault import-emlx ~/Mail/INBOX.mbox/ --identifier me@gmail.com

  # Legacy two-arg form (deprecated, still works)
  msgvault import-emlx me@gmail.com ~/Library/Mail/V10/SOME-GUID
  `,

		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("max-message-bytes") &&
				(opts.MaxMessageBytes <= 0 || opts.MaxMessageBytes == math.MaxInt64) {
				return usageErr(cmd, fmt.Errorf("--max-message-bytes must be positive and at most %d bytes",
					int64(math.MaxInt64-1)))
			}
			switch len(args) {
			case 0:
				// This would import the entire ~/Library/Mail tree under one identifier.
				if opts.Identifier != "" {
					return errors.New("--identifier requires a positional mail-dir argument")
				}
			case 1:
				opts.MailDir = args[0]
			case 2: // Legacy form: import-emlx <identifier> <mail-dir>
				if opts.Identifier != "" {
					return errors.New("cannot use --identifier with two positional arguments")
				}
				opts.Identifier, opts.MailDir = args[0], args[1]
			}
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.Emlx(ctx, opts) })
		},
	}
	command.Flags().StringVar(
		&opts.SourceType, "source-type", "apple-mail",
		"Source type to record in the database",
	)
	command.Flags().BoolVar(
		&opts.NoResume, "no-resume", false,
		"Ignore interrupted progress; completed file receipts remain usable (use --full-reconcile to revisit every file)",
	)
	command.Flags().BoolVar(&opts.FullReconcile, "full-reconcile", false,
		"Revisit every file and reconcile archived content, attachments, and search")
	command.Flags().IntVar(
		&opts.CheckpointInterval, "checkpoint-interval", 200,
		"Save progress every N messages",
	)
	command.Flags().Int64Var(&opts.MaxMessageBytes, "max-message-bytes", 0,
		"Maximum EMLX file and merged MIME bytes, including encoding (1..9223372036854775806; default 128 MiB)")
	command.Flags().BoolVar(
		&opts.NoAttachments, "no-attachments", false,
		"Do not store attachments on disk",
	)
	command.Flags().StringVar(
		&opts.AccountsDB, "accounts-db", applemail.DefaultAccountsDBPath(),
		"Path to Apple's Accounts4.sqlite database",
	)
	command.Flags().StringSliceVar(
		&opts.Accounts, "account", nil,
		"Filter to specific account email(s) (repeatable)",
	)
	command.Flags().StringVar(
		&opts.Identifier, "identifier", "",
		"Explicit email/identifier for single-directory import (manual fallback)",
	)
	command.Flags().BoolVar(
		&opts.NoDefaultIdentity, "no-default-identity", false,
		noDefaultIdentityHelp,
	)
	command.Flags().BoolVar(
		&opts.NoBuildCache, "no-build-cache", false,
		"Skip analytics cache refresh after this import",
	)
	return command
}

func init() { rootCmd.AddCommand(newImportEmlxCmd(forwardImport)) }
