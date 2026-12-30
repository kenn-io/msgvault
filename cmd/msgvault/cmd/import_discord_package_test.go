package cmd

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportDiscordPackageEndToEnd(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	root := t.TempDir()
	require.NoError(os.CopyFS(root, os.DirFS("../../../internal/discord/testdata/package-csv")))
	require.NoError(os.Mkdir(filepath.Join(root, "messages/renamed"), 0o700))
	stdout, stderr, err := f.run(t.Context(), "import-discord-package", root)
	require.NoError(err, stderr)
	assert.Contains(stdout, "Coverage: exporting account's sent messages only")
	assert.Contains(stdout, "Channels: 1 imported, 1 skipped")
	lines := strings.Split(stdout, "\n")
	assert.Contains(lines, "Messages: 5 processed, 5 added, 0 updated, 0 skipped")
	assert.Contains(lines, "Attachments: 1 links without local media, 0 unsupported links")
}

func TestImportDiscordPackageRejectsRemoteClientFiles(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	ctx := configureRemoteDaemonForTest(t, server.URL)
	command := newImportDiscordPackageCmd(forwardImport)
	command.SetContext(ctx)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"package"})
	require.ErrorContains(t, command.Execute(), "run it on the daemon host with --local")
	assert.Zero(t, requests.Load())
}

func TestImportDiscordPackagePartialFailureReport(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newDaemonImportFixture(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "account/user.json", []byte(`{"id":"100000000000000001"}`))
	testutil.WriteFile(t, root, "messages/200000000000000001/messages.json", []byte(`[{"ID":"1","Contents":"persisted before failure"},{"ID":"2","Contents":"invalid attachment shape","Attachments":[]},{"Contents":"missing ID"},{"ID":"3"},{"ID":"4","Attachments":"file:///unsupported"},broken]`))
	stdout, _, err := f.run(t.Context(), "import-discord-package", root)
	require.Error(err)
	assert.Contains(stdout, "1 added")
	lines := strings.Split(stdout, "\n")
	assert.Contains(lines, "Skipped invalid message: 1")
	assert.Contains(lines, "Skipped missing ID: 1")
	assert.Contains(lines, "Skipped empty message: 1")
	assert.Contains(lines, "Skipped unsupported attachment: 1")
	f.assertBuilds(t, 1)
}
