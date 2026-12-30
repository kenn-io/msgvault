package cmd

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/line/linetest"
)

func lineE2EFixture() linetest.Fixture {
	const owner = "u0000000000000000000000000000000a"
	const alice = "u0000000000000000000000000000000b"
	return linetest.Fixture{
		Users: []linetest.User{{MID: alice, Name: "Alice"}},
		Chats: []linetest.Chat{
			{MID: owner, Type: 100, Messages: []linetest.Message{{ID: "1", Millis: 1700000000000, Text: "note"}}},
			{MID: alice, Type: 0, Members: []string{alice}, Messages: []linetest.Message{
				{ID: "2", Millis: 1700000001000, Sender: alice, Text: "hello"},
				{ID: "3", Millis: 1700000002000, Text: "hi"},
				{ID: "4", Millis: 1700000003000, Sender: alice, Text: "how are you"},
			}},
		},
	}
}

func TestImportLineEndToEnd(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	fixture := linetest.Write(t, t.TempDir(), lineE2EFixture())
	stdout, stderr, err := f.run(t.Context(), "import-line", "--limit=3", fixture)
	require.NoError(err, stderr)
	assert.Contains(stdout, "Import paused at --limit.")
	assert.Contains(stdout, "Owner:            u0000000000000000000000000000000a (from the store's Keep Memo chat)")
	assert.Equal(3, f.count(t, "messages WHERE message_type = 'line'"))
	assert.Equal(1, f.count(t, "account_identities"), "the owner's default identity is recorded")
}

func TestImportLineRejectsClientFilesOnRemote(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	ctx := configureRemoteDaemonForTest(t, server.URL)
	command := newImportLineCmd(forwardImport)
	command.SetContext(ctx)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"backup"})
	err := command.Execute()
	require.ErrorContains(t, err, "run it on the daemon host with --local")
	assert.Zero(t, requests.Load())
}

func TestImportLineRejectsNegativeLimit(t *testing.T) {
	command := newImportLineCmd(forwardImport)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--limit=-1", "backup"})
	require.ErrorContains(t, command.Execute(), "--limit must be non-negative")
}
