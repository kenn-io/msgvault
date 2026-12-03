package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/telegramsync"
)

func TestListTelegramChatsPrintsOneTable(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	_, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(t, err)
	_, err = s.GetOrCreateSource("telegram", "user42")
	require.NoError(t, err)
	prev := telegramListDialogs
	t.Cleanup(func() { telegramListDialogs = prev })
	var asked []int64
	telegramListDialogs = func(_ context.Context, _ string, userID int64) ([]telegramsync.Dialog, error) {
		asked = append(asked, userID)
		return []telegramsync.Dialog{
			{Key: "user11", Type: telegramsync.DialogPrivate, Title: "Ada Example"},
			{Key: "channel44", Type: telegramsync.DialogChannel, Title: "News\tfeed\nnow"},
		}, nil
	}

	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	var out bytes.Buffer
	root := newTestRootCmd()
	root.AddCommand(newListTelegramChatsCmd())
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
	prev := telegramListDialogs
	t.Cleanup(func() { telegramListDialogs = prev })
	telegramListDialogs = func(_ context.Context, _ string, userID int64) ([]telegramsync.Dialog, error) {
		if userID == 42 {
			return nil, errors.New("session revoked")
		}
		return []telegramsync.Dialog{{Key: "user11", Type: telegramsync.DialogPrivate, Title: "Ada Example"}}, nil
	}

	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	var out bytes.Buffer
	root := newTestRootCmd()
	root.AddCommand(newListTelegramChatsCmd())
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
