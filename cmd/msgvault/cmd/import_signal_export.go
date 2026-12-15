package cmd

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/signalandroid"
	"go.kenn.io/msgvault/internal/signalexport"
)

func newImportSignalExportCmd() *cobra.Command {
	var phone string
	var noDefaultIdentity bool
	cmd := &cobra.Command{
		Use:   "signal-export <export-dir>",
		Short: "Import a Signal readable export",
		Long: `Import standard messages and available local media from a native Signal
readable directory (metadata.json version 1, main.jsonl, optional files/).

Re-running adds missing history and retries missing media; first archived
text is kept. Unsupported items and missing media are counted.

Example:
  msgvault import signal-export ./signal-export --phone "+447700900000"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if signalandroid.NormalizePhone(phone) == "" {
				return usageErr(cmd, errors.New("--phone must be an E.164 phone number (e.g., +447700900000)"))
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
			}
			return runImportSignalExport(cmd, args[0], phone, noDefaultIdentity)
		},
	}
	cmd.Flags().StringVar(&phone, "phone", "", "your Signal phone number in E.164 format (required)")
	cmd.Flags().BoolVar(&noDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	_ = cmd.MarkFlagRequired("phone")
	return cmd
}

func runImportSignalExport(cmd *cobra.Command, root, phone string, noDefaultIdentity bool) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
	if err != nil {
		return err
	}
	defer cleanup()
	ctx, stop := withInterruptCancel(cmd, "\nInterrupted. Re-run to continue.")
	defer stop()
	summary, err := signalexport.Import(ctx, st, signalexport.ImportOptions{
		RootDir:        root,
		Phone:          phone,
		AttachmentsDir: state.cfg.AttachmentsDir(),
	})
	if errors.Is(err, signalexport.ErrNewerFormat) {
		return err
	}
	if summary.SourceID != 0 {
		post := context.WithoutCancel(ctx)
		if !noDefaultIdentity {
			normalized := signalandroid.NormalizePhone(phone)
			identityops.ConfirmDefaultIdentity(post, cmd.OutOrStdout(), st, summary.SourceID, normalized, normalized, "phone-e164", state.logger)
		}
		err = errors.Join(err, runPostSourceCreateMigrationsForInvocation(post, st, state))
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(),
		"Messages: %d added, %d existing, %d changed existing (first snapshot retained)\n"+
			"Media: %d stored, %d missing\n"+
			"Records: %d empty, %d unrecognized\n",
		summary.MessagesAdded, summary.MessagesExisting, summary.MessagesChanged,
		summary.AttachmentsStored, summary.AttachmentsMissing,
		summary.EmptyFrames, summary.UnknownFrames,
	)
	for _, group := range []struct {
		name   string
		counts map[string]int64
	}{{"Skipped", summary.Skipped}, {"Omitted", summary.Omitted}, {"Missing media", summary.MediaMissing}} {
		for _, key := range slices.Sorted(maps.Keys(group.counts)) {
			if group.counts[key] > 0 {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s %s: %d\n", group.name, key, group.counts[key])
			}
		}
	}
	if summary.SourceID != 0 {
		// Cache publication must include committed messages after interruption.
		err = errors.Join(err, rebuildCacheAfterWrite(context.WithoutCancel(ctx), state.cfg.DatabaseDSN(), state))
	}
	if err != nil {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Import failed. Re-run to continue. Committed messages are preserved.")
		return err
	}
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Import complete. Coverage is limited to supported records; omissions are shown above.")
	return nil
}

func init() {
	importCmd.AddCommand(newImportSignalExportCmd())
}
