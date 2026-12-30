package cmd

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportXRefreshesCacheAfterPartialFailure(t *testing.T) {
	testutil.SkipIfPostgres(t, "reads the analytics cache of a SQLite archive")
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	root := t.TempDir()
	body := `window.YTD.direct_messages.part0 = [{"dmConversation":{"conversationId":"1-2","messages":[{"messageCreate":{"id":"1","senderId":"1","createdAt":"2020-01-02T03:04:05.000Z","text":"committed"}}, invalid]}}]`
	require.NoError(os.WriteFile(filepath.Join(root, "direct-messages.js"), []byte(body), 0600))
	stdout, _, err := f.run(t.Context(), "import-x", root)
	require.ErrorContains(err, "--me")
	assert.NotContains(stdout, "X DM import:")
	assert.NotContains(stdout, "Re-run to safely retry")
	_, _, err = f.run(t.Context(), "import-x", "--me=1", root)
	require.Error(err)
	f.assertBuilds(t, 1)

	f.publishCache(t)
	archive, err := store.Open(f.cfg.DatabaseDSN())
	require.NoError(err)
	t.Cleanup(func() { assert.NoError(archive.Close()) })
	engine, err := analytics.Open(t.Context(), f.cfg.AnalyticsDir(), "", archive.DB())
	require.NoError(err)
	t.Cleanup(func() { assert.NoError(engine.Close()) })
	conversations, err := engine.ListConversations(t.Context(), query.TextFilter{})
	require.NoError(err)
	assert.Len(conversations, 1)
	hits, err := engine.TextSearch(t.Context(), "committed", nil, 10, 0)
	require.NoError(err)
	assert.Len(hits, 1)
}
func TestImportXRejectsClientFilesOnRemote(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	ctx := configureRemoteDaemonForTest(t, server.URL)
	cmd := newImportXCmd(forwardImport)
	cmd.SetContext(ctx)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"export"})
	require.ErrorContains(t, cmd.Execute(), "run it on the daemon host with --local")
	assert.Zero(t, requests.Load())
}
