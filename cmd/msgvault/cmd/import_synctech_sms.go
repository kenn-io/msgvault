package cmd

import (
	"errors"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synctechsms"
	"go.kenn.io/msgvault/internal/textutil"
)

func newImportSynctechSMSCmd() *cobra.Command {
	opts := synctechsms.ImportOptions{
		IncludeSMS:         true,
		IncludeMMS:         true,
		IncludeCalls:       true,
		IncludeAttachments: true,
	}
	cmd := &cobra.Command{
		Use:   "import-synctech-sms <path>",
		Short: "Import SMS Backup & Restore exports",
		Long: `Import SMS, MMS, and call logs from XML or ZIP files produced by
SMS Backup & Restore by SyncTech Pty Ltd.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			cfg := state.cfg
			if err := usageErr(cmd, validateSynctechOwnerPhone(cmd, opts.OwnerPhone)); err != nil {
				return err
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			opts.AttachmentsDir = cfg.AttachmentsDir()
			st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
			if err != nil {
				return err
			}
			defer cleanup()
			summary, err := synctechsms.NewImporter(st, opts).ImportPath(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			cmd.Printf("Imported %d SMS, %d MMS, %d calls, %d attachments from %d files\n",
				summary.SMSImported, summary.MMSImported, summary.CallsImported,
				summary.AttachmentsImported, summary.FilesImported)
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.OwnerPhone, "owner-phone", "", "Owner phone number in E.164 format")
	cmd.Flags().BoolVar(&opts.IncludeSMS, "sms", true, "Import SMS records")
	cmd.Flags().BoolVar(&opts.IncludeMMS, "mms", true, "Import MMS records")
	cmd.Flags().BoolVar(&opts.IncludeCalls, "calls", true, "Import call log records")
	cmd.Flags().BoolVar(&opts.IncludeAttachments, "attachments", true, "Import MMS attachments")
	return cmd
}

func init() {
	rootCmd.AddCommand(newImportSynctechSMSCmd())
}

func validateSynctechOwnerPhone(cmd *cobra.Command, phone string) error {
	if phone == "" {
		return errors.New("--owner-phone is required")
	}
	if textutil.IsE164Phone(phone) || !isDaemonCLISubprocess() {
		return nil
	}

	// Older imports used the literal phone as the source key. Changing it
	// would archive the same backup under a second source.
	n, err := countSynctechOwnerMessages(cmd, phone)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, store.ErrSourceNotFound) {
		return classifyCLIError(cmd, err)
	}
	if n > 0 {
		return nil
	}
	return errors.New("--owner-phone must be an E.164 phone number (e.g., +447700900000)")
}

func countSynctechOwnerMessages(cmd *cobra.Command, phone string) (int64, error) {
	st, cleanup, err := openInitializedStoreForInvocation(cmd.Context(), invocationFromCommand(cmd))
	if err != nil {
		return 0, err
	}
	defer cleanup()
	source, err := st.GetSourceByTypeAndIdentifier(cmd.Context(), synctechsms.SourceType, phone)
	if err != nil {
		return 0, err
	}
	return st.CountMessagesForSourceContext(cmd.Context(), source.ID)
}
