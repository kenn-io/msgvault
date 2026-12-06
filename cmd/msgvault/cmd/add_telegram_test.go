package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegramsync"
	"go.kenn.io/msgvault/internal/testutil"
)

type fakeTelegram struct {
	loginOpts  telegramsync.LoginOptions
	loggedOut  [][]byte
	newSession string
}

func stubTelegram(t *testing.T, newSession string) *fakeTelegram {
	t.Helper()
	fake := &fakeTelegram{newSession: newSession}
	prevLogin, prevLogOut := telegramLogin, telegramLogOut
	t.Cleanup(func() { telegramLogin, telegramLogOut = prevLogin, prevLogOut })
	telegramLogin = func(_ context.Context, opts telegramsync.LoginOptions) (telegramsync.Credentials, *tg.User, error) {
		fake.loginOpts = opts
		creds := telegramsync.Credentials{UserID: 42, APIID: opts.APIID, APIHash: opts.APIHash, Session: []byte(fake.newSession)}
		return creds, &tg.User{ID: 42, FirstName: "Ada", LastName: "Example"}, nil
	}
	telegramLogOut = func(_ context.Context, creds telegramsync.Credentials, _ string) error {
		fake.loggedOut = append(fake.loggedOut, creds.Session)
		return nil
	}
	return fake
}

func runAddTelegram(t *testing.T, cfg *config.Config, args ...string) error {
	t.Helper()
	t.Setenv(envTelegramAPIHash, "hash")
	addTelegramAPIID = 1001
	frontend := &cobra.Command{}
	frontend.SetContext(t.Context())
	frontend.SetOut(io.Discard)
	frontend.SetErr(io.Discard)
	payload, err := loginTelegram(frontend)
	require.NoError(t, err)

	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	t.Setenv(clirun.EnvTelegramLogin, payload)
	root := newTestRootCmd()
	root.AddCommand(newAddTelegramCmd())
	root.SetArgs(append([]string{"add-telegram"}, args...))
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	if err := root.Execute(); err != nil {
		return fmt.Errorf("add-telegram: %w", err)
	}
	return nil
}

func newAddTelegramTestConfig(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	home := t.TempDir()
	cfg := &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}}
	s := testutil.NewTestStore(t)
	setTestDatabaseURL(t, s, cfg)
	return cfg, s
}

func TestAddTelegramSavesLoginAndSource(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	fake := stubTelegram(t, `{"session":"new"}`)

	require.NoError(t, runAddTelegram(t, cfg, "--api-id", "1001", "--no-default-identity"))

	assert.Equal(t, 1001, fake.loginOpts.APIID)
	assert.Equal(t, "hash", fake.loginOpts.APIHash)
	assert.NotNil(t, fake.loginOpts.Password)
	creds, err := telegramsync.LoadCredentials(cfg.TokensDir(), 42)
	require.NoError(t, err)
	assert.JSONEq(t, `{"session":"new"}`, string(creds.Session))
	source, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(t, err)
	assert.Equal(t, "Telegram Ada Example", source.DisplayName.String)
	assert.Empty(t, fake.loggedOut)
}

func TestAddTelegramRepeatLogsOutPreviousSession(t *testing.T) {
	cfg, s := newAddTelegramTestConfig(t)
	previous, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(t, err)
	require.NoError(t, telegramsync.SaveCredentials(cfg.TokensDir(), telegramsync.Credentials{
		UserID: 42, APIID: 1001, APIHash: "hash", Session: []byte(`{"session":"old"}`),
	}))
	fake := stubTelegram(t, `{"session":"new"}`)

	require.NoError(t, runAddTelegram(t, cfg, "--api-id", "1001", "--no-default-identity"))

	require.Len(t, fake.loggedOut, 1)
	assert.JSONEq(t, `{"session":"old"}`, string(fake.loggedOut[0]))
	creds, err := telegramsync.LoadCredentials(cfg.TokensDir(), 42)
	require.NoError(t, err)
	assert.JSONEq(t, `{"session":"new"}`, string(creds.Session))
	source, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(t, err)
	assert.Equal(t, previous.ID, source.ID)
}

func TestAddTelegramChecksDaemonBeforeLogin(t *testing.T) {
	cfg, _ := newAddTelegramTestConfig(t)
	fake := stubTelegram(t, `{}`)
	prev := checkTelegramDaemon
	t.Cleanup(func() { checkTelegramDaemon = prev })
	checkTelegramDaemon = func(context.Context) error { return errors.New("daemon down") }
	t.Setenv(envTelegramAPIHash, "hash")

	root := newTestRootCmd()
	root.AddCommand(newAddTelegramCmd())
	root.SetArgs([]string{"add-telegram", "--api-id", "1001"})
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	err := root.Execute()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "daemon down")
	assert.Zero(t, fake.loginOpts.APIID)
}

func TestAddTelegramRequiresAPIID(t *testing.T) {
	cfg, _ := newAddTelegramTestConfig(t)
	stubTelegram(t, `{}`)
	err := runAddTelegram(t, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--api-id")
}

func TestAddTelegramWarnsWhenHashComesFromStdin(t *testing.T) {
	t.Setenv(envTelegramAPIHash, "")
	readEnd, writeEnd, err := os.Pipe()
	require.NoError(t, err)
	_, err = writeEnd.WriteString("synthetic-hash\n")
	require.NoError(t, err)
	require.NoError(t, writeEnd.Close())
	originalStdin := os.Stdin
	os.Stdin = readEnd
	t.Cleanup(func() { os.Stdin = originalStdin; _ = readEnd.Close() })

	var stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetErr(&stderr)
	hash, err := readTelegramAPIHash(cmd)

	require.NoError(t, err)
	assert.Equal(t, "synthetic-hash", hash)
	assert.Contains(t, stderr.String(), envTelegramAPIHash)
}

func TestAddTelegramWarnsWhenPreviousCredentialsAreUnreadable(t *testing.T) {
	cfg, _ := newAddTelegramTestConfig(t)
	require.NoError(t, telegramsync.SaveCredentials(cfg.TokensDir(), telegramsync.Credentials{
		UserID: 42, APIID: 1001, APIHash: "hash", Session: []byte(`{"session":"old"}`),
	}))
	matches, err := filepath.Glob(filepath.Join(cfg.TokensDir(), "telegram_*.json"))
	require.NoError(t, err)
	require.Len(t, matches, 1)
	require.NoError(t, os.WriteFile(matches[0], []byte("{corrupt"), 0o600))

	fake := stubTelegram(t, `{"session":"new"}`)
	t.Setenv(envTelegramAPIHash, "hash")
	addTelegramAPIID = 1001
	frontend := &cobra.Command{}
	frontend.SetContext(t.Context())
	frontend.SetOut(io.Discard)
	frontend.SetErr(io.Discard)
	payload, err := loginTelegram(frontend)
	require.NoError(t, err)

	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	t.Setenv(clirun.EnvTelegramLogin, payload)
	var stderr bytes.Buffer
	root := newTestRootCmd()
	root.AddCommand(newAddTelegramCmd())
	root.SetArgs([]string{"add-telegram", "--api-id", "1001", "--no-default-identity"})
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	root.SetOut(io.Discard)
	root.SetErr(&stderr)

	require.NoError(t, root.Execute())
	assert.Empty(t, fake.loggedOut)
	assert.Contains(t, stderr.String(), "could not read the previous msgvault session")
}
