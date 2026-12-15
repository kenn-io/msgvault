package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
)

type importEMLFlags struct {
	identifier         string
	sourceType         string
	noResume           bool
	checkpointInterval int
	noAttachments      bool
	noDefaultIdentity  bool
}

func newImportEMLCommand() *cobra.Command {
	return newImportRawDirectoryCommand("eml", importer.ImportEMLDir)
}

func newImportRawDirectoryCommand(format string, runImport func(context.Context, *store.Store, string, importer.EMLImportOptions) (*importer.EMLImportSummary, error)) *cobra.Command {
	var flags importEMLFlags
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
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			cfg := state.cfg
			logger := state.logger
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
			}
			if flags.identifier == "" {
				return usageErr(cmd, errors.New("--identifier is required"))
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			st, cleanup, err := openWritableStoreAndInitForIngestInvocation(ctx, state)
			if err != nil {
				return err
			}
			defer cleanup()

			attachmentsDir := cfg.AttachmentsDir()
			if flags.noAttachments {
				attachmentsDir = ""
			}
			dbPath := cfg.DatabaseDSN()
			summary, importErr := runImport(ctx, st, args[0], importer.EMLImportOptions{
				SourceType:         flags.sourceType,
				Identifier:         flags.identifier,
				NoResume:           flags.noResume,
				CheckpointInterval: flags.checkpointInterval,
				AttachmentsDir:     attachmentsDir,
				RemoteImages:       configuredRemoteImageFetcher(cfg),
				RelayedSenders:     cfg.RelayedSenders,
				Logger:             logger,
			})
			if importErr != nil {
				return errors.Join(importErr, rebuildCacheAfterWrite(ctx, dbPath, state))
			}

			if err := runEMLPostImportMigrations(
				ctx,
				cmd.OutOrStdout(), st, summary, flags, state,
			); err != nil {
				return errors.Join(err, rebuildCacheAfterWrite(ctx, dbPath, state))
			}

			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "Mailboxes: %d/%d\n", summary.MailboxesImported, summary.MailboxesTotal)
			_, _ = fmt.Fprintf(out, "Messages: %d added, %d updated, %d skipped, %d error(s)\n",
				summary.MessagesAdded, summary.MessagesUpdated, summary.MessagesSkipped, summary.Errors)
			if summary.WasResumed {
				_, _ = fmt.Fprintln(out, "Resumed from the previous checkpoint.")
			}
			if summary.SourceID != 0 {
				if err := printNotImported(context.WithoutCancel(ctx), out, st, summary.SourceID, args[0]); err != nil {
					logger.Warn("list files not imported", "error", err)
				}
			}

			resultErr := ctx.Err()
			if resultErr == nil && summary.HardErrors {
				resultErr = fmt.Errorf("import completed with %d errors", summary.Errors)
			}
			return errors.Join(resultErr, rebuildCacheAfterWrite(ctx, dbPath, state))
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

	cmd.Flags().StringVar(&flags.identifier, "identifier", "", "Account identifier for imported messages (required)")
	cmd.Flags().StringVar(&flags.sourceType, "source-type", format, "Source type stored for imported messages")
	cmd.Flags().BoolVar(&flags.noResume, "no-resume", false, "Start a new import instead of resuming an active checkpoint")
	cmd.Flags().IntVar(&flags.checkpointInterval, "checkpoint-interval", 200, "Save progress after this many messages")
	cmd.Flags().BoolVar(&flags.noAttachments, "no-attachments", false, "Do not write attachment files")
	cmd.Flags().BoolVar(&flags.noDefaultIdentity, "no-default-identity", false, "Do not confirm the identifier as the source's default identity")
	return cmd
}

func runEMLPostImportMigrations(
	ctx context.Context,
	out io.Writer,
	st *store.Store,
	summary *importer.EMLImportSummary,
	flags importEMLFlags,
	state *invocation,
) error {
	if summary == nil || summary.SourceID == 0 {
		return nil
	}
	state = invocationState(ctx, state)
	if state == nil || state.logger == nil {
		return errors.New("invocation state is required")
	}
	// The import committed. A stop request that lands now must not skip
	// recording the owner or the migration that follows.
	ctx = context.WithoutCancel(ctx)
	// Establish the source identifier before retrying the legacy migration,
	// including after a partial import. Otherwise migrated legacy identities
	// can suppress the source's own identifier on the next resume.
	if !flags.noDefaultIdentity && store.SourceTypeUsesEmailIdentity(flags.sourceType) {
		identityops.ConfirmDefaultIdentity(
			ctx,
			out, st, summary.SourceID,
			flags.identifier, flags.identifier, "account-identifier",
			state.logger,
		)
	}
	if err := runPostSourceCreateMigrationsForInvocation(ctx, st, state); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}
	return nil
}

// notImportedCauses explains each directory import failure.
var notImportedCauses = map[string]string{
	"directory_read_error":              "couldn't read the file",
	"directory_too_large":               "over the size limit",
	"directory_ingest_error":            "couldn't save it",
	"directory_attachment":              "missing attachments",
	"directory_remote_image":            "missing images",
	"directory_attachment_remote_image": "missing attachments and images",
}

// printNotImported lists up to three files under root that are still not imported.
func printNotImported(ctx context.Context, out io.Writer, st *store.Store, sourceID int64, root string) error {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	items, err := st.ListUnresolvedSyncItemErrors(ctx, sourceID)
	if err != nil {
		return err
	}
	var lines []string
	for _, item := range items {
		rel, err := filepath.Rel(absRoot, item.SourceMessageID)
		if cause, ok := notImportedCauses[store.UnresolvedBaseKind(item.ErrorKind)]; ok && err == nil && filepath.IsLocal(rel) {
			lines = append(lines, fmt.Sprintf("  %s: %s", rel, cause))
		}
	}
	if len(lines) == 0 {
		return nil
	}
	_, _ = fmt.Fprintln(out, "Not imported:")
	for _, line := range lines[:min(3, len(lines))] {
		_, _ = fmt.Fprintln(out, line)
	}
	if len(lines) > 3 {
		_, _ = fmt.Fprintf(out, "  and %d more\n", len(lines)-3)
	}
	return nil
}

func init() {
	rootCmd.AddCommand(newImportEMLCommand())
}
