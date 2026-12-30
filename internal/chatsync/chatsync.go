// Package chatsync syncs chat accounts into an archive that the caller has
// already opened. Manual commands and scheduled jobs share these operations.
package chatsync

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"

	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// Runner holds what one manual command or scheduled job needs. Every request
// gets its own Runner, so concurrent requests share only the Store.
type Runner struct {
	Store  *store.Store
	Config *config.Config
	Logger *slog.Logger
	// Out receives progress and summaries. Write failures do not stop a sync.
	Out io.Writer
	// WorkDir is the directory the command was run from. A relative Inline
	// executable path starts there, as it did when the account was added.
	// Scheduled syncs leave it empty and use the daemon's own directory.
	WorkDir string
	// NewBeeperClient connects to Beeper Desktop with a saved token.
	NewBeeperClient func(token string) *desktop.Client
	// SyncTelegramAccount downloads one Telegram account.
	SyncTelegramAccount TelegramAccountSyncer
	// DiscordAPIURL is the Discord REST endpoint.
	DiscordAPIURL string
	// RefreshPolicy applies saved conversation retention settings before a
	// Discord guild syncs.
	RefreshPolicy func(ctx context.Context) error
	// RecordAttempt reports the outcome of one account's sync.
	RecordAttempt func(ctx context.Context, sourceType, identifier string, err error) error
	// RefreshCache updates analytics after a media backfill. It must also
	// publish partial writes when ctx is already canceled.
	RefreshCache func(ctx context.Context) error
}

func (r Runner) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(r.Out, format, args...)
}

func (r Runner) progress(line string) {
	r.printf("  %s\n", textutil.SanitizeTerminal(line))
}

// interrupted reports a canceled run as a failure, because callers read
// success as a complete sync.
func interrupted(ctx context.Context) error {
	return fmt.Errorf("interrupted: %w", ctx.Err())
}

func activeSources(sources []*store.Source) []*store.Source {
	return slices.DeleteFunc(slices.Clone(sources), func(source *store.Source) bool {
		return source.MergedIntoSourceID != 0
	})
}
