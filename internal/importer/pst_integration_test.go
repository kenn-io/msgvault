package importer

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	stdmime "mime"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dustin/go-humanize"
	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	msgmime "go.kenn.io/msgvault/internal/mime"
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
				ErrorsCount:       1,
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

			var errorsCount int64
			var cursor string
			require.NoError(st.DB().QueryRowContext(
				t.Context(),
				`SELECT cursor_before, errors_count FROM sync_runs ORDER BY id DESC LIMIT 1`,
			).Scan(&cursor, &errorsCount), "read resumed checkpoint")
			assert.Equal(cp.PageToken, cursor)
			assert.Zero(errorsCount, "errors count covers this run")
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
		name      string
		batchSize int
	}{
		{"inside a batch", 2},
		{"between batches", 1},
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
			require.Equal(int64(1), interrupted.MessagesAdded)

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

func TestImportPst_OmittedAttachments(t *testing.T) {
	// Inflate the fixture's reported attachment size in a temporary copy. The
	// reader then omits it while the message body still fits under the limit.
	data, err := os.ReadFile(filepath.Join(pstTestdataDir, "support.pst"))
	require.NoError(t, err)
	var decoder pstlib.HeapOnNodeReader
	alphabet := make([]byte, 256)
	for i := range alphabet {
		alphabet[i] = byte(i)
	}
	decoded := decoder.DecodeCompressibleEncryption(alphabet)
	var inverse [256]byte
	for encoded, plain := range decoded {
		inverse[plain] = byte(encoded)
	}
	encodeSize := func(size uint32) []byte {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], size)
		for i := range b {
			b[i] = inverse[b[i]]
		}
		return b[:]
	}
	original, inflated := encodeSize(3287), encodeSize(3<<30)
	require.Equal(t, 2, bytes.Count(data, original))
	data = bytes.ReplaceAll(data, original, inflated)
	pstPath := filepath.Join(t.TempDir(), "archive.pst")
	require.NoError(t, os.WriteFile(pstPath, data, 0600))
	f, err := pstreader.Open(pstPath)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	const limit int64 = 4600
	var expected []pstreader.AttachmentEntry
	var subject string
	err = f.WalkFolders(func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
		iter, err := folder.GetMessageIterator()
		if err != nil {
			return nil //nolint:nilerr // empty folders have no message iterator
		}
		for iter.Next() {
			msg := iter.Value()
			message := pstreader.ExtractMessage(msg, entry.Path)
			if message == nil {
				continue
			}
			attachments, omitted, err := pstreader.ReadAttachments(msg, limit)
			require.NoError(t, err)
			if len(omitted) > 0 {
				raw, err := pstreader.BuildRFC5322(message, attachments)
				require.NoError(t, err)
				require.LessOrEqual(t, int64(len(raw)), limit)
				expected, subject = omitted, message.Subject
			}
		}
		return iter.Err()
	}, nil)
	require.NoError(t, err)
	require.Len(t, expected, 2)
	assert.EqualValues(t, 3<<30, expected[0].Size)

	st := testutil.NewTestStore(t)
	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier: "pst@example.test", NoResume: true, MaxMessageBytes: limit,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(len(expected)), summary.Errors)
	assert.Equal(t, int64(17), summary.MessagesAdded)
	assert.False(t, summary.HardErrors)
	var syncID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&syncID))
	items, err := st.ListSyncRunItems(syncID, "error", 100)
	require.NoError(t, err)
	require.NotEmpty(t, items)
	for _, attachment := range expected {
		var found bool
		for _, item := range items {
			if strings.Contains(item.ErrorMessage, attachment.Filename) {
				found = true
				assert.Equal(t, "pst_attachment_omitted", item.ErrorKind)
				assert.Contains(t, item.ErrorMessage, subject)
				assert.Contains(t, item.ErrorMessage, humanize.IBytes(uint64(attachment.Size)))
			}
		}
		assert.True(t, found)
	}
	// Simulate an older import that saved the partial raw message without ledger items.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM sync_run_items WHERE sync_run_id = ?`), syncID)
	require.NoError(t, err)
	legacy, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{Identifier: "pst@example.test", NoResume: true, MaxMessageBytes: limit})
	require.NoError(t, err)
	assert.Equal(t, int64(2), legacy.Errors)
	_, unresolved, err := st.ListUnresolvedSyncItems(t.Context(), summary.SourceID, 0, 100)
	require.NoError(t, err)
	require.Len(t, unresolved, 2)
	assert.Contains(t, legacy.FailedItems, unresolved[0].ErrorMessage)
	retry, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{Identifier: "pst@example.test", NoResume: true})
	require.NoError(t, err)
	assert.Equal(t, int64(2), retry.Errors)
	assert.Contains(t, retry.FailedItems, unresolved[0].ErrorMessage)
	_, afterRetry, err := st.ListUnresolvedSyncItems(t.Context(), summary.SourceID, 0, 100)
	require.NoError(t, err)
	require.Len(t, afterRetry, 2)
	assert.Equal(t, unresolved[0].ErrorMessage, afterRetry[0].ErrorMessage)
	_, err = ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{Identifier: "pst@example.test", NoResume: true})
	require.NoError(t, err)
	_, afterOther, err := st.ListUnresolvedSyncItems(t.Context(), summary.SourceID, 0, 100)
	require.NoError(t, err)
	require.Len(t, afterOther, 2)
	assert.Equal(t, unresolved[0].ErrorMessage, afterOther[0].ErrorMessage)
}

func TestImportPst_ReportsAttachmentsMissingFromOlderImport(t *testing.T) {
	st := openIntegrationStore(t)
	path := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "pst@example.test", NoResume: true}
	_, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	var messageID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE subject = ?`, "IMPORTANT: Support portal downtime for maintenance").Scan(&messageID))
	raw, err := st.GetMessageRawContext(t.Context(), messageID)
	require.NoError(t, err)
	parsed, err := msgmime.Parse(raw)
	require.NoError(t, err)
	require.Len(t, parsed.Attachments, 2)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE message_raw SET raw_data = ?, compression = NULL WHERE message_id = (SELECT id FROM messages WHERE subject = ?)`, []byte("Subject: example\r\n\r\nBody"), "IMPORTANT: Support portal downtime for maintenance")
	require.NoError(t, err)
	summary, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 2)
	for _, item := range items {
		assert.Equal(t, "pst_attachment_omitted", item.ErrorKind)
	}
	for _, attachment := range parsed.Attachments {
		assert.Contains(t, items[0].ErrorMessage+items[1].ErrorMessage, attachment.Filename)
	}

	skipped, err := ImportPst(t.Context(), st, path, PstImportOptions{Identifier: opts.Identifier, NoResume: true, SkipFolders: []string{"Drafts", "Sent Messages"}})
	require.NoError(t, err)
	assert.Equal(t, int64(2), skipped.Errors)
	assert.Len(t, skipped.FailedItems, 2)
	var errorsCount int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT errors_count FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&errorsCount))
	assert.Equal(t, int64(2), errorsCount)

	_, err = st.DB().ExecContext(t.Context(), `UPDATE message_raw SET raw_data = ?, compression = NULL WHERE message_id = ?`, raw, messageID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_resolution BEFORE INSERT ON sync_run_items WHEN NEW.status = 'resolved' BEGIN SELECT RAISE(FAIL, 'ledger unavailable'); END`)
	require.NoError(t, err)
	_, err = ImportPst(t.Context(), st, path, opts)
	require.ErrorContains(t, err, "ledger unavailable")
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 2)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_resolution`)
	require.NoError(t, err)
	recovered, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Zero(t, recovered.Errors)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestImportPst_SameNamedAttachmentRetry(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(pstTestdataDir, "support.pst"))
	require.NoError(t, err)
	// Give the first attachment the second one's name in this copied fixture.
	// The encrypted heap map marks its UTF-16 name's end at offset 0x0d53.
	var decoder pstlib.HeapOnNodeReader
	alphabet := make([]byte, 256)
	for i := range alphabet {
		alphabet[i] = byte(i)
	}
	var inverse [256]byte
	for encoded, plain := range decoder.DecodeCompressibleEncryption(alphabet) {
		inverse[plain] = byte(encoded)
	}
	copy(data[596319:596343], data[596772:596796])
	data[596658] = inverse[0x37]
	path := filepath.Join(t.TempDir(), "same-name.pst")
	require.NoError(t, os.WriteFile(path, data, 0600))

	st := openIntegrationStore(t)
	opts := PstImportOptions{Identifier: "same-name@example.test", NoResume: true}
	first, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	var id int64
	var sourceID string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id, source_message_id FROM messages WHERE subject = ?`, "IMPORTANT: Support portal downtime for maintenance").Scan(&id, &sourceID))
	raw, err := st.GetMessageRawContext(t.Context(), id)
	require.NoError(t, err)
	parsed, err := msgmime.Parse(raw)
	require.NoError(t, err)
	require.Len(t, parsed.Attachments, 2)
	require.Equal(t, parsed.Attachments[0].Filename, parsed.Attachments[1].Filename)
	second := parsed.Attachments[1]
	partial, err := pstreader.BuildRFC5322(&pstreader.MessageEntry{BodyText: "Body"}, []pstreader.AttachmentEntry{{Filename: second.Filename, MIMEType: second.ContentType, Content: second.Content}})
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE message_raw SET raw_data = ?, compression = NULL WHERE message_id = ?`, partial, id)
	require.NoError(t, err)
	syncID, err := st.StartSync(first.SourceID, "import-pst")
	require.NoError(t, err)
	key := sourceID + "#1"
	require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: syncID, SourceMessageID: key, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "pst_attachment_unreadable", ErrorMessage: "first attachment unreadable"}))
	require.NoError(t, st.FailSync(syncID, "interrupted"))

	retry, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), retry.Errors)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), first.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, key, items[0].SourceMessageID)
}

func TestImportPst_ReportsIngestFailures(t *testing.T) {
	st := openIntegrationStore(t)
	summary, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{
		Identifier: "failure@example.test", NoResume: true,
		IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
			return errors.New("test ingestion failure")
		},
	})
	require.NoError(t, err)
	assert.True(t, summary.HardErrors)
	var syncID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT MAX(id) FROM sync_runs`).Scan(&syncID))
	items, err := st.ListSyncRunItems(syncID, "error", 100)
	require.NoError(t, err)
	require.Len(t, items, 17)
	var errorsCount int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT errors_count FROM sync_runs WHERE id = ?`, syncID).Scan(&errorsCount))
	assert.Equal(t, summary.Errors, errorsCount)
	_, unresolved, err := st.ListUnresolvedSyncItems(t.Context(), summary.SourceID, 0, 100)
	require.NoError(t, err)
	assert.Len(t, unresolved, 17)
	for _, item := range items {
		assert.Equal(t, "pst_ingest_failed", item.ErrorKind)
		assert.Contains(t, item.ErrorMessage, "test ingestion failure")
	}
	assert.Len(t, testutil.MakeSet(summary.FailedItems...), 17)
	incremental, err := st.StartSync(summary.SourceID, "incremental")
	require.NoError(t, err)
	require.NoError(t, st.CompleteSync(incremental, ""))
	retry, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{Identifier: "failure@example.test"})
	require.NoError(t, err)
	require.True(t, retry.WasResumed)
	require.Zero(t, retry.Errors)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT errors_count FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&errorsCount))
	assert.Zero(t, errorsCount)
	_, unresolved, err = st.ListUnresolvedSyncItems(t.Context(), summary.SourceID, 0, 100)
	require.NoError(t, err)
	assert.Empty(t, unresolved)
}

func TestImportPst_CancelDuringIngestDoesNotReportOmission(t *testing.T) {
	st := openIntegrationStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	summary, err := ImportPst(ctx, st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{
		Identifier: "cancel@example.test",
		IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
			cancel()
			return ctx.Err()
		},
	})
	require.NoError(t, err)
	assert.Empty(t, summary.FailedItems)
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
	_, before, err := st.ListUnresolvedSyncItems(t.Context(), first.SourceID, 0, 100)
	require.NoError(t, err)
	var oversized int
	for _, item := range before {
		if item.ErrorKind == "pst_message_oversized" {
			oversized++
			assert.Contains(t, item.ErrorMessage, "exceeds")
			assert.Contains(t, item.ErrorMessage, item.SourceMessageID)
			assert.Contains(t, item.ErrorMessage, humanize.IBytes(3000))
		}
	}
	require.Positive(t, oversized)
	var token string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT cursor_before FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&token))
	var cp pstCheckpoint
	require.NoError(t, json.Unmarshal([]byte(token), &cp))
	require.Positive(t, cp.MsgIndex)
	require.Positive(t, oversizedBeforeFailure, "an oversized message must precede the checkpoint")
	retry, err := ImportPst(t.Context(), st, path, PstImportOptions{Identifier: "retry@example.test"})
	require.NoError(t, err)
	require.True(t, retry.WasResumed)
	_, after, err := st.ListUnresolvedSyncItems(t.Context(), first.SourceID, 0, 100)
	require.NoError(t, err)
	for _, item := range after {
		assert.NotEqual(t, "pst_message_oversized", item.ErrorKind)
	}
}

func TestImportPst_RecoveredFolderBeforeCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name, folder            string
		interrupted, failIngest bool
	}{
		{"root", "ROOT_FOLDER", false, false},
		{"root interrupted", "ROOT_FOLDER", true, false},
		{"drafts", "ROOT_FOLDER/Top of Personal Folders/Drafts", false, false},
		{"folder item resolves despite an unrelated ingest failure", "ROOT_FOLDER", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			folder := tc.folder
			st := testutil.NewTestStore(t)
			path, err := filepath.Abs(filepath.Join(pstTestdataDir, "support.pst"))
			require.NoError(t, err)
			archiveID, err := pstArchiveFingerprint(path)
			require.NoError(t, err)
			src, err := st.GetOrCreateSource("pst", "recovered@example.test")
			require.NoError(t, err)
			syncID, err := st.StartSync(src.ID, "import-pst")
			require.NoError(t, err)
			key := "pst-folder-" + pstFolderArchiveID(path) + "-" + folder
			if strings.HasSuffix(folder, "/Drafts") {
				key = "pst-folder-messages-" + pstFolderArchiveID(path) + "-" + folder
			}
			kind := "pst_subfolders_unreadable"
			if strings.HasSuffix(folder, "/Drafts") {
				kind = "pst_messages_unreadable"
			}
			require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: syncID, SourceMessageID: key, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: kind, ErrorMessage: "unreadable"}))
			cp := store.Checkpoint{}
			require.NoError(t, savePstCheckpoint(st, syncID, path, archiveID, 1, "ROOT_FOLDER/Top of Personal Folders/Sent Messages", 11, &cp))
			require.NoError(t, st.FailSync(syncID, "interrupted"))
			if tc.interrupted {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				interrupted, err := importPstWithBatchSize(ctx, st, path, PstImportOptions{Identifier: "recovered@example.test", IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
					cancel()
					return ctx.Err()
				}}, 1)
				require.NoError(t, err)
				assert.True(t, interrupted.WasResumed)
				items, err := st.ListUnresolvedSyncItemErrors(t.Context(), src.ID)
				require.NoError(t, err)
				require.Len(t, items, 1)
				assert.Equal(t, key, items[0].SourceMessageID)
			}
			calls := 0
			summary, err := importPstWithBatchSize(t.Context(), st, path, PstImportOptions{Identifier: "recovered@example.test", IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
				items, err := st.ListUnresolvedSyncItemErrors(ctx, sourceID)
				require.NoError(t, err)
				assert.NotEmpty(t, items)
				calls++
				if tc.failIngest && calls == 7 {
					return errors.New("unrelated failure")
				}
				return pstMessageIngester(nil, nil)(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log)
			}}, 200)
			require.NoError(t, err)
			assert.True(t, summary.WasResumed)
			if folder == "ROOT_FOLDER" {
				assert.Equal(t, 17, calls)
			} else {
				assert.Equal(t, 6, calls)
			}
			items, err := st.ListUnresolvedSyncItemErrors(t.Context(), src.ID)
			require.NoError(t, err)
			if tc.failIngest {
				assert.True(t, summary.HardErrors)
				require.Len(t, items, 1)
				assert.Equal(t, "pst_ingest_failed", items[0].ErrorKind)
			} else {
				assert.Empty(t, items)
			}
		})
	}
}

func TestImportPst_FolderWarningAfterHeaderChange(t *testing.T) {
	st := openIntegrationStore(t)
	data, err := os.ReadFile(filepath.Join(pstTestdataDir, "support.pst"))
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "support.pst")
	require.NoError(t, os.WriteFile(path, data, 0600))
	src, err := st.GetOrCreateSource("pst", "folder@example.test")
	require.NoError(t, err)
	syncID, err := st.StartSync(src.ID, "import-pst")
	require.NoError(t, err)
	key := "pst-folder-" + pstFolderArchiveID(path) + "-ROOT_FOLDER"
	require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: syncID, SourceMessageID: key, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "pst_subfolders_unreadable", ErrorMessage: "unreadable"}))
	require.NoError(t, st.FailSync(syncID, "interrupted"))
	data[1024] ^= 1
	require.NoError(t, os.WriteFile(path, data, 0600))
	_, err = ImportPst(t.Context(), st, path, PstImportOptions{Identifier: "folder@example.test", NoResume: true})
	require.NoError(t, err)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), src.ID)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestImportPst_FolderWarningAfterMove(t *testing.T) {
	st := openIntegrationStore(t)
	data, err := os.ReadFile(filepath.Join(pstTestdataDir, "support.pst"))
	require.NoError(t, err)
	dir := t.TempDir()
	path := filepath.Join(dir, "support.pst")
	require.NoError(t, os.WriteFile(path, data, 0600))
	src, err := st.GetOrCreateSource("pst", "folder@example.test")
	require.NoError(t, err)
	syncID, err := st.StartSync(src.ID, "import-pst")
	require.NoError(t, err)
	archiveID, err := pstArchiveFingerprint(path)
	require.NoError(t, err)
	cp := store.Checkpoint{}
	require.NoError(t, savePstCheckpoint(st, syncID, path, archiveID, 0, "", 0, &cp))
	key := "pst-folder-" + pstFolderArchiveID(path) + "-ROOT_FOLDER"
	require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: syncID, SourceMessageID: key, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "pst_subfolders_unreadable", ErrorMessage: "unreadable"}))
	require.NoError(t, st.FailSync(syncID, "interrupted"))
	moved := filepath.Join(dir, "moved.pst")
	require.NoError(t, os.Rename(path, moved))
	_, err = ImportPst(t.Context(), st, moved, PstImportOptions{Identifier: "folder@example.test", NoResume: true})
	require.NoError(t, err)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), src.ID)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestImportPst_FolderMoveCheckpointFailure(t *testing.T) {
	st := openIntegrationStore(t)
	data, err := os.ReadFile(filepath.Join(pstTestdataDir, "support.pst"))
	require.NoError(t, err)
	dir := t.TempDir()
	path := filepath.Join(dir, "original.pst")
	require.NoError(t, os.WriteFile(path, data, 0600))
	src, err := st.GetOrCreateSource("pst", "folder@example.test")
	require.NoError(t, err)
	syncID, err := st.StartSync(src.ID, "import-pst")
	require.NoError(t, err)
	archiveID, err := pstArchiveFingerprint(path)
	require.NoError(t, err)
	cp := store.Checkpoint{}
	require.NoError(t, savePstCheckpoint(st, syncID, path, archiveID, 0, "", 0, &cp))
	key := "pst-folder-" + pstFolderArchiveID(path) + "-ROOT_FOLDER"
	require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: syncID, SourceMessageID: key, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "pst_subfolders_unreadable", ErrorMessage: "unreadable"}))
	require.NoError(t, st.FailSync(syncID, "interrupted"))
	moved := filepath.Join(dir, "moved.pst")
	require.NoError(t, os.Rename(path, moved))
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_checkpoint BEFORE UPDATE OF cursor_before ON sync_runs BEGIN SELECT RAISE(FAIL, 'checkpoint unavailable'); END`)
	require.NoError(t, err)
	_, err = ImportPst(t.Context(), st, moved, PstImportOptions{Identifier: "folder@example.test", NoResume: true})
	require.ErrorContains(t, err, "checkpoint unavailable")
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), src.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, key, items[0].SourceMessageID)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_checkpoint`)
	require.NoError(t, err)
	movedAgain := filepath.Join(dir, "moved-again.pst")
	require.NoError(t, os.Rename(moved, movedAgain))
	_, err = ImportPst(t.Context(), st, movedAgain, PstImportOptions{Identifier: "folder@example.test", NoResume: true})
	require.NoError(t, err)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), src.ID)
	require.NoError(t, err)
	assert.Empty(t, items)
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
			limit := int64(100)
			if status == "resolved" {
				limit = 0
			}
			failed, err := ImportPst(t.Context(), st, path, PstImportOptions{Identifier: "ledger@example.test", NoResume: true, MaxMessageBytes: limit, CheckpointInterval: 1})
			require.ErrorContains(t, err, "ledger unavailable")
			assert.True(t, failed.HardErrors)
			var token string
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT cursor_before FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&token))
			var cp pstCheckpoint
			require.NoError(t, json.Unmarshal([]byte(token), &cp))
			assert.Zero(t, cp.MsgIndex)
			_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_pst_item`)
			require.NoError(t, err)
			retry, err := ImportPst(t.Context(), st, path, PstImportOptions{Identifier: "ledger@example.test", MaxMessageBytes: limit})
			require.NoError(t, err)
			assert.True(t, retry.WasResumed)
			items, err := st.ListUnresolvedSyncItemErrors(t.Context(), retry.SourceID)
			require.NoError(t, err)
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
	assert.Zero(t, summary.Errors)
}

func TestImportPst_ResolvesUnreadableAttachmentWarning(t *testing.T) {
	st := openIntegrationStore(t)
	path := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "retry@example.test", NoResume: true}
	first, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	var messageID string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT source_message_id FROM messages WHERE source_id = ? AND subject = ?`), first.SourceID, "IMPORTANT: Support portal downtime for maintenance").Scan(&messageID))
	syncID, err := st.StartSync(first.SourceID, "import-pst")
	require.NoError(t, err)
	require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: syncID, SourceMessageID: messageID + "#attachments", Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "pst_attachments_unreadable", ErrorMessage: "unreadable"}))
	require.NoError(t, st.FailSync(syncID, "interrupted"))
	retry, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Zero(t, retry.Errors)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), first.SourceID)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestPstArchivedAttachmentNameMatchesLegacyMIME(t *testing.T) {
	for _, name := range []string{"Screenshot 10.00\u202fAM.png", "file\u00a0name.txt", "=?UTF-8?Q?encoded_name.txt?="} {
		t.Run(name, func(t *testing.T) {
			raw, err := pstreader.BuildRFC5322(&pstreader.MessageEntry{BodyText: "Body"}, []pstreader.AttachmentEntry{{Filename: name, Content: []byte("content")}})
			require.NoError(t, err)
			current := stdmime.FormatMediaType("attachment", map[string]string{"filename": name})
			legacy := fmt.Sprintf("attachment; filename=%q", name)
			parsed, err := msgmime.Parse(bytes.Replace(raw, []byte(current), []byte(legacy), 1))
			require.NoError(t, err)
			require.Len(t, parsed.Attachments, 1)
			counts := map[string]int{parsed.Attachments[0].Filename: 1}
			assert.True(t, takePstAttachment(counts, name))
			assert.False(t, takePstAttachment(counts, name))
		})
	}
}

func TestImportPst_AttachmentTableRecoveryLedgerFailure(t *testing.T) {
	st := openIntegrationStore(t)
	data, err := os.ReadFile(filepath.Join(pstTestdataDir, "support.pst"))
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "support.pst")
	opts := PstImportOptions{Identifier: "table@example.test", NoResume: true}
	completeStore := openIntegrationStore(t)
	require.NoError(t, os.WriteFile(path, data, 0600))
	complete, err := ImportPst(t.Context(), completeStore, path, opts)
	require.NoError(t, err)
	intactFingerprint, err := pstArchiveFingerprint(path)
	require.NoError(t, err)
	var completeID int64
	var completeSourceID string
	require.NoError(t, completeStore.DB().QueryRowContext(t.Context(), completeStore.Rebind(`SELECT id, source_message_id FROM messages WHERE source_id = ? AND subject = ?`), complete.SourceID, "IMPORTANT: Support portal downtime for maintenance").Scan(&completeID, &completeSourceID))
	completeRaw, err := completeStore.GetMessageRawContext(t.Context(), completeID)
	require.NoError(t, err)
	completeMessage, err := msgmime.Parse(completeRaw)
	require.NoError(t, err)
	require.Len(t, completeMessage.Attachments, 2)
	damaged := bytes.Clone(data)
	// This block holds the fixture's second attachment property context.
	clear(damaged[596736:597424])
	require.NoError(t, os.WriteFile(path, damaged, 0600))
	damagedFingerprint, err := pstArchiveFingerprint(path)
	require.NoError(t, err)
	assert.Equal(t, intactFingerprint, damagedFingerprint)
	first, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), first.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "pst_attachments_unreadable", items[0].ErrorKind)
	assert.Contains(t, items[0].ErrorMessage, "attachment 2")
	key := items[0].SourceMessageID
	messageID := strings.TrimSuffix(key, "#attachments-2")
	assert.Equal(t, completeSourceID, messageID)
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`), first.SourceID, messageID).Scan(&id))
	raw, err := st.GetMessageRawContext(t.Context(), id)
	require.NoError(t, err)
	parsed, err := msgmime.Parse(raw)
	require.NoError(t, err)
	require.Len(t, parsed.Attachments, 1)
	// Older imports could archive this partial message without a ledger entry.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM sync_run_items WHERE source_message_id = ?`), key)
	require.NoError(t, err)
	retry, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), retry.Errors)
	assert.Len(t, retry.FailedItems, 1)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), first.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, key, items[0].SourceMessageID)
	completeRetry, err := ImportPst(t.Context(), completeStore, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), completeRetry.Errors)
	completeItems, err := completeStore.ListUnresolvedSyncItemErrors(t.Context(), complete.SourceID)
	require.NoError(t, err)
	require.Len(t, completeItems, 1)
	assert.Equal(t, "pst_attachments_unreadable", completeItems[0].ErrorKind)
	completeAfter, err := completeStore.GetMessageRawContext(t.Context(), completeID)
	require.NoError(t, err)
	assert.Equal(t, completeRaw, completeAfter)
	require.NoError(t, os.WriteFile(path, data, 0600))
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_attachment BEFORE INSERT ON sync_run_items WHEN NEW.error_kind = 'pst_attachment_omitted' BEGIN SELECT RAISE(FAIL, 'ledger unavailable'); END`)
	require.NoError(t, err)
	_, err = ImportPst(t.Context(), st, path, opts)
	require.ErrorContains(t, err, "ledger unavailable")
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), first.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, key, items[0].SourceMessageID)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_attachment`)
	require.NoError(t, err)
	last, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), last.Errors)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), first.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "pst_attachment_omitted", items[0].ErrorKind)
	assert.NotEqual(t, key, items[0].SourceMessageID)
	assert.Contains(t, items[0].ErrorMessage, completeMessage.Attachments[1].Filename)
	after, err := st.GetMessageRawContext(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, raw, after)
}
