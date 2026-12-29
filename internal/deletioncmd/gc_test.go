package deletioncmd

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/clitest"
)

func runGC(t *testing.T, cfg *config.Config, opts GCOptions, in io.Reader, out io.Writer) error {
	t.Helper()
	st, err := store.OpenContext(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	defer func() { require.NoError(t, st.Close()) }()
	return opts.Run(t.Context(), st, cfg, in, out)
}

func TestRunGCLocalCancellationWritesNothing(t *testing.T) {
	assert := assert.New(t)
	deletedID, _, _, cfg := clitest.SeedGCCommandArchive(t)
	var output bytes.Buffer

	require.NoError(t, runGC(t, cfg, GCOptions{NoBackup: true}, strings.NewReader("n\n"), &output))
	assert.Contains(output.String(), "Source-deleted messages to purge: 1")
	assert.Contains(output.String(), "Dedup-hidden messages retained: 1")
	assert.Contains(output.String(), "Aborted.")
	assert.True(clitest.GCMessageExists(t, cfg.DatabaseDSN(), deletedID),
		"cancelled GC must preserve the source-deleted row")
}

func TestRunGCLocalBacksUpBeforeDeleteAndCompacts(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	deletedID, activeID, dedupID, cfg := clitest.SeedGCCommandArchive(t)
	var output bytes.Buffer

	orphanBlob := clitest.SeedGCLooseBlob(t, cfg, deletedID, strings.Repeat("0a", 32))
	sharedBlob := clitest.SeedGCLooseBlob(t, cfg, deletedID, strings.Repeat("0b", 32))
	clitest.SeedGCAttachmentRow(t, cfg, activeID, strings.Repeat("0b", 32))

	st, err := store.OpenReadOnlyContext(t.Context(), cfg.DatabaseDSN())
	require.NoError(err, "open archive before GC")
	defer func() { _ = st.Close() }()
	var pagesBefore int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `PRAGMA page_count`).Scan(&pagesBefore))

	require.NoError(runGC(t, cfg, GCOptions{Yes: true}, strings.NewReader(""), &output))
	assert.Contains(output.String(), "Source-deleted messages to purge: 1")
	assert.Contains(output.String(), "Dedup-hidden messages retained: 1")
	assert.Contains(output.String(), "Deleted 1 source-deleted message(s).")
	assert.Contains(output.String(), "SQLite archive compacted.")
	assert.Contains(output.String(), "Removed 1 unreferenced loose attachment blob(s).")
	assert.False(clitest.GCMessageExists(t, cfg.DatabaseDSN(), deletedID))
	assert.True(clitest.GCMessageExists(t, cfg.DatabaseDSN(), activeID))
	assert.True(clitest.GCMessageExists(t, cfg.DatabaseDSN(), dedupID),
		"dedup-only row must survive GC")
	assert.NoFileExists(orphanBlob,
		"a blob referenced only by the purged message must be swept")
	assert.FileExists(sharedBlob,
		"a blob still referenced by an active message must survive")

	backups, err := filepath.Glob(cfg.DatabaseDSN() + ".gc-backup-*")
	require.NoError(err, "glob GC backups")
	require.Len(backups, 1, "default GC must create one backup")
	assert.True(clitest.GCMessageExists(t, backups[0], deletedID),
		"backup must capture the source-deleted row before purge")

	// Close-time statistics maintenance may free pages after VACUUM.
	var pagesAfter int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `PRAGMA page_count`).Scan(&pagesAfter))
	assert.Less(pagesAfter, pagesBefore, "GC must reclaim the deleted payload's pages")
}

func TestRunGCLocalSweepsOrphanBlobsWhenNothingToPurge(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	_, activeID, _, cfg := clitest.SeedGCCommandArchive(t)
	require.NoError(runGC(t, cfg, GCOptions{Yes: true, NoBackup: true}, strings.NewReader(""), io.Discard))

	// An orphan left behind by an earlier sweep failure: no attachment row
	// references it any more.
	orphanHash := strings.Repeat("0c", 32)
	orphanBlob := filepath.Join(cfg.AttachmentsDir(), orphanHash[:2], orphanHash)
	require.NoError(os.MkdirAll(filepath.Dir(orphanBlob), 0o755), "create blob dir")
	require.NoError(os.WriteFile(orphanBlob, []byte("orphan"), 0o600), "write orphan blob")

	var output bytes.Buffer
	require.NoError(runGC(t, cfg, GCOptions{Yes: true}, strings.NewReader(""), &output))

	assert.Contains(output.String(), "Source-deleted messages to purge: 0")
	assert.Contains(output.String(), "No source-deleted messages to purge.")
	assert.Contains(output.String(), "Removed 1 unreferenced loose attachment blob(s).")
	assert.NotContains(output.String(), "Backing up database")
	assert.NotContains(output.String(), "Derived caches may contain deleted rows")
	assert.NoFileExists(orphanBlob, "rerun must retry the orphan sweep")
	assert.True(clitest.GCMessageExists(t, cfg.DatabaseDSN(), activeID))

	backups, err := filepath.Glob(cfg.DatabaseDSN() + ".gc-backup-*")
	require.NoError(err, "glob GC backups")
	assert.Empty(backups, "no backup when there are no rows to purge")
}

func TestRunGCLocalWithLabelFilterPurgesOnlyMatchingMessagesAndBlobs(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	otherDeletedID, activeID, dedupID, cfg := clitest.SeedGCCommandArchive(t)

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

	spamOnlyBlob := clitest.SeedGCLooseBlob(t, cfg, spamDeletedID, strings.Repeat("1a", 32))
	sharedWithOtherDeletedBlob := clitest.SeedGCLooseBlob(t, cfg, spamDeletedID, strings.Repeat("1b", 32))
	clitest.SeedGCAttachmentRow(t, cfg, otherDeletedID, strings.Repeat("1b", 32))

	var output bytes.Buffer

	require.NoError(runGC(t, cfg, GCOptions{Yes: true, NoBackup: true, Labels: []string{"spam"}}, strings.NewReader(""), &output))
	assert.Contains(output.String(), "Label filter: spam")
	assert.Contains(output.String(), "Source-deleted messages to purge: 1")
	assert.Contains(output.String(), "Other source-deleted messages retained: 1")
	assert.Contains(output.String(), "Dedup-hidden messages retained: 1")
	assert.Contains(output.String(), "Deleted 1 source-deleted message(s).")
	assert.Contains(output.String(), "Removed 1 unreferenced loose attachment blob(s).")

	assert.False(clitest.GCMessageExists(t, cfg.DatabaseDSN(), spamDeletedID),
		"matching source-deleted SPAM message must be purged")
	assert.True(clitest.GCMessageExists(t, cfg.DatabaseDSN(), otherDeletedID),
		"non-matching source-deleted message must survive filtered GC")
	assert.True(clitest.GCMessageExists(t, cfg.DatabaseDSN(), spamActiveID),
		"active SPAM message must survive filtered GC")
	assert.True(clitest.GCMessageExists(t, cfg.DatabaseDSN(), activeID))
	assert.True(clitest.GCMessageExists(t, cfg.DatabaseDSN(), dedupID))
	assert.NoFileExists(spamOnlyBlob,
		"blob referenced only by purged SPAM message must be swept")
	assert.FileExists(sharedWithOtherDeletedBlob,
		"blob shared with retained source-deleted message must survive")
}

func TestRunGCLocalWithUnmatchedLabelSkipsBackupAndRetainsOtherSourceDeleted(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	otherDeletedID, _, _, cfg := clitest.SeedGCCommandArchive(t)

	var output bytes.Buffer

	require.NoError(runGC(t, cfg, GCOptions{Yes: true, Labels: []string{"SPAM"}}, strings.NewReader(""), &output))
	assert.Contains(output.String(), "Label filter: SPAM")
	assert.Contains(output.String(), "Source-deleted messages to purge: 0")
	assert.Contains(output.String(), "Other source-deleted messages retained: 1")
	assert.Contains(output.String(), "No matching source-deleted messages to purge.")
	assert.NotContains(output.String(), "Backing up database")
	assert.True(clitest.GCMessageExists(t, cfg.DatabaseDSN(), otherDeletedID),
		"unmatched label filter must retain other source-deleted messages")

	backups, err := filepath.Glob(cfg.DatabaseDSN() + ".gc-backup-*")
	require.NoError(err)
	assert.Empty(backups, "no backup when no filtered rows match")
}
