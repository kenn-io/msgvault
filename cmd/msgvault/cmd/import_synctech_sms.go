package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synctechsms"
	"go.kenn.io/msgvault/internal/textimport"
)

func newImportSynctechSMSCmd() *cobra.Command {
	var noDefaultIdentity bool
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
			if err := validateSynctechOwnerPhone(cmd, opts.OwnerPhone); err != nil {
				return err
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
			}
			files, err := synctechsms.DiscoverBackupFiles(args[0])
			if err != nil {
				return err
			}
			if len(files) == 0 {
				return fmt.Errorf("no SMS Backup & Restore backup found in %s", args[0])
			}
			opts.AttachmentsDir = cfg.AttachmentsDir()
			opts.NoDefaultIdentity = noDefaultIdentity
			st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
			if err != nil {
				return err
			}
			defer cleanup()
			summary, err := synctechsms.NewImporter(st, opts).ImportPath(cmd.Context(), args[0])
			if summary.SourceID != 0 && !noDefaultIdentity {
				// Even after cancellation, match committed participants by normalized phone, not the legacy source key.
				identityops.ConfirmDefaultIdentity(context.WithoutCancel(cmd.Context()), cmd.OutOrStdout(), st, summary.SourceID, opts.OwnerPhone, textimport.NormalizeAddress(opts.OwnerPhone).Value, "phone-e164", state.logger)
			}
			err = errors.Join(err, runExportPostImportMigrations(cmd.Context(), cmd.OutOrStdout(), st, summary.SourceID, noDefaultIdentity, state))
			if err != nil {
				return err
			}
			cmd.Printf("Imported %d SMS, %d MMS, %d calls, %d attachments from %d files\n",
				summary.SMSImported, summary.MMSImported, summary.CallsImported,
				summary.AttachmentsImported, summary.FilesImported)
			if summary.UnpairedSurrogates > 0 {
				cmd.Printf("Characters already broken in the scanned backup files (usually emoji): %d\n", summary.UnpairedSurrogates)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&noDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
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
	if textimport.IsE164(phone) || !isDaemonCLISubprocess() {
		return nil
	}

	// Older imports used the literal phone as the source key. Changing it
	// would archive the same backup under a second source.
	invalid := errors.New("--owner-phone must be an E.164 phone number (e.g., +447700900000); if you imported before, pass the number exactly as shown by 'msgvault list-accounts'")
	ctx := cmd.Context()
	st, cleanup, err := openInitializedStoreForInvocation(ctx, invocationFromCommand(cmd))
	if errors.Is(err, os.ErrNotExist) {
		return invalid
	}
	if err != nil {
		return err
	}
	defer cleanup()
	source, err := st.GetSourceByTypeAndIdentifier(ctx, synctechsms.SourceType, phone)
	if errors.Is(err, store.ErrSourceNotFound) {
		return invalid
	}
	if err != nil {
		return err
	}
	hasMessages, err := st.HasMessagesForSource(ctx, source.ID)
	if err != nil {
		return err
	}
	if !hasMessages {
		return invalid
	}
	return nil
}
