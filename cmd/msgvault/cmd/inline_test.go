package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

func TestAddInlineContinuesWhenDisplayNameConflictsWithSelector(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	// Only the external CLI read contract is synthetic. Registration, config,
	// identity setup, and retry all use their production paths.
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
	for _, selectorKind := range []string{"identifier", "alias"} {
		t.Run(selectorKind, func(t *testing.T) {
			assertions := assert.New(t)
			requires := require.New(t)
			t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
			cfg := config.NewDefaultConfig()
			cfg.HomeDir = t.TempDir()
			cfg.Data.DataDir = cfg.HomeDir
			requires.NoError(os.WriteFile(cfg.ConfigFilePath(), nil, 0600))
			st, err := store.Open(cfg.DatabaseDSN())
			requires.NoError(err)
			t.Cleanup(func() { assertions.NoError(st.Close()) })
			requires.NoError(st.InitSchema())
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
				cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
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
