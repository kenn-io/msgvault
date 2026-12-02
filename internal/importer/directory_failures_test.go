package importer

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestImportMaildirReportsFileFailures(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := filepath.Join(t.TempDir(), "mail")
	email.Maildir(t, root)
	large := filepath.Join(root, "new", "large")
	bad := filepath.Join(root, "new", "bad")
	good := filepath.Join(root, "new", "good")
	require.NoError(t, os.WriteFile(large, make([]byte, 201), 0600))
	require.NoError(t, os.WriteFile(bad, []byte("Subject: bad\r\n\r\nbody"), 0600))
	require.NoError(t, os.WriteFile(good, []byte("Subject: good\r\n\r\nbody"), 0600))
	opts := MaildirImportOptions{Identifier: "user@example.com", MaxMessageBytes: 200, IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
		if string(raw) == "Subject: bad\r\n\r\nbody" {
			return errors.New("ingest failed")
		}
		return IngestRawMessage(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log, nil)
	}}
	result, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), result.MessagesAdded)
	assert.ElementsMatch(t, []string{large + ": message exceeds 200-byte limit", bad + ": ingest failed"}, result.Failures)
	items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), result.SourceID, "maildir")
	require.NoError(t, err)
	require.Len(t, items, 2)
	phases := map[string]string{}
	kinds := map[string]string{}
	for _, item := range items {
		phases[item.SourceMessageID] = item.Phase
		kinds[item.SourceMessageID] = item.ErrorKind
	}
	assert.Equal(t, map[string]string{large: "fetch", bad: "ingest"}, phases)
	assert.Equal(t, map[string]string{large: "directory_read_error", bad: "directory_ingest_error"}, kinds)
}

func TestImportEMLPartialSummaryAfterFatalError(t *testing.T) {
	for _, tc := range []struct {
		name, trigger, want string
	}{
		{"label", `CREATE TRIGGER reject_label BEFORE INSERT ON labels WHEN NEW.name = 'B' BEGIN SELECT RAISE(FAIL, 'label rejected'); END`, "label rejected"},
		{"ledger", `CREATE TRIGGER reject_item BEFORE INSERT ON sync_run_items BEGIN SELECT RAISE(FAIL, 'item rejected'); END`, "item rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, root := openTestStore(t)
			for _, name := range []string{"A", "B"} {
				dir := filepath.Join(root, name+".mailbox")
				require.NoError(t, os.MkdirAll(dir, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "message.eml"), []byte("Subject: test\r\n\r\nbody"), 0600))
			}
			_, err := st.DB().ExecContext(t.Context(), tc.trigger)
			require.NoError(t, err)
			summary, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1})
			require.ErrorContains(t, err, tc.want)
			require.NotNil(t, summary)
			assert.Equal(t, int64(1), summary.Errors)
			assert.True(t, summary.HardErrors)
			assert.Equal(t, []string{filepath.Join(root, "A.mailbox", "message.eml") + ": message exceeds 1-byte limit"}, summary.Failures)
		})
	}
}

func TestImportEMLDirResolvesFileFailures(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := filepath.Join(t.TempDir(), "Inbox.mailbox")
	require.NoError(t, os.MkdirAll(root, 0700))
	first := filepath.Join(root, "first.eml")
	second := filepath.Join(root, "second.eml")
	raw := []byte("Subject: duplicate\r\n\r\nbody")
	require.NoError(t, os.WriteFile(first, raw, 0600))
	require.NoError(t, os.WriteFile(second, raw, 0600))
	opts := EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1}
	failed, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	require.Len(t, failed.Failures, 2)
	require.NoError(t, os.Remove(second))
	opts.MaxMessageBytes = 200
	opts.NoResume = true
	recovered, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), recovered.MessagesAdded)
	assert.Zero(t, recovered.Errors)
	assert.False(t, recovered.HardErrors)
	assert.Empty(t, recovered.Failures)
	items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), failed.SourceID, "eml")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, second, items[0].SourceMessageID)
	require.NoError(t, os.WriteFile(second, raw, 0600))
	recovered, err = ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(2), recovered.MessagesSkipped)
	items, err = st.ListUnresolvedDirectoryImportErrors(t.Context(), failed.SourceID, "eml")
	require.NoError(t, err)
	assert.Empty(t, items)
	var before, after int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sync_run_items").Scan(&before))
	_, err = ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sync_run_items").Scan(&after))
	assert.Equal(t, before, after)
	var messages int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&messages))
	assert.Equal(t, 1, messages)
}

func TestImportFreshRunKeepsUnvisitedFailureOutOfSummary(t *testing.T) {
	for _, format := range []string{"eml", "maildir"} {
		t.Run(format, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root := filepath.Join(t.TempDir(), "mail")
			message := filepath.Join(root, "Inbox.mailbox", "failed.eml")
			other := filepath.Join(root, "Inbox.mailbox", "other.eml")
			importDir := ImportEMLDir
			if format == "maildir" {
				email.Maildir(t, root)
				message = filepath.Join(root, "new", "failed")
				other = filepath.Join(root, "new", "other")
				importDir = ImportMaildir
			} else {
				require.NoError(t, os.MkdirAll(filepath.Dir(message), 0700))
			}
			raw := []byte("Subject: test\r\n\r\nbody")
			require.NoError(t, os.WriteFile(message, raw, 0600))
			opts := EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1}
			first, err := importDir(t.Context(), st, root, opts)
			require.NoError(t, err)
			require.True(t, first.HardErrors)
			require.NoError(t, os.Remove(message))
			require.NoError(t, os.WriteFile(other, raw, 0600))
			opts.NoResume, opts.MaxMessageBytes = true, 200
			fresh, err := importDir(t.Context(), st, root, opts)
			require.NoError(t, err)
			assert.False(t, fresh.HardErrors)
			assert.Zero(t, fresh.Errors)
			assert.Empty(t, fresh.Failures)
			latest, err := st.GetLatestSync(first.SourceID)
			require.NoError(t, err)
			assert.Equal(t, store.SyncStatusCompleted, latest.Status)
			items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, format)
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, message, items[0].SourceMessageID)
			require.NoError(t, os.WriteFile(message, raw, 0600))
			_, err = importDir(t.Context(), st, root, opts)
			require.NoError(t, err)
			items, err = st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, format)
			require.NoError(t, err)
			assert.Empty(t, items)
		})
	}
}

func TestImportMaildirRetryRenamedFailure(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := filepath.Join(t.TempDir(), "mail")
	email.Maildir(t, root)
	old := filepath.Join(root, "new", "one")
	require.NoError(t, os.WriteFile(old, []byte("Subject: test\r\n\r\nbody"), 0600))
	opts := MaildirImportOptions{SourceType: "gmail", Identifier: "user@example.com", MaxMessageBytes: 1}
	first, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	require.Len(t, first.Failures, 1)
	items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, "maildir")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "directory_read_error", items[0].ErrorKind)
	renamed := filepath.Join(root, "cur", "one:2,S")
	require.NoError(t, os.Rename(old, renamed))
	second, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Equal(t, []string{renamed + ": message exceeds 1-byte limit"}, second.Failures)
	opts.MaxMessageBytes = 200
	third, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Zero(t, third.Errors)
	assert.Empty(t, third.Failures)
	items, err = st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, "maildir")
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestImportMaildirRetryMultipleFailureAliases(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := filepath.Join(t.TempDir(), "mail")
	email.Maildir(t, root)
	old := filepath.Join(root, "new", "one")
	renamed := filepath.Join(root, "cur", "one:2,S")
	require.NoError(t, os.WriteFile(renamed, []byte("Subject: test\r\n\r\nbody"), 0600))
	source, err := st.GetOrCreateSource("maildir", "user@example.com")
	require.NoError(t, err)
	syncID, err := st.StartSync(source.ID, "import-maildir")
	require.NoError(t, err)
	for _, path := range []string{old, renamed} {
		require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{
			SyncRunID: syncID, SourceMessageID: path, Phase: "fetch", Status: store.SyncRunItemStatusError,
			ErrorKind: "directory_read_error", ErrorMessage: path + ": old failure",
		}))
	}
	require.NoError(t, st.CompleteSync(syncID, ""))
	summary, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: "user@example.com", NoResume: true, MaxMessageBytes: 1})
	require.NoError(t, err)
	assert.Equal(t, []string{renamed + ": message exceeds 1-byte limit"}, summary.Failures)
	items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), source.ID, "maildir")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, renamed, items[0].SourceMessageID)
	assert.Equal(t, renamed+": message exceeds 1-byte limit", items[0].ErrorMessage)
}

func TestImportEMLResumesCheckpointWithoutLedger(t *testing.T) {
	st, root := openTestStore(t)
	dir := filepath.Join(root, "Inbox.mailbox")
	require.NoError(t, os.MkdirAll(dir, 0700))
	missing := filepath.Join(dir, "missing.eml")
	known := filepath.Join(dir, "known.eml")
	for _, path := range []string{missing, known} {
		require.NoError(t, os.WriteFile(path, []byte("Subject: test\r\n\r\nbody"), 0600))
	}
	opts := EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1}
	first, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	// Older checkpoints recorded paths without sync item rows.
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM sync_run_items WHERE source_message_id = ?`, missing)
	require.NoError(t, err)
	require.NoError(t, os.Remove(missing))
	require.NoError(t, os.Remove(known))
	second, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(2), second.Errors)
	assert.ElementsMatch(t, []string{missing + ": original error unavailable", known + ": message exceeds 1-byte limit"}, second.Failures)
	items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, "eml")
	require.NoError(t, err)
	require.Len(t, items, 2)
	messages := map[string]string{}
	for _, item := range items {
		messages[item.SourceMessageID] = item.ErrorMessage
	}
	assert.Equal(t, missing+": original error unavailable", messages[missing])
	assert.Equal(t, known+": message exceeds 1-byte limit", messages[known])
	require.NoError(t, os.WriteFile(missing, []byte("Subject: test\r\n\r\nbody"), 0600))
	opts.MaxMessageBytes = 200
	third, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Equal(t, []string{known + ": message exceeds 1-byte limit"}, third.Failures)
	items, err = st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, "eml")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, known, items[0].SourceMessageID)
}
