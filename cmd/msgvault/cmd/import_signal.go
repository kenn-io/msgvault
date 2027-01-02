package cmd

import (
	"context"
	"errors"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportSignalCmd(run importRunner) *cobra.Command {
	var opts importcmd.SignalOptions
	command := &cobra.Command{
		Use:   "import-signal <database.sqlite | directory>",
		Short: "Import a decrypted Signal Android backup",
		Long: `Import direct and group chats from a Signal Android backup that
signalbackup-tools has decrypted into a directory:

  signalbackup-tools signal-<date>.backup <passphrase> --output <directory>/

msgvault reads Signal Android database versions 185 through 331. Keep
DatabaseVersion.sbf beside database.sqlite. Run the command again with a newer
backup to add new messages; messages already in the archive are updated in place.
Missing or skipped attachment files leave message text available; rerun with the
files available to archive them.

Examples:
  msgvault import-signal --phone "+447700900000" ~/signal-backup
  msgvault import-signal --phone "+447700900000" ~/signal-backup/database.sqlite`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Phone == "" {
				return usageErr(cmd, errors.New("--phone is required for Signal import (E.164 format, e.g., +447700900000)"))
			}
			opts.Path = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.Signal(ctx, opts) })
		},
	}
	command.Flags().StringVar(&opts.Phone, "phone", "", "your phone number in E.164 format (required)")
	command.Flags().BoolVar(&opts.TrustPhone, "trust-phone", false,
		"accept --phone when the backup does not record its own account's number")
	command.Flags().StringVar(&opts.DisplayName, "display-name", "", "display name for the phone owner")
	command.Flags().StringVar(&opts.AttachmentsDir, "attachments-dir", "",
		"directory holding the Attachment_*.bin files (default: the database's directory)")
	command.Flags().IntVar(&opts.Limit, "limit", 0, "maximum new messages to import (0 imports all)")
	command.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	_ = command.MarkFlagRequired("phone")
	return command
}

func init() {
	rootCmd.AddCommand(newImportSignalCmd(forwardImport))
}
