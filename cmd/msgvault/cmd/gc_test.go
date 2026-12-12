package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestGCAlwaysProxiesThroughDaemonCLIRunner(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t,
		func(req daemonCLIRunTestRequest) {
			assert.Equal(t, []string{"gc", "--no-backup", "--yes"}, req.Args)
		},
		`{"type":"stdout","data":"Deleted 2 source-deleted message(s).\n"}`,
		`{"type":"complete"}`,
	)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx
	t.Setenv(daemonCLISubprocessEnv, "")

	var stdout bytes.Buffer
	cmd := newGCCmd()
	cmd.SetContext(testCtx)
	cmd.SetArgs([]string{"--yes", "--no-backup"})
	cmd.SetOut(&stdout)

	require.NoError(t, cmd.Execute())
	assert.Equal(t, 1, int(requests.Load()))
	assert.Contains(t, stdout.String(), "Deleted 2 source-deleted message(s).")
}

func TestGCConfirmsBeforeProxyingToDaemon(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t,
		func(req daemonCLIRunTestRequest) {
			assert.Equal(t, []string{"gc", "--no-backup", "--yes"}, req.Args)
		},
		`{"type":"complete"}`,
	)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx
	t.Setenv(daemonCLISubprocessEnv, "")

	var stdout bytes.Buffer
	cmd := newGCCmd()
	cmd.SetContext(testCtx)
	cmd.SetArgs([]string{"--no-backup"})
	cmd.SetIn(strings.NewReader("y\n"))
	cmd.SetOut(&stdout)

	require.NoError(t, cmd.Execute())
	assert.Equal(t, 1, int(requests.Load()))
	assert.Contains(t, stdout.String(), "Proceed? This is irreversible.")
}

func TestGCCancelledConfirmationDoesNotProxy(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx
	t.Setenv(daemonCLISubprocessEnv, "")

	var stdout bytes.Buffer
	cmd := newGCCmd()
	cmd.SetContext(testCtx)
	cmd.SetIn(strings.NewReader("n\n"))
	cmd.SetOut(&stdout)

	require.NoError(t, cmd.Execute())
	assert.Zero(t, int(requests.Load()))
	assert.Contains(t, stdout.String(), "Aborted.")
}

func TestRunGCLocalCancellationWritesNothing(t *testing.T) {
	assert := assert.New(t)
	deletedID, _, _, testCtx, cfg := seedGCCommandArchive(t)
	var output bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)
	cmd.SetIn(strings.NewReader("n\n"))
	cmd.SetOut(&output)

	require.NoError(t, runGCLocal(cmd, gcOptions{noBackup: true}))
	assert.Contains(output.String(), "Source-deleted messages to purge: 1")
	assert.Contains(output.String(), "Dedup-hidden messages retained: 1")
	assert.Contains(output.String(), "Aborted.")
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), deletedID),
		"cancelled GC must preserve the source-deleted row")
}

func TestRunGCLocalBacksUpBeforeDeleteAndCompacts(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	deletedID, activeID, dedupID, testCtx, cfg := seedGCCommandArchive(t)
	var output bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)
	cmd.SetOut(&output)

	orphanBlob := seedGCLooseBlob(t, cfg, deletedID, strings.Repeat("0a", 32))
	sharedBlob := seedGCLooseBlob(t, cfg, deletedID, strings.Repeat("0b", 32))
	seedGCAttachmentRow(t, cfg, activeID, strings.Repeat("0b", 32))

	st, err := store.OpenReadOnlyContext(t.Context(), cfg.DatabaseDSN())
	require.NoError(err, "open archive before GC")
	defer func() { _ = st.Close() }()
	var pagesBefore int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `PRAGMA page_count`).Scan(&pagesBefore))

	require.NoError(runGCLocal(cmd, gcOptions{yes: true}))
	assert.Contains(output.String(), "Source-deleted messages to purge: 1")
	assert.Contains(output.String(), "Dedup-hidden messages retained: 1")
	assert.Contains(output.String(), "Deleted 1 source-deleted message(s).")
	assert.Contains(output.String(), "SQLite archive compacted.")
	assert.Contains(output.String(), "Removed 1 unreferenced loose attachment blob(s).")
	assert.False(gcMessageExists(t, cfg.DatabaseDSN(), deletedID))
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), activeID))
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), dedupID),
		"dedup-only row must survive GC")
	assert.NoFileExists(orphanBlob,
		"a blob referenced only by the purged message must be swept")
	assert.FileExists(sharedBlob,
		"a blob still referenced by an active message must survive")

	backups, err := filepath.Glob(cfg.DatabaseDSN() + ".gc-backup-*")
	require.NoError(err, "glob GC backups")
	require.Len(backups, 1, "default GC must create one backup")
	assert.True(gcMessageExists(t, backups[0], deletedID),
		"backup must capture the source-deleted row before purge")

	// Close-time statistics maintenance may free pages after VACUUM.
	var pagesAfter int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `PRAGMA page_count`).Scan(&pagesAfter))
	assert.Less(pagesAfter, pagesBefore, "GC must reclaim the deleted payload's pages")
}

func TestRunGCLocalSweepsOrphanBlobsWhenNothingToPurge(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	_, activeID, _, testCtx, cfg := seedGCCommandArchive(t)
	firstRun := &cobra.Command{}
	firstRun.SetContext(testCtx)
	firstRun.SetOut(&bytes.Buffer{})
	require.NoError(runGCLocal(firstRun, gcOptions{yes: true, noBackup: true}))

	// An orphan left behind by an earlier sweep failure: no attachment row
	// references it any more.
	orphanHash := strings.Repeat("0c", 32)
	orphanBlob := filepath.Join(cfg.AttachmentsDir(), orphanHash[:2], orphanHash)
	require.NoError(os.MkdirAll(filepath.Dir(orphanBlob), 0o755), "create blob dir")
	require.NoError(os.WriteFile(orphanBlob, []byte("orphan"), 0o600), "write orphan blob")

	var output bytes.Buffer
	rerun := &cobra.Command{}
	rerun.SetContext(testCtx)
	rerun.SetOut(&output)
	require.NoError(runGCLocal(rerun, gcOptions{yes: true}))

	assert.Contains(output.String(), "Source-deleted messages to purge: 0")
	assert.Contains(output.String(), "No source-deleted messages to purge.")
	assert.Contains(output.String(), "Removed 1 unreferenced loose attachment blob(s).")
	assert.NotContains(output.String(), "Backing up database")
	assert.NotContains(output.String(), "Derived caches may contain deleted rows")
	assert.NoFileExists(orphanBlob, "rerun must retry the orphan sweep")
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), activeID))

	backups, err := filepath.Glob(cfg.DatabaseDSN() + ".gc-backup-*")
	require.NoError(err, "glob GC backups")
	assert.Empty(backups, "no backup when there are no rows to purge")
}

func TestRunGCLocalBacksUpFileURIDatabaseBesideArchive(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	deletedID, _, _, testCtx, cfg := seedGCCommandArchive(t)
	dbPath := cfg.DatabaseDSN()
	cfg.Data.DatabaseURL = (&url.URL{
		Scheme: "file",
		Path:   dbPath,
	}).String()

	var output bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)
	cmd.SetOut(&output)

	require.NoError(runGCLocal(cmd, gcOptions{yes: true}))

	backups, err := filepath.Glob(dbPath + ".gc-backup-*")
	require.NoError(err, "glob GC backups")
	require.Len(backups, 1, "backup should use the decoded database path")
	assert.True(gcMessageExists(t, backups[0], deletedID),
		"backup must capture the source-deleted row before purge")
	assert.NotContains(filepath.Base(backups[0]), "?")
}

func TestGCForwardsLabelFlagsToDaemonCLIRunner(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t,
		func(req daemonCLIRunTestRequest) {
			assert.Equal(t, []string{"gc", "--label=SPAM", "--label=TRASH", "--yes"}, req.Args)
		},
		`{"type":"complete"}`,
	)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	t.Setenv(daemonCLISubprocessEnv, "")

	var stdout bytes.Buffer
	cmd := newGCCmd()
	cmd.SetContext(testCtx)
	cmd.SetArgs([]string{"--label", "SPAM", "--label", "TRASH", "--yes"})
	cmd.SetOut(&stdout)

	require.NoError(t, cmd.Execute())
	assert.Equal(t, 1, int(requests.Load()))
}

func TestGCRejectsBlankLabelBeforeConfirmationOrProxy(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	t.Setenv(daemonCLISubprocessEnv, "")

	var stdout bytes.Buffer
	cmd := newGCCmd()
	cmd.SetContext(testCtx)
	cmd.SetArgs([]string{"--label", "   "})
	cmd.SetIn(strings.NewReader("y\n"))
	cmd.SetOut(&stdout)

	err := cmd.Execute()
	require.ErrorContains(t, err, "must not be empty")
	assert.Zero(t, int(requests.Load()))
	assert.NotContains(t, stdout.String(), "Proceed?")
}

func TestRunGCLocalWithLabelFilterPurgesOnlyMatchingMessagesAndBlobs(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	otherDeletedID, activeID, dedupID, testCtx, cfg := seedGCCommandArchive(t)

	// Add a source-deleted SPAM message and an active SPAM message to the archive.
	st, err := store.OpenForTest(t.Context(), cfg.DatabaseDSN())
	require.NoError(err)
	source, err := st.GetOrCreateSource("gmail", "gc@example.test")
	require.NoError(err)
	convID, err := st.EnsureConversation(t.Context(), source.ID, "gc-thread", "GC")
	require.NoError(err)
	spamLabelID, err := st.EnsureLabel(t.Context(), source.ID, "SPAM", "SPAM", "system")
	require.NoError(err)
	spamDeletedID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        source.ID,
		SourceMessageID: "gc-command-spam-deleted",
		MessageType:     store.MessageTypeEmail,
	})
	require.NoError(err)
	spamActiveID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        source.ID,
		SourceMessageID: "gc-command-spam-active",
		MessageType:     store.MessageTypeEmail,
	})
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `
		INSERT INTO message_labels (message_id, label_id) VALUES (?, ?), (?, ?)
	`, spamDeletedID, spamLabelID, spamActiveID, spamLabelID)
	require.NoError(err)
	require.NoError(st.MarkMessageDeleted(source.ID, "gc-command-spam-deleted"))
	require.NoError(st.Close())

	spamOnlyBlob := seedGCLooseBlob(t, cfg, spamDeletedID, strings.Repeat("1a", 32))
	sharedWithOtherDeletedBlob := seedGCLooseBlob(t, cfg, spamDeletedID, strings.Repeat("1b", 32))
	seedGCAttachmentRow(t, cfg, otherDeletedID, strings.Repeat("1b", 32))

	var output bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)
	cmd.SetOut(&output)

	require.NoError(runGCLocal(cmd, gcOptions{yes: true, noBackup: true, labels: []string{"spam"}}))
	assert.Contains(output.String(), "Label filter: spam")
	assert.Contains(output.String(), "Source-deleted messages to purge: 1")
	assert.Contains(output.String(), "Other source-deleted messages retained: 1")
	assert.Contains(output.String(), "Dedup-hidden messages retained: 1")
	assert.Contains(output.String(), "Deleted 1 source-deleted message(s).")
	assert.Contains(output.String(), "Removed 1 unreferenced loose attachment blob(s).")

	assert.False(gcMessageExists(t, cfg.DatabaseDSN(), spamDeletedID),
		"matching source-deleted SPAM message must be purged")
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), otherDeletedID),
		"non-matching source-deleted message must survive filtered GC")
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), spamActiveID),
		"active SPAM message must survive filtered GC")
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), activeID))
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), dedupID))
	assert.NoFileExists(spamOnlyBlob,
		"blob referenced only by purged SPAM message must be swept")
	assert.FileExists(sharedWithOtherDeletedBlob,
		"blob shared with retained source-deleted message must survive")
}

func TestRunGCLocalWithUnmatchedLabelSkipsBackupAndRetainsOtherSourceDeleted(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	otherDeletedID, _, _, testCtx, cfg := seedGCCommandArchive(t)

	var output bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)
	cmd.SetOut(&output)

	require.NoError(runGCLocal(cmd, gcOptions{yes: true, labels: []string{"SPAM"}}))
	assert.Contains(output.String(), "Label filter: SPAM")
	assert.Contains(output.String(), "Source-deleted messages to purge: 0")
	assert.Contains(output.String(), "Other source-deleted messages retained: 1")
	assert.Contains(output.String(), "No matching source-deleted messages to purge.")
	assert.NotContains(output.String(), "Backing up database")
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), otherDeletedID),
		"unmatched label filter must retain other source-deleted messages")

	backups, err := filepath.Glob(cfg.DatabaseDSN() + ".gc-backup-*")
	require.NoError(err)
	assert.Empty(backups, "no backup when no filtered rows match")
}

func seedGCCommandArchive(t *testing.T) (deletedID, activeID, dedupID int64, testCtx context.Context, cfg *config.Config) {
	t.Helper()
	require := require.New(t)
	dataDir := t.TempDir()
	savedCfg := cfg
	cfg = &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
	}
	t.Cleanup(func() { cfg = savedCfg })
	testCtx = testInvocationContext(t.Context(), cfg, invocationOptions{})

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	source, err := st.GetOrCreateSource("gmail", "gc@example.test")
	require.NoError(err, "GetOrCreateSource")
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "gc-thread", "GC")
	require.NoError(err, "EnsureConversation")
	insert := func(sourceMessageID string) int64 {
		id, insertErr := st.UpsertMessage(&store.Message{
			ConversationID:  conversationID,
			SourceID:        source.ID,
			SourceMessageID: sourceMessageID,
			MessageType:     store.MessageTypeEmail,
		})
		require.NoError(insertErr, "UpsertMessage %s", sourceMessageID)
		return id
	}
	deletedID = insert("gc-command-deleted")
	activeID = insert("gc-command-active")
	dedupID = insert("gc-command-dedup")
	require.NoError(st.MarkMessageDeleted(source.ID, "gc-command-deleted"),
		"MarkMessageDeleted")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE messages
		SET deleted_at = CURRENT_TIMESTAMP, delete_batch_id = 'gc-command-batch'
		WHERE id = ?
	`), dedupID)
	require.NoError(err, "mark dedup-only row")
	require.NoError(st.UpsertMessageBody(deletedID,
		sql.NullString{String: strings.Repeat("deleted payload ", 100_000), Valid: true},
		sql.NullString{}), "store deleted payload")
	require.NoError(st.Close(), "close seed store")
	return deletedID, activeID, dedupID, testCtx, cfg
}

// seedGCLooseBlob writes a loose content-addressed blob file and attaches it
// to messageID, returning the blob's filesystem path.
func seedGCLooseBlob(t *testing.T, cfg *config.Config, messageID int64, hash string) string {
	t.Helper()
	seedGCAttachmentRow(t, cfg, messageID, hash)
	fullPath := filepath.Join(
		cfg.AttachmentsDir(), hash[:2], hash,
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755), "create blob dir")
	require.NoError(t, os.WriteFile(fullPath, []byte("gc blob "+hash), 0o600),
		"write loose blob")
	return fullPath
}

func seedGCAttachmentRow(t *testing.T, cfg *config.Config, messageID int64, hash string) {
	t.Helper()
	st, err := store.OpenForTest(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err, "open store for attachment seed")
	defer func() { _ = st.Close() }()
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO attachments (message_id, filename, content_hash, storage_path)
		VALUES (?, ?, ?, ?)
	`), messageID, "blob.bin", hash, hash[:2]+"/"+hash)
	require.NoError(t, err, "insert attachment row")
}

func gcMessageExists(t *testing.T, dbPath string, messageID int64) bool {
	t.Helper()
	st, err := store.OpenForTest(t.Context(), dbPath)
	require.NoError(t, err, "open GC archive")
	defer func() { _ = st.Close() }()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE id = ?`), messageID).Scan(&count),
		"count GC message")
	return count == 1
}
