package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegramsync"
	"go.kenn.io/msgvault/internal/textutil"
)

type telegramAccountSyncer func(ctx context.Context, tokensDir string, userID int64, s *store.Store, sourceID int64, opts telegramsync.SyncOptions) (*telegramsync.SyncSummary, error)

func defaultTelegramAccountSyncer(ctx context.Context, tokensDir string, userID int64, s *store.Store, sourceID int64, opts telegramsync.SyncOptions) (*telegramsync.SyncSummary, error) {
	return telegramsync.SyncAccount(ctx, tokensDir, userID, Version, s, sourceID, opts)
}

func newSyncTelegramCmd() *cobra.Command {
	return newSyncTelegramCmdWithDeps(defaultTelegramAccountSyncer)
}

func newSyncTelegramCmdWithDeps(syncAccount telegramAccountSyncer) *cobra.Command {
	var afterFlag string
	var flags telegramSyncFlags
	cmd := &cobra.Command{
		Use:   "sync-telegram",
		Short: "Sync messages from Telegram accounts added with add-telegram",
		Long: `Download new messages from Telegram accounts added with add-telegram.

The first sync of a chat reads its whole history, or the messages after
--after. Later syncs read only messages newer than the last stored one.
[telegram] chats, exclude_chats, and channels in config.toml select the chats;
list-telegram-chats shows their keys.

With [telegram] media = true, the sync also downloads the media of new
messages, up to max_media_mb. Media of messages stored earlier is not
downloaded.

Examples:
  msgvault sync-telegram
  msgvault sync-telegram --after 2026-11-01
  msgvault sync-telegram --account user123456 --limit 1000
  msgvault sync-telegram --no-media`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var err error
			flags.after, err = parseTelegramAfter(afterFlag)
			if err != nil {
				return usageErr(cmd, err)
			}
			if flags.limit < 0 {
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
			paused, err := runTelegramSync(ctx, s, state.cfg, flags, cmd.OutOrStdout(), syncAccount)
			cacheErr := rebuildCacheAfterManualSync(state.cfg.DatabaseDSN(), state)
			if joined := errors.Join(err, cacheErr); joined != nil {
				return joined
			}
			if paused && isDaemonCLISubprocess() {
				cmd.SilenceErrors = true
				return ErrSyncPaused
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&flags.account, "account", "", "sync only this Telegram account (user<id>)")
	cmd.Flags().StringVar(&afterFlag, "after", "", "for chats with no stored messages, start after this time (YYYY-MM-DD or RFC3339)")
	cmd.Flags().IntVar(&flags.limit, "limit", 0, "store at most this many new messages per account, then pause (0 = no limit)")
	cmd.Flags().BoolVar(&flags.noMedia, "no-media", false, "do not download media of the new messages in this run")
	return addManualSyncCacheFlags(cmd)
}

type telegramSyncFlags struct {
	account string
	after   time.Time
	limit   int
	noMedia bool
}

func runTelegramSync(ctx context.Context, s *store.Store, cfg *config.Config, flags telegramSyncFlags, out io.Writer, syncAccount telegramAccountSyncer) (bool, error) {
	account := flags.account
	sources, err := s.ListSourcesContext(ctx, telegramsync.SourceType)
	if err != nil {
		return false, fmt.Errorf("list Telegram sources: %w", err)
	}
	if len(sources) == 0 {
		return false, errors.New("no Telegram accounts (run 'add-telegram' first)")
	}
	if account == "" {
		sources = activeSyncSources(sources)
	}
	opts := telegramsync.SyncOptions{
		Chats: cfg.Telegram.Chats, ExcludeChats: cfg.Telegram.ExcludeChats, Channels: cfg.Telegram.Channels,
		After: flags.after, Limit: flags.limit,
		NoMedia: flags.noMedia, AttachmentsDir: cfg.AttachmentsDir(), MediaPolicy: cfg.Telegram.MediaPolicy(),
		Progress: func(line string) { _, _ = fmt.Fprintln(out, "  "+textutil.SanitizeTerminal(line)) },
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
		summary, err := syncAccount(ctx, cfg.TokensDir(), userID, s, source.ID, opts)
		_ = recordSyncAttempt(ctx, telegramsync.SourceType, source.Identifier, err)
		if summary != nil && (err == nil || summary.Chats > 0 || summary.MessagesAdded > 0 || summary.Paused != nil || summary.LimitReached || len(summary.NoAccess) > 0) {
			_, _ = fmt.Fprintf(out, "%s: %d %s, %d new %s", textutil.SanitizeTerminal(telegramAccountLabel(source)),
				summary.Chats, plural(int64(summary.Chats), "chat", "chats"),
				summary.MessagesAdded, plural(summary.MessagesAdded, "message", "messages"))
			if summary.MediaDownloaded > 0 {
				_, _ = fmt.Fprintf(out, ", %d media %s", summary.MediaDownloaded, plural(summary.MediaDownloaded, "file", "files"))
			}
			_, _ = fmt.Fprintln(out)
			if summary.MediaFailed > 0 {
				_, _ = fmt.Fprintf(out, "%d media %s failed to download.\n", summary.MediaFailed, plural(summary.MediaFailed, "file", "files"))
			}
			resume := fmt.Sprintf("Run %s to continue.", telegramResumeCommand(flags))
			switch {
			case summary.Paused != nil:
				anyPaused = true
				_, _ = fmt.Fprintf(out, "Paused: %v. %s\n", summary.Paused, resume)
				if cfg.Telegram.MediaEnabled() && !flags.noMedia {
					_, _ = fmt.Fprintln(out, "Media of the stopped page is not downloaded.")
				}
			case summary.LimitReached:
				anyPaused = true
				_, _ = fmt.Fprintf(out, "Paused at --limit. %s\n", resume)
			}
			for _, key := range summary.NoAccess {
				_, _ = fmt.Fprintf(out, "Skipped %s: no access to the chat.\n", key)
			}
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", source.Identifier, err))
			if errors.Is(err, telegramsync.ErrLocalStorage) {
				break
			}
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

func runConfiguredTelegramSync(ctx context.Context, s *store.Store, syncAccount telegramAccountSyncer) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	paused, syncErr := runTelegramSync(ctx, s, state.cfg, telegramSyncFlags{}, io.Discard, syncAccount)
	// A failed or paused run can still have committed pages; refresh after
	// every run and keep the refresh when the job is canceled.
	cacheErr := rebuildTelegramCacheAfterScheduledSync(context.WithoutCancel(ctx), telegramsync.SourceType)
	if err := errors.Join(syncErr, cacheErr); err != nil {
		return err
	}
	if paused {
		return scheduler.ErrDeferUntilNextTrigger
	}
	return nil
}

var rebuildTelegramCacheAfterScheduledSync = rebuildCacheAfterScheduledSync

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

func telegramResumeCommand(flags telegramSyncFlags) string {
	parts := []string{"msgvault sync-telegram"}
	if flags.account != "" {
		parts = append(parts, "--account "+flags.account)
	}
	if !flags.after.IsZero() {
		parts = append(parts, "--after "+formatTelegramAfter(flags.after))
	}
	if flags.limit > 0 {
		parts = append(parts, fmt.Sprintf("--limit %d", flags.limit))
	}
	if flags.noMedia {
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
