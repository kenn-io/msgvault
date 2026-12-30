package cmd

import (
	"io"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
			command := newImportWeechatCmd(forwardImport)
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
	command := newImportWeechatCmd(forwardImport)
	command.SetContext(ctx)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"logs", "--me", "alex", "--timezone", "UTC"})
	require.ErrorContains(t, command.Execute(), "run it on the daemon host with --local")
	assert.Zero(t, requests.Load())
}

func TestImportWeechatEndToEnd(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	logs := t.TempDir()
	testutil.WriteFile(t, logs, "irc.example.#chat.weechatlog", []byte(
		"2024-07-15 12:00:00\t-->\talex (alex@host.example) has joined #chat\n"+
			"2024-07-15 12:00:01\t@alex\thello\n"+
			"2024-07-15 12:00:02\tblake\thi alex\n"))
	stdout, stderr, err := f.run(t.Context(), "import", "weechat", "--me=alex", "--settled", "--timezone=Europe/Berlin", logs)
	require.NoError(err, stderr)
	assert.Contains(stdout, "WeeChat IRC import: 1 logs on 1 networks")
	assert.Contains(stdout, "Messages: 2 added, 0 already archived")
	assert.Contains(stdout, "1 joins, parts and notices, 0 malformed lines")
	assert.NotContains(stdout, "Deferred:")

	assert.Equal(1, f.count(t, "messages WHERE message_type = 'irc' AND is_from_me"))
	var sent time.Time
	require.NoError(f.store.DB().QueryRowContext(t.Context(), "SELECT sent_at FROM messages WHERE is_from_me").Scan(&sent))
	assert.Equal("2024-07-15T10:00:01Z", sent.UTC().Format(time.RFC3339))
}

func TestImportWeechatReportsDeferredMessages(t *testing.T) {
	assert := assert.New(t)
	f := newDaemonImportFixture(t)
	logs := t.TempDir()
	testutil.WriteFile(t, logs, "irc.example.#chat.weechatlog", []byte("2024-07-15 12:00:01\t@alex\tonly line\n"))
	stdout, stderr, err := f.run(t.Context(), "import", "weechat", "--me=alex", "--timezone=UTC", logs)
	require.NoError(t, err, stderr)
	assert.Contains(stdout, "Messages: 0 added, 0 already archived")
	assert.Contains(stdout, "Deferred: 1")
	assert.Contains(stdout, "--settled")
}
