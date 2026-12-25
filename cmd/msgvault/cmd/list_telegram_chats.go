package cmd

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/gotd/td/tg"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegram"
	"go.kenn.io/msgvault/internal/telegramsync"
	"go.kenn.io/msgvault/internal/textutil"
)

type telegramDialogsLister func(ctx context.Context, tokensDir string, userID int64) ([]telegramsync.Dialog, error)

func defaultTelegramDialogsLister(ctx context.Context, tokensDir string, userID int64) ([]telegramsync.Dialog, error) {
	var out []telegramsync.Dialog
	err := telegramsync.WithSession(ctx, tokensDir, userID, Version, func(ctx context.Context, client *tg.Client) error {
		var err error
		out, err = telegramsync.ListDialogs(ctx, client)
		return err
	})
	return out, err
}

// telegramSessionWait bounds how long Settings waits for a session that a
// sync holds before it reports the account as busy.
const telegramSessionWait = 2 * time.Second

func daemonTelegramDialogsLister(ctx context.Context, tokensDir string, userID int64) ([]telegramsync.Dialog, error) {
	var out []telegramsync.Dialog
	err := telegramsync.WithSessionWithin(ctx, telegramSessionWait, tokensDir, userID, Version, func(ctx context.Context, client *tg.Client) error {
		var err error
		out, err = telegramsync.ListDialogs(ctx, client)
		return err
	})
	return out, err
}

// telegramRefreshTimeout bounds one refresh of every Telegram account,
// including the session lock wait, the connection, and dialog pages. It stays
// below the daemon request timeout, so a refresh that runs out of time still
// reports it. At one request a second, it lists about 4500 chats an account.
const telegramRefreshTimeout = 50 * time.Second

// telegramChats serves the Telegram chats that Settings can choose from.
type telegramChats struct {
	store       *store.Store
	tokensDir   string
	listDialogs telegramDialogsLister
	timeout     time.Duration
}

func newTelegramChats(s *store.Store, tokensDir string, listDialogs telegramDialogsLister) *telegramChats {
	return &telegramChats{store: s, tokensDir: tokensDir, listDialogs: listDialogs, timeout: telegramRefreshTimeout}
}

// archivedTelegramChatTypes maps archived conversation types to chat types.
var archivedTelegramChatTypes = map[string]string{
	"direct_chat": telegramsync.DialogPrivate,
	"group_chat":  telegramsync.DialogGroup,
	"channel":     telegramsync.DialogChannel,
}

// telegramPeerKey matches the chat keys that Telegram dialogs use. A merged
// source moves conversations into the msgvault-archive namespace; those IDs
// match no dialog, so they cannot be selected.
var telegramPeerKey = regexp.MustCompile(`^(user|chat|channel)[0-9]+$`)

// telegramChatTitle names an untitled chat by its key, so every chat has a title.
func telegramChatTitle(title, key string) string {
	if title == "" {
		return key
	}
	return title
}

// Local lists the chats that synced or imported Telegram sources archived.
func (c *telegramChats) Local(ctx context.Context) (api.TelegramChatsResponse, error) {
	var response api.TelegramChatsResponse
	for _, sourceType := range []string{telegramsync.SourceType, telegram.SourceType} {
		sources, err := c.store.ListSourcesContext(ctx, sourceType)
		if err != nil {
			return response, fmt.Errorf("look up Telegram sources: %w", err)
		}
		for _, src := range sources {
			summaries, err := c.store.ListConversationSummariesContext(ctx, src.ID, telegram.SourceType)
			if err != nil {
				return response, err
			}
			for _, summary := range summaries {
				chatType, ok := archivedTelegramChatTypes[summary.ConversationType]
				if !ok || !telegramPeerKey.MatchString(summary.SourceConversationID) {
					continue
				}
				if chatType == telegramsync.DialogPrivate && summary.SourceConversationID == src.Identifier {
					chatType = telegramsync.DialogSaved
				}
				response.Chats = append(response.Chats, api.TelegramChat{Account: src.Identifier, Key: summary.SourceConversationID, Type: chatType, Title: telegramChatTitle(summary.Title, summary.SourceConversationID), Username: summary.Username})
			}
		}
	}
	return response, nil
}

// Refresh lists the chats of every Telegram account from Telegram. Accounts
// are asked at the same time, so a slow account does not use the time of the
// others. An account that fails or is not listed in time is reported; the
// others are listed.
func (c *telegramChats) Refresh(parent context.Context) (api.TelegramChatsResponse, error) {
	var response api.TelegramChatsResponse
	sources, err := c.store.ListSourcesContext(parent, telegramsync.SourceType)
	if err != nil {
		return response, fmt.Errorf("look up Telegram accounts: %w", err)
	}
	sources = activeSyncSources(sources)
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	chats := make([][]api.TelegramChat, len(sources))
	failures := make([]*api.TelegramChatsAccountError, len(sources))
	var wg sync.WaitGroup
	for i, src := range sources {
		wg.Go(func() { chats[i], failures[i] = c.refreshAccount(ctx, src) })
	}
	wg.Wait()
	if parent.Err() != nil {
		return response, parent.Err()
	}
	for i := range sources {
		response.Chats = append(response.Chats, chats[i]...)
		if failures[i] != nil {
			response.Errors = append(response.Errors, *failures[i])
		}
	}
	return response, nil
}

func (c *telegramChats) refreshAccount(ctx context.Context, src *store.Source) ([]api.TelegramChat, *api.TelegramChatsAccountError) {
	failure := func(code, message string) *api.TelegramChatsAccountError {
		return &api.TelegramChatsAccountError{Account: src.Identifier, Code: code, Message: message}
	}
	userID, err := telegramsync.ParseIdentifier(src.Identifier)
	if err != nil {
		return nil, failure("unavailable", err.Error())
	}
	dialogs, err := c.listDialogs(ctx, c.tokensDir, userID)
	switch {
	case err == nil:
		chats := make([]api.TelegramChat, 0, len(dialogs))
		for _, chat := range dialogs {
			chats = append(chats, api.TelegramChat{Account: src.Identifier, Key: chat.Key, Type: chat.Type, Title: telegramChatTitle(chat.Title, chat.Key), Username: chat.Username})
		}
		return chats, nil
	case errors.Is(err, telegramsync.ErrSessionBusy):
		return nil, failure("busy", "A sync is using this account. Try again when it ends.")
	case ctx.Err() != nil:
		return nil, failure("timeout", "Telegram did not list the chats in time. Run msgvault list-telegram-chats and copy the keys to [telegram] in config.toml.")
	default:
		return nil, failure("unavailable", err.Error())
	}
}

func newListTelegramChatsCmd() *cobra.Command {
	return newListTelegramChatsCmdWithDeps(defaultTelegramDialogsLister)
}

func newListTelegramChatsCmdWithDeps(listDialogs telegramDialogsLister) *cobra.Command {
	return &cobra.Command{
		Use:     "list-telegram-chats [account]",
		PreRunE: refuseBlankSelector("account"),
		Short:   "List the chats of Telegram accounts added with add-telegram",
		Long: `List the chats of one or all Telegram accounts added with add-telegram.

The output is one table with the columns ACCOUNT, KEY, TYPE, and TITLE.
TYPE is private, bot, saved (Saved Messages), group, or channel. To sync only some chats, copy their keys
to config.toml:

  [telegram]
  chats = ["user123456", "chat789012"]

exclude_chats skips chats and wins over chats. A broadcast channel (TYPE
channel) that chats lists always syncs; with an empty chats, broadcast
channels sync only with channels = true.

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
	s, cleanup, err := openReadOnlyStoreForInvocation(ctx, state)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	var candidates []*store.Source
	if len(args) == 1 {
		candidates, err = s.GetSourcesByIdentifierOrDisplayName(args[0])
	} else {
		candidates, err = s.ListSources(telegramsync.SourceType)
	}
	if err != nil {
		return nil, fmt.Errorf("look up Telegram accounts: %w", err)
	}
	var sources []*store.Source
	for _, src := range candidates {
		if src.SourceType == telegramsync.SourceType {
			sources = append(sources, src)
		}
	}
	if len(sources) == 0 {
		if len(args) == 1 {
			return nil, fmt.Errorf("no Telegram account %q; run list-accounts", args[0])
		}
		return nil, errors.New("no Telegram accounts; run add-telegram first")
	}
	return sources, nil
}

func init() { rootCmd.AddCommand(newListTelegramChatsCmd()) }
