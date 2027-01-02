package cmd

import (
	"encoding/json/v2"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/tiktokexport"
)

func TestImportTikTokRejectsRemoteClientFiles(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	ctx := configureRemoteDaemonForTest(t, server.URL)
	command := newImportTikTokCmd(forwardImport)
	command.SetContext(ctx)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"example-account", "export.zip"})
	require.ErrorContains(t, command.Execute(), "run it on the daemon host with --local")
	assert.Zero(t, requests.Load())
}

func TestImportTikTokEndToEnd(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	stdout, stderr, err := f.run(t.Context(), "import-tiktok", "--json", "example-account", "../../../internal/tiktokexport/testdata/json")
	require.NoError(err, stderr)
	var summary tiktokexport.Summary
	require.NoError(json.Unmarshal([]byte(stdout), &summary), "JSON imports must not print cache progress")
	assert.Equal(int64(4), summary.MessagesAdded)
	assert.Contains(stderr, "1 unknown")
}
