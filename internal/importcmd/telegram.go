package importcmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"go.kenn.io/msgvault/internal/telegram"
)

// TelegramOptions selects a Telegram export. An empty Me uses the export's
// owner, and a zero Limit imports everything.
type TelegramOptions struct {
	Dir, Me           string
	Limit             int
	NoResume          bool
	NoDefaultIdentity bool
}

// Telegram imports a Telegram Desktop JSON export.
func (a Archive) Telegram(ctx context.Context, opts TelegramOptions) error {
	dir := a.path(opts.Dir)
	if info, err := os.Stat(dir); err != nil {
		return fmt.Errorf("source directory not found: %w", err)
	} else if !info.IsDir() {
		return fmt.Errorf("source path is not a directory: %s", opts.Dir)
	}

	a.printf("Importing Telegram export from %s\n", opts.Dir)
	a.printf("Me: %s\n\n", cmp.Or(opts.Me, "from export"))

	summary, err := runImport(ctx, a, func(ctx context.Context) (*telegram.ImportSummary, error) {
		return telegram.Import(ctx, a.Store, telegram.ImportOptions{
			Me:             opts.Me,
			RootDir:        dir,
			AttachmentsDir: a.Config.AttachmentsDir(),
			Limit:          opts.Limit,
			NoResume:       opts.NoResume,
			Logger:         a.Logger,
		})
	})
	a.noteInterrupt(ctx, "Saving checkpoint...")
	err = errors.Join(err, a.confirmSource(ctx, summary.SourceID, opts.NoDefaultIdentity))
	if err != nil {
		return a.failedChatImport(ctx, summary.SourceID, err)
	}

	a.printf("\n")
	if summary.WasResumed {
		a.printf("Resumed from checkpoint.\n")
	}
	if summary.LimitReached {
		a.printf("Import paused at --limit. More messages remain; re-run to continue.\n")
	} else {
		a.printf("Import complete!\n")
	}
	a.printf("  Duration:         %s\n", summary.Duration.Round(time.Millisecond))
	a.printf("  Chats:            %d processed, %d skipped\n", summary.ChatsProcessed, summary.ChatsSkipped)
	a.printf("  Messages:         %d added, %d updated, %d skipped\n", summary.MessagesAdded, summary.MessagesUpdated, summary.MessagesSkipped)
	a.printf("  Service skipped:  %d\n", summary.ServiceMessagesSkipped)
	if summary.UnsupportedEntriesSkipped > 0 {
		a.printf("  Unsupported skipped: %d\n", summary.UnsupportedEntriesSkipped)
	}
	a.printf("  Participants:     %d\n", summary.ParticipantsResolved)
	a.printf("  Attachments:      %d stored, %d missing\n", summary.AttachmentsStored, summary.AttachmentsMissing)
	return a.RefreshCache(ctx)
}

// failedChatImport refreshes analytics for the chats a failed Telegram or LINE
// import committed.
func (a Archive) failedChatImport(ctx context.Context, sourceID int64, err error) error {
	var cacheErr error
	if sourceID != 0 {
		cacheErr = a.RefreshCache(ctx)
	}
	if ctx.Err() != nil {
		a.printf("\nImport interrupted. Re-run to continue.\n")
	}
	return errors.Join(fmt.Errorf("import failed: %w", err), cacheErr)
}
