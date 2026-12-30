package cmd

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportGoogleChatRejectsClientFilesOnRemote(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	command := newImportGoogleChatCmd(forwardImport)
	command.SetContext(configureRemoteDaemonForTest(t, server.URL))
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--me", "owner@example.com", "part-a", "part-b"})
	require.ErrorContains(t, command.Execute(), "run it on the daemon host with --local")
	assert.Zero(t, requests.Load())
}

func TestImportGoogleChatRequiresOwner(t *testing.T) {
	command := newImportGoogleChatCmd(forwardImport)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"part-a"})
	require.ErrorContains(t, command.Execute(), "--me")
}

func TestImportGoogleChatRefreshesCacheAfterPartialFailure(t *testing.T) {
	require := require.New(t)
	f := newDaemonImportFixture(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "Groups/DM a/messages.json", []byte(`{"messages":[{"message_id":"a/topic/one","creator":{"email":"owner@example.com"},"text":"committed synthetic text","reactions":[{"emoji":{"unicode":"👍"},"reactor_emails":["peer@example.com"]}],"created_date":"Monday, January 18, 2021 at 1:27:33 PM UTC"}]}`))
	testutil.WriteFile(t, root, "Groups/Space b/messages.json", []byte(`{"messages":[`))
	stdout, _, err := f.run(t.Context(), "import", "google-chat", "--me=owner@example.com", root)
	require.ErrorContains(err, "JSON")
	assert.Contains(t, stdout, "Reactions: 1 supplied")
	f.assertBuilds(t, 1)
}
