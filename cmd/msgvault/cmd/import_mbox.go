package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/fsname"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/importer/mboxzip"
)

const mailImportInterruptedMessage = "Import interrupted. Run again to resume."

type mailImportInterruptedError struct{}

func (*mailImportInterruptedError) Error() string { return context.Canceled.Error() }
func (*mailImportInterruptedError) Unwrap() error { return context.Canceled }

func reportEarlyMailImportInterrupt(ctx context.Context, cmd *cobra.Command, runErr *error) {
	if ctx.Err() != nil && importer.OnlyErrorsOf(*runErr, context.Canceled) {
		if _, reported := errors.AsType[*mailImportInterruptedError](*runErr); !reported {
			*runErr = reportMailImportInterrupt(cmd, false)
		}
	}
}

var (
	importMboxSourceType         string
	importMboxLabels             []string
	importMboxNoResume           bool
	importMboxCheckpointInterval int
	importMboxNoAttachments      bool
	noDefaultIdentityImportMbox  bool
)

var importMboxCmd = &cobra.Command{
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
	RunE: func(cmd *cobra.Command, args []string) (runErr error) {
		state := invocationFromCommand(cmd)
		if state == nil || state.cfg == nil {
			return errors.New("configuration is unavailable")
		}
		cfg := state.cfg
		logger := state.logger
		if !isDaemonCLISubprocess() {
			return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
		}

		identifier := args[0]
		exportPath := config.ExpandTilde(fsname.UnquoteWindowsPath(args[1]))

		// Handle Ctrl+C gracefully (save checkpoint and exit cleanly).
		ctx, cancel := context.WithCancel(cmd.Context())
		defer cancel()
		defer reportEarlyMailImportInterrupt(ctx, cmd, &runErr)
		sigChan := make(chan os.Signal, 2)
		signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
		done := make(chan struct{})
		defer func() {
			close(done)
			signal.Stop(sigChan)
			for {
				select {
				case <-sigChan:
					// Drain queued signals to avoid late os.Exit(130) during teardown.
				default:
					return
				}
			}
		}()
		go func() {
			signals := 0
			for {
				select {
				case <-done:
					return
				case <-sigChan:
					select {
					case <-done:
						return
					default:
					}
					signals++
					if signals == 1 {
						_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "\nInterrupted. Saving checkpoint...")
						cancel()
						continue
					}
					_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Interrupted again. Exiting immediately.")
					os.Exit(130)
				}
			}
		}()

		st, cleanup, err := openWritableStoreAndInitForIngestInvocation(ctx, state)
		if err != nil {
			return err
		}
		defer cleanup()
		dbPath := cfg.DatabaseDSN()

		attachmentsDir := cfg.AttachmentsDir()
		if importMboxNoAttachments {
			attachmentsDir = ""
		}

		mboxFiles, err := mboxzip.ResolveMboxExport(ctx, exportPath, cfg.Data.DataDir, logger)
		if err != nil {
			return inputNotFoundErr(exportPath, err)
		}
		// Sources names a ZIP's failures by the member's path inside it.
		var members map[string]string
		if strings.EqualFold(filepath.Ext(exportPath), ".zip") {
			if members, err = mboxzip.MboxMembers(exportPath); err != nil {
				return err
			}
		}

		var (
			totalProcessed     int64
			totalAdded         int64
			totalUpdated       int64
			totalSkipped       int64
			totalDeleted       int64
			totalLabelsUpdated int64
			totalErrors        int64
			totalBytes         int64
			hadHardErrors      bool
			sourceID           int64
		)
		type processedFile struct {
			Path    string
			Partial bool
		}
		processedFiles := make([]processedFile, 0, len(mboxFiles))

		for i, mboxPath := range mboxFiles {
			summary, err := importer.ImportMbox(ctx, st, mboxPath, importer.MboxImportOptions{
				Export:             exportPath,
				Member:             members[filepath.Base(mboxPath)],
				SourceType:         importMboxSourceType,
				Identifier:         identifier,
				Labels:             importMboxLabels,
				NoResume:           importMboxNoResume,
				MoreFiles:          i+1 < len(mboxFiles),
				CheckpointInterval: importMboxCheckpointInterval,
				AttachmentsDir:     attachmentsDir,
				RemoteImages:       configuredRemoteImageFetcher(cfg),
				RelayedSenders:     cfg.RelayedSenders,
				Logger:             logger,
			})
			if err != nil {
				return err
			}

			totalProcessed += summary.MessagesProcessed
			totalAdded += summary.MessagesAdded
			totalUpdated += summary.MessagesUpdated
			totalSkipped += summary.MessagesSkipped
			totalDeleted += summary.MessagesDeleted
			totalLabelsUpdated += summary.LabelsUpdated
			totalErrors += summary.Errors
			totalBytes += summary.BytesProcessed
			if sourceID == 0 && summary.SourceID != 0 {
				sourceID = summary.SourceID
			}
			if summary.HardErrors {
				hadHardErrors = true
			}

			var partial bool
			if fi, err := os.Stat(mboxPath); err == nil && summary.FinalOffset < fi.Size() {
				partial = true
			}
			processedFiles = append(processedFiles, processedFile{Path: mboxPath, Partial: partial})

			if ctx.Err() != nil {
				break
			}

			// A later completed run would hide this file's failed checkpoint.
			if summary.HardErrors {
				break
			}
		}

		// An interrupted import has already created the source and committed
		// messages, so both post-import steps run on an uncancelled context.
		postImportCtx := context.WithoutCancel(ctx)

		// Auto-default-identity must run BEFORE the legacy migration
		// retry — see comment in account_identity.go. Earlier shape
		// ran the migration first and ConfirmDefaultIdentity later,
		// which suppressed the source's own account identifier
		// whenever the legacy [identity] block had populated rows.
		// That applies to interrupted imports too: the migration below
		// runs for them, so the identity has to be confirmed first.
		// A Google Groups identifier names a shared archive, not its owner.
		if !hadHardErrors && !noDefaultIdentityImportMbox && importMboxSourceType != "google-groups" {
			if sourceID != 0 {
				identityops.ConfirmDefaultIdentity(postImportCtx, cmd.OutOrStdout(), st, sourceID, identifier, identifier, "account-identifier", state.logger)
			}
		}

		// Re-run startup migrations after the importer has had a chance
		// to create the first source. Required when the deferred legacy
		// identity migration parked at startup because no source existed.
		// Cheap no-op once the migration sentinel is set.
		//
		// Migration error returns before the summary print on purpose:
		// minimal in-scope shape for #304's deferred legacy [identity]
		// migration retry. The alternative (capture, print summary,
		// return after) would restructure pre-existing summary code
		// this PR otherwise leaves alone. Migration is idempotent —
		// next invocation retries and prints summary then. UX polish
		// tracked in
		// private/drafts/2026-05-02-issue-import-migration-error-ux.md.
		if sourceID != 0 {
			if err := runPostSourceCreateMigrationsForInvocation(postImportCtx, st, state); err != nil {
				return fmt.Errorf("post-source-create migrations: %w", err)
			}
		}

		out := cmd.OutOrStdout()
		interrupted := ctx.Err() != nil
		if interrupted {
			_, _ = fmt.Fprintln(out, mailImportInterruptedMessage)
		} else if totalErrors > 0 {
			_, _ = fmt.Fprintln(out, "Import complete (with errors).")
		} else {
			_, _ = fmt.Fprintln(out, "Import complete.")
		}
		printImportResult(out, exportPath, totalAdded, totalErrors > 0)
		for _, p := range processedFiles {
			if p.Partial {
				_, _ = fmt.Fprintf(out, "  Imported (partial): %s\n", p.Path)
			} else {
				_, _ = fmt.Fprintf(out, "  Imported:           %s\n", p.Path)
			}
		}
		_, _ = fmt.Fprintf(out, "  Processed:      %d messages\n", totalProcessed)
		_, _ = fmt.Fprintf(out, "  Added:          %d messages\n", totalAdded)
		_, _ = fmt.Fprintf(out, "  Updated:        %d messages\n", totalUpdated)
		_, _ = fmt.Fprintf(out, "  Skipped:        %d messages\n", totalSkipped)
		if totalDeleted > 0 {
			_, _ = fmt.Fprintf(out, "  Deleted or moved in Thunderbird: %d messages (not imported)\n", totalDeleted)
		}
		_, _ = fmt.Fprintf(out, "  Labels updated: %d messages\n", totalLabelsUpdated)
		_, _ = fmt.Fprintf(out, "  Errors:         %d\n", totalErrors)
		_, _ = fmt.Fprintf(out, "  Bytes:          %s\n", export.FormatBytesLong(totalBytes))

		cacheErr := rebuildCacheAfterWrite(ctx, dbPath, state)

		if hadHardErrors || totalErrors > 0 && !interrupted {
			return errors.Join(fmt.Errorf("import completed with %d %s", totalErrors, clioutput.Plural(totalErrors, "error", "errors")), cacheErr)
		}
		if cacheErr != nil {
			return cacheErr
		}
		if interrupted {
			return &mailImportInterruptedError{}
		}
		return cacheErr
	},
}

func init() {
	rootCmd.AddCommand(importMboxCmd)

	importMboxCmd.Flags().StringVar(&importMboxSourceType, "source-type", "mbox", "Source type to record in the database (e.g. mbox, hey, google-groups)")
	importMboxCmd.Flags().StringSliceVar(&importMboxLabels, "label", nil, "Label(s) to apply to imported messages (repeatable, or comma-separated)")
	importMboxCmd.Flags().BoolVar(&importMboxNoResume, "no-resume", false, "Do not resume from an interrupted import")
	importMboxCmd.Flags().IntVar(&importMboxCheckpointInterval, "checkpoint-interval", 200, "Save progress every N messages")
	importMboxCmd.Flags().BoolVar(&importMboxNoAttachments, "no-attachments", false, "Do not store attachments (disk or database). Messages will still be marked as having attachments. Note: rerunning later without --no-attachments will not backfill attachments for already-imported messages.")
	importMboxCmd.Flags().BoolVar(&noDefaultIdentityImportMbox, "no-default-identity", false, noDefaultIdentityHelp)
}

// printImportResult writes the line the Web UI reads for its import notice (web/src/lib/sources/mail-file.ts importSummary).
// It must come right after the summary header, before any text taken from the imported file, so it is the first match.
// The file name is percent-encoded so it stays on one ASCII line whatever bytes it holds.
func printImportResult(out io.Writer, path string, added int64, withErrors bool) {
	_, _ = fmt.Fprintf(out, "Result: added=%d with_errors=%t file=%s\n", added, withErrors, url.PathEscape(filepath.Base(path)))
}
