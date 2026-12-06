package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gotd/td/tg"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegramsync"
	"go.kenn.io/msgvault/internal/textutil"
)

var (
	syncTelegramAccount string
	syncTelegramAfter   string
	syncTelegramLimit   int
)

var telegramSyncAccount = func(ctx context.Context, tokensDir string, userID int64, s *store.Store, sourceID int64, opts telegramsync.SyncOptions) (*telegramsync.SyncSummary, error) {
	var summary *telegramsync.SyncSummary
	err := telegramsync.Run(ctx, tokensDir, userID, Version, func(ctx context.Context, api *tg.Client) error {
		var err error
		summary, err = telegramsync.Sync(ctx, api, s, sourceID, opts)
		return err
	})
	return summary, err
}

func newSyncTelegramCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sync-telegram",
		Short: "Sync text messages from Telegram accounts added with add-telegram",
		Long: `Download new text messages from Telegram accounts added with add-telegram.

The first sync of a chat reads its whole history, or the messages after
--after. Later syncs read only messages newer than the last stored one.
[telegram] chats, exclude_chats, and channels in config.toml select the chats;
list-telegram-chats shows their keys.

Examples:
  msgvault sync-telegram
  msgvault sync-telegram --after 2026-11-01
  msgvault sync-telegram --account user123456 --limit 1000`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			after, err := parseTelegramAfter(syncTelegramAfter)
			if err != nil {
				return usageErr(cmd, err)
			}
			if syncTelegramLimit < 0 {
				return usageErr(cmd, errors.New("--limit must be non-negative"))
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			s, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
			if err != nil {
				return err
			}
			defer cleanup()
			ctx, stop := withInterruptCancel(cmd, "\nInterrupted. Saving Telegram checkpoint...")
			defer stop()
			err = runTelegramSync(ctx, s, state.cfg, syncTelegramAccount, after, syncTelegramLimit, cmd.OutOrStdout())
			return errors.Join(err, rebuildCacheAfterManualSync(state.cfg.DatabaseDSN(), state))
		},
	}
	cmd.Flags().StringVar(&syncTelegramAccount, "account", "", "sync only this Telegram account (user<id>)")
	cmd.Flags().StringVar(&syncTelegramAfter, "after", "", "for chats with no stored messages, start after this time (YYYY-MM-DD or RFC3339)")
	cmd.Flags().IntVar(&syncTelegramLimit, "limit", 0, "store at most this many new messages per account, then pause (0 = no limit)")
	return addManualSyncCacheFlags(cmd)
}

func runTelegramSync(ctx context.Context, s *store.Store, cfg *config.Config, account string, after time.Time, limit int, out io.Writer) error {
	sources, err := s.ListSourcesContext(ctx, telegramsync.SourceType)
	if err != nil {
		return fmt.Errorf("list Telegram sources: %w", err)
	}
	if len(sources) == 0 {
		return errors.New("no Telegram accounts (run 'add-telegram' first)")
	}
	if account == "" {
		sources = activeSyncSources(sources)
	}
	opts := telegramsync.SyncOptions{
		Chats: cfg.Telegram.Chats, ExcludeChats: cfg.Telegram.ExcludeChats, Channels: cfg.Telegram.Channels,
		After: after, Limit: limit,
		Progress: func(line string) { _, _ = fmt.Fprintln(out, "  "+textutil.SanitizeTerminal(line)) },
	}
	found := false
	var failures []string
	for _, source := range sources {
		if account != "" && source.Identifier != account {
			continue
		}
		found = true
		userID, err := telegramsync.ParseIdentifier(source.Identifier)
		if err != nil {
			return err
		}
		summary, err := telegramSyncAccount(ctx, cfg.TokensDir(), userID, s, source.ID, opts)
		attemptErr := err
		if attemptErr == nil && summary != nil && len(summary.Failures) > 0 {
			attemptErr = errors.New(strings.Join(summary.Failures, "; "))
		}
		_ = recordSyncAttempt(ctx, telegramsync.SourceType, source.Identifier, attemptErr)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", source.Identifier, err))
			continue
		}
		_, _ = fmt.Fprintf(out, "%s: %d %s, %d new %s\n", textutil.SanitizeTerminal(telegramAccountLabel(source)),
			summary.Chats, plural(int64(summary.Chats), "chat", "chats"),
			summary.MessagesAdded, plural(summary.MessagesAdded, "message", "messages"))
		resume := fmt.Sprintf("Run %s to continue.", telegramResumeCommand(account, after, limit))
		switch {
		case summary.Paused != nil:
			_, _ = fmt.Fprintf(out, "Paused: %v. %s\n", summary.Paused, resume)
		case summary.LimitReached:
			_, _ = fmt.Fprintf(out, "Paused at --limit. %s\n", resume)
		}
		for _, key := range summary.NoAccess {
			_, _ = fmt.Fprintf(out, "Skipped %s: no access to the chat.\n", key)
		}
		for _, failure := range summary.Failures {
			failures = append(failures, source.Identifier+" "+failure)
		}
	}
	if account != "" && !found {
		return fmt.Errorf("telegram account %q is not registered", account)
	}
	if len(failures) > 0 {
		return fmt.Errorf("telegram sync failed: %s", strings.Join(failures, "; "))
	}
	return nil
}

func telegramAccountLabel(source *store.Source) string {
	if source.DisplayName.String == "" {
		return "Telegram " + source.Identifier
	}
	return source.DisplayName.String + " (" + source.Identifier + ")"
}

func init() { rootCmd.AddCommand(newSyncTelegramCmd()) }

func parseTelegramAfter(value string) (time.Time, error) {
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

func telegramResumeCommand(account string, after time.Time, limit int) string {
	parts := []string{"msgvault sync-telegram"}
	if account != "" {
		parts = append(parts, "--account "+account)
	}
	if !after.IsZero() {
		parts = append(parts, "--after "+formatTelegramAfter(after))
	}
	if limit > 0 {
		parts = append(parts, fmt.Sprintf("--limit %d", limit))
	}
	return strings.Join(parts, " ")
}

func formatTelegramAfter(after time.Time) string {
	if after.Equal(after.Truncate(24*time.Hour)) && after.Location() == time.UTC {
		return after.Format(time.DateOnly)
	}
	return after.Format(time.RFC3339)
}
