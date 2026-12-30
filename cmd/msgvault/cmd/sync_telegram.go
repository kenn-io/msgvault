package cmd

import (
	"context"
	"errors"
	"io"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/chatsync"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegramsync"
)

func defaultTelegramAccountSyncer(ctx context.Context, tokensDir string, userID int64, s *store.Store, sourceID int64, opts telegramsync.SyncOptions) (*telegramsync.SyncSummary, error) {
	return telegramsync.SyncAccount(ctx, tokensDir, userID, Version, s, sourceID, opts)
}

func newSyncTelegramCmd(run func(*cobra.Command, chatsync.TelegramOptions) error) *cobra.Command {
	var afterFlag string
	var opts chatsync.TelegramOptions
	cmd := &cobra.Command{
		Use:     "sync-telegram",
		PreRunE: refuseBlankFlags("account", "after"),
		Short:   "Sync messages from Telegram accounts added with add-telegram",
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
			opts.After, err = chatsync.ParseTelegramAfter(afterFlag)
			if err != nil {
				return usageErr(cmd, err)
			}
			if opts.Limit < 0 {
				return usageErr(cmd, errors.New("--limit must be non-negative"))
			}
			if run != nil {
				return run(cmd, opts)
			}
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		},
	}
	cmd.Flags().StringVar(&opts.Account, "account", "", "sync only this Telegram account (user<id>)")
	cmd.Flags().StringVar(&afterFlag, "after", "", "for chats with no stored messages, start after this time (YYYY-MM-DD or RFC3339)")
	cmd.Flags().IntVar(&opts.Limit, "limit", 0, "store at most this many new messages per account, then pause (0 = no limit)")
	cmd.Flags().BoolVar(&opts.NoMedia, "no-media", false, "do not download media of the new messages in this run")
	return addManualSyncCacheFlags(cmd)
}

func runConfiguredTelegramSync(ctx context.Context, s *store.Store, syncAccount chatsync.TelegramAccountSyncer) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	runner := newChatRunner(state, s, io.Discard)
	runner.SyncTelegramAccount = syncAccount
	paused, syncErr := runner.SyncTelegram(ctx, chatsync.TelegramOptions{})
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

func init() { rootCmd.AddCommand(newSyncTelegramCmd(nil)) }
