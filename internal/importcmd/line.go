package importcmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"go.kenn.io/msgvault/internal/line"
)

// LineOptions selects a LINE backup, Messages directory or store file. An empty
// Me uses the store's owner, and a zero Limit imports everything.
type LineOptions struct {
	Path, Me          string
	Limit             int
	NoResume          bool
	NoDefaultIdentity bool
}

// Line imports the chats of a LINE iOS message store.
func (a Archive) Line(ctx context.Context, opts LineOptions) error {
	path := a.path(opts.Path)
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("source path not found: %w", err)
	}

	a.printf("Importing LINE messages from %s\n", opts.Path)
	a.printf("Me: %s\n\n", cmp.Or(opts.Me, "from store"))

	summary, err := runImport(ctx, a, func(ctx context.Context) (*line.ImportSummary, error) {
		return line.Import(ctx, a.Store, line.ImportOptions{
			Me:       opts.Me,
			Path:     path,
			Limit:    opts.Limit,
			NoResume: opts.NoResume,
			Logger:   a.Logger,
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
		a.printf("Import paused at --limit.\n")
	} else {
		a.printf("Import complete!\n")
	}
	if summary.OwnerFromStore {
		a.printf("  Owner:            %s (from the store's Keep Memo chat)\n", summary.Owner)
	}
	a.printf("  Duration:         %s\n", summary.Duration.Round(time.Millisecond))
	a.printf("  Chats:            %d processed, %d skipped\n", summary.ChatsProcessed, summary.ChatsSkipped)
	a.printf("  Messages:         %d added, %d skipped\n", summary.MessagesAdded, summary.MessagesSkipped)
	a.printf("  Media skipped:    %d (the iOS store holds no media bytes)\n", summary.MediaSkipped)
	a.printf("  Stickers skipped: %d\n", summary.StickersSkipped)
	a.printf("  Calls skipped:    %d\n", summary.CallsSkipped)
	a.printf("  System skipped:   %d\n", summary.SystemSkipped)
	if summary.UnsentSkipped > 0 {
		a.printf("  Unsent skipped:   %d\n", summary.UnsentSkipped)
	}
	if summary.UnsupportedSkipped > 0 {
		a.printf("  Unsupported skipped: %d\n", summary.UnsupportedSkipped)
	}
	a.printf("  Participants:     %d\n", summary.ParticipantsResolved)
	return a.RefreshCache(ctx)
}
