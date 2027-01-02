package importer

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/mooijtech/go-pst/v6/pkg/properties"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
	pstreader "go.kenn.io/msgvault/internal/pst"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/search"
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

// Entries of support.pst that tests keep. The first four are drafts, in file order.
const (
	pstDraft       pstlib.Identifier = 2097188
	pstUntitled    pstlib.Identifier = 2097220
	pstRelease     pstlib.Identifier = 2097252
	pstTestRelease pstlib.Identifier = 2097284
	pstImportant   pstlib.Identifier = 2097540 // sent mail, with attachments
	pstShort       pstlib.Identifier = 2097700 // sent mail, plain text only
)

// keepPstEmails makes the test's imports skip every other entry of support.pst.
// Call it before replacing extractPstMessage, so the replacement wraps it.
func keepPstEmails(t *testing.T, ids ...pstlib.Identifier) {
	t.Helper()
	extract := extractPstMessage
	t.Cleanup(func() { extractPstMessage = extract })
	extractPstMessage = func(msg *pstlib.Message, folder string, limit int64) (*pstreader.MessageEntry, error) {
		if !slices.Contains(ids, msg.Identifier) {
			return nil, pstreader.ErrNotEmail
		}
		return extract(msg, folder, limit)
	}
}

func TestImportPst_RecipientAddressesWithoutHeaders(t *testing.T) {
	st := testutil.NewTestStore(t)
	extract := extractPstMessage
	t.Cleanup(func() { extractPstMessage = extract })
	var address string
	extractPstMessage = func(msg *pstlib.Message, folder string, limit int64) (*pstreader.MessageEntry, error) {
		if props, ok := msg.Properties.(*properties.Message); ok {
			// Use the original To header as an independent source for the search.
			if original, err := mail.ReadMessage(strings.NewReader(props.GetTransportMessageHeaders())); err == nil {
				to, err := original.Header.AddressList("To")
				if err == nil && len(to) == 1 && to[0].Name != "" && !strings.Contains(props.GetDisplayTo(), "@") {
					address = to[0].Address
				}
			}
			props.TransportMessageHeaders = nil
		}
		return extract(msg, folder, limit)
	}

	_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{Identifier: "work@example.test", AttachmentsDir: t.TempDir()})
	require.NoError(t, err)
	require.NotEmpty(t, address)
	hits, _, err := st.SearchMessagesQuery(search.Parse("to:"+address), 0, 10)
	require.NoError(t, err)
	assert.Len(t, hits, 1)

	var placeholders int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_recipients WHERE recipient_type IN ('to', 'cc', 'bcc') AND email_address LIKE '%@pst.invalid'`).Scan(&placeholders))
	assert.Zero(t, placeholders)
}

func importModifiedRecipientTable(t *testing.T, modify func([]byte)) *store.Store {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(pstTestdataDir, "support.pst"))
	require.NoError(t, err)
	modify(data)
	path := filepath.Join(t.TempDir(), "modified.pst")
	require.NoError(t, os.WriteFile(path, data, 0600))

	extract := extractPstMessage
	t.Cleanup(func() { extractPstMessage = extract })
	extractPstMessage = func(msg *pstlib.Message, folder string, limit int64) (*pstreader.MessageEntry, error) {
		if props, ok := msg.Properties.(*properties.Message); ok {
			props.TransportMessageHeaders = nil
		}
		return extract(msg, folder, limit)
	}
	st := testutil.NewTestStore(t)
	summary, err := ImportPst(t.Context(), st, path, PstImportOptions{Identifier: "work@example.test", AttachmentsDir: t.TempDir()})
	require.NoError(t, err)
	assert.Equal(t, int64(17), summary.MessagesAdded)
	assert.Zero(t, summary.Errors)
	return st
}

func TestImportPst_DamagedRecipientTable(t *testing.T) {
	importModifiedRecipientTable(t, func(data []byte) {
		// Corrupt the first recipient heap's allocation map offset.
		data[95104] = 0
	})
}

func TestImportPst_String8RecipientAddress(t *testing.T) {
	const address = "casey@example.test"
	st := importModifiedRecipientTable(t, func(data []byte) {
		// support.pst uses permuted bytes. Keep the original 46-byte cell size.
		alphabet := make([]byte, 256)
		for i := range alphabet {
			alphabet[i] = byte(i)
		}
		decoded := new(pstlib.HeapOnNodeReader).DecodeCompressibleEncryption(alphabet)
		const column, cell = 466770, 467459
		require.Equal(t, byte(pstlib.PropertyTypeString), decoded[data[column]])
		data[column] = byte(bytes.IndexByte(decoded, byte(pstlib.PropertyTypeString8)))
		for i, b := range []byte(fmt.Sprintf("%-46s", address)) {
			data[cell+i] = byte(bytes.IndexByte(decoded, b))
		}
	})
	hits, _, err := st.SearchMessagesQuery(search.Parse("bcc:"+address), 0, 10)
	require.NoError(t, err)
	assert.Len(t, hits, 1)
}

func TestImportPst_EmptyFileDoesNotBlockNextImport(t *testing.T) {
	st := testutil.NewTestStore(t)
	opts := PstImportOptions{Identifier: "me@example.com"}
	empty := filepath.Join(t.TempDir(), "empty.pst")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	_, err := ImportPst(t.Context(), st, empty, opts)
	require.ErrorContains(t, err, "open pst")

	keepPstEmails(t, pstDraft)
	summary, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(t, err)
	require.EqualValues(t, 1, summary.MessagesAdded)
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
	assert.Equal(2, summary.FoldersTotal, "FoldersTotal")

	// All 17 messages must persist non-empty bodies (16 binary HTML, 1 plain text)
	// and non-empty search snippets derived from those bodies.
	var withBody, withHTML, withSnippet int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `
		SELECT
			COUNT(CASE WHEN COALESCE(mb.body_text, '') <> '' OR COALESCE(mb.body_html, '') <> '' THEN 1 END),
			COUNT(CASE WHEN COALESCE(mb.body_html, '') <> '' THEN 1 END),
			COUNT(CASE WHEN COALESCE(m.snippet, '') <> '' THEN 1 END)
		FROM messages m
		LEFT JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.source_id = ?
	`, summary.SourceID).Scan(&withBody, &withHTML, &withSnippet))
	assert.Equal(17, withBody, "all 17 messages should have persisted bodies")
	assert.Equal(16, withHTML, "16 messages should have persisted HTML bodies")
	assert.Equal(17, withSnippet, "all 17 messages should have non-empty snippets")

	var matchingDates int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*)
		FROM messages
		WHERE source_id = ? AND unixepoch(internal_date) = unixepoch(sent_at)
	`, summary.SourceID).Scan(&matchingDates))
	assert.Equal(17, matchingDates, "internal_date should match the Date header")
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
				t.Context(), st, syncID, absPath, archiveID,
				tc.folderIndex, tc.folderPath, tc.messageIndex, &cp,
			), "save checkpoint")
			require.NoError(st.FailSync(syncID, "worker stopped"), "fail prior sync")

			mock := &mockIngestFunc{}
			summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
				Identifier:         "resume@example.com",
				CheckpointInterval: 1,
				IngestFunc:         mock.fn,
			})
			require.NoError(err, "ImportPst")
			require.True(summary.WasResumed, "expected checkpoint resume")
			assert.Len(mock.calls, tc.wantCalls, "ingest calls")
			assert.Equal(tc.wantFolders, summary.FoldersImported, "FoldersImported")
			assert.Equal(tc.wantProcessed, summary.MessagesProcessed, "MessagesProcessed")

			var errorsCount int64
			require.NoError(st.DB().QueryRowContext(
				t.Context(),
				`SELECT errors_count FROM sync_runs ORDER BY id DESC LIMIT 1`,
			).Scan(&errorsCount), "read resumed checkpoint")
			assert.Equal(int64(1), errorsCount, "prior errors retained")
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
			_, err := pstreader.ExtractMessage(msg, entry.Path, 0)
			if errors.Is(err, pstreader.ErrNotEmail) {
				continue
			}
			require.NoError(err, "extract message")
			_, err = msg.GetAttachmentIterator()
			if errors.Is(err, pstlib.ErrTableContextNoRows) {
				count++
			}
		}
		return nil
	}), "walk folders")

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

// A later export has a changed header, so every source message ID is new.
func TestImportPst_LaterExportAddsOnlyNewMail(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true}
	first, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	messageCount := func() (n int) {
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&n))
		return n
	}

	second, err := ImportPst(t.Context(), st, laterPstExport(t), opts)
	require.NoError(err)
	assert.Zero(second.Errors)
	assert.Zero(second.MessagesAdded)
	assert.Equal(first.MessagesAdded, second.MessagesSkipped)
	assert.Equal(int(first.MessagesAdded), messageCount())
}

// laterPstExport copies support.pst with the header counter Outlook raises on
// each write, so every source message ID is new.
func laterPstExport(t *testing.T) string {
	t.Helper()
	return pstExportAfter(t, 1)
}

// pstExportAfter is laterPstExport after this many writes.
func pstExportAfter(t *testing.T, writes byte) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(pstTestdataDir, "support.pst"))
	require.NoError(t, err)
	data[40] += writes // dwUnique
	path := filepath.Join(t.TempDir(), "later.pst")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

func TestImportPst_EarlierCopyLabelFailureIsRetried(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := openIntegrationStore(t)
	opts := PstImportOptions{Identifier: "owner@example.test"}
	first, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)
	labelCount := func() (n int) {
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_labels`).Scan(&n))
		return n
	}
	labels := labelCount()
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_labels`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_label BEFORE INSERT ON message_labels
		BEGIN SELECT RAISE(ABORT, 'label write failed'); END`)
	require.NoError(err)
	later := laterPstExport(t)
	failed, err := ImportPst(t.Context(), st, later, opts)
	require.NoError(err)
	assert.True(failed.HardErrors)
	assert.Equal(first.MessagesAdded, failed.Errors)
	assert.Zero(failed.MessagesAdded)
	assert.Len(failed.NotImported, int(first.MessagesAdded))
	unresolved, err := st.SummarizeUnresolved(t.Context(), first.SourceID)
	require.NoError(err)
	assert.NotEmpty(unresolved.Groups)

	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_label`)
	require.NoError(err)
	rerun, err := ImportPst(t.Context(), st, later, opts)
	require.NoError(err)
	assert.Zero(rerun.Errors)
	assert.Equal(labels, labelCount())
}

// Not parallel: it replaces the attachment reader.
func TestImportPst_LaterExportKeepsSavedAttachments(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := openIntegrationStore(t)
	read := readPstAttachments
	t.Cleanup(func() { readPstAttachments = read })
	files := []pstreader.AttachmentEntry{
		{Filename: "a.txt", MIMEType: "text/plain", Content: []byte("first")},
		{Filename: "b.txt", MIMEType: "text/plain", Content: []byte("second")},
	}
	readPstAttachments = func(*pstlib.Message, int64) ([]pstreader.AttachmentEntry, error) { return files, nil }
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true, AttachmentsDir: t.TempDir()}
	_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)

	// The first file was removed before the later export, so the second takes its position.
	files = files[1:]
	_, err = ImportPst(t.Context(), st, laterPstExport(t), opts)
	require.NoError(err)
	for _, name := range []string{"a.txt", "b.txt"} {
		var n int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments WHERE filename = ?`, name).Scan(&n))
		assert.Equal(2, n, name)
	}
}

// Not parallel: it replaces the message and attachment readers.
func TestImportPst_EarlierCopyGetsMissingImages(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := openIntegrationStore(t)
	read := readPstAttachments
	t.Cleanup(func() { readPstAttachments = read })
	// Without files, only images are in play here.
	readPstAttachments = func(*pstlib.Message, int64) ([]pstreader.AttachmentEntry, error) { return nil, nil }
	extract := extractPstMessage
	t.Cleanup(func() { extractPstMessage = extract })
	html := `<img src="http://images.example/chart">`
	extractPstMessage = func(msg *pstlib.Message, folder string, limit int64) (*pstreader.MessageEntry, error) {
		entry, err := extract(msg, folder, limit)
		if err == nil {
			entry.BodyHTML = html
		}
		return entry, err
	}
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true}
	first, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)
	imageCount := func() (n int) {
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&n))
		return n
	}

	// A file where the directory should be makes every image write fail.
	blocked := filepath.Join(t.TempDir(), "blocked")
	require.NoError(os.WriteFile(blocked, nil, 0o600))
	opts.RemoteImages, opts.AttachmentsDir = imageServerFetcher(t), blocked
	later := laterPstExport(t)
	failed, err := ImportPst(t.Context(), st, later, opts)
	require.NoError(err)
	assert.True(failed.HardErrors)
	assert.Equal(first.MessagesAdded, failed.Errors)
	unresolved, err := st.SummarizeUnresolved(t.Context(), first.SourceID)
	require.NoError(err)
	assert.True(unresolved.PendingImages)

	opts.AttachmentsDir = t.TempDir()
	rerun, err := ImportPst(t.Context(), st, later, opts)
	require.NoError(err)
	assert.Zero(rerun.Errors)
	assert.Zero(rerun.MessagesAdded)
	assert.Equal(int(first.MessagesAdded), imageCount())
	unresolved, err = st.SummarizeUnresolved(t.Context(), first.SourceID)
	require.NoError(err)
	assert.Empty(unresolved.Groups)
}

// Not parallel: it replaces the attachment reader.
func TestImportPst_OverLimitAttachmentsAreNotAddedAgain(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := openIntegrationStore(t)
	read := readPstAttachments
	t.Cleanup(func() { readPstAttachments = read })
	readPstAttachments = func(*pstlib.Message, int64) ([]pstreader.AttachmentEntry, error) {
		return nil, pstreader.ErrAttachmentsOverLimit
	}
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true, AttachmentsDir: t.TempDir()}
	for _, path := range []string{filepath.Join(pstTestdataDir, "support.pst"), laterPstExport(t)} {
		_, err := ImportPst(t.Context(), st, path, opts)
		require.NoError(err)
		var messages int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messages))
		assert.Equal(2, messages)
	}
}

// Not parallel: it replaces the attachment reader.
func TestImportPst_LaterExportSavesAttachmentsLeftOutByNoAttachments(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	read := readPstAttachments
	t.Cleanup(func() { readPstAttachments = read })
	readPstAttachments = func(*pstlib.Message, int64) ([]pstreader.AttachmentEntry, error) {
		return []pstreader.AttachmentEntry{{Filename: "a.txt", MIMEType: "text/plain", Content: []byte("first")}}, nil
	}
	// An empty AttachmentsDir is --no-attachments.
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true}
	for i, step := range []struct {
		dir                string
		added, attachments int64
	}{
		{"", 2, 0},
		{"", 0, 0},
		{t.TempDir(), 0, 2},
		{t.TempDir(), 0, 2},
		{"", 0, 2},
	} {
		opts.AttachmentsDir = step.dir
		summary, err := ImportPst(t.Context(), st, pstExportAfter(t, byte(i)), opts)
		require.NoError(err)
		assert.Equal(step.added, summary.MessagesAdded, "import %d added", i)
		var attachments int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attachments))
		assert.Equal(step.attachments, attachments, "import %d attachments", i)
	}
}

func pstFile(name string) pstreader.AttachmentEntry {
	return pstreader.AttachmentEntry{Filename: name, MIMEType: "application/octet-stream", Content: []byte("content of " + name)}
}

// setPstFiles gives every message these files, and the read error, for the test.
func setPstFiles(t *testing.T, readErr error, names ...string) {
	t.Helper()
	files := make([]pstreader.AttachmentEntry, len(names))
	for i, name := range names {
		files[i] = pstFile(name)
	}
	read := readPstAttachments
	t.Cleanup(func() { readPstAttachments = read })
	readPstAttachments = func(*pstlib.Message, int64) ([]pstreader.AttachmentEntry, error) { return files, readErr }
}

// pstCounts returns the number of emails and of attachment rows with each name.
func pstCounts(t *testing.T, st *store.Store) (messages int, files map[string]int) {
	t.Helper()
	return pstSourceCounts(t, st, "%")
}

// pstSourceCounts is pstCounts for the sources whose identifier matches the pattern.
func pstSourceCounts(t *testing.T, st *store.Store, identifier string) (messages int, files map[string]int) {
	t.Helper()
	require := require.New(t)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages m JOIN sources s ON s.id = m.source_id WHERE s.identifier LIKE ?`), identifier).Scan(&messages))
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT a.filename, COUNT(*) FROM attachments a
		JOIN messages m ON m.id = a.message_id JOIN sources s ON s.id = m.source_id
		WHERE s.identifier LIKE ? GROUP BY a.filename`), identifier)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	files = make(map[string]int)
	for rows.Next() {
		var name string
		var n int
		require.NoError(rows.Scan(&name, &n))
		files[name] = n
	}
	require.NoError(rows.Err())
	return messages, files
}

// Not parallel: it replaces the message and attachment readers.
func TestImportPst_LaterExportAddsFilesAfterRemoteImagesWereArchived(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	extract := extractPstMessage
	t.Cleanup(func() { extractPstMessage = extract })
	extractPstMessage = func(msg *pstlib.Message, folder string, limit int64) (*pstreader.MessageEntry, error) {
		entry, err := extract(msg, folder, limit)
		if err == nil {
			entry.BodyHTML = `<img src="http://images.example/chart">`
		}
		return entry, err
	}
	setPstFiles(t, nil, "a.bin")
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true}
	first, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)

	// As msgvault archive-remote-images does.
	dir, images := t.TempDir(), imageServerFetcher(t)
	var ids []int64
	rows, err := st.DB().QueryContext(t.Context(), `SELECT id FROM messages`)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		require.NoError(rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(rows.Err())
	require.NoError(rows.Close())
	for _, id := range ids {
		saved, err := st.GetMessageContext(t.Context(), id)
		require.NoError(err)
		require.Empty(images.Archive(t.Context(), st, dir, id, saved.BodyHTML).Errors)
	}

	opts.AttachmentsDir, opts.RemoteImages = dir, images
	for i := range 2 {
		summary, err := ImportPst(t.Context(), st, pstExportAfter(t, byte(i+1)), opts)
		require.NoError(err)
		assert.Zero(summary.Errors)
		assert.Zero(summary.MessagesAdded)
		messages, files := pstCounts(t, st)
		assert.Equal(int(first.MessagesAdded), messages)
		assert.Equal(2, files["a.bin"])
		total := 0
		for _, n := range files {
			total += n
		}
		assert.Equal(4, total, "each email keeps its image and file")
	}
}

// Not parallel: it replaces the attachment reader.
func TestImportPst_PartlyReadableLaterExportAddsWhatItCanRead(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	setPstFiles(t, nil, "a.bin", "b.bin")
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true}
	_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)

	setPstFiles(t, pstreader.ErrAttachmentsOverLimit, "b.bin")
	opts.AttachmentsDir = t.TempDir()
	partial, err := ImportPst(t.Context(), st, pstExportAfter(t, 1), opts)
	require.NoError(err)
	assert.Zero(partial.MessagesAdded)
	assert.Len(partial.NotImported, 2)
	messages, files := pstCounts(t, st)
	assert.Equal(2, messages)
	assert.Equal(map[string]int{"b.bin": 2}, files)

	setPstFiles(t, nil, "a.bin", "b.bin")
	full, err := ImportPst(t.Context(), st, pstExportAfter(t, 2), opts)
	require.NoError(err)
	assert.Zero(full.Errors)
	assert.Zero(full.MessagesAdded)
	messages, files = pstCounts(t, st)
	assert.Equal(2, messages)
	assert.Equal(map[string]int{"a.bin": 2, "b.bin": 2}, files)
}

// Not parallel: it replaces the attachment reader.
func TestImportPst_LaterImportsKeepEverySavedFile(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	type step struct {
		writes  byte // 0 is the first PST
		readErr error
		files   []string
	}
	partial := pstreader.ErrAttachmentsOverLimit
	st := testutil.NewTestStore(t) // each case has its own source
	for _, tc := range []struct {
		name     string
		steps    []step
		messages int
		files    map[string]int
	}{
		{
			name:     "first PST again without the added file",
			steps:    []step{{0, partial, []string{"b.bin"}}, {1, nil, []string{"a.bin", "b.bin"}}, {0, nil, []string{"b.bin"}}},
			messages: 2, files: map[string]int{"a.bin": 2, "b.bin": 2},
		},
		{
			name:     "first PST again with both files",
			steps:    []step{{0, partial, []string{"b.bin"}}, {1, nil, []string{"a.bin", "b.bin"}}, {0, nil, []string{"a.bin", "b.bin"}}},
			messages: 2, files: map[string]int{"a.bin": 2, "b.bin": 2},
		},
		{
			name:     "partly read export with another file",
			steps:    []step{{0, nil, []string{"v1.bin"}}, {1, partial, []string{"v2.bin"}}},
			messages: 4, files: map[string]int{"v1.bin": 2, "v2.bin": 2},
		},
		{
			name:     "each export has an extra copy of a different file",
			steps:    []step{{0, nil, []string{"a.bin", "a.bin", "b.bin"}}, {1, nil, []string{"a.bin", "b.bin", "b.bin"}}},
			messages: 4, files: map[string]int{"a.bin": 6, "b.bin": 6},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := PstImportOptions{Identifier: tc.name, NoResume: true, AttachmentsDir: t.TempDir()}
			for _, s := range tc.steps {
				setPstFiles(t, s.readErr, s.files...)
				_, err := ImportPst(t.Context(), st, pstExportAfter(t, s.writes), opts)
				require.NoError(t, err)
			}
			messages, files := pstSourceCounts(t, st, tc.name)
			assert.Equal(t, tc.messages, messages)
			assert.Equal(t, tc.files, files)
		})
	}
}

// Not parallel: it replaces the message and attachment readers.
func TestImportPst_DifferentEmailsWithOneMessageIDKeepTheirOwnFiles(t *testing.T) {
	keepPstEmails(t, pstDraft, pstRelease, pstTestRelease)
	const firstID, secondID, thirdID = "2097188", "2097252", "2097284"
	type emails map[string][]string // the emails that share a Message-ID, and their files
	for _, tc := range []struct {
		name         string
		first, later emails
		files        map[string]int
	}{
		{
			name:  "both match one saved email without files",
			later: emails{firstID: {"x.bin"}, secondID: {"y.bin"}},
			files: map[string]int{"x.bin": 1, "y.bin": 1},
		},
		{
			name:  "one has the files of two saved emails",
			first: emails{firstID: {"x.bin"}, secondID: {"y.bin"}},
			later: emails{firstID: {"x.bin"}, secondID: {"y.bin"}, thirdID: {"x.bin", "y.bin"}},
			files: map[string]int{"x.bin": 2, "y.bin": 2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			setPstFiles(t, nil)
			shared, current := tc.first, ""
			setPstHeaders(t, func(id string) string {
				if _, ok := shared[id]; ok {
					id = firstID
				}
				return "Message-ID: <" + id + "@example.test>\r\nFrom: sender@example.test\r\nDate: Mon, 6 Jul 2015 10:00:00 +0000"
			})
			extract := extractPstMessage
			t.Cleanup(func() { extractPstMessage = extract })
			extractPstMessage = func(msg *pstlib.Message, folder string, limit int64) (*pstreader.MessageEntry, error) {
				entry, err := extract(msg, folder, limit)
				if err == nil {
					current = entry.EntryID
					entry.Subject, entry.BodyText, entry.BodyHTML = "report", "see attached", ""
				}
				return entry, err
			}
			readPstAttachments = func(*pstlib.Message, int64) (files []pstreader.AttachmentEntry, _ error) {
				for _, name := range shared[current] {
					files = append(files, pstFile(name))
				}
				return files, nil
			}
			opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true, AttachmentsDir: t.TempDir()}
			_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
			require.NoError(err)

			shared = tc.later
			for i, added := range []int64{1, 0} {
				summary, err := ImportPst(t.Context(), st, pstExportAfter(t, byte(i+1)), opts)
				require.NoError(err)
				assert.Equal(added, summary.MessagesAdded, "import %d", i)
				messages, files := pstCounts(t, st)
				assert.Equal(4, messages)
				assert.Equal(tc.files, files)
			}
		})
	}
}

// Not parallel: it replaces the message reader.
// Not parallel: it replaces the message and attachment readers.
func TestImportPst_LaterExportReadsOnlyMailSentTheSameSecond(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t) // SQLite, whose columns hold any type
	setPstFiles(t, nil, "a.bin")
	hour := 10
	setPstHeaders(t, func(id string) string {
		return fmt.Sprintf("Message-ID: <%s@example.test>\r\nFrom: sender@example.test\r\nDate: Mon, 6 Jul 2015 %d:00:00 +0000", id, hour)
	})
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true, AttachmentsDir: t.TempDir()}
	_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)
	// Reading a saved email's files now fails, so the import fails if it tries.
	_, err = st.DB().ExecContext(t.Context(), `UPDATE attachments SET size = 'damaged'`)
	require.NoError(err)

	hour = 11
	later, err := ImportPst(t.Context(), st, laterPstExport(t), opts)
	require.NoError(err)
	require.False(later.HardErrors)
	require.EqualValues(2, later.MessagesAdded)
}

func TestImportPst_LaterExportAddsMailWithANewSubject(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	for _, tc := range []struct {
		name, savedHeader string
	}{
		{name: "no header"},
		{name: "sent empty", savedHeader: "\r\nSubject: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			st := testutil.NewTestStore(t)
			subject := tc.savedHeader
			extract := extractPstMessage
			t.Cleanup(func() { extractPstMessage = extract })
			extractPstMessage = func(msg *pstlib.Message, folder string, limit int64) (*pstreader.MessageEntry, error) {
				entry, err := extract(msg, folder, limit)
				if err == nil {
					entry.Subject = ""
				}
				return entry, err
			}
			setPstHeaders(t, func(id string) string {
				return "Message-ID: <" + id + "@example.test>\r\nFrom: sender@example.test" + subject
			})
			opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true}
			_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
			require.NoError(err)

			subject = "\r\nSubject: report"
			later, err := ImportPst(t.Context(), st, laterPstExport(t), opts)
			require.NoError(err)
			assert.EqualValues(t, 2, later.MessagesAdded)
		})
	}
}

// Not parallel: it replaces the message reader.
func TestImportPst_ChangedEmailInTwoFoldersKeepsBothLabels(t *testing.T) {
	keepPstEmails(t, pstDraft, pstUntitled, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	extract, changed := extractPstMessage, false
	t.Cleanup(func() { extractPstMessage = extract })
	ids := make(map[string]string) // folder → its first email
	extractPstMessage = func(msg *pstlib.Message, folder string, limit int64) (*pstreader.MessageEntry, error) {
		entry, err := extract(msg, folder, limit)
		if err != nil {
			return entry, err
		}
		if ids[folder] == "" {
			ids[folder] = entry.EntryID
		}
		if changed {
			entry.BodyText, entry.BodyHTML = "edited", ""
			if entry.EntryID == ids["Sent Messages"] {
				entry.EntryID = ids["Drafts"]
			}
		}
		return entry, nil
	}
	setPstHeaders(t, func(id string) string {
		return "Message-ID: <" + id + "@example.test>\r\nFrom: sender@example.test"
	})
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true}
	_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)

	changed = true
	later, err := ImportPst(t.Context(), st, laterPstExport(t), opts)
	require.NoError(err)
	assert.EqualValues(2, later.MessagesAdded)
	var labels int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_labels ml JOIN messages m ON m.id = ml.message_id
		WHERE m.source_message_id LIKE '%-`+ids["Drafts"]+`' AND m.source_message_id NOT LIKE 'pst-e892af7026d8-%'`).Scan(&labels))
	assert.Equal(2, labels)
}

// Not parallel: it replaces the attachment reader.
func TestImportPst_FailedFileWriteKeepsTheOthers(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := openIntegrationStore(t)
	setPstFiles(t, nil, "b.bin")
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true, AttachmentsDir: t.TempDir()}
	_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_a BEFORE INSERT ON attachments
		WHEN NEW.filename = 'a.bin' BEGIN SELECT RAISE(FAIL, 'attachment write failed'); END`)
	require.NoError(err)

	setPstFiles(t, nil, "a.bin", "b.bin", "c.bin")
	failed, err := ImportPst(t.Context(), st, laterPstExport(t), opts)
	require.NoError(err)
	require.Len(failed.NotImported, 2)
	assert.Contains(failed.NotImported[0], "couldn't save the attachments")
	_, files := pstCounts(t, st)
	assert.Equal(map[string]int{"b.bin": 2, "c.bin": 2}, files)

	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_a`)
	require.NoError(err)
	_, err = ImportPst(t.Context(), st, laterPstExport(t), opts)
	require.NoError(err)
	_, files = pstCounts(t, st)
	assert.Equal(map[string]int{"a.bin": 2, "b.bin": 2, "c.bin": 2}, files)
}

// Not parallel: it replaces the attachment reader.
func TestImportPst_LaterExportKeepsOldFormatFile(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	setPstFiles(t, nil, "a.bin")
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true, AttachmentsDir: t.TempDir()}
	_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE attachments
		SET filename = 'old.bin', source_part_key = NULL, attachment_role = 'unknown', role_source = 'unknown'`)
	require.NoError(err)

	setPstFiles(t, nil, "a.bin", "a.bin")
	_, err = ImportPst(t.Context(), st, laterPstExport(t), opts)
	require.NoError(err)
	messages, files := pstCounts(t, st)
	assert.Equal(t, 2, messages)
	assert.Equal(t, map[string]int{"old.bin": 2, "a.bin": 2}, files)
}

// Not parallel: it replaces the message and attachment readers.
func TestImportPst_LaterExportMatchesMailWithAnInlineTextFile(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	extract := extractPstMessage
	read := readPstAttachments
	t.Cleanup(func() { extractPstMessage, readPstAttachments = extract, read })
	file := func(mimeType, content string) pstreader.AttachmentEntry {
		return pstreader.AttachmentEntry{Filename: content, MIMEType: mimeType, ContentID: content, Content: []byte(content)}
	}
	files := []pstreader.AttachmentEntry{file("text/plain", "first\r\n--\r\n"), file("text/html", "<p>second</p>")}
	st := testutil.NewTestStore(t) // each case has its own source
	for _, tc := range []struct{ name, text, html string }{
		{name: "plain body", text: "see attached"},
		{name: "HTML body", html: "<p>see attached</p>"},
		{name: "both", text: "see attached", html: "<p>see attached</p>"},
		{name: "no body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			extractPstMessage = func(msg *pstlib.Message, folder string, limit int64) (*pstreader.MessageEntry, error) {
				entry, err := extract(msg, folder, limit)
				if err == nil {
					entry.BodyText, entry.BodyHTML = tc.text, tc.html
				}
				return entry, err
			}
			opts := PstImportOptions{Identifier: tc.name, NoResume: true, AttachmentsDir: t.TempDir()}
			// Readable in neither, both, or one export.
			for i, readable := range []int{0, 2, 0, 1} {
				readPstAttachments = func(*pstlib.Message, int64) ([]pstreader.AttachmentEntry, error) {
					if readable == len(files) {
						return files, nil
					}
					return files[:readable], errors.New("unreadable")
				}
				_, err := ImportPst(t.Context(), st, pstExportAfter(t, byte(i)), opts)
				require.NoError(err)
				messages, _ := pstSourceCounts(t, st, tc.name)
				assert.Equal(2, messages, "import %d", i)
			}
		})
	}
}

// Not parallel: it replaces the attachment reader.
func TestImportPst_LaterExportKeepsTheFileSavedAtTheSamePosition(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	setPstFiles(t, nil, "b.bin")
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true, AttachmentsDir: t.TempDir()}
	_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)

	setPstFiles(t, nil, "a.bin", "b.bin")
	for i := range 2 {
		later, err := ImportPst(t.Context(), st, pstExportAfter(t, byte(i+1)), opts)
		require.NoError(err)
		assert.Zero(later.Errors)
		assert.Zero(later.MessagesAdded)
		messages, files := pstCounts(t, st)
		assert.Equal(2, messages)
		assert.Equal(map[string]int{"a.bin": 2, "b.bin": 2}, files)
	}
	// The added file counts as saved, though the first original lacks it.
	setPstFiles(t, nil, "a.bin")
	added, err := ImportPst(t.Context(), st, pstExportAfter(t, 3), opts)
	require.NoError(err)
	assert.Zero(added.MessagesAdded)
}

// Not parallel: it replaces the attachment reader.
func TestImportPst_LaterExportMatchesMailWithAnUnnamedInlineNote(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	note := func(mimeType, content string) []pstreader.AttachmentEntry {
		return []pstreader.AttachmentEntry{{MIMEType: mimeType, ContentID: "note", Content: []byte(content)}}
	}
	named := []pstreader.AttachmentEntry{{Filename: "invite.ics", MIMEType: "text/calendar; method=REQUEST", Content: []byte("BEGIN:VCALENDAR")}}
	older := strings.NewReplacer(`; name=attachment`, "", `filename=attachment`, `filename=""`,
		"text/calendar; method=REQUEST; name=invite.ics", "") // what older versions wrote
	st := testutil.NewTestStore(t) // each case has its own source
	for _, tc := range []struct {
		name         string
		older        bool
		first, later []pstreader.AttachmentEntry
		messages     int
		files        map[string]int
	}{
		{name: "only the later export reads it", later: note("text/plain", "note"), messages: 2, files: map[string]int{"attachment": 2}},
		{name: "only the first export reads it", first: note("text/html", "<p>note</p>"), messages: 2, files: map[string]int{"attachment": 2}},
		{name: "older version saved it", older: true, first: note("text/plain", "note"), later: note("text/plain", "note"), messages: 2, files: map[string]int{"attachment": 2}},
		{name: "older version saved another", older: true, first: note("text/plain", "first"), later: note("text/plain", "second"), messages: 4, files: map[string]int{"attachment": 2}},
		{name: "older version lost a calendar's name", older: true, first: named, later: named, messages: 2, files: map[string]int{"invite.ics": 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			read := readPstAttachments
			t.Cleanup(func() { readPstAttachments = read })
			opts := PstImportOptions{Identifier: tc.name, NoResume: true, AttachmentsDir: t.TempDir()}
			for i, files := range [][]pstreader.AttachmentEntry{tc.first, tc.later, tc.later} {
				readPstAttachments = func(*pstlib.Message, int64) ([]pstreader.AttachmentEntry, error) {
					if files == nil {
						return nil, errors.New("unreadable")
					}
					return files, nil
				}
				opts.IngestFunc = nil
				if tc.older && i == 0 {
					ingest := pstMessageIngester(nil, nil)
					opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
						old := older.Replace(string(raw))
						require.NotEqual(string(raw), old)
						return ingest(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, []byte(old), fallbackDate, log)
					}
				}
				_, err := ImportPst(t.Context(), st, pstExportAfter(t, byte(i)), opts)
				require.NoError(err)
			}
			messages, saved := pstSourceCounts(t, st, tc.name)
			assert.Equal(tc.messages, messages)
			assert.Equal(tc.files, saved)
		})
	}
}

// Not parallel: it replaces the message and attachment readers.
func TestImportPst_LaterExportWithoutHTMLKeepsBothMessages(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	st := testutil.NewTestStore(t)
	setPstFiles(t, nil)
	extract := extractPstMessage
	t.Cleanup(func() { extractPstMessage = extract })
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true, AttachmentsDir: t.TempDir()}
	for i, html := range []string{"<p>hello</p>", ""} {
		extractPstMessage = func(msg *pstlib.Message, folder string, limit int64) (*pstreader.MessageEntry, error) {
			entry, err := extract(msg, folder, limit)
			if err == nil {
				entry.BodyText, entry.BodyHTML = "hello", html
			}
			return entry, err
		}
		_, err := ImportPst(t.Context(), st, pstExportAfter(t, byte(i)), opts)
		require.NoError(t, err)
	}
	messages, _ := pstCounts(t, st)
	assert.Equal(t, 4, messages)
}

// Not parallel: it replaces the message and attachment readers.
func TestImportPst_LaterExportKeepsMailWithDifferentContent(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	type email struct {
		subject, body string // an empty body keeps the PST's own
		file          pstreader.AttachmentEntry
	}
	note := func(mimeType, content string) pstreader.AttachmentEntry {
		return pstreader.AttachmentEntry{MIMEType: mimeType, ContentID: "note", Content: []byte(content)}
	}
	file := pstFile("a.bin")
	quoted := "Forwarded source:\r\n--" + strings.Repeat("a", 60) + "\r\nContent-Disposition: attachment\r\n\r\n"
	st := testutil.NewTestStore(t) // each case has its own source
	for _, tc := range []struct {
		name         string
		first, later email
	}{
		{"changed text", email{"report", "", file}, email{"report", "edited", file}},
		{"changed subject", email{"report", "", file}, email{"edited", "", file}},
		{"different file", email{"report", "", file}, email{"report", "", pstFile("c.bin")}},
		{"unnamed inline text", email{"report", "hello", note("text/plain", "first")}, email{"report", "hello", note("text/plain", "second")}},
		{"unnamed inline HTML", email{"report", "hello", note("text/html", "<p>first</p>")}, email{"report", "hello", note("text/html", "<p>second</p>")}},
		{"text below a quoted email's source", email{"report", quoted + "first", file}, email{"report", quoted + "second", file}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			current := tc.first
			setPstHeaders(t, func(id string) string {
				return "Message-ID: <" + id + "@example.test>\r\nFrom: sender@example.test\r\nSubject: " + current.subject
			})
			extract, read := extractPstMessage, readPstAttachments
			t.Cleanup(func() { extractPstMessage, readPstAttachments = extract, read })
			extractPstMessage = func(msg *pstlib.Message, folder string, limit int64) (*pstreader.MessageEntry, error) {
				entry, err := extract(msg, folder, limit)
				if err == nil && current.body != "" {
					entry.BodyText, entry.BodyHTML = current.body, ""
				}
				return entry, err
			}
			readPstAttachments = func(*pstlib.Message, int64) ([]pstreader.AttachmentEntry, error) {
				return []pstreader.AttachmentEntry{current.file}, nil
			}
			opts := PstImportOptions{Identifier: tc.name, NoResume: true, AttachmentsDir: t.TempDir()}
			_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
			require.NoError(err)

			current = tc.later
			for i, added := range []int64{2, 0} {
				later, err := ImportPst(t.Context(), st, pstExportAfter(t, byte(i+1)), opts)
				require.NoError(err)
				assert.Equal(added, later.MessagesAdded, "import %d", i)
				messages, _ := pstSourceCounts(t, st, tc.name)
				assert.Equal(4, messages)
			}
		})
	}
}

// Not parallel: it replaces the attachment reader.
func TestImportPst_LaterExportAddsFilesToOneSavedCopy(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	setPstFiles(t, nil, "a.bin")
	// Every entry reads as one email, so the archive holds it twice.
	setPstHeaders(t, func(string) string {
		return "Message-ID: <one@example.test>\r\nFrom: sender@example.test\r\nDate: Mon, 6 Jul 2015 10:00:00 +0000"
	})
	extract := extractPstMessage
	extractPstMessage = func(msg *pstlib.Message, folder string, limit int64) (*pstreader.MessageEntry, error) {
		entry, err := extract(msg, folder, limit)
		if err == nil {
			entry.Subject, entry.BodyText, entry.BodyHTML = "report", "see attached", ""
		}
		return entry, err
	}
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true}
	first, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)
	require.EqualValues(2, first.MessagesAdded)

	opts.AttachmentsDir = t.TempDir()
	later, err := ImportPst(t.Context(), st, laterPstExport(t), opts)
	require.NoError(err)
	assert.Zero(later.MessagesAdded)
	messages, files := pstCounts(t, st)
	assert.Equal(2, messages)
	assert.Equal(map[string]int{"a.bin": 1}, files)
}

// Not parallel: it replaces the attachment reader.
func TestImportPst_LaterExportMatchesSavedFilesByContent(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	setPstFiles(t, nil, "image.png")
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true, AttachmentsDir: t.TempDir()}
	_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)

	renamed, renamedAgain := pstFile("image.png"), pstFile("image.png")
	renamed.Filename, renamedAgain.Filename = "logo.png", "icon.png"
	// Each saved row stands for one file, under its own name first, so only the
	// second copy of the content is added, and a new name alone adds nothing.
	for i, files := range [][]pstreader.AttachmentEntry{{renamed, pstFile("image.png")}, {renamedAgain}} {
		readPstAttachments = func(*pstlib.Message, int64) ([]pstreader.AttachmentEntry, error) { return files, nil }
		later, err := ImportPst(t.Context(), st, pstExportAfter(t, byte(i+1)), opts)
		require.NoError(err)
		assert.Zero(later.MessagesAdded)
		_, rows := pstCounts(t, st)
		assert.Equal(map[string]int{"image.png": 2, "logo.png": 2}, rows, "import %d", i)
	}
}

// setPstHeaders replaces each message's transport headers for the test.
func setPstHeaders(t *testing.T, headers func(entryID string) string) {
	t.Helper()
	extract := extractPstMessage
	t.Cleanup(func() { extractPstMessage = extract })
	extractPstMessage = func(msg *pstlib.Message, folder string, limit int64) (*pstreader.MessageEntry, error) {
		entry, err := extract(msg, folder, limit)
		if err == nil {
			entry.TransportHeaders = headers(entry.EntryID)
		}
		return entry, err
	}
}

// Not parallel: it replaces the message reader.
func TestImportPst_LaterExportAddsNoRelayAddressParticipant(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := openIntegrationStore(t)
	setPstHeaders(t, func(id string) string {
		return "Message-ID: <" + id + "@example.test>\r\nFrom: relay@example.test\r\nX-Relay-User: alice"
	})
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true, RelayedSenders: []mime.RelayedSenderRule{
		{Address: "relay@example.test", Header: "X-Relay-User", IdentifierType: "github"},
	}}
	_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)
	second, err := ImportPst(t.Context(), st, laterPstExport(t), opts)
	require.NoError(err)
	assert.Equal(int64(2), second.MessagesSkipped)
	var participants int
	require.NoError(st.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM participants WHERE email_address = 'relay@example.test'`).Scan(&participants))
	assert.Zero(participants)
}

// Not parallel: it replaces the message reader.
func TestImportPst_LaterExportKeepsMailWhoseMessageIDIsNotSaved(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	mark := "\uFFFD"
	setPstHeaders(t, func(id string) string {
		return "Message-ID: <" + mark + id + "@example.test>\r\nFrom: sender@example.test"
	})
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true}
	first, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)

	// Import saves no ID containing a null byte, so it names no archived mail.
	mark = "\x00"
	second, err := ImportPst(t.Context(), st, laterPstExport(t), opts)
	require.NoError(err)
	assert.Zero(second.Errors)
	assert.Equal(first.MessagesAdded, second.MessagesAdded)
}

// Not parallel: it replaces the message reader.
func TestImportPst_LaterExportMatchesSenderAddress(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	sender := "old@example.test"
	setPstHeaders(t, func(id string) string {
		return "Message-ID: <" + id + "@example.test>\r\nFrom: " + sender
	})
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true}
	first, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(err)

	// Chat syncs merge a sender's record into another with its own address.
	ids, err := st.EnsureParticipantsBatch(t.Context(), []mime.Address{{Email: sender}, {Email: "new@example.test"}})
	require.NoError(err)
	require.NoError(st.MergeParticipants(ids[sender], ids["new@example.test"]))
	merged, err := ImportPst(t.Context(), st, laterPstExport(t), opts)
	require.NoError(err)
	assert.Zero(merged.MessagesAdded)
	assert.Equal(first.MessagesAdded, merged.MessagesSkipped)

	sender = "other@example.test"
	other, err := ImportPst(t.Context(), st, pstExportAfter(t, 2), opts)
	require.NoError(err)
	assert.Equal(first.MessagesAdded, other.MessagesAdded)
}

func TestImportPst_FailedExistenceCheckSavesNothing(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	for _, tc := range []struct{ name, damage, mend string }{
		{
			name:   "archived check",
			damage: `ALTER TABLE message_raw RENAME TO message_raw_away`,
			mend:   `ALTER TABLE message_raw_away RENAME TO message_raw`,
		},
		{
			name:   "earlier copy lookup",
			damage: `ALTER TABLE message_recipients RENAME COLUMN email_address TO email_address_away`,
			mend:   `ALTER TABLE message_recipients RENAME COLUMN email_address_away TO email_address`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := openIntegrationStore(t)
			path := filepath.Join(pstTestdataDir, "support.pst")
			opts := PstImportOptions{Identifier: "owner@example.test"}
			_, err := st.DB().ExecContext(t.Context(), tc.damage)
			require.NoError(err)
			failed, err := ImportPst(t.Context(), st, path, opts)
			require.NoError(err)
			assert.True(failed.HardErrors)
			assert.Equal(int64(1), failed.Errors)
			require.Len(failed.NotImported, 1)
			assert.Contains(failed.NotImported[0], "couldn't check what's already archived")
			var messages int
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messages))
			assert.Zero(messages)
			var status string
			require.NoError(st.DB().QueryRowContext(t.Context(),
				`SELECT status FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&status))
			assert.Equal(store.SyncStatusFailed, status)

			_, err = st.DB().ExecContext(t.Context(), tc.mend)
			require.NoError(err)
			rerun, err := ImportPst(t.Context(), st, path, opts)
			require.NoError(err)
			assert.Zero(rerun.Errors)
			assert.Equal(int64(2), rerun.MessagesAdded)
		})
	}
}

func TestImportPst_DoesNotCheckpointPastHeaderRepairFailure(t *testing.T) {
	keepPstEmails(t, pstDraft, pstUntitled, pstRelease, pstImportant)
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

	summary, _ := ImportPst(ctx, st, pstPath, PstImportOptions{
		Identifier: "support@hackingteam.com",
		NoResume:   true,
	})

	// Must not panic and must return a (possibly zero) summary.
	require.NotNil(t, summary, "ImportPst returned nil summary")
}

func TestImportPst_ContextCancellationResumesWithoutSkippingMessages(t *testing.T) {
	keepPstEmails(t, pstDraft, pstUntitled, pstImportant)
	for _, tc := range []struct {
		name                string
		batchSize, cancelAt int
		cancelDuring        bool
	}{
		{"inside a batch", 2, 1, false},
		{"between batches", 1, 1, false},
		{"during ingest", 2, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openIntegrationStore(t)
			path := filepath.Join(pstTestdataDir, "support.pst")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			interrupted, err := importPstWithBatchSize(ctx, st, path, PstImportOptions{
				Identifier: "owner@example.test", CheckpointInterval: 200,
				IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
					calls++
					if calls == tc.cancelAt && tc.cancelDuring {
						cancel()
						return context.Canceled
					}
					err := IngestRawMessage(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log, nil)
					if err == nil && calls == tc.cancelAt {
						cancel()
					}
					return err
				},
			}, tc.batchSize)
			require.NoError(t, err)
			require.Equal(t, tc.cancelAt, calls)
			run, err := st.GetLatestSync(interrupted.SourceID)
			require.NoError(t, err)
			assert.Equal(t, store.SyncStatusCancelled, run.Status)
			if tc.cancelDuring {
				var cursor pstCheckpoint
				require.NoError(t, json.Unmarshal([]byte(run.CursorBefore.String), &cursor))
				require.EqualValues(t, 1, cursor.MsgIndex)
			}
			resumed, err := ImportPst(t.Context(), st, path, PstImportOptions{Identifier: "owner@example.test"})
			require.NoError(t, err)
			assert.True(t, resumed.WasResumed)
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_id = ?`, interrupted.SourceID).Scan(&count))
			assert.Equal(t, 3, count)
		})
	}
}

// TestImportPst_32BitPST verifies that a 32-bit ANSI PST (Outlook 97-2002)
// traverses subfolders cleanly without unreadable-folder errors.
func TestImportPst_32BitPST(t *testing.T) {
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "32-bit.pst")

	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier: "user@example.com",
		NoResume:   true,
	})
	require.NoError(t, err, "ImportPst")
	assert.False(t, summary.HardErrors, "HardErrors")
	assert.Zero(t, summary.Errors, "Errors")
	assert.Empty(t, summary.NotImported, "32-bit ANSI subfolders must not be reported as unreadable")
	assert.Equal(t, 1, summary.FoldersImported, "Calendar folder with 1 appointment must be visited")
	assert.Equal(t, int64(0), summary.MessagesProcessed, "Calendar appointment in 32-bit.pst is skipped as non-email")
}

// A cancel that lands after an existing message's header repair commits
// leaves the checkpoint at that message, so a resumed import never revisits
// it. Its folder label must be restored before the import stops.
//
// Not parallel: it replaces the process-wide slog default and SQL log options.
func TestImportPst_CancelAfterHeaderRepairRestoresFolderLabel(t *testing.T) {
	keepPstEmails(t, pstDraft, pstUntitled, pstImportant)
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

func TestImportPst_OmissionsLastUntilCompleteImport(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, MaxMessageBytes: onlyImportantTooLarge}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.NotEmpty(summary.NotImported)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Len(unresolved.Groups, 1)
	require.Equal(store.UnresolvedCauseTooLarge, unresolved.Groups[0].Cause)
	require.Equal(int64(len(summary.NotImported)), unresolved.Groups[0].Count)
	require.Equal([]string{`support.pst › "IMPORTANT: Support portal downtime for maintenance" in Sent Messages`}, unresolved.Groups[0].Examples)

	opts.MaxMessageBytes = 0
	_, err = ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	unresolved, err = st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Empty(unresolved.Groups)
}

// pstOmission records an omission for the first archived message, as an earlier import would.
func pstOmission(t *testing.T, st *store.Store, sourceID int64, suffix, kind string) string {
	t.Helper()
	var messageID string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT source_message_id FROM messages ORDER BY id LIMIT 1`).Scan(&messageID))
	run, err := st.StartSync(sourceID, "import-pst")
	require.NoError(t, err)
	require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: messageID + suffix, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: kind, ErrorMessage: "earlier"}))
	require.NoError(t, st.FailSync(run, "completed with 1 errors"))
	return messageID
}

func TestImportPst_RetrySettlesAttachmentOmissionAndKeepsLabels(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	messageID := pstOmission(t, st, summary.SourceID, "#attachments", "pst_attachments_unreadable")

	// Without attachment storage, the missing attachments stay missing.
	rerun, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Equal([]string{"earlier: couldn't read some attachments"}, rerun.NotImported)
	opts.AttachmentsDir = t.TempDir()
	var archivedID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = ?`, messageID).Scan(&archivedID))
	label, err := st.EnsureLabel(t.Context(), summary.SourceID, "Kept", "Kept", "user")
	require.NoError(err)
	require.NoError(st.AddMessageLabels(t.Context(), archivedID, []int64{label}))

	// The rerun imports the archived message again, reading its attachments.
	rerun, err = ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Empty(rerun.NotImported)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Empty(unresolved.Groups)
	labels, err := st.MessageLabelIDsContext(t.Context(), archivedID)
	require.NoError(err)
	require.Contains(labels, label)
}

func TestImportPst_RunWithErrorsKeepsEarlierOmissions(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, SkipFolders: []string{"Sent Messages"}}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	pstOmission(t, st, summary.SourceID, "", "pst_ingest")

	// The oversized message fails this run, so the earlier omission stays.
	opts.SkipFolders, opts.MaxMessageBytes = nil, onlyImportantTooLarge
	rerun, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Contains(rerun.NotImported, "earlier: couldn't save the message")
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.EqualValues(2, unresolved.Messages)
}

func TestImportPst_PartialImportListsEarlierOmissions(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, MaxMessageBytes: onlyImportantTooLarge}
	first, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Len(first.NotImported, 1)

	// A run that skips the omitted message's folder still lists it.
	opts.SkipFolders = []string{"Sent Messages"}
	second, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Equal(first.NotImported, second.NotImported)
}

func TestImportPst_LowerLimitLeavesArchivedMessagesAlone(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	opts.MaxMessageBytes = onlyImportantTooLarge
	rerun, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Empty(rerun.NotImported, "the archived copy is complete")
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Empty(unresolved.Groups)
}

func TestImportPst_UnrecordedOmissionStillListed(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_omission BEFORE INSERT ON sync_run_items WHEN NEW.status = 'error' AND NEW.source_message_id NOT LIKE '%#saving' BEGIN SELECT RAISE(FAIL, 'ledger unavailable'); END`)
	require.NoError(err)
	summary, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, MaxMessageBytes: onlyImportantTooLarge})
	require.NoError(err)
	require.Equal([]string{`support.pst › "IMPORTANT: Support portal downtime for maintenance" in Sent Messages: the message is over the size limit`}, summary.NotImported)
	require.True(summary.HardErrors, "an omission Sources can't show fails the run")
}

func TestImportPst_RetryKeepsCompleteArchivedCopy(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, AttachmentsDir: t.TempDir()}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	pstOmission(t, st, summary.SourceID, "", "pst_ingest")
	rawLength := func() (n int) {
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT length(r.raw_data) FROM messages m JOIN message_raw r ON r.message_id = m.id WHERE m.subject = 'IMPORTANT: Support portal downtime for maintenance'`).Scan(&n))
		return n
	}
	before := rawLength()

	// The attachments the archived copy has now fail to read.
	failAttachmentReads(t)
	rerun, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Equal([]string{"earlier: couldn't save the message"}, rerun.NotImported)
	require.Equal(before, rawLength())
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.EqualValues(1, unresolved.Messages, "a short read keeps earlier omissions")
}

func TestImportPst_AttachmentStorageFailureIsOmission(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	notADir := filepath.Join(t.TempDir(), "attachments")
	require.NoError(os.WriteFile(notADir, nil, 0o600))
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, AttachmentsDir: notADir}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Equal([]string{`support.pst › "IMPORTANT: Support portal downtime for maintenance" in Sent Messages: couldn't save the attachments`}, summary.NotImported)
	require.True(summary.NeedsAttachments)
	require.False(summary.NeedsImages)
	var withAttachments int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE has_attachments OR attachment_count > 0`).Scan(&withAttachments))
	require.Zero(withAttachments, "no file was saved")
	var status string
	var errorsCount int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT status, errors_count FROM sync_runs WHERE source_id = ? ORDER BY id DESC LIMIT 1`, summary.SourceID).Scan(&status, &errorsCount))
	require.Equal("failed", status)
	require.EqualValues(1, errorsCount, "Sources shows a failed run with errors as partial")
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Len(unresolved.Groups, 1)
	require.Equal(store.UnresolvedCauseAttachments, unresolved.Groups[0].Cause)

	opts.AttachmentsDir = t.TempDir()
	rerun, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Empty(rerun.NotImported)
	unresolved, err = st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Empty(unresolved.Groups)
}

func TestImportPst_InterruptedRunListsEarlierOmissions(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true})
	require.NoError(err)
	pstOmission(t, st, summary.SourceID, "", "pst_ingest")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	interrupted, err := importPstWithBatchSize(ctx, st, pstPath, PstImportOptions{
		Identifier: "support@hackingteam.com",
		NoResume:   true,
		IngestFunc: func(
			ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string,
			labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time,
			log *slog.Logger,
		) error {
			cancel()
			return nil
		},
	}, 1)
	require.NoError(err)
	require.Equal([]string{"earlier: couldn't save the message"}, interrupted.NotImported)
}

// supportImportantID is the support.pst message with attachments.
const supportImportantID = "pst-e892af7026d8-2097540"

// onlyImportantTooLarge is a message size limit that only that message exceeds
// once binary HTML bodies are included.
const onlyImportantTooLarge = 8192

// failIngestOf ingests every message but id normally, and fails id with err.
func failIngestOf(id string, err error) func(context.Context, *store.Store, int64, string, string, []int64, string, string, []byte, time.Time, *slog.Logger) error {
	ingest := pstMessageIngester(nil, nil)
	return func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
		if sourceMsgID == id {
			return err
		}
		return ingest(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log)
	}
}

func TestImportPst_FailedSaveKeepsAttachmentNeed(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	failAttachmentReads(t)
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, IngestFunc: failIngestOf(supportImportantID, errors.New("disk full"))}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	readPstAttachments = pstreader.ReadAttachments

	// A clean run without attachment storage can't bring the attachments in.
	opts.IngestFunc = nil
	_, err = ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.EqualValues(1, unresolved.Messages)
}

func TestImportPst_RetryFailureOnCompleteCopyIsNoOmission(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	pstOmission(t, st, summary.SourceID, "", "pst_ingest")

	opts.IngestFunc = failIngestOf(supportImportantID, emlxRetryable(&attachmentCompletionError{errors.New("disk full")}))
	rerun, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Equal([]string{"earlier: couldn't save the message"}, rerun.NotImported)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.EqualValues(1, unresolved.Messages, "the failed read keeps the earlier omission")
}

func TestImportPst_UnfinishedImportSettlesNothing(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	pstOmission(t, st, summary.SourceID, "", "pst_ingest")
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_completion BEFORE UPDATE ON sync_runs WHEN NEW.status = 'completed' BEGIN SELECT RAISE(FAIL, 'database locked'); END`)
	require.NoError(err)

	rerun, err := ImportPst(t.Context(), st, pstPath, opts)
	require.Error(err)
	require.Equal([]string{"earlier: couldn't save the message"}, rerun.NotImported)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.EqualValues(1, unresolved.Messages)
}

// failAttachmentReads fails reading any message's attachments, for the rest of t.
func failAttachmentReads(t *testing.T) {
	t.Helper()
	readPstAttachments = func(msg *pstlib.Message, maxBytes int64) ([]pstreader.AttachmentEntry, error) {
		attachments, err := pstreader.ReadAttachments(msg, maxBytes)
		if err == nil && len(attachments) > 0 {
			return nil, errors.New("attachment table damaged")
		}
		return attachments, err
	}
	t.Cleanup(func() { readPstAttachments = pstreader.ReadAttachments })
}

func TestImportPst_OversizedShortReadKeepsAttachmentNeed(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	failAttachmentReads(t)
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, MaxMessageBytes: 2000}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Contains(summary.NotImported, `support.pst › "IMPORTANT: Support portal downtime for maintenance" in Sent Messages: the message is over the size limit`)
	readPstAttachments = pstreader.ReadAttachments

	// A clean run without attachment storage settles the rest, but can't bring the attachments in.
	opts.MaxMessageBytes = 0
	_, err = ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.EqualValues(1, unresolved.Messages)
}

func TestImportPst_UnreadableFolderTreeIsOmission(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	walkPstFolders = func(*pstreader.File, pstreader.WalkFolderFunc, pstreader.SkippedFunc) error {
		return errors.New("root folder damaged")
	}
	t.Cleanup(func() { walkPstFolders = (*pstreader.File).WalkFoldersReportingSkips })
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.Error(err)
	_, err = st.GetLatestCheckpointedSyncByType(t.Context(), summary.SourceID, "import-pst")
	require.ErrorIs(err, store.ErrSyncRunNotFound)
	require.Equal([]string{"support.pst: couldn't read its folders"}, summary.NotImported)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Equal([]store.UnresolvedItemGroup{{Cause: store.UnresolvedCauseFolders, Count: 1, Examples: []string{"support.pst"}}}, unresolved.Groups)

	// A complete import of the same archive settles it.
	walkPstFolders = (*pstreader.File).WalkFoldersReportingSkips
	_, err = ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	unresolved, err = st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Empty(unresolved.Groups)
}

func TestImportPst_UnrecordedAttachmentOmissionLeavesMessageForLater(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_omission BEFORE INSERT ON sync_run_items WHEN NEW.status = 'error' BEGIN SELECT RAISE(FAIL, 'ledger unavailable'); END`)
	require.NoError(err)
	failAttachmentReads(t)
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, AttachmentsDir: t.TempDir()}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.True(summary.HardErrors)
	var saved int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_message_id = ?`, supportImportantID).Scan(&saved))
	require.Zero(saved, "a message missing attachments isn't saved while its omission can't be recorded")

	// A later import brings it in whole.
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_omission`)
	require.NoError(err)
	readPstAttachments = pstreader.ReadAttachments
	_, err = ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	var attachments int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT attachment_count FROM messages WHERE source_message_id = ?`, supportImportantID).Scan(&attachments))
	require.Equal(2, attachments)
}

// threadPstChain ingests every message, giving three of them a reply chain
// A → B → C that names only each message's parent.
func threadPstChain(fail string) func(context.Context, *store.Store, int64, string, string, []int64, string, string, []byte, time.Time, *slog.Logger) error {
	chain := map[string]string{
		"pst-e892af7026d8-2097188": "Message-ID: <a@chain.test>\r\n",
		"pst-e892af7026d8-2097252": "Message-ID: <b@chain.test>\r\nIn-Reply-To: <a@chain.test>\r\n",
		"pst-e892af7026d8-2097284": "Message-ID: <c@chain.test>\r\nIn-Reply-To: <b@chain.test>\r\n",
	}
	ingest := pstMessageIngester(nil, nil)
	return func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
		if sourceMsgID == fail {
			return errors.New("disk full")
		}
		if headers, ok := chain[sourceMsgID]; ok {
			var kept [][]byte
			for _, line := range bytes.SplitAfter(raw, []byte("\n")) {
				lower := bytes.ToLower(line)
				if !bytes.HasPrefix(lower, []byte("message-id:")) && !bytes.HasPrefix(lower, []byte("in-reply-to:")) && !bytes.HasPrefix(lower, []byte("references:")) {
					kept = append(kept, line)
				}
			}
			raw = append([]byte(headers), bytes.Join(kept, nil)...)
		}
		return ingest(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log)
	}
}

func TestImportPst_FailedRetryKeepsThreads(t *testing.T) {
	keepPstEmails(t, pstDraft, pstRelease, pstTestRelease, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, IngestFunc: threadPstChain("")}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	conversations := func() (n int) {
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT conversation_id) FROM messages WHERE source_message_id IN ('pst-e892af7026d8-2097188', 'pst-e892af7026d8-2097252', 'pst-e892af7026d8-2097284')`).Scan(&n))
		return n
	}
	require.Equal(1, conversations())
	pstOmission(t, st, summary.SourceID, "", "pst_ingest")

	// The retry saves the chain again, then fails on another message.
	opts.IngestFunc = threadPstChain(supportImportantID)
	rerun, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.True(rerun.HardErrors)
	require.Equal(1, conversations())
}

func TestImportPst_ImageNeedLastsUntilImagesCanBeSaved(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true,
		IngestFunc: failIngestOf(supportImportantID, emlxRetryable(&remoteImageCompletionError{errors.New("image host unavailable")}))}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	// A later failure of another kind keeps the image need.
	opts.IngestFunc, opts.MaxMessageBytes = nil, onlyImportantTooLarge
	_, err = ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	opts.MaxMessageBytes = 0

	images, attachments := remoteimage.NewFetcher(), t.TempDir()
	for _, settings := range []struct {
		name   string
		images *remoteimage.Fetcher
		dir    string
	}{
		{"image archiving off", nil, attachments},
		{"attachment storage off", images, ""},
	} {
		opts.RemoteImages, opts.AttachmentsDir = settings.images, settings.dir
		rerun, err := ImportPst(t.Context(), st, pstPath, opts)
		require.NoError(err, settings.name)
		require.Len(rerun.NotImported, 1, settings.name)
		require.True(rerun.NeedsImages, "an earlier omission's image need is listed: %s", settings.name)
		unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
		require.NoError(err)
		require.EqualValues(1, unresolved.Messages, settings.name)
		require.True(unresolved.PendingImages, settings.name)
	}

	opts.RemoteImages, opts.AttachmentsDir = images, attachments
	rerun, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Empty(rerun.NotImported)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Empty(unresolved.Groups)
}

func TestImportPst_RetryKeepsArchivedCopyWhenAttachmentsReadShort(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	// Storing the attachment files fails, so the message is saved with an omission of its own.
	notADir := filepath.Join(t.TempDir(), "attachments")
	require.NoError(os.WriteFile(notADir, nil, 0o600))
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, AttachmentsDir: notADir}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	rawLength := func() (n int) {
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT length(r.raw_data) FROM messages m JOIN message_raw r ON r.message_id = m.id WHERE m.source_message_id = ?`, supportImportantID).Scan(&n))
		return n
	}
	before := rawLength()

	// The retry can't read the attachments, so the saved copy is their only one.
	failAttachmentReads(t)
	opts.AttachmentsDir = t.TempDir()
	_, err = ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Equal(before, rawLength())
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.EqualValues(1, unresolved.Messages)
}

func TestImportPst_InterruptedRetryKeepsThreads(t *testing.T) {
	keepPstEmails(t, pstDraft, pstRelease, pstTestRelease, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, IngestFunc: threadPstChain("")}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	pstOmission(t, st, summary.SourceID, "", "pst_ingest")

	// The retry saves the reply that ends the chain again, then is interrupted.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	chain := threadPstChain("")
	opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
		err := chain(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log)
		if sourceMsgID == "pst-e892af7026d8-2097284" {
			cancel()
		}
		return err
	}
	_, err = importPstWithBatchSize(ctx, st, pstPath, opts, 1)
	require.NoError(err)
	var conversations int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT conversation_id) FROM messages WHERE source_message_id IN ('pst-e892af7026d8-2097188', 'pst-e892af7026d8-2097252', 'pst-e892af7026d8-2097284')`).Scan(&conversations))
	require.Equal(1, conversations)
}

func TestImportPst_ResumedImportKeepsOmissions(t *testing.T) {
	keepPstEmails(t, pstDraft, pstUntitled, pstRelease, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true})
	require.NoError(err)
	pstOmission(t, st, summary.SourceID, "", "pst_ingest")

	// A retry saves progress, then is interrupted.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ingest, calls := pstMessageIngester(nil, nil), 0
	_, err = importPstWithBatchSize(ctx, st, pstPath, PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, CheckpointInterval: 1,
		IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
			if calls++; calls == 3 {
				cancel()
			}
			return ingest(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log)
		}}, 1)
	require.NoError(err)

	// Resuming reads only the rest of the archive, so the omission stays.
	resumed, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{Identifier: "support@hackingteam.com", CheckpointInterval: 1})
	require.NoError(err)
	require.True(resumed.WasResumed)
	require.Equal([]string{"earlier: couldn't save the message", `support.pst › "Release 9.5.2" in Drafts: couldn't save the message`}, resumed.NotImported)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.EqualValues(2, unresolved.Messages)

	_, err = ImportPst(t.Context(), st, pstPath, PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true})
	require.NoError(err)
	unresolved, err = st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Empty(unresolved.Groups)
}

func TestImportPst_FailedRetryThreadsThroughCancel(t *testing.T) {
	keepPstEmails(t, pstDraft, pstRelease, pstTestRelease, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, IngestFunc: threadPstChain("")}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	pstOmission(t, st, summary.SourceID, "", "pst_ingest")

	// The retry saves the chain again, fails on another message, and is cancelled while it threads.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	threadPstMessages = func(ctx context.Context, st *store.Store, sourceID int64) error {
		cancel()
		return finishPstThreads(ctx, st, sourceID)
	}
	t.Cleanup(func() { threadPstMessages = finishPstThreads })
	opts.IngestFunc = threadPstChain(supportImportantID)
	_, err = ImportPst(ctx, st, pstPath, opts)
	require.NoError(err)
	var conversations int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT conversation_id) FROM messages WHERE source_message_id IN ('pst-e892af7026d8-2097188', 'pst-e892af7026d8-2097252', 'pst-e892af7026d8-2097284')`).Scan(&conversations))
	require.Equal(1, conversations)
}

func TestImportPst_ResumeRevisitsUnrecordedOmission(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_omission BEFORE INSERT ON sync_run_items WHEN NEW.status = 'error' BEGIN SELECT RAISE(FAIL, 'ledger unavailable'); END`)
	require.NoError(err)
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, MaxMessageBytes: onlyImportantTooLarge, CheckpointInterval: 1}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.True(summary.HardErrors)

	// Once the ledger works again, resuming reaches the oversized message and records it.
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_omission`)
	require.NoError(err)
	opts.NoResume = false
	resumed, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.True(resumed.WasResumed)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.EqualValues(1, unresolved.Messages)
}

func TestImportPst_UnrecordedStorageFailureIsRetried(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	// Attachment files can't be written, and neither can the omission that reports it.
	notADir := filepath.Join(t.TempDir(), "attachments")
	require.NoError(os.WriteFile(notADir, nil, 0o600))
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_omission BEFORE INSERT ON sync_run_items WHEN NEW.status = 'error' AND NEW.source_message_id NOT LIKE '%#saving' BEGIN SELECT RAISE(FAIL, 'ledger unavailable'); END`)
	require.NoError(err)
	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, AttachmentsDir: notADir}
	summary, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.EqualValues(1, unresolved.Messages, "Sources shows the unfinished save")

	// Once storage and the ledger work, the next import saves the attachments.
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_omission`)
	require.NoError(err)
	opts.AttachmentsDir = t.TempDir()
	rerun, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Empty(rerun.NotImported)
	var stored int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments a JOIN messages m ON m.id = a.message_id WHERE m.source_message_id = ?`, supportImportantID).Scan(&stored))
	require.Equal(2, stored)
	unresolved, err = st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Empty(unresolved.Groups)
}

func TestImportPst_UnrecordedPendingSaveLeavesMessageForLater(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_pending BEFORE INSERT ON sync_run_items WHEN NEW.source_message_id LIKE '%#saving' AND NEW.status = 'error' BEGIN SELECT RAISE(FAIL, 'ledger unavailable'); END`)
	require.NoError(err)
	// Exercise the individual save path. Atomic batches need no pending marker.
	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{IngestFunc: pstMessageIngester(nil, nil), Identifier: "support@hackingteam.com", NoResume: true, AttachmentsDir: t.TempDir()})
	require.NoError(err)
	require.True(summary.HardErrors)
	require.Len(summary.NotImported, 2)
	require.Contains(summary.NotImported, `support.pst › "IMPORTANT: Support portal downtime for maintenance" in Sent Messages: couldn't save the message`)
	var saved int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_message_id = ?`, supportImportantID).Scan(&saved))
	require.Zero(saved)
}

func TestImportPst_RecordsPendingSaveWithoutAttachments(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	st := openIntegrationStore(t)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_pending BEFORE INSERT ON sync_run_items WHEN NEW.source_message_id LIKE '%#saving' AND NEW.status = 'error' BEGIN SELECT RAISE(FAIL, 'ledger unavailable'); END`)
	require.NoError(t, err)
	// Exercise the individual save path. Atomic batches need no pending marker.
	summary, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{IngestFunc: pstMessageIngester(nil, nil), Identifier: "support@hackingteam.com", NoResume: true})
	require.NoError(t, err)
	require.True(t, summary.HardErrors)
	var saved int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&saved))
	require.Zero(t, saved)
}

func TestImportPst_SettledPendingSavesAreNoFailures(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	summary, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true, AttachmentsDir: t.TempDir()})
	require.NoError(err)
	require.Empty(summary.NotImported)
	var run int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM sync_runs WHERE source_id = ? ORDER BY id DESC LIMIT 1`, summary.SourceID).Scan(&run))
	failed, err := st.ListSyncRunItemsContext(t.Context(), run, store.SyncRunItemStatusError, store.SyncRunItemErrorDisplayLimit)
	require.NoError(err)
	require.Empty(failed, "Sources lists no failed items after a clean import")
}

func TestImportPst_UnreadableBodyIsOmissionAndPreservesArchivedCopy(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")

	extract := extractPstMessage
	t.Cleanup(func() { extractPstMessage = extract })

	// Simulate an unreadable binary HTML property on one message.
	extractPstMessage = func(msg *pstlib.Message, folderPath string, maxBodyBytes int64) (*pstreader.MessageEntry, error) {
		entry, err := extract(msg, folderPath, maxBodyBytes)
		if err == nil && entry != nil && entry.EntryID == "2097540" {
			return entry, errors.New("corrupt html property")
		}
		return entry, err
	}

	opts := PstImportOptions{Identifier: "support@hackingteam.com", NoResume: true}
	first, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Equal([]string{`support.pst › "IMPORTANT: Support portal downtime for maintenance" in Sent Messages: couldn't convert the message`}, first.NotImported)
	unresolved, err := st.SummarizeUnresolved(t.Context(), first.SourceID)
	require.NoError(err)
	require.Len(unresolved.Groups, 1)
	require.Equal(store.UnresolvedCauseUnreadable, unresolved.Groups[0].Cause)

	// The failed message must not be saved as an empty-body copy.
	var saved int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_message_id = ?`, supportImportantID).Scan(&saved))
	require.Zero(saved)

	// Once readable, a clean rerun archives the message and clears the omission.
	extractPstMessage = extract
	second, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Empty(second.NotImported)
	unresolved, err = st.SummarizeUnresolved(t.Context(), first.SourceID)
	require.NoError(err)
	require.Empty(unresolved.Groups)

	var archivedHTML string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT COALESCE(mb.body_html, '')
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.source_message_id = ?
	`, supportImportantID).Scan(&archivedHTML))
	require.NotEmpty(archivedHTML)

	// A later body read failure leaves the already-complete archived copy alone.
	extractPstMessage = func(msg *pstlib.Message, folderPath string, maxBodyBytes int64) (*pstreader.MessageEntry, error) {
		entry, err := extract(msg, folderPath, maxBodyBytes)
		if err == nil && entry != nil && entry.EntryID == "2097540" {
			return entry, pstreader.ErrBodyTooLarge
		}
		return entry, err
	}
	third, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Empty(third.NotImported)

	var afterHTML string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT COALESCE(mb.body_html, '')
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.source_message_id = ?
	`, supportImportantID).Scan(&afterHTML))
	require.Equal(archivedHTML, afterHTML, "archived body must survive a later read failure")
}

func TestImportPst_OversizedBodyIsOmission(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant, pstShort)
	require := require.New(t)
	st := openIntegrationStore(t)
	pstPath := filepath.Join(pstTestdataDir, "support.pst")

	summary, err := ImportPst(t.Context(), st, pstPath, PstImportOptions{
		Identifier:      "support@hackingteam.com",
		NoResume:        true,
		MaxMessageBytes: 512,
	})
	require.NoError(err)
	require.Equal(int64(1), summary.MessagesAdded)
	require.Len(summary.NotImported, 2)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Len(unresolved.Groups, 1)
	require.Equal(store.UnresolvedCauseTooLarge, unresolved.Groups[0].Cause)
	require.Equal(int64(2), unresolved.Groups[0].Count)
}

func TestPstNamedParticipants(t *testing.T) {
	st := openIntegrationStore(t)
	src, err := st.GetOrCreateSource("pst", "owner@example.test")
	require.NoError(t, err)
	entry := &pstreader.MessageEntry{SenderName: "Casey Park", DisplayTo: "Bob Lee", BodyText: "Hello"}
	raw, err := pstreader.BuildRFC5322(entry, nil)
	require.NoError(t, err)
	ingest := pstMessageIngester(nil, nil)
	require.NoError(t, ingest(t.Context(), st, src.ID, src.Identifier, t.TempDir(), nil, "pst-synthetic", "hash", raw, time.Time{}, slog.Default()))
	for _, query := range []string{"from:casey", `to:"bob lee"`} {
		results, _, err := st.SearchMessagesQuery(search.Parse(query), 0, 10)
		require.NoError(t, err)
		assert.Len(t, results, 1, query)
	}
}

func TestImportPst_PartialAttachmentRead(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	path := filepath.Join(pstTestdataDir, "support.pst")
	partial := errors.New("another file failed")
	run := func(t *testing.T, files []pstreader.AttachmentEntry, readErr error, opts PstImportOptions, st *store.Store) []string {
		t.Helper()
		readPstAttachments = func(msg *pstlib.Message, limit int64) ([]pstreader.AttachmentEntry, error) {
			if msg.Identifier != 2097540 {
				return pstreader.ReadAttachments(msg, limit)
			}
			return files, readErr
		}
		defer func() { readPstAttachments = pstreader.ReadAttachments }()
		opts.Identifier = "owner@example.test"
		summary, err := ImportPst(t.Context(), st, path, opts)
		require.NoError(t, err)
		require.Len(t, summary.NotImported, 1)
		return summary.NotImported
	}
	t.Run("preserve first readable file on retry", func(t *testing.T) {
		st := openIntegrationStore(t)
		opts := PstImportOptions{NoResume: true, AttachmentsDir: t.TempDir()}
		for _, name := range []string{"first.txt", "second.txt"} {
			run(t, []pstreader.AttachmentEntry{{Filename: name, MIMEType: "text/plain", Content: []byte(name)}}, partial, opts, st)
			var stored string
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT a.filename FROM attachments a JOIN messages m ON m.id = a.message_id WHERE m.source_message_id = ?`, supportImportantID).Scan(&stored))
			assert.Equal(t, "first.txt", stored)
		}
	})
	t.Run("encoded message exceeds limit", func(t *testing.T) {
		st := openIntegrationStore(t)
		omissions := run(t, []pstreader.AttachmentEntry{{Filename: "large.bin", Content: make([]byte, 900<<10)}}, partial, PstImportOptions{MaxMessageBytes: 1 << 20, AttachmentsDir: t.TempDir()}, st)
		assert.Contains(t, omissions[0], "over the size limit")
		var hasAttachments bool
		var body string
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT m.has_attachments, b.body_text FROM messages m JOIN message_bodies b ON b.message_id=m.id WHERE m.source_message_id=?`, supportImportantID).Scan(&hasAttachments, &body))
		assert.False(t, hasAttachments)
		assert.NotEmpty(t, body)
	})
	t.Run("mixed failures", func(t *testing.T) {
		var logs bytes.Buffer
		opts := PstImportOptions{Logger: slog.New(slog.NewTextHandler(&logs, nil))}
		omissions := run(t, nil, errors.Join(errors.New("bad file"), pstreader.ErrAttachmentsOverLimit), opts, openIntegrationStore(t))
		assert.Contains(t, omissions[0], "couldn't read some attachments")
		assert.Contains(t, omissions[0], "over the size limit")
		assert.Contains(t, logs.String(), "bad file")
	})
}

func TestImportPst_FailedExistenceCheckKeepsThreads(t *testing.T) {
	keepPstEmails(t, pstDraft, pstRelease, pstTestRelease, pstImportant)
	require := require.New(t)
	st := openIntegrationStore(t)
	// The archived check fails once the whole chain is saved.
	chain, saved := threadPstChain(""), 0
	opts := PstImportOptions{Identifier: "support@hackingteam.com", IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
		err := chain(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log)
		switch sourceMsgID {
		case "pst-e892af7026d8-2097188", "pst-e892af7026d8-2097252", "pst-e892af7026d8-2097284":
			if saved++; saved == 3 {
				_, damageErr := st.DB().ExecContext(ctx, `ALTER TABLE message_raw RENAME TO message_raw_away`)
				require.NoError(damageErr)
			}
		}
		return err
	}}
	failed, err := importPstWithBatchSize(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts, 1)
	require.NoError(err)
	require.True(failed.HardErrors)
	require.Contains(failed.NotImported[len(failed.NotImported)-1], "couldn't check what's already archived")
	var conversations int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(DISTINCT conversation_id) FROM messages WHERE source_message_id IN ('pst-e892af7026d8-2097188', 'pst-e892af7026d8-2097252', 'pst-e892af7026d8-2097284')`).Scan(&conversations))
	require.Equal(1, conversations)
}

func TestImportPst_EmbeddedEmailDeduplicatesAcrossExports(t *testing.T) {
	keepPstEmails(t, pstDraft)
	assert := assert.New(t)
	require := require.New(t)
	st := openIntegrationStore(t)

	// Simulate an embedded email attachment built fresh on each export via BuildRFC5322,
	// containing both text+HTML and a nested attachment.
	prevRead := readPstAttachments
	t.Cleanup(func() { readPstAttachments = prevRead })
	readPstAttachments = func(*pstlib.Message, int64) ([]pstreader.AttachmentEntry, error) {
		raw, err := pstreader.BuildRFC5322(&pstreader.MessageEntry{
			Subject:     "Nested Report",
			SenderName:  "Alice",
			SenderEmail: "alice@example.com",
			MessageID:   "<nested-report@example.com>",
			BodyText:    "Plain report text.",
			BodyHTML:    "<p>HTML report text.</p>",
		}, []pstreader.AttachmentEntry{{
			Filename: "numbers.csv",
			MIMEType: "text/csv",
			Content:  []byte("a,b\n1,2\n"),
		}})
		if err != nil {
			return nil, err
		}
		return []pstreader.AttachmentEntry{{
			Filename: "Nested Report.eml",
			MIMEType: "message/rfc822",
			Content:  raw,
			Size:     int32(len(raw)), // #nosec G115 -- Small test payload.
		}}, nil
	}

	pstPath := filepath.Join(pstTestdataDir, "support.pst")
	export2 := filepath.Join(t.TempDir(), "support-copy.pst")
	data, err := os.ReadFile(pstPath)
	require.NoError(err)
	require.NoError(os.WriteFile(export2, data, 0600))

	opts := PstImportOptions{
		Identifier:     "owner@example.com",
		AttachmentsDir: t.TempDir(),
		NoResume:       true,
	}
	first, err := ImportPst(t.Context(), st, pstPath, opts)
	require.NoError(err)
	require.Equal(int64(1), first.MessagesAdded)

	second, err := ImportPst(t.Context(), st, export2, opts)
	require.NoError(err)
	assert.Zero(second.MessagesAdded, "matching export with embedded email attachment must deduplicate")
	assert.Equal(int64(1), second.MessagesSkipped)

	var msgCount, attCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&msgCount))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attCount))
	assert.Equal(1, msgCount)
	assert.Equal(1, attCount)
}

func TestPstAttachmentFailure_MixedEmbeddedReadAndLimit(t *testing.T) {
	mixedErr := errors.Join(
		errors.New("embedded message attachment 0: read attachment 0 (\"chart.ole\"): unsupported embedded OLE object"),
		pstreader.ErrAttachmentsOverLimit,
	)
	assert.Equal(t, "pst_attachments_mixed", pstAttachmentFailure(mixedErr))
	assert.Equal(t, "pst_attachments_too_large", pstAttachmentFailure(errors.Join(pstreader.ErrAttachmentsOverLimit)))
}
