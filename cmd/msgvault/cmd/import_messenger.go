package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/fbmessenger"
	"go.kenn.io/msgvault/internal/textutil"
)

var (
	importMessengerNoDefaultIdentity bool
	importMessengerMe                string
	importMessengerFormat            string
	importMessengerLimit             int
	importMessengerNoResume          bool
	importMessengerCheckpointEvery   int
)

var importMessengerCmd = &cobra.Command{
	Use:   "import-messenger <dyi-export-dir>",
	Short: "Import Facebook Messenger from a Meta data export",
	Long: `Import Facebook Messenger conversations from a DYI export (JSON or HTML).

Both JSON and HTML DYI formats are supported. When a thread contains both, the
JSON form wins because it preserves timestamps at millisecond precision and
reactions with relational fidelity. Use --format both to import both copies
into a single conversation with disambiguated source_message_id values.

Participants are synthesized as <slug>@facebook.messenger addresses. Two
participants whose display names produce the same slug are merged with a
warning — DYI exports do not expose stable user IDs, so this is the best we
can do without false-splitting one person into two phantom participants.

Your own identifier is required via --me and must itself be a
<slug>@facebook.messenger address; this value becomes the source identifier
and drives is_from_me on outbound messages.

HTML exports do not expose timezone information; timestamps are stored as
UTC. JSON exports have millisecond-precision timestamps that are preserved
verbatim.

Examples:
  msgvault import-messenger --me test.user@facebook.messenger ~/downloads/facebook-export
  msgvault import-messenger --me test.user@facebook.messenger --format both ./dyi
  msgvault import-messenger --me test.user@facebook.messenger --limit 100 ./dyi
  `,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !isDaemonCLISubprocess() {
			return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
		}
		return runImportMessenger(cmd, args[0])
	},
}

func runImportMessenger(cmd *cobra.Command, rootDir string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	if info, err := os.Stat(rootDir); err != nil {
		return fmt.Errorf("source directory not found: %w", err)
	} else if !info.IsDir() {
		return fmt.Errorf("source path is not a directory: %s", rootDir)
	}

	dbPath := cfg.DatabaseDSN()
	s, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx, stop := withInterruptCancel(cmd, "\nInterrupted. Saving checkpoint...")
	defer stop()

	opts := fbmessenger.ImportOptions{
		Me:              importMessengerMe,
		RootDir:         rootDir,
		Format:          importMessengerFormat,
		AttachmentsDir:  cfg.AttachmentsDir(),
		Limit:           importMessengerLimit,
		NoResume:        importMessengerNoResume,
		CheckpointEvery: importMessengerCheckpointEvery,
		Logger:          logger,

		NoDefaultIdentity: importMessengerNoDefaultIdentity,
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Importing Facebook Messenger DYI from %s\n", rootDir)
	account := textutil.SanitizeTerminal(importMessengerMe)
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Me: %s\n", account)
	_, _ = fmt.Fprintln(cmd.OutOrStdout())

	summary, err := fbmessenger.ImportDYI(ctx, s, opts)
	if err != nil {
		if ctx.Err() != nil {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "\nImport interrupted. Re-run to continue.")
			return rebuildCacheAfterWrite(ctx, dbPath, state)
		}
		return fmt.Errorf("import failed: %w", err)
	}

	// The import committed. A stop request that lands now must not skip the
	// migration that follows.
	if err := runPostSourceCreateMigrationsForInvocation(context.WithoutCancel(ctx), s, state); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}

	_, _ = fmt.Fprintln(cmd.OutOrStdout())
	if summary.WasResumed {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Resumed from checkpoint.")
	}
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Import complete!")
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Duration:       %s\n", summary.Duration.Round(time.Millisecond))
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Threads:        %d processed, %d skipped\n",
		summary.ThreadsProcessed, summary.ThreadsSkipped)
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Files skipped:  %d (unrecognized siblings)\n", summary.FilesSkipped)
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Messages:       %d processed, %d added, %d skipped\n",
		summary.MessagesProcessed, summary.MessagesAdded, summary.MessagesSkipped)
	if summary.MessagesSkipped > 0 || summary.HardErrors {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "  To retry failed threads and skipped messages, run the import again.")
	}
	if summary.UnreadDates > 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Unread dates:   %d %s skipped, for example %q\n", summary.UnreadDates, plural(int64(summary.UnreadDates), "message", "messages"), summary.UnreadDateExample)
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Participants:   %d\n", summary.ParticipantsResolved)
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Attachments:    %d found, %d stored\n", summary.AttachmentsFound, summary.AttachmentsStored)
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Reactions:      %d\n", summary.ReactionsAdded)
	if summary.Errors > 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Errors:         %d\n", summary.Errors)
	}
	if summary.MessagesAdded > 0 && summary.FromMeCount == 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), `
  Warning: no messages matched --me %q (slug: %q).
  The --me value must match the slug of your display name in the export.

  Importing again with a different --me creates a second account and saves the same messages twice.
  If --me was wrong every time you imported into this account, first remove the account with
  msgvault remove-account, using the same archive as this import:

    Account: %s
    Source type: facebook_messenger

  Then import all of its exports again with the correct --me.

  Otherwise, keep this account. The export may not include any messages you sent.
`, importMessengerMe, fbmessenger.Slug(fbmessenger.StripDomain(importMessengerMe)), account)
	}

	return rebuildCacheAfterWrite(ctx, dbPath, state)
}

func init() {
	importMessengerCmd.Flags().BoolVar(&importMessengerNoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	importMessengerCmd.Flags().StringVar(&importMessengerMe, "me", "", "your <slug>@facebook.messenger identifier (required)")
	importMessengerCmd.Flags().StringVar(&importMessengerFormat, "format", "auto", "format to import: auto|json|html|both")
	importMessengerCmd.Flags().IntVar(&importMessengerLimit, "limit", 0, "limit number of messages (for testing)")
	importMessengerCmd.Flags().BoolVar(&importMessengerNoResume, "no-resume", false, "ignore any existing checkpoint and start fresh")
	importMessengerCmd.Flags().IntVar(&importMessengerCheckpointEvery, "checkpoint-interval", 200, "checkpoint every N messages")
	_ = importMessengerCmd.MarkFlagRequired("me")
	rootCmd.AddCommand(importMessengerCmd)
}
