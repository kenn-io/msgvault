package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/fbmessenger"
)

type instagramCLIOptions struct {
	Account  string
	SelfName string
	Limit    int
}

func newImportInstagramCmd() *cobra.Command {
	var opts instagramCLIOptions
	command := &cobra.Command{
		Use:   "instagram --account <handle> --self-name <display-name> <export-dir>",
		Short: "Import Instagram message JSON from a Meta data export",
		Long: `Import retained Instagram inbox chats, message requests, and available media
from an extracted Meta JSON account download.

Only <thread>/message_<N>.json files in inbox and message_requests under
your_instagram_activity/messages are supported; HTML, ZIP files, and other
layouts are not imported.

--account identifies the Instagram handle and --self-name marks sent messages
on an exact decoded display-name match without confirming participant identity.
Each run rereads the export, adding missing messages and media without deleting
archived history.

Examples:
  msgvault import instagram --account orbit.example --self-name "Nova Example" ./export
  msgvault import instagram --account orbit.example --self-name "Nova Example" --limit 100 ./export
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Account == "" || opts.SelfName == "" {
				return errors.New("--account and --self-name are required")
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
			}
			return runImportInstagram(cmd, args[0], opts)
		},
	}
	command.Flags().StringVar(&opts.Account, "account", "", "Instagram account handle (@ is optional; required)")
	command.Flags().StringVar(&opts.SelfName, "self-name", "", "exact Instagram export display name for sent messages (required)")
	command.Flags().IntVar(&opts.Limit, "limit", 0, "limit number of new messages per run (0 = unlimited)")
	return command
}

func runImportInstagram(cmd *cobra.Command, exportDir string, opts instagramCLIOptions) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
	if err != nil {
		return err
	}
	defer cleanup()
	ctx, stop := withInterruptCancel(cmd, "\nInterrupted. Re-run the export to continue.")
	defer stop()

	summary, importErr := fbmessenger.ImportInstagram(ctx, st, fbmessenger.InstagramImportOptions{
		RootDir:        exportDir,
		Account:        opts.Account,
		SelfName:       opts.SelfName,
		Limit:          opts.Limit,
		AttachmentsDir: state.cfg.AttachmentsDir(),
		Logger:         state.logger,
	})
	// Source migrations and cache refresh must finish after a partial commit,
	// even when cancellation interrupted the importer.
	cleanupCtx := context.WithoutCancel(ctx)
	if summary.SourceID != 0 {
		err = runPostSourceCreateMigrationsForInvocation(cleanupCtx, st, state)
		err = errors.Join(err, rebuildCacheAfterWrite(cleanupCtx, state.cfg.DatabaseDSN(), state))
	}

	out := cmd.OutOrStdout()
	_, _ = fmt.Fprintf(out, "Instagram: %d threads processed (%d skipped); %d records supported, %d skipped; %d new messages; %d sent records.\n",
		summary.ThreadsProcessed, summary.ThreadsSkipped, summary.MessagesProcessed-summary.RecordsUnsupported, summary.RecordsUnsupported, summary.MessagesAdded, summary.FromMeCount)
	unsupportedFiles := max(summary.FilesSkipped-int64(len(summary.FailedFiles)), 0)
	_, _ = fmt.Fprintf(out, "Media: %d stored, %d missing, %d rejected. Unsupported files skipped: %d. Failed message files: %d.\n",
		summary.AttachmentsStored, summary.MediaMissing, summary.MediaRejected, unsupportedFiles, len(summary.FailedFiles))
	for _, failed := range summary.FailedFiles {
		_, _ = fmt.Fprintf(out, "  failed %s: %v\n", failed.Path, failed.Err)
	}
	if summary.LimitReached {
		_, _ = fmt.Fprintln(out, "Import paused at --limit. Re-run to add more messages.")
	}
	if summary.Incomplete {
		_, _ = fmt.Fprintln(out, "Incomplete coverage: some content could not be imported.")
	}
	return errors.Join(importErr, err)
}

func init() { importCmd.AddCommand(newImportInstagramCmd()) }
