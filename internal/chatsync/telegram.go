package chatsync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegramsync"
	"go.kenn.io/msgvault/internal/textutil"
)

// TelegramAccountSyncer downloads new messages for one Telegram account.
type TelegramAccountSyncer func(ctx context.Context, tokensDir string, userID int64, s *store.Store, sourceID int64, opts telegramsync.SyncOptions) (*telegramsync.SyncSummary, error)

// TelegramOptions selects a Telegram account and how much of it to sync.
type TelegramOptions struct {
	Account string // empty means every registered account
	After   time.Time
	Limit   int
	NoMedia bool
}

// SyncTelegram syncs the selected accounts. paused reports that an account
// stopped early without failing and has more to download.
func (r Runner) SyncTelegram(ctx context.Context, options TelegramOptions) (paused bool, err error) {
	cfg, account := r.Config, options.Account
	sources, err := r.Store.ListSourcesContext(ctx, telegramsync.SourceType)
	if err != nil {
		return false, fmt.Errorf("list Telegram sources: %w", err)
	}
	if len(sources) == 0 {
		return false, errors.New("no Telegram accounts (run 'add-telegram' first)")
	}
	if account == "" {
		sources = activeSources(sources)
	}
	opts := telegramsync.SyncOptions{
		Chats: cfg.Telegram.Chats, ExcludeChats: cfg.Telegram.ExcludeChats, Channels: cfg.Telegram.Channels,
		After: options.After, Limit: options.Limit,
		NoMedia: options.NoMedia, AttachmentsDir: cfg.AttachmentsDir(), MediaPolicy: cfg.Telegram.MediaPolicy(),
		Progress: r.progress,
	}
	found := false
	anyPaused := false
	var failures []error
	for _, source := range sources {
		if account != "" && source.Identifier != account {
			continue
		}
		found = true
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		userID, err := telegramsync.ParseIdentifier(source.Identifier)
		if err != nil {
			return false, err
		}
		summary, err := r.SyncTelegramAccount(ctx, cfg.TokensDir(), userID, r.Store, source.ID, opts)
		_ = r.RecordAttempt(ctx, telegramsync.SourceType, source.Identifier, err)
		if summary != nil && (err == nil || summary.Chats > 0 || summary.MessagesAdded > 0 || summary.Paused != nil || summary.LimitReached || len(summary.NoAccess) > 0) {
			r.printf("%s: %d %s, %d new %s", textutil.SanitizeTerminal(telegramAccountLabel(source)),
				summary.Chats, clioutput.Plural(int64(summary.Chats), "chat", "chats"),
				summary.MessagesAdded, clioutput.Plural(summary.MessagesAdded, "message", "messages"))
			if summary.MediaDownloaded > 0 {
				r.printf(", %d media %s", summary.MediaDownloaded, clioutput.Plural(summary.MediaDownloaded, "file", "files"))
			}
			r.printf("\n")
			resume := fmt.Sprintf("Run %s to continue.", options.resumeCommand())
			if summary.MediaFailed > 0 {
				r.printf("%d media %s failed to download. Failed downloads are not retried.\n", summary.MediaFailed, clioutput.Plural(summary.MediaFailed, "file", "files"))
			}
			switch {
			case summary.Paused != nil:
				anyPaused = true
				r.printf("Paused: %v. %s\n", summary.Paused, resume)
			case summary.LimitReached:
				anyPaused = true
				r.printf("Paused at --limit. %s\n", resume)
			}
			for _, key := range summary.NoAccess {
				r.printf("Skipped %s: no access to the chat.\n", key)
			}
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", source.Identifier, err))
		}
	}
	if account != "" && !found {
		return false, fmt.Errorf("telegram account %q is not registered", account)
	}
	if len(failures) > 0 {
		return false, fmt.Errorf("telegram sync failed: %w", errors.Join(failures...))
	}
	return anyPaused, nil
}

func telegramAccountLabel(source *store.Source) string {
	if source.DisplayName.String == "" {
		return "Telegram " + source.Identifier
	}
	return source.DisplayName.String + " (" + source.Identifier + ")"
}

// ParseTelegramAfter reads a YYYY-MM-DD or RFC3339 lower bound.
func ParseTelegramAfter(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		parsed, err = time.Parse(time.DateOnly, value)
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid --after %q (expected YYYY-MM-DD or RFC3339): %w", value, err)
	}
	if parsed.After(time.Now()) {
		return time.Time{}, fmt.Errorf("--after %q is in the future", value)
	}
	return parsed, nil
}

func (o TelegramOptions) resumeCommand() string {
	parts := []string{"msgvault sync-telegram"}
	if o.Account != "" {
		parts = append(parts, "--account "+o.Account)
	}
	if !o.After.IsZero() {
		parts = append(parts, "--after "+formatTelegramAfter(o.After))
	}
	if o.Limit > 0 {
		parts = append(parts, fmt.Sprintf("--limit %d", o.Limit))
	}
	if o.NoMedia {
		parts = append(parts, "--no-media")
	}
	return strings.Join(parts, " ")
}

func formatTelegramAfter(after time.Time) string {
	if after.Equal(after.Truncate(24*time.Hour)) && after.Location() == time.UTC {
		return after.Format(time.DateOnly)
	}
	return after.Format(time.RFC3339)
}
