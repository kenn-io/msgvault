package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/inline"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// writeFakeInlineCLI returns an executable for an account without chats.
func writeFakeInlineCLI(t *testing.T) string {
	t.Helper()
	executable := filepath.Join(t.TempDir(), "inline")
	require.NoError(t, os.WriteFile(executable, []byte(`#!/bin/sh
case "$*" in
  "--version") printf '%s' 'inline 0.7.16' ;;
  "doctor --json --compact") printf '%s' '{"config":{"apiBaseUrl":"https://api.inline.chat/v1","realtimeUrl":"wss://api.inline.chat/realtime"}}' ;;
  "auth me --json --compact") printf '%s' '{"id":42,"first_name":"Example","last_name":"User"}' ;;
  "chats list --include-subthreads --json --compact") printf '%s' '{"chats":[],"dialogs":[],"spaces":[],"users":[],"messages":[],"folders":[]}' ;;
  *) exit 9 ;;
esac
`), 0700))
	return executable
}

func TestInlineCommandsFindConfiguredExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	executable := writeFakeInlineCLI(t)
	dir, name := filepath.Split(executable)
	account := inline.Account{UserID: 42, Origin: inline.ProductionOrigin}.Identifier()
	for _, tt := range []struct {
		name, path   string
		fromPATH     bool
		anyDirectory bool
	}{
		{name: "relative to the caller", path: "./" + name},
		{name: "absolute", path: executable, anyDirectory: true},
		{name: "default from PATH", path: "", fromPATH: true, anyDirectory: true},
		{name: "name from PATH", path: name, fromPATH: true, anyDirectory: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.fromPATH {
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			cfg, st := newAddTelegramTestConfig(t)
			cfg.Inline.Accounts = []config.InlineAccount{{Identifier: account, Transport: "cli", CLIPath: tt.path}}
			_, err := st.GetOrCreateSource(sourceTypeInline, account)
			require.NoError(t, err)
			adapter := &storeAPIAdapter{store: st, config: cfg, logger: testDiscardLogger()}
			for _, args := range [][]string{{"add-inline", "--transport=cli", "--cli-path=" + tt.path}, {"sync-inline", "--probe"}, {"sync-inline"}, {"backfill-inline-media"}} {
				var events chatSyncEvents
				require.NoError(t, adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: args, Cwd: dir}, events.emit), events.stderr.String())
				if args[0] == "add-inline" {
					saved, err := savedRequestConfig(cfg)
					require.NoError(t, err)
					require.Len(t, saved.Inline.Accounts, 1)
					assert.Equal(t, tt.path, saved.Inline.Accounts[0].CLIPath)
				}
				err := adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: args, Cwd: t.TempDir()}, nil)
				assert.Equal(t, tt.anyDirectory, err == nil, "from another directory: %v", err)
			}
		})
	}
}

func TestAddInlineContinuesWhenDisplayNameConflictsWithSelector(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	// Only the external CLI read contract is synthetic. Registration, config,
	// identity setup, and retry all use their production paths.
	executable := writeFakeInlineCLI(t)
	for _, selectorKind := range []string{"identifier", "alias"} {
		t.Run(selectorKind, func(t *testing.T) {
			assertions := assert.New(t)
			requires := require.New(t)

			cfg := config.NewDefaultConfig()
			cfg.HomeDir = t.TempDir()
			cfg.Data.DataDir = cfg.HomeDir
			requires.NoError(os.WriteFile(cfg.ConfigFilePath(), nil, 0600))
			st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			identifier := "InLiNe"
			if selectorKind == "alias" {
				identifier = "reader@example.test"
			}
			other, err := st.GetOrCreateSource(sourceTypeGmail, identifier)
			requires.NoError(err)
			if selectorKind == "alias" {
				alias := "iNlInE"
				_, err = st.UpdateSourceSettingsContext(t.Context(), other.ID, store.SourceSettingsUpdate{Alias: &alias})
				requires.NoError(err)
			}

			for range 2 {
				cmd := newAddInlineCmd()
				cmd.SetContext(testSourceContext(testInvocationContext(t.Context(), cfg, invocationOptions{}), t))
				var output bytes.Buffer
				cmd.SetOut(&output)
				cmd.SetErr(&output)
				cmd.SetArgs([]string{"--transport", "cli", "--cli-path", executable})
				requires.NoError(cmd.Execute())
				assertions.Contains(output.String(), "Added Inline account api.inline.chat:user:42")
			}
			source, err := st.GetSourceByTypeAndIdentifier(t.Context(), sourceTypeInline, "api.inline.chat:user:42")
			requires.NoError(err)
			assertions.False(source.DisplayName.Valid)
			identities, err := st.ListAccountIdentities(source.ID)
			requires.NoError(err)
			requires.Len(identities, 1, "registration must complete identity setup and retry without duplicates")
			assertions.Equal("api.inline.chat:user:42", identities[0].Address)
		})
	}
}

func TestInlineCLISetupUsesDaemonExecutable(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
		assert.Equal(t, []string{"add-inline", "--chat-id=123", "--cli-path=/opt/example/inline", "--transport=cli"}, req.Args)
	}, `{"type":"stdout","data":"Inline configured\n"}`, `{"type":"complete"}`)
	ctx := configureRemoteDaemonForTest(t, server.URL)
	cmd := newAddInlineCmd()
	cmd.SetContext(ctx)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--transport", "cli", "--cli-path", "/opt/example/inline", "--chat-id", "123"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, 1, int(requests.Load()))
	assert.Equal(t, "Inline configured\n", out.String())
}

func TestInlineSyncCommandsRouteToDaemon(t *testing.T) {
	for _, backfill := range []bool{false, true} {
		name := "sync-inline"
		if backfill {
			name = "backfill-inline-media"
		}
		for _, flag := range []string{"", "--build-cache", "--no-build-cache", "--build-cache=false", "--no-build-cache=false"} {
			t.Run(name+flag, func(t *testing.T) {
				want := []string{name}
				args := []string{"api.inline.chat:user:42"}
				if flag != "" {
					want = append(want, flag)
					args = append(args, flag)
				}
				want = append(want, args[0])
				server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
					assert.Equal(t, want, req.Args)
				}, `{"type":"complete"}`)
				cmd := newInlineReadCommand(backfill, nil)
				cmd.SetContext(configureRemoteDaemonForTest(t, server.URL))
				cmd.SetArgs(args)
				require.NoError(t, cmd.Execute())
				assert.Equal(t, 1, int(requests.Load()))
			})
		}
		t.Run(name+" conflicting cache flags", func(t *testing.T) {
			server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
			cmd := newInlineReadCommand(backfill, nil)
			cmd.SetContext(configureRemoteDaemonForTest(t, server.URL))
			cmd.SetArgs([]string{"--build-cache", "--no-build-cache"})
			require.ErrorContains(t, cmd.Execute(), "[build-cache no-build-cache]")
			assert.Zero(t, requests.Load())
		})
	}
}
