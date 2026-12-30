package cmd

import (
	"context"
	"errors"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
	"go.kenn.io/msgvault/internal/textimport"
)

func newImportSynctechSMSCmd(run importRunner) *cobra.Command {
	var opts importcmd.SynctechSMSOptions
	cmd := &cobra.Command{
		Use:   "import-synctech-sms <path>",
		Short: "Import SMS Backup & Restore exports",
		Long: `Import SMS, MMS, and call logs from XML or ZIP files produced by
SMS Backup & Restore by SyncTech Pty Ltd.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Import.OwnerPhone == "" {
				return errSynctechOwnerPhoneRequired
			}
			opts.Path = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.SynctechSMS(ctx, opts) })
		},
	}
	cmd.Flags().BoolVar(&opts.Import.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	cmd.Flags().StringVar(&opts.Import.OwnerPhone, "owner-phone", "", "Owner phone number in E.164 format")
	cmd.Flags().BoolVar(&opts.Import.IncludeSMS, "sms", true, "Import SMS records")
	cmd.Flags().BoolVar(&opts.Import.IncludeMMS, "mms", true, "Import MMS records")
	cmd.Flags().BoolVar(&opts.Import.IncludeCalls, "calls", true, "Import call log records")
	cmd.Flags().BoolVar(&opts.Import.IncludeAttachments, "attachments", true, "Import MMS attachments")
	return cmd
}

func init() {
	rootCmd.AddCommand(newImportSynctechSMSCmd(forwardImport))
}

var errSynctechOwnerPhoneRequired = errors.New("--owner-phone is required")

// validateSynctechOwnerPhone checks a Drive source's owner in the daemon's
// child process, which opens the archive itself.
func validateSynctechOwnerPhone(cmd *cobra.Command, phone string) error {
	if phone == "" {
		return errSynctechOwnerPhoneRequired
	}
	if textimport.IsE164(phone) || !isDaemonCLISubprocess() {
		return nil
	}
	ctx := cmd.Context()
	st, cleanup, err := openInitializedStoreForInvocation(ctx, invocationFromCommand(cmd))
	if errors.Is(err, os.ErrNotExist) {
		return importcmd.ErrSynctechOwnerPhone
	}
	if err != nil {
		return err
	}
	defer cleanup()
	return importcmd.CheckSynctechOwnerPhone(ctx, st, phone)
}
