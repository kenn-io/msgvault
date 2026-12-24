package cmd

import (
	"bytes"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportInstagramRejectsClientFilesOnRemote(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	command := newImportInstagramCmd()
	command.SetContext(configureRemoteDaemonForTest(t, server.URL))
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--account", "orbit.example", "--self-name", "Nova Example", "/fictional/export"})
	require.ErrorContains(t, command.Execute(), "run it on the daemon host with --local")
	assert.Zero(t, requests.Load())
}

func TestImportInstagramRequiresAccountAndSelfName(t *testing.T) {
	command := newImportInstagramCmd()
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"./export"})
	require.ErrorContains(t, command.Execute(), "--account and --self-name are required")
}

func TestImportInstagramEndToEndAndFailedMessageFiles(t *testing.T) {
	useRealCacheRebuild(t)
	assert := assert.New(t)
	require := require.New(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Data.DataDir = t.TempDir()

	root := t.TempDir()
	require.NoError(os.CopyFS(root, os.DirFS(filepath.Join("..", "..", "..", "internal", "fbmessenger", "testdata", "instagram"))))
	circleDir := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "circle_202")
	require.NoError(os.WriteFile(filepath.Join(circleDir, "message_2.json"), []byte(`{"messages":[`), 0600))
	require.NoError(os.WriteFile(filepath.Join(circleDir, "message_final.json"), []byte(`{"messages":[]}`), 0600))

	command := &cobra.Command{Use: "instagram"}
	command.SetContext(withStoreResolverConfig(t, cfg))
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(io.Discard)
	require.NoError(runImportInstagram(command, root, instagramCLIOptions{Account: "@Orbit.Example", SelfName: "Nova Example"}))

	text := output.String()
	assert.Contains(text, "Instagram: 2 threads processed (0 skipped)")
	assert.Contains(text, "Unsupported files skipped: 1. Failed message files: 1.")
	assert.Contains(text, "your_instagram_activity/messages/inbox/circle_202/message_2.json")
	assert.Contains(text, "corrupt json")
	assert.Contains(text, "Incomplete coverage")

	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	source, err := st.GetSourceByIdentifier(t.Context(), "orbit.example")
	require.NoError(err)
	assert.Equal("instagram_export", source.SourceType)

	db, err := sql.Open("duckdb", "")
	require.NoError(err)
	t.Cleanup(func() { require.NoError(db.Close()) })
	var n int
	require.NoError(db.QueryRowContext(t.Context(), `SELECT count(*) FROM read_parquet(?,hive_partitioning=true)`,
		filepath.Join(cfg.AnalyticsDir(), "messages", "**", "*.parquet")).Scan(&n))
	assert.Equal(6, n)
}
