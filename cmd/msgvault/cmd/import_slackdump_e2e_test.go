package cmd

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/testutil"
)

const slackdumpFixture = "../../../internal/slack/testdata/slackdump/standard"

func TestImportSlackdumpEndToEnd(t *testing.T) {
	testutil.SkipIfPostgres(t, "reads the analytics cache of a SQLite archive")
	assert := assert.New(t)
	require := require.New(t)

	f := newDaemonImportFixture(t)
	f.runCacheChildren(t)
	st := f.store
	stdout, stderr, err := f.run(t.Context(), "import-slackdump", "--me=alice@example.com", slackdumpFixture)
	require.NoError(err, stderr)
	assert.Contains(stdout, "Import complete!")
	assert.Contains(stdout, "Messages:      6 processed, 6 added, 0 updated")
	assert.Contains(stdout, "Attachments:   2 stored, 1 missing, 0 skipped")

	sources, err := st.GetSourcesByIdentifier("T_TEST:UALICE")
	require.NoError(err)
	require.Len(sources, 1)
	assert.Equal("slackdump", sources[0].SourceType)
	identities, err := st.ListAccountIdentities(sources[0].ID)
	require.NoError(err)
	require.Len(identities, 1)
	assert.Equal("T_TEST:UALICE", identities[0].Address)
	assert.Equal("account-identifier", identities[0].SourceSignal)
	assert.Contains(stdout, "Confirmed identity T_TEST:UALICE")
	duckdb, err := sql.Open("duckdb", "")
	require.NoError(err)
	t.Cleanup(func() { _ = duckdb.Close() })
	var ownerRows int
	require.NoError(duckdb.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM read_parquet(?) WHERE source_id = ?`,
		filepath.Join(f.cfg.AnalyticsDir(), "owner_participants", "*.parquet"), sources[0].ID,
	).Scan(&ownerRows))
	assert.Equal(1, ownerRows)

	results, total, err := st.SearchMessages("first day", 0, 10)
	require.NoError(err)
	assert.EqualValues(1, total)
	require.Len(results, 1)
	assert.Equal("C001:1704067200.000001", results[0].SourceMessageID)

	var linked int
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM messages child
		JOIN messages parent ON parent.id = child.reply_to_message_id
		WHERE child.source_message_id = 'C001:1704153600.000002'
		  AND parent.source_message_id = 'C001:1704067200.000001'`).Scan(&linked))
	assert.Equal(1, linked)

	var storagePath string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT storage_path FROM attachments
		WHERE source_attachment_id = 'slack:F_STD' AND attachment_state = 'stored'`).Scan(&storagePath))
	content, err := os.ReadFile(filepath.Join(f.cfg.AttachmentsDir(), filepath.FromSlash(storagePath)))
	require.NoError(err)
	assert.Equal([]byte("standard attachment bytes\n"), content)
}

// A panic used to end only the child process, which freed the source. The daemon
// keeps running, so it must free the source itself.
func TestImportSlackdumpCanRunAgainAfterPanic(t *testing.T) {
	require := require.New(t)
	f := newDaemonImportFixture(t)
	args := []string{"import-slackdump", "--me=alice@example.com", slackdumpFixture}
	err := f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: args}, func(event api.CLIRunEvent) error {
		if event.Type == cliStreamStdout && f.count(t, "sync_runs WHERE status = 'running'") > 0 {
			panic("synthetic failure")
		}
		return nil
	})
	require.ErrorContains(err, "import stopped by an internal error: synthetic failure")
	require.Equal(1, f.count(t, "sync_runs WHERE status = 'failed'"))

	stdout, stderr, err := f.run(t.Context(), args...)
	require.NoError(err, stderr)
	require.Contains(stdout, "Import complete!")
}

func TestImportSlackdumpSanitizesMissingFolderName(t *testing.T) {
	f := newDaemonImportFixture(t)
	fixture := t.TempDir()
	require.NoError(t, os.CopyFS(fixture, os.DirFS(slackdumpFixture)))
	require.NoError(t, os.WriteFile(filepath.Join(fixture, "users.json"), []byte(`[{"id":"UALICE","team_id":"T_TEST","profile":{"email":"alice@example.com"}},{"id":"UBOB","team_id":"T_TEST","profile":{"display_name":"evil\u001b[2J\nforged"}}]`), 0o600))
	require.NoError(t, os.RemoveAll(filepath.Join(fixture, "D001")))
	stdout, stderr, err := f.run(t.Context(), "import-slackdump", "--me=alice@example.com", fixture)
	require.NoError(t, err, stderr)
	assert.NotContains(t, stdout, "\x1b")
	assert.Contains(t, stdout, "No folder:     evil forged (D001) (empty, or missing from the export)\n")
}

func TestImportSlackdumpNoDefaultIdentity(t *testing.T) {
	f := newDaemonImportFixture(t)
	_, stderr, err := f.run(t.Context(), "import-slackdump", "--me=UALICE", "--no-default-identity", slackdumpFixture)
	require.NoError(t, err, stderr)
	f.source(t, "slackdump", "T_TEST:UALICE")
	assert.Zero(t, f.count(t, "account_identities"))
}

func TestImportSlackdumpPartialFailureConfirmsIdentity(t *testing.T) {
	require := require.New(t)
	f := newDaemonImportFixture(t)
	exportRoot := filepath.Join(t.TempDir(), "export")
	require.NoError(os.CopyFS(exportRoot, os.DirFS(slackdumpFixture)))
	require.NoError(os.WriteFile(filepath.Join(exportRoot, "general", "2024-01-02.json"), []byte(`[{"type":"message"`), 0o600))
	_, _, err := f.run(t.Context(), "import-slackdump", "--me=UALICE", exportRoot)
	require.ErrorContains(err, "2024-01-02.json")
	require.Positive(f.count(t, "messages"))
	require.Equal(1, f.count(t, "account_identities WHERE address = 'T_TEST:UALICE'"))
}

// A conversation can become policy-managed as the import confirms its owner.
// The import settles that before it publishes the analytics cache.
func TestImportSlackdumpSettlesConversationPolicy(t *testing.T) {
	f := newDaemonImportFixture(t)
	_, stderr, err := f.run(t.Context(), "import-slackdump", "--me=UALICE", slackdumpFixture)
	require.NoError(t, err, stderr)
	due, err := f.store.ConversationPolicyRefreshDue(t.Context(), f.cfg.ConversationPolicySettings(), time.Now())
	require.NoError(t, err)
	assert.False(t, due)
}
