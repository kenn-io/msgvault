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
	"go.kenn.io/kit/atomicfile"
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
	logOutErr  error
	deps       addTelegramDeps
}

func newFakeTelegram(newSession string) *fakeTelegram {
	fake := &fakeTelegram{newSession: newSession}
	fake.deps = addTelegramDeps{
		login: func(_ context.Context, opts telegramsync.LoginOptions) (telegramsync.Credentials, *tg.User, error) {
			fake.loginOpts = opts
			creds := telegramsync.Credentials{UserID: 42, APIID: opts.APIID, APIHash: opts.APIHash, Session: []byte(fake.newSession)}
			return creds, &tg.User{ID: 42, FirstName: "Ada", LastName: "Example"}, nil
		},
		logOut: func(_ context.Context, creds telegramsync.Credentials, _ string) error {
			fake.loggedOut = append(fake.loggedOut, append([]byte(nil), creds.Session...))
			return fake.logOutErr
		},
		checkDaemon:            func(context.Context) error { return nil },
		saveCredentials:        telegramsync.SaveCredentials,
		savePendingCredentials: telegramsync.SavePendingCredentials,
	}
	return fake
}

func makeTelegramHandoff(t *testing.T, fake *fakeTelegram) string {
	t.Helper()
	t.Setenv(envTelegramAPIHash, "hash")
	frontend := &cobra.Command{}
	frontend.SetContext(t.Context())
	frontend.SetOut(io.Discard)
	frontend.SetErr(io.Discard)
	payload, err := loginTelegram(frontend, 1001, fake.deps.login)
	require.NoError(t, err)
	return payload
}

func runAddTelegramWithPayload(t *testing.T, cfg *config.Config, deps addTelegramDeps, payload string, stderr io.Writer, args ...string) error {
	t.Helper()
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	t.Setenv(clirun.EnvTelegramLogin, payload)
	root := newTestRootCmd()
	root.AddCommand(newAddTelegramCmdWithDeps(deps))
	root.SetArgs(append([]string{"add-telegram"}, args...))
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	root.SetOut(io.Discard)
	if stderr == nil {
		stderr = io.Discard
	}
	root.SetErr(stderr)
	if err := root.Execute(); err != nil {
		return fmt.Errorf("add-telegram: %w", err)
	}
	return nil
}

func runAddTelegram(t *testing.T, cfg *config.Config, fake *fakeTelegram, args ...string) error {
	t.Helper()
	payload := makeTelegramHandoff(t, fake)
	return runAddTelegramWithPayload(t, cfg, fake.deps, payload, io.Discard, args...)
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
	fake := newFakeTelegram(`{"session":"new"}`)

	require.NoError(t, runAddTelegram(t, cfg, fake, "--api-id", "1001", "--no-default-identity"))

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
	fake := newFakeTelegram(`{"session":"new"}`)

	require.NoError(t, runAddTelegram(t, cfg, fake, "--api-id", "1001", "--no-default-identity"))

	require.Len(t, fake.loggedOut, 1)
	assert.JSONEq(t, `{"session":"old"}`, string(fake.loggedOut[0]))
	creds, err := telegramsync.LoadCredentials(cfg.TokensDir(), 42)
	require.NoError(t, err)
	assert.JSONEq(t, `{"session":"new"}`, string(creds.Session))
	_, hasPending, err := telegramsync.LoadPendingCredentials(cfg.TokensDir(), 42)
	require.NoError(t, err)
	assert.False(t, hasPending)
	source, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(t, err)
	assert.Equal(t, previous.ID, source.ID)
}

func TestAddTelegramPreservesPublishedSessionOnSaveErrPublished(t *testing.T) {
	cfg, _ := newAddTelegramTestConfig(t)
	fake := newFakeTelegram(`{"session":"published"}`)
	fake.deps.saveCredentials = func(dir string, creds telegramsync.Credentials) error {
		require.NoError(t, telegramsync.SaveCredentials(dir, creds))
		return fmt.Errorf("sync dir: %w", atomicfile.ErrPublished)
	}

	err := runAddTelegram(t, cfg, fake, "--api-id", "1001", "--no-default-identity")
	require.Error(t, err)
	assert.Empty(t, fake.loggedOut, "published session on disk must not be logged out")
	creds, loadErr := telegramsync.LoadCredentials(cfg.TokensDir(), 42)
	require.NoError(t, loadErr)
	assert.JSONEq(t, `{"session":"published"}`, string(creds.Session))
}

func TestAddTelegramKeepsExistingLoginAndStagesPendingWhenLogoutFails(t *testing.T) {
	cfg, _ := newAddTelegramTestConfig(t)
	require.NoError(t, telegramsync.SaveCredentials(cfg.TokensDir(), telegramsync.Credentials{
		UserID: 42, APIID: 1001, APIHash: "hash", Session: []byte(`{"session":"old"}`),
	}))
	fake := newFakeTelegram(`{"session":"new"}`)
	fake.logOutErr = errors.New("network down")

	err := runAddTelegram(t, cfg, fake, "--api-id", "1001", "--no-default-identity")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "existing login unchanged")
	require.Len(t, fake.loggedOut, 1)
	assert.JSONEq(t, `{"session":"old"}`, string(fake.loggedOut[0]))

	active, err := telegramsync.LoadCredentials(cfg.TokensDir(), 42)
	require.NoError(t, err)
	assert.JSONEq(t, `{"session":"old"}`, string(active.Session))

	pending, ok, err := telegramsync.LoadPendingCredentials(cfg.TokensDir(), 42)
	require.NoError(t, err)
	require.True(t, ok)
	assert.JSONEq(t, `{"session":"new"}`, string(pending.Session))
}

func TestAddTelegramStopsReplacementWhenPendingLogoutFails(t *testing.T) {
	cfg, _ := newAddTelegramTestConfig(t)
	require.NoError(t, telegramsync.SaveCredentials(cfg.TokensDir(), telegramsync.Credentials{
		UserID: 42, APIID: 1001, APIHash: "hash", Session: []byte(`{"session":"old"}`),
	}))

	// First failed replacement: logout of "old" fails, leaving "pending1" staged.
	first := newFakeTelegram(`{"session":"pending1"}`)
	first.logOutErr = errors.New("network down")
	err := runAddTelegram(t, cfg, first, "--api-id", "1001", "--no-default-identity")
	require.Error(t, err)

	// Second failed replacement: logout of "pending1" fails, so replacement must stop
	// without overwriting "pending1" (and log out the unsaved "pending2").
	second := newFakeTelegram(`{"session":"pending2"}`)
	second.deps.logOut = func(_ context.Context, creds telegramsync.Credentials, _ string) error {
		second.loggedOut = append(second.loggedOut, append([]byte(nil), creds.Session...))
		if string(creds.Session) == `{"session":"pending1"}` {
			return errors.New("still unreachable")
		}
		return nil
	}
	err = runAddTelegram(t, cfg, second, "--api-id", "1001", "--no-default-identity")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "prior unfinished Telegram session")
	require.Len(t, second.loggedOut, 2)
	assert.JSONEq(t, `{"session":"pending1"}`, string(second.loggedOut[0]))
	assert.JSONEq(t, `{"session":"pending2"}`, string(second.loggedOut[1]))

	// Both active "old" and staged "pending1" remain preserved on disk.
	active, err := telegramsync.LoadCredentials(cfg.TokensDir(), 42)
	require.NoError(t, err)
	assert.JSONEq(t, `{"session":"old"}`, string(active.Session))
	pending, ok, err := telegramsync.LoadPendingCredentials(cfg.TokensDir(), 42)
	require.NoError(t, err)
	require.True(t, ok)
	assert.JSONEq(t, `{"session":"pending1"}`, string(pending.Session))
}

func TestAddTelegramSameHandoffDeliveryIsIdempotent(t *testing.T) {
	cfg, _ := newAddTelegramTestConfig(t)
	fake := newFakeTelegram(`{"session":"same"}`)
	payload := makeTelegramHandoff(t, fake)

	require.NoError(t, runAddTelegramWithPayload(t, cfg, fake.deps, payload, io.Discard, "--api-id", "1001", "--no-default-identity"))
	require.NoError(t, runAddTelegramWithPayload(t, cfg, fake.deps, payload, io.Discard, "--api-id", "1001", "--no-default-identity"))

	assert.Empty(t, fake.loggedOut, "replaying the same handoff must not log out the active session")
	creds, err := telegramsync.LoadCredentials(cfg.TokensDir(), 42)
	require.NoError(t, err)
	assert.JSONEq(t, `{"session":"same"}`, string(creds.Session))
}

func TestAddTelegramReplayPreservesUnrelatedPendingSession(t *testing.T) {
	cfg, _ := newAddTelegramTestConfig(t)
	first := newFakeTelegram(`{"session":"accepted"}`)
	acceptedPayload := makeTelegramHandoff(t, first)
	require.NoError(t, runAddTelegramWithPayload(t, cfg, first.deps, acceptedPayload, io.Discard, "--api-id", "1001", "--no-default-identity"))

	// A failed replacement stages a different pending session while leaving "accepted" active.
	replacement := newFakeTelegram(`{"session":"pending-replacement"}`)
	replacement.logOutErr = errors.New("network down")
	require.Error(t, runAddTelegram(t, cfg, replacement, "--api-id", "1001", "--no-default-identity"))

	// Replaying the accepted handoff must not delete the unrelated pending replacement file.
	require.NoError(t, runAddTelegramWithPayload(t, cfg, first.deps, acceptedPayload, io.Discard, "--api-id", "1001", "--no-default-identity"))
	assert.Empty(t, first.loggedOut)
	pending, ok, err := telegramsync.LoadPendingCredentials(cfg.TokensDir(), 42)
	require.NoError(t, err)
	require.True(t, ok, "unrelated pending replacement session must remain on disk for retry or removal")
	assert.JSONEq(t, `{"session":"pending-replacement"}`, string(pending.Session))
}

func TestAddTelegramChecksDaemonBeforeLogin(t *testing.T) {
	cfg, _ := newAddTelegramTestConfig(t)
	fake := newFakeTelegram(`{}`)
	fake.deps.checkDaemon = func(context.Context) error { return errors.New("daemon down") }
	t.Setenv(envTelegramAPIHash, "hash")

	root := newTestRootCmd()
	root.AddCommand(newAddTelegramCmdWithDeps(fake.deps))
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
	fake := newFakeTelegram(`{}`)
	err := runAddTelegram(t, cfg, fake)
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

	fake := newFakeTelegram(`{"session":"new"}`)
	payload := makeTelegramHandoff(t, fake)
	var stderr bytes.Buffer
	require.NoError(t, runAddTelegramWithPayload(t, cfg, fake.deps, payload, &stderr, "--api-id", "1001", "--no-default-identity"))
	assert.Empty(t, fake.loggedOut)
	assert.Contains(t, stderr.String(), "could not read the previous msgvault session")
}
