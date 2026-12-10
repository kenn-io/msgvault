package cmd

import (
	"bytes"
	"io"
	"path/filepath"
	"testing"
	_ "time/tzdata"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportWeechatValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"missing directory", []string{"--me", "alex"}, "accepts 1 arg(s)"},
		{"missing --me", []string{"logs"}, `required flag(s) "me" not set`},
		{"unknown time zone", []string{"logs", "--me", "alex", "--timezone", "Example/Nowhere"}, "--timezone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := newImportWeechatCmd()
			command.SetOut(io.Discard)
			command.SetErr(io.Discard)
			command.SetArgs(tc.args)
			require.ErrorContains(t, command.ExecuteContext(t.Context()), tc.want)
		})
	}
}

func TestImportWeechatRejectsRemoteClientFiles(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	ctx := configureRemoteDaemonForTest(t, server.URL)
	command := newImportWeechatCmd()
	command.SetContext(ctx)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"logs", "--me", "alex", "--timezone", "UTC"})
	require.ErrorContains(t, command.Execute(), "run it on the daemon host with --local")
	assert.Zero(t, requests.Load())
}

func TestImportWeechatEndToEnd(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
	assert := assert.New(t)
	require := require.New(t)
	markDaemonCLISubprocessForTest(t)
	ensureHelpLayout(rootCmd)
	command, rest, err := rootCmd.Find([]string{"import", "weechat"})
	require.NoError(err)
	require.Empty(rest)
	require.Equal("msgvault import weechat", command.CommandPath())
	homeFlag := rootCmd.PersistentFlags().Lookup("home")
	previousHome, previousChanged := homeFlag.Value.String(), homeFlag.Changed
	prevOut, prevErr := rootCmd.OutOrStdout(), rootCmd.ErrOrStderr()
	t.Cleanup(func() {
		command.Flags().VisitAll(func(flag *pflag.Flag) {
			if list, ok := flag.Value.(pflag.SliceValue); ok {
				require.NoError(list.Replace(nil))
			} else {
				require.NoError(flag.Value.Set(flag.DefValue))
			}
			flag.Changed = false
		})
		require.NoError(homeFlag.Value.Set(previousHome))
		homeFlag.Changed = previousChanged
		rootCmd.SetOut(prevOut)
		rootCmd.SetErr(prevErr)
		rootCmd.SetArgs(nil)
	})
	home := t.TempDir()
	logs := t.TempDir()
	testutil.WriteFile(t, logs, "irc.example.#chat.weechatlog", []byte(
		"2024-07-15 12:00:00\t-->\talex (alex@host.example) has joined #chat\n"+
			"2024-07-15 12:00:01\t@alex\thello\n"+
			"2024-07-15 12:00:02\tblake\thi alex\n"))
	var stdout, stderr bytes.Buffer
	rootCmd.SetOut(&stdout)
	rootCmd.SetErr(&stderr)
	rootCmd.SetArgs([]string{"--home", home, "import", "weechat", logs, "--me", "alex", "--timezone", "Europe/Berlin", "--settled"})
	require.NoError(executeRootContext(t.Context(), rootCmd), stderr.String())
	assert.Contains(stdout.String(), "WeeChat IRC import: 1 logs on 1 networks")
	assert.Contains(stdout.String(), "Messages: 2 added, 0 already archived")
	assert.Contains(stdout.String(), "1 joins, parts and notices, 0 malformed lines")
	assert.NotContains(stdout.String(), "Deferred:")

	st, err := store.Open(filepath.Join(home, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	var fromMe int
	var sent string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM messages WHERE message_type = 'irc' AND is_from_me").Scan(&fromMe))
	assert.Equal(1, fromMe)
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT strftime('%Y-%m-%dT%H:%M:%SZ', sent_at) FROM messages WHERE is_from_me").Scan(&sent))
	assert.Equal("2024-07-15T10:00:01Z", sent)
}

func TestImportWeechatReportsDeferredMessages(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
	assert := assert.New(t)
	require := require.New(t)
	markDaemonCLISubprocessForTest(t)
	ensureHelpLayout(rootCmd)
	home := t.TempDir()
	logs := t.TempDir()
	testutil.WriteFile(t, logs, "irc.example.#chat.weechatlog", []byte("2024-07-15 12:00:01\t@alex\tonly line\n"))
	var stdout, stderr bytes.Buffer
	rootCmd.SetOut(&stdout)
	rootCmd.SetErr(&stderr)
	rootCmd.SetArgs([]string{"--home", home, "import", "weechat", logs, "--me", "alex", "--timezone", "UTC"})
	require.NoError(executeRootContext(t.Context(), rootCmd), stderr.String())
	assert.Contains(stdout.String(), "Messages: 0 added, 0 already archived")
	assert.Contains(stdout.String(), "Deferred: 1")
	assert.Contains(stdout.String(), "--settled")
}
