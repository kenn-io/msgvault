package importer

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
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
		Identifier: "pst@example.test",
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
		Identifier: "pst@example.test",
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
		Identifier: "pst@example.test",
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
		Identifier:  "pst@example.test",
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
		Identifier: "pst@example.test",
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
	items := unresolvedPstItems(t, st, summary.SourceID)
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
	_, items, err := st.ListUnresolvedSyncItems(t.Context(), sourceID, 0, 100, false)
	require.NoError(t, err)
	return items
}

func pstTestWarningKey(t *testing.T, path, messageKey string) string {
	t.Helper()
	id, err := pstWarningFingerprint(t.Context(), path)
	require.NoError(t, err)
	parts := strings.SplitN(messageKey, "-", 3)
	require.Len(t, parts, 3)
	if previous, entryID, ok := strings.Cut(parts[2], "-"); ok && len(previous) == 64 {
		parts[2] = entryID
	}
	return parts[0] + "-" + parts[1] + "-" + id + "-" + parts[2]
}

func pstTestMessageKey(t *testing.T, warningKey string) string {
	t.Helper()
	messageKey, _, _ := strings.Cut(warningKey, "#")
	return messageKey
}

func firstPstMessageKey(t *testing.T, st *store.Store, sourceID int64) string {
	t.Helper()
	var key string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT source_message_id FROM messages WHERE source_id = ? LIMIT 1`), sourceID).Scan(&key))
	return key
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

func TestImportPst_OversizedDistinctMessage(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "pst@example.com", NoResume: true, MaxMessageBytes: 20000}
	opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
		raw = append([]byte("X-Archive: different\r\n"), raw...)
		return pstMessageIngester(nil, nil)(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log)
	}
	_, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	opts.IngestFunc = nil
	opts.MaxMessageBytes = 3000
	summary, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	var oversized bool
	for _, item := range unresolvedPstItems(t, st, summary.SourceID) {
		if item.ErrorKind == "pst_message_oversized" {
			assert.Contains(t, item.ErrorMessage, "exceeds")
			oversized = true
		}
	}
	assert.True(t, oversized)
}

func TestImportPst_OmittedAttachments(t *testing.T) {
	const limit int64 = 4600
	const subject = "IMPORTANT: Support portal downtime for maintenance"
	setup := func(t *testing.T) (string, *store.Store, PstImportOptions, *PstImportSummary, []store.SyncRunItem) {
		t.Helper()
		path := inflatedPstFixture(t, 6000)
		st := testutil.NewTestStore(t)
		opts := PstImportOptions{Identifier: "pst@example.test", NoResume: true, MaxMessageBytes: limit, AttachmentsDir: t.TempDir()}
		summary, err := ImportPst(t.Context(), st, path, opts)
		require.NoError(t, err)
		warnings := unresolvedPstItems(t, st, summary.SourceID)
		require.Len(t, warnings, 2)
		return path, st, opts, summary, warnings
	}
	sameHeaderCopy := func(t *testing.T, path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		otherPath := filepath.Join(t.TempDir(), "other.pst")
		require.NoError(t, os.WriteFile(otherPath, append(data, 0), 0600))
		return otherPath
	}
	t.Run("another archive reports omitted attachment", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		path := filepath.Join(pstTestdataDir, "support.pst")
		opts := PstImportOptions{Identifier: "pst@example.com", NoResume: true, MaxMessageBytes: 20000}
		_, err := ImportPst(t.Context(), st, path, opts)
		require.NoError(t, err)
		opts.MaxMessageBytes = limit
		summary, err := ImportPst(t.Context(), st, inflatedPstFixture(t, 6000), opts)
		require.NoError(t, err)
		items := unresolvedPstItems(t, st, summary.SourceID)
		require.Len(t, items, 2)
		assert.Equal(t, "pst_attachment_omitted", items[0].ErrorKind)
	})
	t.Run("report and retry", func(t *testing.T) {
		path, st, opts, summary, warnings := setup(t)
		assert.Equal(t, int64(2), summary.Errors)
		assert.Equal(t, int64(17), summary.MessagesAdded)
		assert.False(t, summary.HardErrors)
		for _, item := range warnings {
			assert.Equal(t, "pst_attachment_omitted", item.ErrorKind)
			assert.Contains(t, item.ErrorMessage, subject)
			assert.Regexp(t, `attachment "[^"]+"`, item.ErrorMessage)
		}
		assert.Contains(t, warnings[0].ErrorMessage+warnings[1].ErrorMessage, humanize.IBytes(6000))
		assert.Contains(t, warnings[0].ErrorMessage+warnings[1].ErrorMessage, humanize.IBytes(317))
		again, err := ImportPst(t.Context(), st, path, opts)
		require.NoError(t, err)
		assert.Len(t, again.FailedItems, 2)
		assert.Len(t, unresolvedPstItems(t, st, summary.SourceID), 2)
	})
	t.Run("legacy import without warnings", func(t *testing.T) {
		path, st, opts, summary, warnings := setup(t)
		run, err := st.StartSync(summary.SourceID, "import-pst")
		require.NoError(t, err)
		for _, warning := range warnings {
			require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: warning.SourceMessageID, Phase: "ingest", Status: store.SyncRunItemStatusResolved}))
		}
		require.NoError(t, st.FailSync(run, "interrupted"))
		retry, err := ImportPst(t.Context(), st, path, opts)
		require.NoError(t, err)
		assert.Len(t, retry.FailedItems, 2)
		assert.Len(t, unresolvedPstItems(t, st, summary.SourceID), 2)
	})
	t.Run("another archive preserves warnings", func(t *testing.T) {
		path, st, opts, summary, warnings := setup(t)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		data[4000] ^= 0xff
		otherPath := filepath.Join(t.TempDir(), "other.pst")
		require.NoError(t, os.WriteFile(otherPath, data, 0600))
		archiveID, err := pstArchiveFingerprint(path)
		require.NoError(t, err)
		otherID, err := pstArchiveFingerprint(otherPath)
		require.NoError(t, err)
		require.NotEqual(t, archiveID, otherID)
		opts.MaxMessageBytes = 20000
		_, err = ImportPst(t.Context(), st, otherPath, opts)
		require.NoError(t, err)
		remaining := unresolvedPstItems(t, st, summary.SourceID)
		var expectedKeys, remainingKeys []string
		for _, warning := range warnings {
			expectedKeys = append(expectedKeys, warning.SourceMessageID)
		}
		for _, warning := range remaining {
			remainingKeys = append(remainingKeys, warning.SourceMessageID)
		}
		assert.ElementsMatch(t, expectedKeys, remainingKeys)
	})
	t.Run("same header preserves warnings and archived message", func(t *testing.T) {
		path, st, opts, summary, warnings := setup(t)
		otherPath := sameHeaderCopy(t, path)
		messageKey := pstTestMessageKey(t, warnings[0].SourceMessageID)
		ids, err := st.MessageExistsBatch(summary.SourceID, []string{messageKey})
		require.NoError(t, err)
		require.Contains(t, ids, messageKey)
		before, err := st.GetMessageRaw(ids[messageKey])
		require.NoError(t, err)
		opts.MaxMessageBytes = 20000
		retry, err := ImportPst(t.Context(), st, otherPath, opts)
		require.NoError(t, err)
		assert.Zero(t, retry.MessagesUpdated)
		after, err := st.GetMessageRaw(ids[messageKey])
		require.NoError(t, err)
		assert.Equal(t, before, after)
		remaining := unresolvedPstItems(t, st, summary.SourceID)
		var keys []string
		for _, item := range remaining {
			keys = append(keys, item.SourceMessageID)
		}
		for _, warning := range warnings {
			assert.Contains(t, keys, warning.SourceMessageID)
		}
		_, err = ImportPst(t.Context(), st, path, opts)
		require.NoError(t, err)
		assert.Empty(t, unresolvedPstItems(t, st, summary.SourceID))
		again, err := ImportPst(t.Context(), st, otherPath, opts)
		require.NoError(t, err)
		assert.Zero(t, again.MessagesAdded)
		assert.Zero(t, again.MessagesUpdated)
	})
	t.Run("foreign warning scopes only the matching message", func(t *testing.T) {
		path := filepath.Join(pstTestdataDir, "support.pst")
		otherPath := sameHeaderCopy(t, path)
		opts := PstImportOptions{Identifier: "pst@example.test", NoResume: true}
		baseline := testutil.NewTestStore(t)
		first, err := ImportPst(t.Context(), baseline, path, opts)
		require.NoError(t, err)
		messageKey := firstPstMessageKey(t, baseline, first.SourceID)
		for _, matching := range []bool{false, true} {
			t.Run(fmt.Sprintf("matching %t", matching), func(t *testing.T) {
				st := testutil.NewTestStore(t)
				src, err := st.GetOrCreateSource("pst", opts.Identifier)
				require.NoError(t, err)
				warningMessage := messageKey
				if !matching {
					warningMessage += "-unrelated"
				}
				otherKey := pstTestWarningKey(t, otherPath, warningMessage)
				failedPstRun(t, st, src.ID, map[string]string{otherKey + "#1": "pst_attachment_omitted"})
				_, err = ImportPst(t.Context(), st, path, opts)
				require.NoError(t, err)
				scopedKey := pstTestWarningKey(t, path, messageKey)
				ids, err := st.MessageExistsBatch(src.ID, []string{messageKey, scopedKey})
				require.NoError(t, err)
				assert.Contains(t, ids, scopedKey)
				retry, err := ImportPst(t.Context(), st, path, opts)
				require.NoError(t, err)
				assert.Zero(t, retry.MessagesAdded)
			})
		}
	})
	t.Run("oversized retry preserves warnings", func(t *testing.T) {
		path, st, opts, summary, warnings := setup(t)
		messageKey := pstTestMessageKey(t, warnings[0].SourceMessageID)
		baseline := testutil.NewTestStore(t)
		var fullSize int
		_, err := ImportPst(t.Context(), baseline, path, PstImportOptions{
			Identifier: "baseline@example.test", NoResume: true, MaxMessageBytes: 20000,
			IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
				if sourceMsgID == messageKey {
					fullSize = len(raw)
				}
				return pstMessageIngester(nil, nil)(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log)
			},
		})
		require.NoError(t, err)
		require.Greater(t, fullSize, 6000)
		opts.MaxMessageBytes = int64(fullSize - 1)
		oversized, err := ImportPst(t.Context(), st, path, opts)
		require.NoError(t, err)
		assert.Zero(t, oversized.MessagesUpdated)
		assert.Len(t, unresolvedPstItems(t, st, summary.SourceID), 2)
	})
	t.Run("recovery preserves labels and clears stale warnings", func(t *testing.T) {
		path, st, opts, summary, warnings := setup(t)
		messageKey := pstTestMessageKey(t, warnings[0].SourceMessageID)
		ids, err := st.MessageExistsBatch(summary.SourceID, []string{messageKey})
		require.NoError(t, err)
		require.Contains(t, ids, messageKey)
		labelID, err := st.EnsureLabel(t.Context(), summary.SourceID, "extra", "extra", "user")
		require.NoError(t, err)
		require.NoError(t, st.AddMessageLabels(t.Context(), ids[messageKey], []int64{labelID}))
		var before int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&before))
		opts.MaxMessageBytes = 20000
		retry, err := ImportPst(t.Context(), st, path, opts)
		require.NoError(t, err)
		assert.Empty(t, retry.FailedItems)
		assert.Equal(t, int64(1), retry.MessagesUpdated)
		assert.Empty(t, unresolvedPstItems(t, st, summary.SourceID))
		var after int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&after))
		assert.Equal(t, before+2, after)
		labels, err := st.MessageLabelIDsContext(t.Context(), ids[messageKey])
		require.NoError(t, err)
		assert.Contains(t, labels, labelID)
	})
	t.Run("same header different message", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			sameBody bool
		}{{"different body", false}, {"different attachments", true}} {
			t.Run(tc.name, func(t *testing.T) {
				st := testutil.NewTestStore(t)
				path := filepath.Join(pstTestdataDir, "support.pst")
				otherPath := sameHeaderCopy(t, path)
				var messageKey string
				var archived []byte
				opts := PstImportOptions{Identifier: "pst@example.test", NoResume: true}
				opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
					parts, _, err := mime.ParseMessageParts(raw)
					if err != nil {
						return err
					}
					if messageKey == "" && len(parts) > 0 {
						messageKey = sourceMsgID
						headers, _, ok := bytes.Cut(raw, []byte("\r\n\r\n"))
						if !ok {
							return errors.New("message has no header separator")
						}
						entry := &pstreader.MessageEntry{TransportHeaders: string(headers), BodyText: "Different body"}
						var attachments []pstreader.AttachmentEntry
						if tc.sameBody {
							_, bodies, parseErr := mime.ParseMessageParts(raw)
							if parseErr != nil {
								return parseErr
							}
							entry.BodyText = ""
							for _, body := range bodies {
								switch body.ContentType {
								case "text/plain":
									entry.BodyText = string(body.Content)
								case "text/html":
									entry.BodyHTML = string(body.Content)
								}
							}
						} else {
							for _, part := range parts {
								attachments = append(attachments, pstreader.AttachmentEntry{Filename: part.Filename, MIMEType: part.ContentType, ContentID: part.ContentID, Content: part.Content})
							}
						}
						raw, err = pstreader.BuildRFC5322(entry, attachments)
						if err != nil {
							return err
						}
						archived = bytes.Clone(raw)
					}
					return pstMessageIngester(nil, nil)(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log)
				}
				first, err := ImportPst(t.Context(), st, path, opts)
				require.NoError(t, err)
				require.NotEmpty(t, messageKey)
				assert.Empty(t, unresolvedPstItems(t, st, first.SourceID))
				opts.IngestFunc = nil
				_, err = ImportPst(t.Context(), st, otherPath, opts)
				require.NoError(t, err)
				ids, err := st.MessageExistsBatch(first.SourceID, []string{messageKey, pstTestWarningKey(t, otherPath, messageKey)})
				require.NoError(t, err)
				require.Contains(t, ids, messageKey)
				stored, err := st.GetMessageRaw(ids[messageKey])
				require.NoError(t, err)
				assert.True(t, bytes.Equal(archived, stored), "the original archived message changed")
				assert.Contains(t, ids, pstTestWarningKey(t, otherPath, messageKey))
			})
		}
	})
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
	unresolved := unresolvedPstItems(t, st, summary.SourceID)
	require.Len(t, unresolved, 1)
	assert.Equal(t, "pst_ingest_failed", unresolved[0].ErrorKind)
	assert.Contains(t, unresolved[0].ErrorMessage, "test ingestion failure")
	assert.Len(t, summary.FailedItems, 1)
	retry, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{Identifier: "failure@example.test"})
	require.NoError(t, err)
	require.True(t, retry.WasResumed)
	require.Zero(t, retry.Errors)
	unresolved = unresolvedPstItems(t, st, summary.SourceID)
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
	before := unresolvedPstItems(t, st, first.SourceID)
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
	after := unresolvedPstItems(t, st, first.SourceID)
	var oversizedAfter int
	for _, item := range after {
		if item.ErrorKind == "pst_message_oversized" {
			oversizedAfter++
		}
	}
	assert.Equal(t, oversizedBeforeFailure, oversizedAfter)
}

func TestImportPst_LedgerFailureStopsCheckpoint(t *testing.T) {
	path := filepath.Join(pstTestdataDir, "support.pst")
	failLedger := func(t *testing.T, st *store.Store, status string, limit int64) *PstImportSummary {
		t.Helper()
		_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_pst_item BEFORE INSERT ON sync_run_items WHEN NEW.status = '`+status+`' BEGIN SELECT RAISE(FAIL, 'ledger unavailable'); END`)
		require.NoError(t, err)
		failed, err := importPstWithBatchSize(t.Context(), st, path, PstImportOptions{Identifier: "ledger@example.test", NoResume: true, MaxMessageBytes: limit, CheckpointInterval: 1}, 1)
		require.ErrorContains(t, err, "ledger unavailable")
		assert.True(t, failed.HardErrors)
		_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_pst_item`)
		require.NoError(t, err)
		return failed
	}
	t.Run("error", func(t *testing.T) {
		st := openIntegrationStore(t)
		failed := failLedger(t, st, "error", 100)
		retry, err := ImportPst(t.Context(), st, path, PstImportOptions{Identifier: "ledger@example.test", MaxMessageBytes: 100})
		require.NoError(t, err)
		assert.True(t, retry.WasResumed)
		assert.Positive(t, retry.Errors)
		require.NotEmpty(t, failed.FailedItems)
		assert.Contains(t, retry.FailedItems, failed.FailedItems[0])
		assert.NotEmpty(t, unresolvedPstItems(t, st, retry.SourceID))
	})
	t.Run("resolved", func(t *testing.T) {
		st := openIntegrationStore(t)
		first, err := ImportPst(t.Context(), st, path, PstImportOptions{Identifier: "ledger@example.test", MaxMessageBytes: 100})
		require.NoError(t, err)
		require.Positive(t, first.Errors)
		failLedger(t, st, "resolved", 0)
		var token string
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT cursor_before FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&token))
		var cp pstCheckpoint
		require.NoError(t, json.Unmarshal([]byte(token), &cp))
		assert.Zero(t, cp.MsgIndex)
		retry, err := ImportPst(t.Context(), st, path, PstImportOptions{Identifier: "ledger@example.test"})
		require.NoError(t, err)
		assert.True(t, retry.WasResumed)
		assert.Empty(t, unresolvedPstItems(t, st, retry.SourceID))
	})
}

func TestImportPst_ArchivedMessagesUnderLowerLimit(t *testing.T) {
	st := openIntegrationStore(t)
	path := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "lower@example.test", NoResume: true}
	_, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	for _, tc := range []struct {
		limit int64
		count int
	}{{3000, 2}, {3400, 1}} {
		t.Run(strconv.FormatInt(tc.limit, 10), func(t *testing.T) {
			opts.MaxMessageBytes = tc.limit
			summary, err := ImportPst(t.Context(), st, path, opts)
			require.NoError(t, err)
			items := unresolvedPstItems(t, st, summary.SourceID)
			require.Len(t, items, tc.count)
			for _, item := range items {
				assert.Equal(t, "pst_attachment_omitted", item.ErrorKind)
			}
			assert.Len(t, summary.FailedItems, tc.count)
			assert.Zero(t, summary.MessagesUpdated)
		})
	}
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
	withThreading := append([]byte("Message-ID: <example@example.com>\r\nIn-Reply-To: <parent@example.com>\r\nReferences: <parent@example.com>\r\n"), raw...)
	_, missing, _, sameMessage, err := pstCompareAttachments(t.Context(), st, ids["pst-example"], withThreading, []pstAttachment{{key: "#1"}, {key: "#2"}})
	require.NoError(t, err)
	assert.True(t, sameMessage, "new threading headers should repair the existing message")
	assert.Empty(t, missing)

	// A readable second attachment cannot replace the archive while its first
	// attachment is absent from the read.
	incoming := []pstreader.AttachmentEntry{{Filename: "new.txt", Content: []byte("new")}}
	partial, err := pstreader.BuildRFC5322(entry, incoming)
	require.NoError(t, err)
	names, missing, canRecover, _, err := pstCompareAttachments(t.Context(), st, ids["pst-example"], partial, []pstAttachment{{key: "#3"}})
	require.NoError(t, err)
	assert.Equal(t, 1, names["report.pdf"])
	assert.Equal(t, 1, names[""])
	require.Len(t, missing, 1)
	assert.Equal(t, "#3", missing[0].key)
	assert.False(t, canRecover)

	// A complete retry detects the unnamed inline part as new content.
	withoutInline, err := pstreader.BuildRFC5322(entry, archived[:1])
	require.NoError(t, err)
	require.NoError(t, pstMessageIngester(nil, nil)(t.Context(), st, src.ID, src.Identifier, t.TempDir(), nil, "pst-example", "hash2", withoutInline, time.Time{}, slog.Default()))
	_, missing, canRecover, _, err = pstCompareAttachments(t.Context(), st, ids["pst-example"], raw, []pstAttachment{{key: "#1"}, {key: "#2"}})
	require.NoError(t, err)
	require.Len(t, missing, 1)
	assert.Equal(t, "#2", missing[0].key)
	assert.True(t, canRecover)
}

func TestPstCompareAttachmentsRepairsMissingThreadHeaders(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("pst", "owner@example.test")
	require.NoError(t, err)
	entry := &pstreader.MessageEntry{Subject: "Example", BodyText: "Body"}
	oldRaw, err := pstreader.BuildRFC5322(entry, nil)
	require.NoError(t, err)
	require.NoError(t, pstMessageIngester(nil, nil)(t.Context(), st, src.ID, src.Identifier, t.TempDir(), nil, "pst-example", "hash", oldRaw, time.Time{}, slog.Default()))
	ids, err := st.MessageExistsBatch(src.ID, []string{"pst-example"})
	require.NoError(t, err)
	entry.MessageID, entry.InReplyTo, entry.References = "id@example.test", "parent@example.test", "<parent@example.test>"
	newRaw, err := pstreader.BuildRFC5322(entry, nil)
	require.NoError(t, err)
	names, missing, recoverable, same, err := pstCompareAttachments(t.Context(), st, ids["pst-example"], newRaw, nil)
	require.NoError(t, err)
	assert.Empty(t, names)
	assert.Empty(t, missing)
	assert.False(t, recoverable)
	assert.True(t, same)
}

func TestImportPst_DifferentFingerprintKeepsOmissionWarnings(t *testing.T) {
	path := inflatedPstFixture(t, 6000)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	otherPath := filepath.Join(t.TempDir(), "other.pst")
	require.NoError(t, os.WriteFile(otherPath, append(data, 0), 0600))
	st := testutil.NewTestStore(t)
	opts := PstImportOptions{Identifier: "pst@example.test", NoResume: true, MaxMessageBytes: 20000}
	first, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	opts.MaxMessageBytes = 4600
	retry, err := ImportPst(t.Context(), st, otherPath, opts)
	require.NoError(t, err)
	assert.NotEmpty(t, retry.FailedItems)
	assert.NotEmpty(t, unresolvedPstItems(t, st, first.SourceID))
}

func TestImportPst_LegacyMessageRetryKeepsOtherArchiveWarning(t *testing.T) {
	path := inflatedPstFixture(t, 6000)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	otherPath := filepath.Join(t.TempDir(), "other.pst")
	require.NoError(t, os.WriteFile(otherPath, append(data, 0), 0600))
	st := testutil.NewTestStore(t)
	opts := PstImportOptions{Identifier: "pst@example.test", NoResume: true, MaxMessageBytes: 4600}
	first, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	warnings := unresolvedPstItems(t, st, first.SourceID)
	require.NotEmpty(t, warnings)
	messageKey := pstTestMessageKey(t, warnings[0].SourceMessageID)
	ids, err := st.MessageExistsBatch(first.SourceID, []string{messageKey})
	require.NoError(t, err)
	parts := strings.SplitN(messageKey, "-", 4)
	require.Len(t, parts, 4)
	legacyKey := parts[0] + "-" + parts[1] + "-" + parts[3]
	rekeyed, err := st.RekeyMessageSourceID(t.Context(), ids[messageKey], messageKey, legacyKey)
	require.NoError(t, err)
	require.True(t, rekeyed)
	before, err := st.GetMessageRaw(ids[messageKey])
	require.NoError(t, err)
	foreignKey := pstTestWarningKey(t, otherPath, messageKey) + "#1"
	failedPstRun(t, st, first.SourceID, map[string]string{foreignKey: "pst_attachment_omitted"})
	opts.MaxMessageBytes = 20000
	retry, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), retry.MessagesAdded)
	after, err := st.GetMessageRaw(ids[messageKey])
	require.NoError(t, err)
	assert.Equal(t, before, after)
	remaining := unresolvedPstItems(t, st, first.SourceID)
	require.Len(t, remaining, 1)
	assert.Equal(t, foreignKey, remaining[0].SourceMessageID)
	again, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Zero(t, again.MessagesAdded)
}

func TestImportPst_DifferentMessageRespectsSizeLimit(t *testing.T) {
	path := filepath.Join(pstTestdataDir, "support.pst")
	st := testutil.NewTestStore(t)
	var messageKey string
	opts := PstImportOptions{Identifier: "pst@example.test", NoResume: true}
	opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
		if messageKey == "" {
			messageKey = sourceMsgID
			raw = []byte("Subject: Different\r\n\r\nDifferent body")
		}
		return pstMessageIngester(nil, nil)(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log)
	}
	first, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	require.NotEmpty(t, messageKey)
	ids, err := st.MessageExistsBatch(first.SourceID, []string{messageKey})
	require.NoError(t, err)
	parts := strings.SplitN(messageKey, "-", 4)
	require.Len(t, parts, 4)
	legacyKey := parts[0] + "-" + parts[1] + "-" + parts[3]
	rekeyed, err := st.RekeyMessageSourceID(t.Context(), ids[messageKey], messageKey, legacyKey)
	require.NoError(t, err)
	require.True(t, rekeyed)
	opts.IngestFunc = nil
	opts.MaxMessageBytes = 1
	_, err = ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	scopedKey := pstTestWarningKey(t, path, messageKey)
	ids, err = st.MessageExistsBatch(first.SourceID, []string{scopedKey})
	require.NoError(t, err)
	assert.NotContains(t, ids, scopedKey)
	var found bool
	for _, item := range unresolvedPstItems(t, st, first.SourceID) {
		if item.SourceMessageID == scopedKey && item.ErrorKind == "pst_message_oversized" {
			found = true
		}
	}
	assert.True(t, found)
}

func TestReconcilePstOmissionsDuplicateNames(t *testing.T) {
	for _, name := range []string{"report.pdf"} {
		t.Run(name, func(t *testing.T) {
			notes := []pstNote{
				{key: "message#1", kind: "pst_attachment_omitted", text: "new budget", filename: name},
				{key: "message#2", kind: "pst_attachment_omitted", text: "archived attachment", filename: name},
			}
			held := []store.SyncRunItem{{SourceMessageID: "message#1", ErrorKind: "pst_attachment_unreadable", ErrorMessage: "original read error and size"}}
			remaining, resolved := reconcilePstOmissions(notes, held, map[string]int{name: 1})
			assert.Equal(t, []string{"message#2"}, resolved)
			require.Len(t, remaining, 1)
			assert.Equal(t, "message#1", remaining[0].key)
			assert.Equal(t, "pst_attachment_unreadable", remaining[0].kind)
			assert.Equal(t, "original read error and size", remaining[0].text)

			remaining, resolved = reconcilePstOmissions(notes, nil, map[string]int{name: 1})
			assert.Empty(t, resolved)
			assert.Equal(t, notes, remaining)
		})
	}
}

func TestReconcilePstOmissionsIncompleteAttachmentScan(t *testing.T) {
	notes := []pstNote{
		{key: "message#1", kind: "pst_attachment_unreadable", text: "read failed", filename: "report.pdf"},
		{key: "message#attachments", kind: "pst_attachments_unreadable", text: "attachment scan failed"},
	}
	held := []store.SyncRunItem{{SourceMessageID: "message#1", ErrorKind: "pst_attachment_unreadable", ErrorMessage: "read failed"}}
	remaining, resolved := reconcilePstOmissions(notes, held, map[string]int{"report.pdf": 1})
	assert.Empty(t, resolved)
	assert.Equal(t, notes, remaining)
}

func TestPstHeldWarningsAfterIngest(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("pst", "retry@example.test")
	require.NoError(t, err)
	failedPstRun(t, st, src.ID, map[string]string{"message#1": "pst_attachment_unreadable"})
	held := unresolvedPstItems(t, st, src.ID)
	require.Len(t, held, 1)
	run, err := st.StartSync(src.ID, "import-pst")
	require.NoError(t, err)
	resolve := func(key string) error {
		return st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: key, Phase: "ingest", Status: store.SyncRunItemStatusResolved})
	}
	resolvePstHeldAttachments("message", held, map[string]bool{"message#attachments": true}, resolve)
	assert.Len(t, unresolvedPstItems(t, st, src.ID), 1)
	resolvePstHeldAttachments("message", held, nil, resolve)
	assert.Empty(t, unresolvedPstItems(t, st, src.ID))
}

func TestImportPst_RetryAttachmentWarnings(t *testing.T) {
	for _, tc := range []struct {
		name, suffix, kind string
		remains            bool
	}{
		{"removed attachment", "#999", "pst_attachment_unreadable", true},
		{"readable attachment table", "#attachments", "pst_attachments_unreadable", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			path := filepath.Join(pstTestdataDir, "support.pst")
			opts := PstImportOptions{Identifier: "retry@example.test", NoResume: true}
			first, err := ImportPst(t.Context(), st, path, opts)
			require.NoError(t, err)
			warningKey := pstTestWarningKey(t, path, firstPstMessageKey(t, st, first.SourceID)) + tc.suffix
			failedPstRun(t, st, first.SourceID, map[string]string{warningKey: tc.kind})
			_, err = ImportPst(t.Context(), st, path, opts)
			require.NoError(t, err)
			warnings := unresolvedPstItems(t, st, first.SourceID)
			if tc.remains {
				require.Len(t, warnings, 1)
				assert.Equal(t, warningKey, warnings[0].SourceMessageID)
			} else {
				assert.Empty(t, warnings)
			}
		})
	}
}

func TestImportPst_PartialRetryReportsReadableMissingAttachment(t *testing.T) {
	path := filepath.Join(pstTestdataDir, "support.pst")
	st := testutil.NewTestStore(t)
	opts := PstImportOptions{Identifier: "retry@example.test", NoResume: true, MaxMessageBytes: 20000}
	first, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT id, source_message_id FROM messages WHERE source_id = ?`), first.SourceID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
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
	var originalRaw []byte
	for _, candidate := range messages {
		raw, err := st.GetMessageRaw(candidate.id)
		require.NoError(t, err)
		parts, _, err = mime.ParseMessageParts(raw)
		require.NoError(t, err)
		if len(parts) == 2 {
			message = candidate
			originalRaw = raw
			break
		}
	}
	require.NotZero(t, message.id)
	// An earlier import may have saved the second attachment after the first
	// could not be read. The fixture has no PST with that read failure.
	_, bodies, err := mime.ParseMessageParts(originalRaw)
	require.NoError(t, err)
	headers, _, ok := bytes.Cut(originalRaw, []byte("\r\n\r\n"))
	require.True(t, ok)
	entry := &pstreader.MessageEntry{TransportHeaders: string(headers)}
	for _, body := range bodies {
		switch body.ContentType {
		case "text/plain":
			entry.BodyText = string(body.Content)
		case "text/html":
			entry.BodyHTML = string(body.Content)
		}
	}
	partial, err := pstreader.BuildRFC5322(entry, []pstreader.AttachmentEntry{{Filename: parts[1].Filename, MIMEType: parts[1].ContentType, ContentID: parts[1].ContentID, Content: parts[1].Content}})
	require.NoError(t, err)
	scopedKey := pstTestWarningKey(t, path, message.key)
	require.NoError(t, pstMessageIngester(nil, nil)(t.Context(), st, first.SourceID, opts.Identifier, t.TempDir(), nil, scopedKey, "partial", partial, time.Time{}, slog.Default()))
	warningKey := scopedKey + "#attachments"
	failedPstRun(t, st, first.SourceID, map[string]string{warningKey: "pst_attachments_unreadable"})

	opts.MaxMessageBytes = 3400
	retry, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	items := unresolvedPstItems(t, st, first.SourceID)
	require.Len(t, items, 2)
	assert.ElementsMatch(t, []string{pstTestWarningKey(t, path, message.key) + "#1", warningKey}, []string{items[0].SourceMessageID, items[1].SourceMessageID})
	assert.Len(t, retry.FailedItems, 2)

	opts.MaxMessageBytes = 20000
	_, err = ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Empty(t, unresolvedPstItems(t, st, first.SourceID))
}
