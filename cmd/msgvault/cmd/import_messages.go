package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/messageimport"
)

func newImportMessagesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "import-messages <file.jsonl>",
		Short: "Import messages from a file of message import API requests",
		Long: `Import messages from a JSON Lines file. Each line is one request body of
POST /api/v1/import/message ({"source": {...}, "message": {...}}) and is
validated and stored as that request would be, so re-running a file is safe
and unchanged messages are not rewritten. Source setup and the sync run
happen once per source instead of once per message.

A line may also list local files to store with its message:
  "attachments": [{"path": "files/photo.jpg", "filename": "photo.jpg",
                   "mime_type": "image/jpeg", "id": "F0123"}]
Only "path" is required. The type defaults from the file name. "id" names
the file within its message so that a re-import replaces it; without one, a
changed file is added beside the old one. Attachments are never removed.

A line that is malformed or invalid is reported and skipped, and the command
fails after importing the rest. A file that cannot be read is reported and
its message is still stored. Run on the daemon host.

Examples:
  msgvault import-messages irc-lines.jsonl
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
			}
			return runImportMessages(cmd, args[0])
		},
	}
}

func runImportMessages(cmd *cobra.Command, path string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open messages file: %w", err)
	}
	defer func() { _ = f.Close() }()
	st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
	if err != nil {
		return err
	}
	defer cleanup()
	ctx, stop := withInterruptCancel(cmd, "\nInterrupted. Re-run to finish the import.")
	defer stop()

	out := cmd.OutOrStdout()
	importer := messageimport.NewImporter(st, messageimport.Hooks{
		AfterSourceSetup: func() error {
			// The source is already created; a stop request must not skip
			// its migrations.
			return runPostSourceCreateMigrationsForInvocation(context.WithoutCancel(ctx), st, state)
		},
	}).WithLogger(state.logger)
	total, importErr := importer.ImportFile(ctx, f, messageimport.FileOptions{
		AttachmentsDir: state.cfg.AttachmentsDir(),
		Skipped: func(line int, err error) {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "line %d: %v\n", line, err)
		},
		SourceDone: func(source messageimport.MessageImportSource, r messageimport.BatchResult) {
			_, _ = fmt.Fprintf(out, "%s: %d created, %d updated, %d unchanged\n",
				source.Identifier, r.Created, r.Updated, r.Unchanged)
		},
	})
	_, _ = fmt.Fprintf(out, "Messages: %d created, %d updated, %d unchanged, %d lines skipped\n",
		total.Created, total.Updated, total.Unchanged, total.Invalid)
	if total.AttachmentsStored+total.AttachmentsSkipped > 0 {
		_, _ = fmt.Fprintf(out, "Attachments: %d stored, %d not stored\n", total.AttachmentsStored, total.AttachmentsSkipped)
	}
	if importErr == nil && total.Invalid > 0 {
		importErr = fmt.Errorf("%d lines were not imported", total.Invalid)
	}
	// Refresh even when no message changed: confirming an account address
	// changes which messages count as sent. The refresh skips a current cache,
	// and it must reach messages committed before a cancellation or failure.
	cacheErr := rebuildCacheAfterWrite(ctx, state.cfg.DatabaseDSN(), state)
	return errors.Join(importErr, cacheErr)
}

func init() { rootCmd.AddCommand(newImportMessagesCmd()) }
