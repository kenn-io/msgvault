package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/gotd/td/tg"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegramsync"
	"go.kenn.io/msgvault/internal/textutil"
)

type telegramDialogsLister func(ctx context.Context, tokensDir string, userID int64) ([]telegramsync.Dialog, error)

func defaultTelegramDialogsLister(ctx context.Context, tokensDir string, userID int64) ([]telegramsync.Dialog, error) {
	var out []telegramsync.Dialog
	err := telegramsync.WithSession(ctx, tokensDir, userID, Version, func(ctx context.Context, api *tg.Client) error {
		var err error
		out, err = telegramsync.ListDialogs(ctx, api)
		return err
	})
	return out, err
}

func newListTelegramChatsCmd() *cobra.Command {
	return newListTelegramChatsCmdWithDeps(defaultTelegramDialogsLister)
}

func newListTelegramChatsCmdWithDeps(listDialogs telegramDialogsLister) *cobra.Command {
	return &cobra.Command{
		Use:   "list-telegram-chats [account]",
		Short: "List the chats of Telegram accounts added with add-telegram",
		Long: `List the chats of one or all Telegram accounts added with add-telegram.

The output is one table with the columns ACCOUNT, KEY, TYPE, and TITLE.
TYPE is private, bot, saved (Saved Messages), group, or channel. To sync only some chats, copy their keys
to config.toml:

  [telegram]
  chats = ["user123456", "chat789012"]

exclude_chats skips chats and wins over chats. Broadcast channels (TYPE
channel) sync only with channels = true.

Examples:
  msgvault list-telegram-chats
  msgvault list-telegram-chats user123456`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			return runListTelegramChats(cmd, args, listDialogs)
		},
	}
}

func runListTelegramChats(cmd *cobra.Command, args []string, listDialogs telegramDialogsLister) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	sources, err := telegramSyncSources(cmd.Context(), state, args)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, "ACCOUNT\tKEY\tTYPE\tTITLE"); err != nil {
		return fmt.Errorf("print Telegram chats: %w", err)
	}
	var failures []error
	for _, src := range sources {
		userID, err := telegramsync.ParseIdentifier(src.Identifier)
		if err != nil {
			return err
		}
		chats, err := listDialogs(cmd.Context(), state.cfg.TokensDir(), userID)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", src.Identifier, err))
			continue
		}
		for _, chat := range chats {
			if _, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", src.Identifier, chat.Key, chat.Type, strings.ReplaceAll(textutil.SanitizeTerminal(chat.Title), "\t", " ")); err != nil {
				return fmt.Errorf("print Telegram chats: %w", err)
			}
		}
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("print Telegram chats: %w", err)
	}
	return errors.Join(failures...)
}

func telegramSyncSources(ctx context.Context, state *invocation, args []string) ([]*store.Source, error) {
	var (
		out []*store.Source
	)
	callErr := withArchive(ctx, state, func(_ context.Context, archive readOnlyStore) error {
		s := archive.Store
		var err error
		var candidates []*store.Source
		if len(args) == 1 {
			candidates, err = s.GetSourcesByIdentifierOrDisplayName(args[0])
		} else {
			candidates, err = s.ListSources(telegramsync.SourceType)
		}
		if err != nil {
			return fmt.Errorf("look up Telegram accounts: %w", err)
		}
		var sources []*store.Source
		for _, src := range candidates {
			if src.SourceType == telegramsync.SourceType {
				sources = append(sources, src)
			}
		}
		if len(sources) == 0 {
			if len(args) == 1 {
				return fmt.Errorf("no Telegram account %q; run list-accounts", args[0])
			}
			return errors.New("no Telegram accounts; run add-telegram first")
		}
		out = sources
		return nil
	})
	return out, callErr
}

func init() { rootCmd.AddCommand(newListTelegramChatsCmd()) }
