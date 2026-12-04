package importer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dustin/go-humanize"
	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
	pstreader "go.kenn.io/msgvault/internal/pst"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

const pstTestdataDir = "../pst/testdata"

func openIntegrationStore(t *testing.T) *store.Store {
	t.Helper()
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	tmp := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmp, "msgvault.db"))
	return st
}

// TestImportPst_SupportPST imports the real support.pst fixture and asserts
// the expected message counts and deduplication behaviour.
func TestImportPst_SupportPST(t *testing.T) {
	assert := assert.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")

	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier: "support@hackingteam.com",
		NoResume:   true,
	})
	require.NoError(t, err, "ImportPst")

	// support.pst has 17 email messages across Drafts (6) and Sent Messages (11).
	assert.Equal(int64(17), summary.MessagesProcessed, "MessagesProcessed")
	assert.Equal(int64(17), summary.MessagesAdded, "MessagesAdded")
	assert.Equal(int64(0), summary.MessagesSkipped, "MessagesSkipped on first import")
	assert.Equal(int64(0), summary.Errors, "Errors")
	assert.False(summary.HardErrors, "HardErrors")
	assert.Positive(summary.FoldersImported, "FoldersImported")
	assert.Equal(int64(0), summary.Errors, "Errors")
	assert.Equal(2, summary.FoldersTotal, "FoldersTotal")
}

func TestImportPst_SearchFolderResume(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	absPath, err := filepath.Abs(pstPath)
	require.NoError(err, "abs PST path")
	archiveID, err := pstArchiveFingerprint(absPath)
	require.NoError(err, "PST fingerprint")

	tests := []struct {
		name          string
		folderIndex   int
		folderPath    string
		messageIndex  int64
		wantCalls     int
		wantFolders   int
		wantProcessed int64
	}{
		{
			name:          "matching checkpoint resumes in the saved folder",
			folderIndex:   1,
			folderPath:    "ROOT_FOLDER/Top of Personal Folders/Sent Messages",
			messageIndex:  3,
			wantCalls:     8,
			wantFolders:   1,
			wantProcessed: 8,
		},
		{
			name:          "shifted checkpoint restarts after path mismatch",
			folderIndex:   0,
			folderPath:    "ROOT_FOLDER/Top of Personal Folders/Sent Messages",
			messageIndex:  3,
			wantCalls:     17,
			wantFolders:   2,
			wantProcessed: 17,
		},
		{
			name:          "out of range checkpoint restarts",
			folderIndex:   99,
			folderPath:    "ROOT_FOLDER/Top of Personal Folders/Sent Messages",
			messageIndex:  3,
			wantCalls:     17,
			wantFolders:   2,
			wantProcessed: 17,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := openIntegrationStore(t)
			src, err := st.GetOrCreateSource("pst", "resume@example.com")
			require.NoError(err, "get/create source")
			syncID, err := st.StartSync(src.ID, "import-pst")
			require.NoError(err, "start sync")
			cp := store.Checkpoint{
				MessagesProcessed: 9,
				MessagesAdded:     9,
			}
			require.NoError(savePstCheckpoint(
				st, syncID, absPath, archiveID,
				tc.folderIndex, tc.folderPath, tc.messageIndex, &cp,
			), "save checkpoint")
			require.NoError(st.FailSync(syncID, "worker stopped"), "fail prior sync")

			mock := &mockIngestFunc{}
			summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
				Identifier: "resume@example.com",
				IngestFunc: mock.fn,
			})
			require.NoError(err, "ImportPst")
			require.True(summary.WasResumed, "expected checkpoint resume")
			assert.Len(mock.calls, tc.wantCalls, "ingest calls")
			assert.Equal(tc.wantFolders, summary.FoldersImported, "FoldersImported")
			assert.Equal(tc.wantProcessed, summary.MessagesProcessed, "MessagesProcessed")
		})
	}
}

func countEmptyAttachmentTables(t *testing.T, path string) int {
	t.Helper()
	require := require.New(t)

	pst, err := pstreader.Open(path)
	require.NoError(err, "open PST")
	t.Cleanup(func() {
		require.NoError(pst.Close(), "close PST")
	})

	count := 0
	require.NoError(pst.WalkFolders(func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
		msgIter, err := folder.GetMessageIterator()
		if err != nil {
			return nil //nolint:nilerr // skip folders whose message iterator cannot be read
		}
		for msgIter.Next() {
			msg := msgIter.Value()
			if pstreader.ExtractMessage(msg, entry.Path) == nil {
				continue
			}
			_, err := msg.GetAttachmentIterator()
			if errors.Is(err, pstlib.ErrTableContextNoRows) {
				count++
			}
		}
		return nil
	}, nil), "walk folders")

	return count
}

// TestImportPst_EmptyAttachmentTableArchive imports a real PST containing a
// message flagged with attachments whose attachment table has no rows. Set
// MSGVAULT_TEST_PST_EMPTY_ATTACHMENT_TABLE to its path to run it.
func TestImportPst_EmptyAttachmentTableArchive(t *testing.T) {
	pstPath := os.Getenv("MSGVAULT_TEST_PST_EMPTY_ATTACHMENT_TABLE")
	if pstPath == "" {
		t.Skip("set MSGVAULT_TEST_PST_EMPTY_ATTACHMENT_TABLE to a PST containing an empty attachment table")
	}
	require := require.New(t)
	assert := assert.New(t)
	require.Positive(countEmptyAttachmentTables(t, pstPath), "archive has no empty attachment table")

	var logs bytes.Buffer
	st := openIntegrationStore(t)
	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier: "user@example.com",
		NoResume:   true,
		Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
	})
	require.NoError(err, "ImportPst")
	assert.NotContains(logs.String(), "read attachments failed")
	assert.Positive(summary.MessagesProcessed, "MessagesProcessed")
	assert.False(summary.HardErrors, "HardErrors")
}

// TestImportPst_SupportPST_Idempotent verifies that re-importing the same PST
// skips all messages (content-hash deduplication).
func TestImportPst_SupportPST_Idempotent(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{
		Identifier: "support@hackingteam.com",
		NoResume:   true,
	}

	// First import.
	first, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err, "first ImportPst")
	require.NotZero(first.MessagesAdded, "first import added no messages")

	// Second import — everything should be skipped.
	second, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err, "second ImportPst")
	assert.Equal(first.MessagesAdded, second.MessagesSkipped,
		"second import skipped count should equal first import added count")
	assert.Equal(int64(0), second.MessagesAdded, "second import: added")
}

func TestImportPst_DoesNotCheckpointPastHeaderRepairFailure(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	first, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier: "owner@example.test",
		NoResume:   true,
	})
	require.NoError(err)
	require.Zero(first.Errors)

	var failedID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT id FROM messages
		WHERE source_id = ? AND rfc822_message_id IS NOT NULL AND rfc822_message_id <> ''
		ORDER BY id LIMIT 1
	`, first.SourceID).Scan(&failedID))
	var laterMessages int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM messages WHERE source_id = ? AND id > ?`, first.SourceID, failedID,
	).Scan(&laterMessages))
	require.GreaterOrEqual(laterMessages, 2, "the failed repair must have a later batch")
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET metadata = '{' WHERE id = ?`, failedID)
	require.NoError(err)

	failed, err := importPstWithBatchSize(t.Context(), st, pstPath, PstImportOptions{
		Identifier:         "owner@example.test",
		NoResume:           true,
		CheckpointInterval: 1,
	}, 2)
	require.NoError(err)
	require.True(failed.HardErrors)
	require.Equal(int64(1), failed.Errors)

	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET metadata = NULL WHERE id = ?`, failedID)
	require.NoError(err)
	resumed, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier:         "owner@example.test",
		CheckpointInterval: 1,
	})
	require.NoError(err)
	require.True(resumed.WasResumed)

	var metadata string
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COALESCE(metadata, '') FROM messages WHERE id = ?`, failedID,
	).Scan(&metadata))
	assert.Contains(metadata, `"pst_thread_key"`)
}

// TestImportPst_SupportPST_CrossFolderLabels verifies that duplicate messages
// (same content in Drafts and Sent Messages) get both folder labels applied
// rather than being ingested twice.
func TestImportPst_SupportPST_CrossFolderLabels(t *testing.T) {
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")

	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier: "support@hackingteam.com",
		NoResume:   true,
	})
	require.NoError(t, err, "ImportPst")

	// support.pst has 17 raw items but some subjects appear in both Drafts and
	// Sent Messages (duplicates). The total processed should equal all items.
	// Added + Skipped should equal processed (no items dropped).
	assert.Equal(t,
		summary.MessagesProcessed,
		summary.MessagesAdded+summary.MessagesSkipped+summary.MessagesUpdated,
		"accounting mismatch: added(%d)+skipped(%d)+updated(%d) != processed(%d)",
		summary.MessagesAdded, summary.MessagesSkipped, summary.MessagesUpdated, summary.MessagesProcessed)
}

// TestImportPst_SupportPST_SkipFolder verifies that --skip-folder correctly
// excludes the specified folder from import.
func TestImportPst_SupportPST_SkipFolder(t *testing.T) {
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")

	// Skip Drafts (6 messages) — should only import Sent Messages (11).
	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier:  "support@hackingteam.com",
		SkipFolders: []string{"Drafts"},
		NoResume:    true,
	})
	require.NoError(t, err, "ImportPst")

	// With Drafts skipped we process fewer messages. Some "Sent Messages" subjects
	// also appear in Drafts — but those aren't processed since Drafts is skipped.
	// At minimum we should have processed fewer than all 17.
	assert.Less(t, summary.MessagesProcessed, int64(17),
		"MessagesProcessed with Drafts skipped; expected < 17")
	assert.NotZero(t, summary.MessagesProcessed,
		"MessagesProcessed; Sent Messages should still be imported")
}

// TestImportPst_SupportPST_ContextCancelled verifies that cancelling mid-import
// saves a checkpoint and returns cleanly (no panic, no hang).
func TestImportPst_SupportPST_ContextCancelled(t *testing.T) {
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")

	// Cancel immediately — this should cause ImportPst to abort early.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	summary, err := ImportPst(ctx, st, pstPath, PstImportOptions{
		Identifier: "support@hackingteam.com",
		NoResume:   true,
	})

	// Must not panic and must return a (possibly zero) summary.
	require.NotNil(t, summary, "ImportPst returned nil summary")
	require.NoError(t, err)
}

func TestImportPst_ContextCancellationResumesWithoutSkippingMessages(t *testing.T) {
	for _, tc := range []struct {
		name        string
		batchSize   int
		cancelError bool
	}{
		{"inside a batch", 2, false},
		{"between batches", 1, false},
		{"ingest returns cancellation", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := openIntegrationStore(t)
			pstPath := filepath.Join(pstTestdataDir, "support.pst")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var ingestCalls int
			interrupted, err := importPstWithBatchSize(ctx, st, pstPath, PstImportOptions{
				Identifier:         "owner@example.test",
				CheckpointInterval: 200,
				IngestFunc: func(
					ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string,
					labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time,
					log *slog.Logger,
				) error {
					ingestCalls++
					if tc.cancelError {
						cancel()
						return ctx.Err()
					}
					err := IngestRawMessage(ctx, st, sourceID, identifier, attachmentsDir, labelIDs,
						sourceMsgID, rawHash, raw, fallbackDate, log, nil)
					if err == nil && ingestCalls == 1 {
						cancel()
					}
					return err
				},
			}, tc.batchSize)
			require.NoError(err, "an interrupted import reports through the summary, not an error")
			require.Equal(1, ingestCalls)
			if tc.cancelError {
				assert.Zero(interrupted.Errors)
				assert.Empty(unresolvedPstItems(t, st, interrupted.SourceID))
			} else {
				require.Equal(int64(1), interrupted.MessagesAdded)
			}

			resumed, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
				Identifier: "owner@example.test",
			})
			require.NoError(err)
			assert.True(resumed.WasResumed)

			var messageCount int64
			require.NoError(st.DB().QueryRowContext(
				t.Context(),
				`SELECT COUNT(*) FROM messages WHERE source_id = ?`, interrupted.SourceID,
			).Scan(&messageCount))
			assert.Equal(int64(17), messageCount)
		})
	}
}

// TestImportPst_32BitPST verifies that a 32-bit format PST is handled
// gracefully. go-pst may fail to read sub-folder metadata in 32-bit files;
// the importer reports any unreadable branches.
func TestImportPst_32BitPST(t *testing.T) {
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "32-bit.pst")

	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier: "user@example.com",
		NoResume:   true,
	})
	require.NoError(t, err, "ImportPst")
	// 32-bit.pst has no readable email messages.
	assert.Equal(t, int64(0), summary.MessagesProcessed, "MessagesProcessed")
	assert.False(t, summary.HardErrors, "HardErrors")
	assert.Equal(t, int64(1), summary.Errors)
	var syncID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&syncID))
	items, err := st.ListSyncRunItems(syncID, "error", 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "pst_subfolders_unreadable", items[0].ErrorKind)
}

// A cancel that lands after an existing message's header repair commits
// leaves the checkpoint at that message, so a resumed import never revisits
// it. Its folder label must be restored before the import stops.
//
// Not parallel: it replaces the process-wide slog default and SQL log options.
func TestImportPst_CancelAfterHeaderRepairRestoresFolderLabel(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "owner@example.test"}
	first, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Zero(first.Errors)

	db := st.DB()
	messageLabels := func() []string {
		rows, err := db.QueryContext(t.Context(), `
			SELECT ml.message_id || ':' || ml.label_id FROM message_labels ml
			JOIN messages m ON m.id = ml.message_id
			WHERE m.source_id = ? ORDER BY ml.message_id, ml.label_id`, first.SourceID)
		require.NoError(err)
		defer func() { require.NoError(rows.Close()) }()
		var labels []string
		for rows.Next() {
			var label string
			require.NoError(rows.Scan(&label))
			labels = append(labels, label)
		}
		require.NoError(rows.Err())
		return labels
	}
	want := messageLabels()
	require.NotEmpty(want)

	// Drop the folder labels the re-import must restore, and the header facts
	// whose repair is the commit the cancel waits for.
	_, err = db.ExecContext(t.Context(), `DELETE FROM message_labels
		WHERE message_id IN (SELECT id FROM messages WHERE source_id = ?)`, first.SourceID)
	require.NoError(err)
	_, err = db.ExecContext(t.Context(),
		`UPDATE messages SET rfc822_message_id = NULL WHERE source_id = ?`, first.SourceID)
	require.NoError(err)

	queryCtx := context.WithoutCancel(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var repaired int
		require.NoError(db.QueryRowContext(queryCtx, `SELECT COUNT(*) FROM messages
			WHERE source_id = ? AND rfc822_message_id IS NOT NULL`, first.SourceID).Scan(&repaired))
		return repaired > 0
	})

	interrupted, err := ImportPst(ctx, st, pstPath, opts)
	require.NoError(err, "an interrupted import reports through the summary, not an error")
	require.True(canceled(), "the cancel must land after a header repair commits")
	require.Less(interrupted.MessagesProcessed, first.MessagesProcessed, "the cancel must stop the import")

	resumed, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.True(resumed.WasResumed)
	assert.Equal(want, messageLabels(), "every message must regain its folder labels")
}

// pstEncrypt encodes plain bytes as the fixture's compressible encryption stores them.
func pstEncrypt(plain ...byte) []byte {
	alphabet := make([]byte, 256)
	for i := range alphabet {
		alphabet[i] = byte(i)
	}
	var inverse [256]byte
	for encoded, decoded := range new(pstlib.HeapOnNodeReader).DecodeCompressibleEncryption(alphabet) {
		inverse[decoded] = byte(encoded)
	}
	for i, b := range plain {
		plain[i] = inverse[b]
	}
	return plain
}

// inflatedPstFixture changes the reported size without changing attachment data.
func inflatedPstFixture(t *testing.T, size uint32) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(pstTestdataDir, "support.pst"))
	require.NoError(t, err)
	original := pstEncrypt(binary.LittleEndian.AppendUint32(nil, 3287)...)
	require.Equal(t, 2, bytes.Count(data, original))
	data = bytes.ReplaceAll(data, original, pstEncrypt(binary.LittleEndian.AppendUint32(nil, size)...))
	path := filepath.Join(t.TempDir(), "archive.pst")
	require.NoError(t, os.WriteFile(path, data, 0600))
	return path
}

func unresolvedPstItems(t *testing.T, st *store.Store, sourceID int64) []store.SyncRunItem {
	t.Helper()
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), sourceID)
	require.NoError(t, err)
	return items
}

// failedPstRun leaves an interrupted import run with one unresolved item per key.
func failedPstRun(t *testing.T, st *store.Store, sourceID int64, kinds map[string]string) {
	t.Helper()
	syncID, err := st.StartSync(sourceID, "import-pst")
	require.NoError(t, err)
	for key, kind := range kinds {
		require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: syncID, SourceMessageID: key, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: kind, ErrorMessage: "unreadable"}))
	}
	require.NoError(t, st.FailSync(syncID, "interrupted"))
}

func TestImportPst_OmittedAttachments(t *testing.T) {
	pstPath := inflatedPstFixture(t, 3<<30)
	const limit int64 = 4600
	const subject = "IMPORTANT: Support portal downtime for maintenance"

	st := testutil.NewTestStore(t)
	attachmentsDir := t.TempDir()
	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier: "pst@example.test", NoResume: true, MaxMessageBytes: limit, AttachmentsDir: attachmentsDir,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(2), summary.Errors)
	assert.Equal(t, int64(17), summary.MessagesAdded)
	assert.False(t, summary.HardErrors)
	var syncID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&syncID))
	items, err := st.ListSyncRunItems(syncID, "error", 100)
	require.NoError(t, err)
	for _, attachment := range []struct {
		name string
		size uint64
	}{{"support@hackingteam.it.asc", 3 << 30}, {"ATT00001.htm", 317}} {
		var found bool
		for _, item := range items {
			if strings.Contains(item.ErrorMessage, attachment.name) {
				found = true
				assert.Equal(t, "pst_attachment_omitted", item.ErrorKind)
				assert.Contains(t, item.ErrorMessage, subject)
				assert.Contains(t, item.ErrorMessage, humanize.IBytes(attachment.size))
			}
		}
		assert.True(t, found)
	}
	var before int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&before))
	again, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{Identifier: "pst@example.test", NoResume: true, MaxMessageBytes: limit, AttachmentsDir: attachmentsDir})
	require.NoError(t, err)
	assert.Len(t, again.FailedItems, 2)
	assert.Len(t, unresolvedPstItems(t, st, summary.SourceID), 2)

	retry, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{Identifier: "pst@example.test", NoResume: true, MaxMessageBytes: 4 << 30, AttachmentsDir: attachmentsDir})
	require.NoError(t, err)
	assert.Empty(t, retry.FailedItems)
	assert.Equal(t, int64(1), retry.MessagesUpdated)
	assert.Empty(t, unresolvedPstItems(t, st, summary.SourceID))
	var after int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&after))
	assert.Equal(t, before+2, after)
}

func TestImportPst_ReportsIngestFailures(t *testing.T) {
	st := openIntegrationStore(t)
	var calls int
	summary, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{
		Identifier: "failure@example.test", NoResume: true,
		IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
			calls++
			if calls == 1 {
				return errors.New("test ingestion failure")
			}
			return pstMessageIngester(nil, nil)(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log)
		},
	})
	require.NoError(t, err)
	assert.True(t, summary.HardErrors)
	_, unresolved, err := st.ListUnresolvedSyncItems(t.Context(), summary.SourceID, 0, 100, false)
	require.NoError(t, err)
	require.Len(t, unresolved, 1)
	for _, item := range unresolved {
		assert.Equal(t, "pst_ingest_failed", item.ErrorKind)
		assert.Contains(t, item.ErrorMessage, "test ingestion failure")
	}
	assert.Len(t, summary.FailedItems, 1)
	retry, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{Identifier: "failure@example.test"})
	require.NoError(t, err)
	require.True(t, retry.WasResumed)
	require.Zero(t, retry.Errors)
	_, unresolved, err = st.ListUnresolvedSyncItems(t.Context(), summary.SourceID, 0, 100, false)
	require.NoError(t, err)
	assert.Empty(t, unresolved)
}

func TestImportPst_RetryOversizedBeforeCheckpoint(t *testing.T) {
	st := openIntegrationStore(t)
	path := filepath.Join(pstTestdataDir, "support.pst")
	calls := 0
	var oversizedBeforeFailure int
	first, err := importPstWithBatchSize(t.Context(), st, path, PstImportOptions{
		Identifier: "retry@example.test", MaxMessageBytes: 3000, CheckpointInterval: 1,
		IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
			calls++
			if calls == 3 {
				items, err := st.ListUnresolvedSyncItemErrors(ctx, sourceID)
				require.NoError(t, err)
				for _, item := range items {
					if item.ErrorKind == "pst_message_oversized" {
						oversizedBeforeFailure++
					}
				}
				return errors.New("test failure")
			}
			return pstMessageIngester(nil, nil)(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log)
		},
	}, 1)
	require.NoError(t, err)
	require.True(t, first.HardErrors)
	_, before, err := st.ListUnresolvedSyncItems(t.Context(), first.SourceID, 0, 100, false)
	require.NoError(t, err)
	var oversizedItem *store.SyncRunItem
	for _, item := range before {
		if item.ErrorKind == "pst_message_oversized" {
			oversizedItem = &item
			break
		}
	}
	var token string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT cursor_before FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&token))
	var cp pstCheckpoint
	require.NoError(t, json.Unmarshal([]byte(token), &cp))
	require.Positive(t, cp.MsgIndex)
	require.Positive(t, oversizedBeforeFailure, "an oversized message must precede the checkpoint")
	require.NotNil(t, oversizedItem)
	assert.Contains(t, oversizedItem.ErrorMessage, "exceeds")
	assert.Contains(t, oversizedItem.ErrorMessage, oversizedItem.SourceMessageID[strings.LastIndex(oversizedItem.SourceMessageID, "-"):])
	assert.Contains(t, oversizedItem.ErrorMessage, humanize.IBytes(3000))
	retry, err := ImportPst(t.Context(), st, path, PstImportOptions{Identifier: "retry@example.test"})
	require.NoError(t, err)
	require.True(t, retry.WasResumed)
	_, after, err := st.ListUnresolvedSyncItems(t.Context(), first.SourceID, 0, 100, false)
	require.NoError(t, err)
	var oversizedAfter int
	for _, item := range after {
		if item.ErrorKind == "pst_message_oversized" {
			oversizedAfter++
		}
	}
	assert.Equal(t, oversizedBeforeFailure, oversizedAfter)
}

func TestImportPst_LedgerFailureStopsCheckpoint(t *testing.T) {
	for _, status := range []string{"error", "resolved"} {
		t.Run(status, func(t *testing.T) {
			st := openIntegrationStore(t)
			path := filepath.Join(pstTestdataDir, "support.pst")
			if status == "resolved" {
				first, err := ImportPst(t.Context(), st, path, PstImportOptions{Identifier: "ledger@example.test", MaxMessageBytes: 100})
				require.NoError(t, err)
				require.Positive(t, first.Errors)
			}
			_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_pst_item BEFORE INSERT ON sync_run_items WHEN NEW.status = '`+status+`' BEGIN SELECT RAISE(FAIL, 'ledger unavailable'); END`)
			require.NoError(t, err)
			limit := int64(3450)
			if status == "resolved" {
				limit = 0
			}
			failed, err := importPstWithBatchSize(t.Context(), st, path, PstImportOptions{Identifier: "ledger@example.test", NoResume: true, MaxMessageBytes: limit, CheckpointInterval: 1}, 1)
			require.ErrorContains(t, err, "ledger unavailable")
			assert.True(t, failed.HardErrors)
			var token string
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT cursor_before FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&token))
			var cp pstCheckpoint
			require.NoError(t, json.Unmarshal([]byte(token), &cp))
			if status == "error" {
				assert.Equal(t, int64(2), cp.MsgIndex)
			} else {
				assert.Zero(t, cp.MsgIndex)
			}
			_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_pst_item`)
			require.NoError(t, err)
			retry, err := ImportPst(t.Context(), st, path, PstImportOptions{Identifier: "ledger@example.test", MaxMessageBytes: limit})
			require.NoError(t, err)
			assert.True(t, retry.WasResumed)
			items := unresolvedPstItems(t, st, retry.SourceID)
			if status == "error" {
				assert.Positive(t, retry.Errors)
				assert.NotEmpty(t, items)
			} else {
				assert.Empty(t, items)
			}
		})
	}
}

func TestImportPst_ArchivedMessagesUnderLowerLimit(t *testing.T) {
	st := openIntegrationStore(t)
	path := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "lower@example.test", NoResume: true}
	_, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	opts.MaxMessageBytes = 3000
	summary, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	// Archived copies already hold their attachments; a lower limit omits
	// nothing from the archive.
	assert.Empty(t, unresolvedPstItems(t, st, summary.SourceID))
	assert.Empty(t, summary.FailedItems)
}

func TestImportPst_FinalCheckpointFailure(t *testing.T) {
	st := openIntegrationStore(t)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_final_checkpoint BEFORE UPDATE ON sync_runs WHEN NEW.messages_processed > 0 BEGIN SELECT RAISE(FAIL, 'checkpoint unavailable'); END`)
	require.NoError(t, err)
	summary, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{Identifier: "checkpoint@example.test", NoResume: true})
	require.ErrorContains(t, err, "checkpoint unavailable")
	require.NotNil(t, summary)
	assert.True(t, summary.HardErrors)
	var status string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT status FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&status))
	assert.Equal(t, "failed", status)
}

func TestImportPst_RecoveryPreservesSizeLimitAndLabels(t *testing.T) {
	pstPath := inflatedPstFixture(t, 6000)

	baseline := testutil.NewTestStore(t)
	var fullSize int
	_, err := ImportPst(t.Context(), baseline, pstPath, PstImportOptions{
		Identifier: "baseline@example.test", NoResume: true, MaxMessageBytes: 20000,
		IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
			if bytes.Count(raw, []byte("Content-Disposition:")) == 2 {
				fullSize = len(raw)
			}
			return pstMessageIngester(nil, nil)(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log)
		},
	})
	require.NoError(t, err)
	require.Greater(t, fullSize, 6000)

	st := testutil.NewTestStore(t)
	opts := PstImportOptions{Identifier: "retry@example.test", NoResume: true, MaxMessageBytes: 4600}
	first, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(t, err)
	require.Len(t, unresolvedPstItems(t, st, first.SourceID), 2)
	labelID, err := st.EnsureLabel(t.Context(), first.SourceID, "extra", "extra", "user")
	require.NoError(t, err)
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ?`), first.SourceID)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	for _, id := range ids {
		require.NoError(t, st.AddMessageLabels(t.Context(), id, []int64{labelID}))
	}

	opts.MaxMessageBytes = int64(fullSize - 1)
	oversized, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(t, err)
	assert.Zero(t, oversized.MessagesUpdated)
	assert.Len(t, unresolvedPstItems(t, st, first.SourceID), 2)

	opts.MaxMessageBytes = 0
	retry, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), retry.MessagesUpdated)
	assert.Empty(t, unresolvedPstItems(t, st, first.SourceID))
	for _, id := range ids {
		labels, err := st.MessageLabelIDsContext(t.Context(), id)
		require.NoError(t, err)
		assert.Contains(t, labels, labelID)
	}
}

func TestImportPst_PartialRetryPreservesArchivedAttachments(t *testing.T) {
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	st := testutil.NewTestStore(t)
	opts := PstImportOptions{Identifier: "retry@example.test", NoResume: true, MaxMessageBytes: 20000}
	first, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(t, err)
	require.Empty(t, unresolvedPstItems(t, st, first.SourceID))

	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ?`), first.SourceID)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	raws := make(map[int64][32]byte, len(ids))
	for _, id := range ids {
		raw, err := st.GetMessageRaw(id)
		require.NoError(t, err)
		raws[id] = sha256.Sum256(raw)
	}
	opts.MaxMessageBytes = 3400
	retry, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(t, err)
	assert.Zero(t, retry.MessagesUpdated)
	for _, id := range ids {
		raw, err := st.GetMessageRaw(id)
		require.NoError(t, err)
		assert.Equal(t, raws[id], sha256.Sum256(raw))
	}
}

func TestImportPst_RecoversPreviouslyUnreportedOmissions(t *testing.T) {
	path := inflatedPstFixture(t, 6000)
	st := testutil.NewTestStore(t)
	opts := PstImportOptions{Identifier: "retry@example.test", NoResume: true, MaxMessageBytes: 4600}
	first, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	warnings := unresolvedPstItems(t, st, first.SourceID)
	require.Len(t, warnings, 2)
	syncID, err := st.StartSync(first.SourceID, "import-pst")
	require.NoError(t, err)
	for _, warning := range warnings {
		require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: syncID, SourceMessageID: warning.SourceMessageID, Phase: "ingest", Status: store.SyncRunItemStatusResolved}))
	}
	require.NoError(t, st.FailSync(syncID, "interrupted"))
	require.Empty(t, unresolvedPstItems(t, st, first.SourceID))

	retry, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Len(t, retry.FailedItems, 2)
	assert.Len(t, unresolvedPstItems(t, st, first.SourceID), 2)
	opts.MaxMessageBytes = 20000
	recovered, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), recovered.MessagesUpdated)
	assert.Empty(t, unresolvedPstItems(t, st, first.SourceID))
}

func TestImportPst_ClearsFingerprintWarningsOnlyForSameArchive(t *testing.T) {
	path := inflatedPstFixture(t, 6000)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	otherPath := filepath.Join(t.TempDir(), "other.pst")
	// The two archives share a record key and item IDs, but have different fingerprints.
	data[4000] ^= 0xff
	require.NoError(t, os.WriteFile(otherPath, data, 0600))
	archiveID, err := pstArchiveFingerprint(path)
	require.NoError(t, err)
	otherID, err := pstArchiveFingerprint(otherPath)
	require.NoError(t, err)
	require.NotEqual(t, archiveID, otherID)
	st := testutil.NewTestStore(t)
	opts := PstImportOptions{Identifier: "retry@example.test", NoResume: true, MaxMessageBytes: 4600}
	first, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	warnings := unresolvedPstItems(t, st, first.SourceID)
	require.Len(t, warnings, 2)
	var keys []string
	for _, warning := range warnings {
		keys = append(keys, warning.SourceMessageID)
	}
	opts.MaxMessageBytes = 20000
	_, err = ImportPst(t.Context(), st, otherPath, opts)
	require.NoError(t, err)
	remaining := unresolvedPstItems(t, st, first.SourceID)
	var remainingKeys []string
	for _, item := range remaining {
		remainingKeys = append(remainingKeys, item.SourceMessageID)
	}
	assert.ElementsMatch(t, keys, remainingKeys)

	retry, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), retry.MessagesUpdated)
	assert.Empty(t, unresolvedPstItems(t, st, first.SourceID))
}

func TestImportPst_ClearsWarningsForAlreadyArchivedOmissions(t *testing.T) {
	path := inflatedPstFixture(t, 6000)
	st := testutil.NewTestStore(t)
	opts := PstImportOptions{Identifier: "retry@example.test", NoResume: true, MaxMessageBytes: 4600}
	first, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	warnings := unresolvedPstItems(t, st, first.SourceID)
	require.Len(t, warnings, 2)
	opts.MaxMessageBytes = 20000
	_, err = ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	require.Empty(t, unresolvedPstItems(t, st, first.SourceID))
	stale := make(map[string]string)
	for _, warning := range warnings {
		stale[warning.SourceMessageID] = warning.ErrorKind
	}
	failedPstRun(t, st, first.SourceID, stale)
	opts.MaxMessageBytes = 4600
	retry, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Empty(t, retry.FailedItems)
	assert.Empty(t, unresolvedPstItems(t, st, first.SourceID))
}

func TestPstCompareAttachments(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("pst", "owner@example.test")
	require.NoError(t, err)
	entry := &pstreader.MessageEntry{Subject: "Example", BodyText: "Body"}
	archived := []pstreader.AttachmentEntry{
		{Filename: `C:\Docs\report.pdf`, Content: []byte("report")},
		{MIMEType: "text/html", ContentID: "inline", Content: []byte("<p>inline</p>")},
	}
	raw, err := pstreader.BuildRFC5322(entry, archived)
	require.NoError(t, err)
	require.NoError(t, pstMessageIngester(nil, nil)(t.Context(), st, src.ID, src.Identifier, t.TempDir(), nil, "pst-example", "hash", raw, time.Time{}, slog.Default()))
	ids, err := st.MessageExistsBatch(src.ID, []string{"pst-example"})
	require.NoError(t, err)
	require.Contains(t, ids, "pst-example")

	// A readable second attachment cannot replace the archive while its first
	// attachment is absent from the read.
	incoming := []pstreader.AttachmentEntry{{Filename: "new.txt", Content: []byte("new")}}
	partial, err := pstreader.BuildRFC5322(entry, incoming)
	require.NoError(t, err)
	names, missing, canRecover, same, err := pstCompareAttachments(t.Context(), st, ids["pst-example"], partial, []pstAttachment{{key: "#3"}})
	require.NoError(t, err)
	assert.Equal(t, 1, names["report.pdf"])
	assert.Equal(t, 1, names[""])
	require.Len(t, missing, 1)
	assert.Equal(t, "#3", missing[0].key)
	assert.False(t, canRecover)
	assert.False(t, same)

	// A complete retry detects the unnamed inline part as new content.
	withoutInline, err := pstreader.BuildRFC5322(entry, archived[:1])
	require.NoError(t, err)
	require.NoError(t, pstMessageIngester(nil, nil)(t.Context(), st, src.ID, src.Identifier, t.TempDir(), nil, "pst-example", "hash2", withoutInline, time.Time{}, slog.Default()))
	_, missing, canRecover, same, err = pstCompareAttachments(t.Context(), st, ids["pst-example"], raw, []pstAttachment{{key: "#1"}, {key: "#2"}})
	require.NoError(t, err)
	require.Len(t, missing, 1)
	assert.Equal(t, "#2", missing[0].key)
	assert.True(t, canRecover)
	assert.False(t, same)
}

func TestImportPst_PartialRetryReportsReadableMissingAttachment(t *testing.T) {
	path := filepath.Join(pstTestdataDir, "support.pst")
	st := testutil.NewTestStore(t)
	opts := PstImportOptions{Identifier: "retry@example.test", NoResume: true, MaxMessageBytes: 20000}
	first, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT id, source_message_id FROM messages WHERE source_id = ?`), first.SourceID)
	require.NoError(t, err)
	type savedMessage struct {
		id  int64
		key string
	}
	var messages []savedMessage
	for rows.Next() {
		var message savedMessage
		require.NoError(t, rows.Scan(&message.id, &message.key))
		messages = append(messages, message)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	var message savedMessage
	var parts []mime.Attachment
	for _, candidate := range messages {
		raw, err := st.GetMessageRaw(candidate.id)
		require.NoError(t, err)
		parts, err = mime.ParseAttachmentParts(raw)
		require.NoError(t, err)
		if len(parts) == 2 {
			message = candidate
			break
		}
	}
	require.NotZero(t, message.id)
	// Keep only the second attachment in the archived copy.
	entry := &pstreader.MessageEntry{Subject: "Partial archive", BodyText: "Body"}
	partial, err := pstreader.BuildRFC5322(entry, []pstreader.AttachmentEntry{{Filename: parts[1].Filename, MIMEType: parts[1].ContentType, ContentID: parts[1].ContentID, Content: parts[1].Content}})
	require.NoError(t, err)
	require.NoError(t, pstMessageIngester(nil, nil)(t.Context(), st, first.SourceID, opts.Identifier, t.TempDir(), nil, message.key, "partial", partial, time.Time{}, slog.Default()))

	opts.MaxMessageBytes = 3400
	retry, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	items := unresolvedPstItems(t, st, first.SourceID)
	require.Len(t, items, 1)
	assert.Equal(t, message.key+"#1", items[0].SourceMessageID)
	assert.Len(t, retry.FailedItems, 1)

	opts.MaxMessageBytes = 20000
	_, err = ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Empty(t, unresolvedPstItems(t, st, first.SourceID))
}
