package importcmd

import (
	"context"
	"fmt"
	"os"
	"time"

	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/fbmessenger"
)

// MessengerOptions selects a Meta "Download your information" export.
type MessengerOptions struct {
	Dir, Me, Format   string
	Limit             int
	NoResume          bool
	CheckpointEvery   int
	NoDefaultIdentity bool
}

// Messenger imports Facebook Messenger conversations.
func (a Archive) Messenger(ctx context.Context, opts MessengerOptions) error {
	dir := a.path(opts.Dir)
	if info, err := os.Stat(dir); err != nil {
		return fmt.Errorf("source directory not found: %w", err)
	} else if !info.IsDir() {
		return fmt.Errorf("source path is not a directory: %s", opts.Dir)
	}

	a.printf("Importing Facebook Messenger DYI from %s\n", opts.Dir)
	a.printf("Me: %q\n\n", opts.Me)

	summary, err := runImport(ctx, a, func(ctx context.Context) (*fbmessenger.ImportSummary, error) {
		return fbmessenger.ImportDYI(ctx, a.Store, fbmessenger.ImportOptions{
			Me:              opts.Me,
			RootDir:         dir,
			Format:          opts.Format,
			AttachmentsDir:  a.Config.AttachmentsDir(),
			Limit:           opts.Limit,
			NoResume:        opts.NoResume,
			CheckpointEvery: opts.CheckpointEvery,
			Logger:          a.Logger,

			NoDefaultIdentity: opts.NoDefaultIdentity,
		})
	})
	a.noteInterrupt(ctx, "Saving checkpoint...")
	if err != nil {
		if ctx.Err() != nil {
			a.printf("\nImport interrupted. Re-run to continue.\n")
			return a.RefreshCache(ctx)
		}
		return fmt.Errorf("import failed: %w", err)
	}

	a.printf("\n")
	if summary.WasResumed {
		a.printf("Resumed from checkpoint.\n")
	}
	a.printf("Import complete!\n")
	a.printf("  Duration:       %s\n", summary.Duration.Round(time.Millisecond))
	a.printf("  Threads:        %d processed, %d skipped\n", summary.ThreadsProcessed, summary.ThreadsSkipped)
	a.printf("  Files skipped:  %d (unrecognized siblings)\n", summary.FilesSkipped)
	a.printf("  Messages:       %d processed, %d added, %d skipped\n",
		summary.MessagesProcessed, summary.MessagesAdded, summary.MessagesSkipped)
	if summary.MessagesSkipped > 0 || summary.HardErrors {
		a.printf("  To retry failed threads and skipped messages, run the import again.\n")
	}
	if summary.UnreadDates > 0 {
		a.printf("  Unread dates:   %d %s skipped, for example %q\n", summary.UnreadDates, clioutput.Plural(int64(summary.UnreadDates), "message", "messages"), summary.UnreadDateExample)
	}
	if summary.UnknownSenderMessages > 0 {
		a.printf("  Unknown senders: %d %s skipped (sender did not match the participant list)\n", summary.UnknownSenderMessages, clioutput.Plural(int64(summary.UnknownSenderMessages), "message", "messages"))
	}
	if summary.LegacyReactedMatches > 0 {
		a.printf("  Legacy matches: %d archived HTML %s with reactions kept as-is\n", summary.LegacyReactedMatches, clioutput.Plural(summary.LegacyReactedMatches, "message", "messages"))
	}
	if summary.HTMLReactedAddedInExisting > 0 {
		a.printf("  Note: %d reacted HTML %s did not match an earlier import's exact text and %s added as new rows without rewriting archived messages.\n",
			summary.HTMLReactedAddedInExisting,
			clioutput.Plural(summary.HTMLReactedAddedInExisting, "message", "messages"),
			clioutput.Plural(summary.HTMLReactedAddedInExisting, "was", "were"))
	}
	a.printf("  Participants:   %d\n", summary.ParticipantsResolved)
	a.printf("  Attachments:    %d found, %d stored\n", summary.AttachmentsFound, summary.AttachmentsStored)
	a.printf("  Reactions:      %d\n", summary.ReactionsAdded)
	if summary.Errors > 0 {
		a.printf("  Errors:         %d\n", summary.Errors)
	}
	if summary.MessagesAdded > 0 && summary.FromMeCount == 0 {
		a.printf(`
  Warning: no messages matched --me %q (slug: %q).
  The --me value must match the slug of your display name in the export.
  If it doesn't, find this account's ID with 'msgvault account list' and run
  'msgvault account remove --source-id <ID>' before importing your exports again,
  both with this import's --home, --config, or --local flags, if any.
  Otherwise every message will be saved twice.
  Keep the account if --me is right or matched messages in an earlier import.
`, opts.Me, fbmessenger.Slug(fbmessenger.StripDomain(opts.Me)))
	}
	return a.RefreshCache(ctx)
}
