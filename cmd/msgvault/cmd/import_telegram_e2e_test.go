package cmd

import (
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportTelegramEndToEnd(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	stdout, stderr, err := f.run(t.Context(), "import-telegram", "--limit=3", "../../../internal/telegram/testdata/full")
	require.NoError(err, stderr)
	assert.Contains(stdout, "Import paused at --limit. More messages remain; re-run to continue.")
	assert.Equal(3, f.count(t, "messages WHERE message_type = 'telegram'"))
}

func TestImportTelegramRefreshesCacheAfterPartialFailure(t *testing.T) {
	testutil.SkipIfPostgres(t, "reads the analytics cache of a SQLite archive")
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	root := t.TempDir()
	require.NoError(os.WriteFile(filepath.Join(root, "result.json"), []byte(`{"personal_information":{"user_id":1},"chats":{"list":[{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1610909872","from_id":"user1","text":"committed before failure"}]},{"id":3,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"invalid"}]}]}}`), 0600))
	_, _, err := f.run(t.Context(), "import-telegram", root)
	require.ErrorContains(err, "date_unixtime")
	f.assertBuilds(t, 1)
	f.publishCache(t)
	db, err := sql.Open("duckdb", "")
	require.NoError(err)
	t.Cleanup(func() { _ = db.Close() })
	var n int
	require.NoError(db.QueryRowContext(t.Context(), `SELECT count(*) FROM read_parquet(?, hive_partitioning=true)`, filepath.Join(f.cfg.AnalyticsDir(), "messages", "**", "*.parquet")).Scan(&n))
	assert.Equal(1, n)
	require.NoError(db.QueryRowContext(t.Context(), `SELECT count(*) FROM read_parquet(?)`, filepath.Join(f.cfg.AnalyticsDir(), "owner_participants", "*.parquet")).Scan(&n))
	assert.Equal(1, n)
}

func TestImportTelegramRejectsClientFilesOnRemote(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	ctx := configureRemoteDaemonForTest(t, server.URL)
	command := newImportTelegramCmd(forwardImport)
	command.SetContext(ctx)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"export"})
	err := command.Execute()
	require.ErrorContains(t, err, "run it on the daemon host with --local")
	assert.Zero(t, requests.Load())
}

func TestImportTelegramRejectsNegativeLimit(t *testing.T) {
	command := newImportTelegramCmd(forwardImport)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--limit=-1", "export"})
	require.ErrorContains(t, command.Execute(), "--limit must be non-negative")
}
