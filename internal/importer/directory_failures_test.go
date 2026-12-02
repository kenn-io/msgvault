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
	for _, item := range items {
		phases[item.SourceMessageID] = item.Phase
		assert.NotEqual(t, "fetch_error", item.ErrorKind)
		assert.NotEqual(t, "ingest_error", item.ErrorKind)
	}
	assert.Equal(t, map[string]string{large: "fetch", bad: "ingest"}, phases)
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
	assert.Equal(t, int64(1), recovered.Errors)
	assert.True(t, recovered.HardErrors)
	assert.Equal(t, []string{second + ": message exceeds 1-byte limit"}, recovered.Failures)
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

func TestImportMaildirRetryRenamedAndDeletedFailures(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := filepath.Join(t.TempDir(), "mail")
	email.Maildir(t, root)
	old := filepath.Join(root, "new", "one")
	deleted := filepath.Join(root, "new", "two")
	for _, path := range []string{old, deleted} {
		require.NoError(t, os.WriteFile(path, []byte("Subject: test\r\n\r\nbody"), 0600))
	}
	opts := MaildirImportOptions{SourceType: "gmail", Identifier: "user@example.com", MaxMessageBytes: 1}
	first, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	require.Len(t, first.Failures, 2)
	providerItems, err := st.ListUnresolvedSyncItemErrors(t.Context(), first.SourceID)
	require.NoError(t, err)
	assert.Empty(t, providerItems)
	directoryItems, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, "maildir")
	require.NoError(t, err)
	require.Len(t, directoryItems, 2)
	for _, item := range directoryItems {
		assert.NotEqual(t, "fetch_error", item.ErrorKind)
		assert.NotEqual(t, "ingest_error", item.ErrorKind)
	}
	run, err := st.StartSync(first.SourceID, "incremental")
	require.NoError(t, err)
	require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: old, Phase: "fetch", Status: store.SyncRunItemStatusResolved, ErrorKind: "acquired", ErrorMessage: "acquired"}))
	require.NoError(t, st.CompleteSync(run, "done"))
	total, visible, err := st.ListUnresolvedSyncItems(t.Context(), first.SourceID, 0, 100, false)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	assert.Len(t, visible, 2)
	renamed := filepath.Join(root, "cur", "one:2,S")
	require.NoError(t, os.Rename(old, renamed))
	require.NoError(t, os.Remove(deleted))
	second, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Len(t, second.Failures, 2)
	assert.Contains(t, second.Failures, deleted+": message exceeds 1-byte limit")
	assert.Contains(t, second.Failures, renamed+": message exceeds 1-byte limit")
	opts.MaxMessageBytes = 200
	third, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), third.Errors)
	assert.Equal(t, []string{deleted + ": message exceeds 1-byte limit"}, third.Failures)
	items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, "maildir")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, deleted, items[0].SourceMessageID)
	require.NoError(t, os.WriteFile(deleted, []byte("Subject: test\r\n\r\nbody"), 0600))
	fourth, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Zero(t, fourth.Errors)
	assert.Empty(t, fourth.Failures)
	items, err = st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, "maildir")
	require.NoError(t, err)
	assert.Empty(t, items)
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
