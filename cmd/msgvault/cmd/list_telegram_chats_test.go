package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegram"
	"go.kenn.io/msgvault/internal/telegramsync"
)

func TestListTelegramChatsPrintsOneTable(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	_, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(t, err)
	_, err = s.GetOrCreateSource("telegram", "user42")
	require.NoError(t, err)
	var asked []int64
	lister := func(_ context.Context, _ string, userID int64) ([]telegramsync.Dialog, error) {
		asked = append(asked, userID)
		return []telegramsync.Dialog{
			{Key: "user11", Type: telegramsync.DialogPrivate, Title: "Ada Example"},
			{Key: "channel44", Type: telegramsync.DialogChannel, Title: "News\tfeed\nnow"},
		}, nil
	}

	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	var out bytes.Buffer
	root := newTestRootCmd()
	root.AddCommand(newListTelegramChatsCmdWithDeps(lister))
	root.SetArgs([]string{"list-telegram-chats"})
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	root.SetOut(&out)
	root.SetErr(io.Discard)
	require.NoError(t, root.Execute())

	assert.Equal(t, []int64{42}, asked)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 3)
	assert.Equal(t, []string{"ACCOUNT", "KEY", "TYPE", "TITLE"}, strings.Fields(lines[0]))
	assert.Equal(t, []string{"user42", "user11", "private", "Ada", "Example"}, strings.Fields(lines[1]))
	assert.Equal(t, []string{"user42", "channel44", "channel", "News", "feed", "now"}, strings.Fields(lines[2]))
}

func TestListTelegramChatsKeepsHealthyAccountsWhenOneFails(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	_, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(t, err)
	_, err = s.GetOrCreateSource(telegramsync.SourceType, "user43")
	require.NoError(t, err)
	lister := func(_ context.Context, _ string, userID int64) ([]telegramsync.Dialog, error) {
		if userID == 42 {
			return nil, errors.New("session revoked")
		}
		return []telegramsync.Dialog{{Key: "user11", Type: telegramsync.DialogPrivate, Title: "Ada Example"}}, nil
	}

	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	var out bytes.Buffer
	root := newTestRootCmd()
	root.AddCommand(newListTelegramChatsCmdWithDeps(lister))
	root.SetArgs([]string{"list-telegram-chats"})
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	root.SilenceUsage = true
	root.SetOut(&out)
	root.SetErr(io.Discard)
	err = root.Execute()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "user42: session revoked")
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 2)
	assert.Equal(t, []string{"user43", "user11", "private", "Ada", "Example"}, strings.Fields(lines[1]))
}

func TestListTelegramChatsWithoutAccounts(t *testing.T) {
	cfg, _ := newAddTelegramTestConfig(t)
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	root := newTestRootCmd()
	root.AddCommand(newListTelegramChatsCmd())
	root.SetArgs([]string{"list-telegram-chats"})
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	err := root.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "add-telegram")
}

func TestTelegramChatsLocalListsArchivedChatsWithoutTelegram(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	synced, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(t, err)
	imported, err := s.GetOrCreateSource(telegram.SourceType, "export")
	require.NoError(t, err)
	_, err = s.EnsureConversationWithTypeContext(t.Context(), synced.ID, "chat456", "group_chat", "Book club")
	require.NoError(t, err)
	_, err = s.EnsureConversationWithTypeContext(t.Context(), imported.ID, "user11", "direct_chat", "Ada Example")
	require.NoError(t, err)
	_, err = s.EnsureConversationWithTypeContext(t.Context(), synced.ID, "msgvault-archive:7:conversation:3", "group_chat", "Merged club")
	require.NoError(t, err)
	require.NoError(t, telegram.RecordUsername(t.Context(), s, synced.ID, "chat456", "book_club"))
	_, err = s.EnsureConversationWithTypeContext(t.Context(), synced.ID, "user42", "direct_chat", "Me")
	require.NoError(t, err)
	lister := func(context.Context, string, int64) ([]telegramsync.Dialog, error) {
		t.Fatal("Local must not contact Telegram")
		return nil, nil
	}

	response, err := newTelegramChats(s, cfg.TokensDir(), lister).Local(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []api.TelegramChat{
		{Account: "user42", Key: "chat456", Type: "group", Title: "Book club", Username: "book_club"},
		{Account: "user42", Key: "user42", Type: "saved", Title: "Me"},
		{Account: "export", Key: "user11", Type: "private", Title: "Ada Example"},
	}, response.Chats)
	assert.Empty(t, response.Errors)
}

func TestTelegramChatsRefreshReportsEachFailedAccount(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	for _, identifier := range []string{"user42", "user43", "user44"} {
		_, err := s.GetOrCreateSource(telegramsync.SourceType, identifier)
		require.NoError(t, err)
	}
	lister := func(_ context.Context, _ string, userID int64) ([]telegramsync.Dialog, error) {
		switch userID {
		case 42:
			return nil, fmt.Errorf("list: %w", telegramsync.ErrSessionBusy)
		case 43:
			return nil, errors.New("session revoked")
		}
		return []telegramsync.Dialog{{Key: "chat7", Type: telegramsync.DialogGroup, Title: "Book club", Username: "book_club"}, {Key: "user8", Type: telegramsync.DialogPrivate}}, nil
	}

	response, err := newTelegramChats(s, cfg.TokensDir(), lister).Refresh(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []api.TelegramChat{
		{Account: "user44", Key: "chat7", Type: "group", Title: "Book club", Username: "book_club"},
		{Account: "user44", Key: "user8", Type: "private", Title: "user8"},
	}, response.Chats)
	require.Len(t, response.Errors, 2)
	assert.Equal(t, "user42", response.Errors[0].Account)
	assert.Equal(t, "busy", response.Errors[0].Code)
	assert.Equal(t, api.TelegramChatsAccountError{Account: "user43", Code: "unavailable", Message: "session revoked"}, response.Errors[1])
}

func TestTelegramChatsRefreshSkipsMergedAccounts(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	retired, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(t, err)
	kept, err := s.GetOrCreateSource(telegramsync.SourceType, "user43")
	require.NoError(t, err)
	_, err = s.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: retired.ID, IntoSourceID: kept.ID})
	require.NoError(t, err)
	var asked []int64
	lister := func(_ context.Context, _ string, userID int64) ([]telegramsync.Dialog, error) {
		asked = append(asked, userID)
		return nil, nil
	}

	_, err = newTelegramChats(s, cfg.TokensDir(), lister).Refresh(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []int64{43}, asked)
}

func TestTelegramChatsRefreshKeepsFastAccountsWhenOneIsSlow(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	for _, identifier := range []string{"user42", "user43"} {
		_, err := s.GetOrCreateSource(telegramsync.SourceType, identifier)
		require.NoError(t, err)
	}
	synctest.Test(t, func(t *testing.T) {
		lister := func(ctx context.Context, _ string, userID int64) ([]telegramsync.Dialog, error) {
			if userID == 43 {
				return []telegramsync.Dialog{{Key: "chat7", Type: telegramsync.DialogGroup, Title: "Book club"}}, nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		chats := newTelegramChats(s, cfg.TokensDir(), lister)
		response, err := chats.Refresh(t.Context())
		require.NoError(t, err)
		require.Len(t, response.Chats, 1, "a slow account does not keep the others out")
		assert.Equal(t, "user43", response.Chats[0].Account)
		require.Len(t, response.Errors, 1)
		assert.Equal(t, "user42", response.Errors[0].Account)
		assert.Equal(t, "timeout", response.Errors[0].Code)
	})
}

func TestTelegramChatsRefreshKeepsChatsListedBeforeTheDeadline(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	_, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		lister := func(ctx context.Context, _ string, _ int64) ([]telegramsync.Dialog, error) {
			<-ctx.Done()
			return []telegramsync.Dialog{{Key: "user7", Type: telegramsync.DialogPrivate, Title: "Alice Example"}}, ctx.Err()
		}
		response, err := newTelegramChats(s, cfg.TokensDir(), lister).Refresh(t.Context())
		require.NoError(t, err)
		require.Len(t, response.Chats, 1)
		assert.Equal(t, "user7", response.Chats[0].Key)
		require.Len(t, response.Errors, 1)
		assert.Equal(t, "partial", response.Errors[0].Code)
	})
}
