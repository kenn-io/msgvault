package cmd

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImportInstagramRejectsClientFilesOnRemote(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	command := newImportInstagramCmd(forwardImport)
	command.SetContext(configureRemoteDaemonForTest(t, server.URL))
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--account", "orbit.example", "--self-name", "Nova Example", "/fictional/export"})
	require.ErrorContains(t, command.Execute(), "run it on the daemon host with --local")
	assert.Zero(t, requests.Load())
}

func TestImportInstagramRequiresAccountAndSelfName(t *testing.T) {
	command := newImportInstagramCmd(forwardImport)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"./export"})
	require.ErrorContains(t, command.Execute(), "--account and --self-name are required")
}

func TestImportInstagramEndToEndAndFailedMessageFiles(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)

	root := t.TempDir()
	require.NoError(os.CopyFS(root, os.DirFS(filepath.Join("..", "..", "..", "internal", "fbmessenger", "testdata", "instagram"))))
	circleDir := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "circle_202")
	require.NoError(os.WriteFile(filepath.Join(circleDir, "message_2.json"), []byte(`{"messages":[`), 0600))
	require.NoError(os.WriteFile(filepath.Join(circleDir, "message_final.json"), []byte(`{"messages":[]}`), 0600))

	text, stderr, err := f.run(t.Context(), "import", "instagram", "--account=@Orbit.Example", "--self-name=Nova Example", root)
	require.NoError(err, stderr)
	assert.Contains(text, "Instagram: 2 threads processed (0 skipped)")
	assert.Contains(text, "Unsupported files skipped: 1. Failed message files: 1.")
	assert.Contains(text, "your_instagram_activity/messages/inbox/circle_202/message_2.json")
	assert.Contains(text, "corrupt json")
	assert.Contains(text, "Incomplete coverage")

	f.source(t, "instagram_export", "orbit.example")
	f.assertBuilds(t, 6)
}
