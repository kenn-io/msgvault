package cmd

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImportRedditRefreshesCacheAfterPartialFailure(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	root := t.TempDir()
	require.NoError(os.WriteFile(filepath.Join(root, "comments.csv"), []byte("id,body,date,media,permalink\n"+
		"one,lantern comment,2026-05-24 03:19:35 UTC,https://example.com/media.png,/r/example/comments/a/lantern/one\n"+
		"one,retained duplicate,2026-05-24 03:19:35 UTC,https://example.com/media.png,\n"+
		"one,blank media cell,2026-05-24 03:19:35 UTC,   ,\n"), 0600))
	require.NoError(os.WriteFile(filepath.Join(root, "posts.csv"), []byte("id,title,date,url\n"+
		"a,lantern,2026-05-24 03:19:35 UTC,https://example.com/lantern\nb,\"unterminated\n"), 0600))
	require.NoError(os.WriteFile(filepath.Join(root, "votes.csv"), []byte("id,vote\none,up\n"), 0600))
	stdout, _, err := f.run(t.Context(), "import-reddit", "--me=fictional_owner", root)
	require.ErrorContains(err, "posts.csv")
	assert.Contains(stdout, "Unsupported: votes.csv")
	assert.Regexp(`(?m)^comments\.csv: 3 rows, 1 added, 2 already archived[^\n]*; 2 missing media references$`, stdout)
	assert.Regexp(`(?m)^posts\.csv:[^\n]*; 0 missing media references$`, stdout)
	f.assertBuilds(t, 2)
}

func TestImportRedditRejectsClientFilesOnRemote(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	command := newImportRedditCmd(forwardImport)
	command.SetContext(configureRemoteDaemonForTest(t, server.URL))
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"export"})
	require.ErrorContains(command.Execute(), "run it on the daemon host with --local")
	assert.Zero(requests.Load())
}

func TestImportRedditPreflightFailureOmitsTotalLine(t *testing.T) {
	f := newDaemonImportFixture(t)
	stdout, _, err := f.run(t.Context(), "import-reddit", "--me=fictional_owner", t.TempDir())
	require.ErrorContains(t, err, "recognized")
	assert.NotContains(t, stdout, "Total:")
}
