package messageimport

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// batchLine is one import-messages line for source, with extra top-level
// members (such as attachments) appended verbatim.
func batchLine(source, externalID, body, extra string) string {
	return fmt.Sprintf(`{"source": {"identifier": %q, "account_email": "user@example.com"}, `+
		`"message": {"external_id": %q, "message_type": "chat_line", `+
		`"conversation": {"external_id": "room-1", "title": "Example room"}, `+
		`"sender": {"name": "Example Sender", "id": "sender-1"}, `+
		`"sent_at": "2026-11-07T10:00:00Z", "body_text": %q}%s}`, source, externalID, body, extra)
}

type skippedLine struct {
	line int
	err  error
}

func importLines(t *testing.T, st *store.Store, attachmentsDir string, lines ...string) (BatchResult, []skippedLine, error) {
	t.Helper()
	var skipped []skippedLine
	result, err := NewImporter(st, Hooks{}).ImportFile(t.Context(), strings.NewReader(strings.Join(lines, "\n")+"\n"), FileOptions{
		AttachmentsDir: attachmentsDir,
		Skipped:        func(line int, err error) { skipped = append(skipped, skippedLine{line, err}) },
	})
	return result, skipped, err
}

func countRows(t *testing.T, st *store.Store, query string, args ...any) int {
	t.Helper()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(query), args...).Scan(&count))
	return count
}

func TestImportFileGroupsSourcesAndSkipsUnchangedOnRerun(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	lines := []string{
		batchLine("chat-a", "a-1", "first line", ""),
		batchLine("chat-b", "b-1", "other source", ""),
		"",
		batchLine("chat-a", "a-2", "second line", ""),
	}

	var done []string
	result, err := NewImporter(st, Hooks{}).ImportFile(t.Context(), strings.NewReader(strings.Join(lines, "\n")), FileOptions{
		SourceDone: func(source MessageImportSource, r BatchResult) {
			done = append(done, fmt.Sprintf("%s:%d", source.Identifier, r.Created))
		},
	})
	require.NoError(err)
	assert.Equal(BatchResult{Created: 3}, result)
	assert.Equal([]string{"chat-a:2", "chat-b:1"}, done)
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM sources WHERE source_type = ?`, SourceType))
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM sync_runs WHERE status = ?`, store.SyncStatusCompleted),
		"one sync run per source")
	assert.Equal(2, countRows(t, st, `
		SELECT c.message_count FROM conversations c JOIN sources s ON s.id = c.source_id WHERE s.identifier = ?`, "chat-a"))
	assert.Equal(2, countRows(t, st, `
		SELECT messages_added FROM sync_runs r JOIN sources s ON s.id = r.source_id WHERE s.identifier = ?`, "chat-a"))

	result, skipped, err := importLines(t, st, "", lines...)
	require.NoError(err)
	assert.Empty(skipped)
	assert.Equal(BatchResult{Unchanged: 3}, result)

	lines[3] = batchLine("chat-a", "a-2", "second line, edited", "")
	result, _, err = importLines(t, st, "", lines...)
	require.NoError(err)
	assert.Equal(BatchResult{Updated: 1, Unchanged: 2}, result)
	assert.Equal(3, countRows(t, st, `SELECT COUNT(*) FROM messages`))
}

func TestImportFileStoresWhatTheAPIStores(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, Hooks{})
	_, err := importer.Import(t.Context(), validRequest(t))
	require.NoError(err)

	// The same request as one line: metadata numbers and trimming must
	// produce the evidence the API stored.
	var compact map[string]json.RawMessage
	require.NoError(json.Unmarshal([]byte(validRequestJSON), &compact))
	line, err := json.Marshal(compact)
	require.NoError(err)
	result, err := importer.ImportFile(t.Context(), strings.NewReader(string(line)), FileOptions{})
	require.NoError(err)
	assert.Equal(t, BatchResult{Unchanged: 1}, result)
}

func TestImportFileSkipsBadLinesAndImportsTheRest(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)

	result, skipped, err := importLines(t, st, "",
		batchLine("chat-a", "a-1", "good", ""),
		`{"source": `,
		batchLine("chat-a", "a-2", "unknown member", `, "extra": 1`),
		batchLine("", "a-3", "no source identifier", ""),
		strings.Replace(batchLine("chat-a", "a-4", "bad type", ""), "chat_line", "Chat-Line", 1),
		batchLine("chat-a", "a-5", "also good", ""),
	)
	require.NoError(err)
	assert.Equal(BatchResult{Created: 2, Invalid: 4}, result)
	require.Len(skipped, 4)
	assert.Equal([]int{2, 3, 4, 5}, []int{skipped[0].line, skipped[1].line, skipped[2].line, skipped[3].line})
	require.ErrorIs(skipped[0].err, ErrMalformedRequest)
	require.ErrorIs(skipped[1].err, ErrMalformedRequest)
	require.ErrorIs(skipped[2].err, ErrValidation)
	require.ErrorIs(skipped[3].err, ErrValidation)
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM messages`))
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM sync_runs WHERE status = ?`, store.SyncStatusCompleted))
}

func TestImportFileStoresAttachments(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	attachmentsDir := t.TempDir()
	files := t.TempDir()
	photo := filepath.Join(files, "photo.jpg")
	content := []byte("synthetic jpeg bytes")
	require.NoError(os.WriteFile(photo, content, 0o600))
	digest := sha256.Sum256(content)
	hash := hex.EncodeToString(digest[:])
	attachments := func(entries ...string) string {
		return `, "attachments": [` + strings.Join(entries, ", ") + `]`
	}
	photoEntry := fmt.Sprintf(`{"path": %q, "id": "F1"}`, photo)

	// The message is stored first without files; a later run adds them.
	_, _, err := importLines(t, st, attachmentsDir, batchLine("chat-a", "a-1", "see photo", ""))
	require.NoError(err)
	line := batchLine("chat-a", "a-1", "see photo", attachments(
		photoEntry, fmt.Sprintf(`{"path": %q}`, filepath.Join(files, "missing.pdf"))))
	result, skipped, err := importLines(t, st, attachmentsDir, line)
	require.NoError(err)
	assert.Equal(BatchResult{Unchanged: 1, AttachmentsStored: 1, AttachmentsSkipped: 1}, result)
	require.Len(skipped, 1)
	assert.Equal(1, skipped[0].line)
	require.ErrorIs(skipped[0].err, ErrAttachmentUnreadable)

	var filename, mimeType, mediaType, storagePath, contentHash string
	var attachmentCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT a.filename, a.mime_type, a.media_type, a.storage_path, a.content_hash, m.attachment_count
		FROM attachments a JOIN messages m ON m.id = a.message_id`).Scan(
		&filename, &mimeType, &mediaType, &storagePath, &contentHash, &attachmentCount))
	assert.Equal("photo.jpg", filename)
	assert.Equal("image/jpeg", mimeType)
	assert.Equal("image", mediaType)
	assert.Equal(hash, contentHash)
	assert.Equal(hash[:2]+"/"+hash, storagePath)
	assert.Equal(1, attachmentCount)
	stored, err := os.ReadFile(filepath.Join(attachmentsDir, filepath.FromSlash(storagePath)))
	require.NoError(err)
	assert.Equal(content, stored)

	// A rerun and an edited message keep the one attachment.
	_, _, err = importLines(t, st, attachmentsDir, batchLine("chat-a", "a-1", "see photo", attachments(photoEntry)))
	require.NoError(err)
	result, _, err = importLines(t, st, attachmentsDir, batchLine("chat-a", "a-1", "see photo, edited", ""))
	require.NoError(err)
	assert.Equal(BatchResult{Updated: 1}, result)
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM attachments`))
	assert.Equal(1, countRows(t, st, `SELECT attachment_count FROM messages`))

	// The same id with new bytes replaces the file; no id adds one.
	require.NoError(os.WriteFile(photo, []byte("replacement bytes"), 0o600))
	_, _, err = importLines(t, st, attachmentsDir, batchLine("chat-a", "a-1", "see photo, edited", attachments(photoEntry)))
	require.NoError(err)
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM attachments`))
	assert.Equal(0, countRows(t, st, `SELECT COUNT(*) FROM attachments WHERE content_hash = ?`, hash))
	note := filepath.Join(files, "note.txt")
	require.NoError(os.WriteFile(note, []byte("a note"), 0o600))
	_, _, err = importLines(t, st, attachmentsDir, batchLine("chat-a", "a-1", "see photo, edited",
		attachments(fmt.Sprintf(`{"path": %q, "filename": "renamed.bin", "mime_type": "Application/X-Example; v=1"}`, note))))
	require.NoError(err)
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM attachments`))
	assert.Equal(1, countRows(t, st, `
		SELECT COUNT(*) FROM attachments WHERE filename = ? AND mime_type = ? AND media_type = ?`,
		"renamed.bin", "application/x-example", "document"))
}

func TestAttachFileAddsToAnArchivedMessage(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	imported, err := NewImporter(st, Hooks{}).Import(t.Context(), validRequest(t))
	require.NoError(err)
	attachmentsDir := t.TempDir()
	path := filepath.Join(t.TempDir(), "clip.mp4")
	require.NoError(os.WriteFile(path, []byte("synthetic video"), 0o600))

	for range 2 {
		require.NoError(attachFile(t.Context(), st, attachmentsDir, imported.MessageID, Attachment{Path: path}))
	}
	assert.Equal(t, 1, countRows(t, st, `SELECT COUNT(*) FROM attachments WHERE message_id = ? AND media_type = ?`,
		imported.MessageID, "video"))

	err = attachFile(t.Context(), st, attachmentsDir, imported.MessageID, Attachment{Path: filepath.Dir(path)})
	require.ErrorIs(err, ErrAttachmentUnreadable)
	require.Error(attachFile(t.Context(), st, attachmentsDir, imported.MessageID+100, Attachment{Path: path}))
}

func TestImportFileWritesManyMessagesPerTransaction(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	// More than one transaction's worth. The last ID is repeated while its
	// first copy is still buffered, and an email-typed message keeps the
	// single-message path.
	lines := make([]string, 0, batchSize+4)
	for i := range batchSize + 2 {
		lines = append(lines, batchLine("chat-a", fmt.Sprintf("m-%d", i), fmt.Sprintf("line %d", i), ""))
	}
	repeated := fmt.Sprintf("m-%d", batchSize+1)
	lines = append(lines,
		batchLine("chat-a", repeated, "edited later in the file", ""),
		strings.Replace(batchLine("chat-a", "mail-1", "an email body", ""), `"chat_line"`, `"email"`, 1),
	)

	result, skipped, err := importLines(t, st, "", lines...)
	require.NoError(err)
	assert.Empty(skipped)
	assert.Equal(BatchResult{Created: batchSize + 3, Updated: 1}, result)
	assert.Equal(batchSize+3, countRows(t, st, `SELECT COUNT(*) FROM messages`))
	assert.Equal(1, countRows(t, st, `
		SELECT COUNT(*) FROM messages m JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_message_id = ? AND b.body_text = ?`, repeated, "edited later in the file"),
		"the later copy of a repeated ID wins")
	assert.Equal(batchSize+3, countRows(t, st, `SELECT message_count FROM conversations`))

	result, _, err = importLines(t, st, "", lines...)
	require.NoError(err)
	// The repeated ID is written twice again, as replaying both requests would.
	assert.Equal(BatchResult{Updated: 2, Unchanged: batchSize + 2}, result)
}

func TestImportFileKeepsFileOrderWhenSourceDetailsVary(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	renamed := func(line string) string {
		line = strings.Replace(line, `"account_email": "user@example.com"`,
			`"account_email": "second@example.com", "display_name": "Renamed chat"`, 1)
		return line
	}
	lines := []string{
		renamed(batchLine("chat-a", "a-1", "first version", "")),
		batchLine("chat-a", "a-2", "another line", ""),
		batchLine("chat-a", "a-1", "second version", ""),
	}

	result, skipped, err := importLines(t, st, "", lines...)
	require.NoError(err)
	assert.Empty(skipped)
	assert.Equal(BatchResult{Created: 2, Updated: 1}, result)
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM sources WHERE source_type = ?`, SourceType))
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM sync_runs`), "one sync run for the source")
	assert.Equal(1, countRows(t, st, `
		SELECT COUNT(*) FROM messages m JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_message_id = ? AND b.body_text = ?`, "a-1", "second version"),
		"the later line in the file wins")
	assert.Equal(2, countRows(t, st, `
		SELECT COUNT(*) FROM account_identities WHERE address IN (?, ?)`, "user@example.com", "second@example.com"),
		"both account addresses are confirmed")
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM sources WHERE display_name = ?`, "Renamed chat"))
}

func TestImportFileSkipsAnAttachmentWithoutAPath(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)

	result, skipped, err := importLines(t, st, t.TempDir(),
		batchLine("chat-a", "a-1", "kept", ""),
		batchLine("chat-a", "a-2", "has a broken attachment", `, "attachments": [{"path": " "}]`),
		batchLine("chat-b", "b-1", "a later source still imports", ""),
	)
	require.NoError(err)
	assert.Equal(BatchResult{Created: 2, Invalid: 1}, result)
	require.Len(skipped, 1)
	assert.Equal(2, skipped[0].line)
	require.ErrorIs(skipped[0].err, ErrValidation)
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM messages`))
}

func TestImportFileCountsStoredMessagesWhenAnAttachmentFails(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	photo := filepath.Join(t.TempDir(), "photo.jpg")
	require.NoError(os.WriteFile(photo, []byte("synthetic jpeg bytes"), 0o600))

	// No attachment store: storing the file fails after its batch committed.
	result, _, err := importLines(t, st, "",
		batchLine("chat-a", "a-1", "with a file", fmt.Sprintf(`, "attachments": [{"path": %q}]`, photo)),
		batchLine("chat-a", "a-2", "same batch", ""),
	)
	require.ErrorContains(err, "attachment store directory")
	assert.Equal(2, result.Created, "messages stored before the failure are counted")
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM messages`))
	assert.Equal(2, countRows(t, st, `SELECT messages_added FROM sync_runs`))
}

func TestImportFileSkipsALineTooLongToRead(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	huge := batchLine("chat-a", "a-2", strings.Repeat("x", int(MaxRequestBytes)), "")

	result, skipped, err := importLines(t, st, "",
		batchLine("chat-a", "a-1", "before the long line", ""),
		huge,
		batchLine("chat-a", "a-3", "after the long line", ""),
	)
	require.NoError(err)
	assert.Equal(BatchResult{Created: 2, Invalid: 1}, result)
	require.Len(skipped, 1)
	assert.Equal(2, skipped[0].line)
	require.ErrorIs(skipped[0].err, ErrValidation)
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM messages`))
}

func TestImportFileSkipsAttachmentTextTheArchiveCannotStore(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	photo := filepath.Join(t.TempDir(), "photo.jpg")
	require.NoError(os.WriteFile(photo, []byte("synthetic jpeg bytes"), 0o600))

	result, skipped, err := importLines(t, st, t.TempDir(),
		batchLine("chat-a", "a-1", "bad attachment name",
			fmt.Sprintf(`, "attachments": [{"path": %q, "filename": "bad\u0000name.jpg"}]`, photo)),
		batchLine("chat-a", "a-2", "still imported", ""),
	)
	require.NoError(err)
	assert.Equal(BatchResult{Created: 1, Invalid: 1}, result)
	require.Len(skipped, 1)
	assert.Equal(1, skipped[0].line)
	require.ErrorIs(skipped[0].err, ErrValidation)
	assert.Zero(countRows(t, st, `SELECT COUNT(*) FROM attachments`))
}
