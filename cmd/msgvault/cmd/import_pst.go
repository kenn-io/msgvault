package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/fsname"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
)

var (
	importPstSourceType         string
	importPstSkipFolders        []string
	importPstNoResume           bool
	importPstCheckpointInterval int
	importPstNoAttachments      bool
)

var importPstCmd = &cobra.Command{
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
		pstPath := config.ExpandTilde(fsname.UnquoteWindowsPath(args[1]))

		// Graceful Ctrl+C: first signal saves checkpoint, second exits immediately.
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
					// NOTE: os.Exit bypasses all deferred cleanup (db.Close,
					// pstFile.Close, etc.). This is deliberate: the first
					// Ctrl+C already triggered graceful shutdown with checkpoint
					// saving via context cancellation. SQLite WAL journaling
					// ensures database consistency even on hard exit.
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

		attachmentsDir := cfg.AttachmentsDir()
		if importPstNoAttachments {
			attachmentsDir = ""
		}

		summary, err := importer.ImportPst(ctx, st, pstPath, importer.PstImportOptions{
			SourceType:         importPstSourceType,
			Identifier:         identifier,
			SkipFolders:        importPstSkipFolders,
			NoResume:           importPstNoResume,
			CheckpointInterval: importPstCheckpointInterval,
			AttachmentsDir:     attachmentsDir,
			RemoteImages:       configuredRemoteImageFetcher(cfg),
			RelayedSenders:     cfg.RelayedSenders,
			Logger:             logger,
		})
		if err != nil {
			// The summary lists what wasn't imported, which Sources may not have recorded.
			if summary != nil {
				printPstSummary(ctx.Err() != nil, cmd.OutOrStdout(), pstPath, summary, true)
			}
			return inputNotFoundErr(pstPath, err)
		}
		// These steps run for interrupted imports too (see the function), so
		// a cancel must not stop them before the summary prints.
		migrationErr := runPstPostImportMigrations(context.WithoutCancel(ctx), cmd.OutOrStdout(), st, summary, importPstSourceType, identifier, state)
		interrupted := ctx.Err() != nil
		printPstSummary(interrupted, cmd.OutOrStdout(), pstPath, summary, false)
		if migrationErr != nil {
			return migrationErr
		}

		if summary.HardErrors {
			return fmt.Errorf("import completed with %d errors", summary.Errors)
		}
		if interrupted {
			return &mailImportInterruptedError{}
		}
		if pstImportHasErrors(summary) {
			return errors.New("some PST content was not imported")
		}
		return nil
	},
}

func pstImportHasErrors(summary *importer.PstImportSummary) bool {
	return summary.Errors > 0 || summary.HardErrors || len(summary.NotImported) > 0
}

func printPstSummary(interrupted bool, out io.Writer, pstPath string, summary *importer.PstImportSummary, failed bool) {
	withErrors := pstImportHasErrors(summary)
	switch {
	case failed:
		_, _ = fmt.Fprintln(out, "Import failed.")
	case interrupted:
		_, _ = fmt.Fprintln(out, mailImportInterruptedMessage)
	case withErrors:
		_, _ = fmt.Fprintln(out, "Import complete (with errors).")
	default:
		_, _ = fmt.Fprintln(out, "Import complete.")
	}
	printImportResult(out, pstPath, summary.MessagesAdded, withErrors)

	if summary.WasResumed {
		_, _ = fmt.Fprintln(out, "  Resumed from checkpoint.")
	}
	_, _ = fmt.Fprintf(out, "  File:           %s\n", pstPath)
	_, _ = fmt.Fprintf(out, "  Folders:        %d / %d\n", summary.FoldersImported, summary.FoldersTotal)
	_, _ = fmt.Fprintf(out, "  Processed:      %d messages\n", summary.MessagesProcessed)
	_, _ = fmt.Fprintf(out, "  Added:          %d messages\n", summary.MessagesAdded)
	_, _ = fmt.Fprintf(out, "  Updated:        %d messages\n", summary.MessagesUpdated)
	_, _ = fmt.Fprintf(out, "  Skipped:        %d messages\n", summary.MessagesSkipped)
	_, _ = fmt.Fprintf(out, "  Errors:         %d\n", summary.Errors)
	if len(summary.NotImported) > 0 {
		_, _ = fmt.Fprintln(out, "  Not imported:")
		for _, line := range summary.NotImported {
			_, _ = fmt.Fprintf(out, "    %s\n", line)
		}
		// A resumed or partial run never clears these, so say how to retry them,
		// with the settings their missing content needs.
		if !interrupted {
			_, _ = fmt.Fprintln(out, "  To retry these, fix the cause and import the PST again with --no-resume and no --skip-folder.")
			if summary.NeedsAttachments || summary.NeedsImages {
				_, _ = fmt.Fprintln(out, "  Leave out --no-attachments so missing attachments and images are saved.")
			}
			if summary.NeedsImages {
				_, _ = fmt.Fprintln(out, "  Turn on [sync] archive_remote_images so missing remote images are saved.")
			}
		}
	}
	_, _ = fmt.Fprintf(out, "  Duration:       %s\n", summary.Duration.Round(1e9))
}

func init() {
	rootCmd.AddCommand(importPstCmd)

	importPstCmd.Flags().StringVar(&importPstSourceType, "source-type", "pst", "Source type recorded in the database")
	importPstCmd.Flags().StringArrayVar(&importPstSkipFolders, "skip-folder", nil, "Folder name to skip (repeatable, case-insensitive)")
	importPstCmd.Flags().BoolVar(&importPstNoResume, "no-resume", false, "Do not resume from an interrupted import")
	importPstCmd.Flags().IntVar(&importPstCheckpointInterval, "checkpoint-interval", 200, "Save progress every N messages")
	importPstCmd.Flags().BoolVar(&importPstNoAttachments, "no-attachments", false, "Do not store attachments to disk (messages are still imported)")
}

func runPstPostImportMigrations(
	ctx context.Context,
	out io.Writer,
	st *store.Store,
	summary *importer.PstImportSummary,
	sourceType string,
	identifier string,
	state *invocation,
) error {
	if summary == nil || summary.SourceID == 0 {
		return nil
	}
	if state == nil || state.logger == nil {
		return errors.New("invocation state is required")
	}
	// Auto-default-identity must run BEFORE the legacy migration retry
	// whenever the migration will run, including interrupted or hard-error
	// imports, so migrated legacy [identity] rows cannot suppress the
	// source's own account identifier on a later resume.
	if store.SourceTypeUsesEmailIdentity(sourceType) {
		identityops.ConfirmDefaultIdentity(ctx, out, st, summary.SourceID, identifier, identifier, "account-identifier", state.logger)
	}
	if err := runPostSourceCreateMigrationsForInvocation(ctx, st, state); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}
	return nil
}
