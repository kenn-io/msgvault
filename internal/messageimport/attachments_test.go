package messageimport

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// importLinesFrom imports lines whose attachments are read from root.
func importLinesFrom(t *testing.T, st *store.Store, attachmentsDir, root string, lines ...string) (BatchResult, []skippedLine, error) {
	t.Helper()
	var skipped []skippedLine
	result, err := NewImporter(st, Hooks{}).ImportFile(t.Context(), strings.NewReader(strings.Join(lines, "\n")+"\n"), FileOptions{
		AttachmentsDir:  attachmentsDir,
		AttachmentsRoot: root,
		Skipped:         func(line int, err error) { skipped = append(skipped, skippedLine{line, err}) },
	})
	return result, skipped, err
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
	_, _, err := importLinesFrom(t, st, attachmentsDir, files, batchLine("chat-a", "a-1", "see photo", ""))
	require.NoError(err)
	line := batchLine("chat-a", "a-1", "see photo", attachments(
		photoEntry, fmt.Sprintf(`{"path": %q}`, filepath.Join(files, "missing.pdf"))))
	result, skipped, err := importLinesFrom(t, st, attachmentsDir, files, line)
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
	result, _, err = importLinesFrom(t, st, attachmentsDir, files, batchLine("chat-a", "a-1", "see photo", attachments(photoEntry)))
	require.NoError(err)
	assert.Equal(BatchResult{Unchanged: 1}, result, "a file already recorded is not stored again")
	result, _, err = importLinesFrom(t, st, attachmentsDir, files, batchLine("chat-a", "a-1", "see photo, edited", ""))
	require.NoError(err)
	assert.Equal(BatchResult{Updated: 1}, result)
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM attachments`))
	assert.Equal(1, countRows(t, st, `SELECT attachment_count FROM messages`))

	// The same id with new bytes replaces the file; no id adds one.
	require.NoError(os.WriteFile(photo, []byte("replacement bytes"), 0o600))
	_, _, err = importLinesFrom(t, st, attachmentsDir, files, batchLine("chat-a", "a-1", "see photo, edited", attachments(photoEntry)))
	require.NoError(err)
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM attachments`))
	assert.Equal(0, countRows(t, st, `SELECT COUNT(*) FROM attachments WHERE content_hash = ?`, hash))
	note := filepath.Join(files, "note.txt")
	require.NoError(os.WriteFile(note, []byte("a note"), 0o600))
	_, _, err = importLinesFrom(t, st, attachmentsDir, files, batchLine("chat-a", "a-1", "see photo, edited",
		attachments(fmt.Sprintf(`{"path": %q, "filename": "renamed.bin", "mime_type": "Application/X-Example; v=1"}`, note))))
	require.NoError(err)
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM attachments`))
	assert.Equal(1, countRows(t, st, `
		SELECT COUNT(*) FROM attachments WHERE filename = ? AND mime_type = ? AND media_type = ?`,
		"renamed.bin", "application/x-example", "document"))
}

func TestImportFileSkipsAnAttachmentWithoutAPath(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)

	// A real root, so only the blank path can make the line invalid.
	result, skipped, err := importLinesFrom(t, st, t.TempDir(), t.TempDir(),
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
	result, _, err := importLinesFrom(t, st, "", filepath.Dir(photo),
		batchLine("chat-a", "a-1", "with a file", fmt.Sprintf(`, "attachments": [{"path": %q}]`, photo)),
		batchLine("chat-a", "a-2", "same batch", ""),
	)
	require.ErrorContains(err, "attachment store directory")
	assert.Equal(2, result.Created, "messages stored before the failure are counted")
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM messages`))
	assert.Equal(2, countRows(t, st, `SELECT messages_added FROM sync_runs`))
}

func TestImportFileSkipsAttachmentTextTheArchiveCannotStore(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	photo := filepath.Join(t.TempDir(), "photo.jpg")
	require.NoError(os.WriteFile(photo, []byte("synthetic jpeg bytes"), 0o600))

	result, skipped, err := importLinesFrom(t, st, t.TempDir(), filepath.Dir(photo),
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

func TestImportFileReadsAttachmentsOnlyFromTheRoot(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	attachmentsDir := t.TempDir()
	root := t.TempDir()
	require.NoError(os.MkdirAll(filepath.Join(root, "files"), 0o700))
	photo := filepath.Join(root, "files", "photo.jpg")
	require.NoError(os.WriteFile(photo, []byte("synthetic jpeg bytes"), 0o600))
	// A file the import must never copy, beside the root and behind a
	// symlink inside it.
	secret := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(os.WriteFile(secret, []byte("synthetic secret"), 0o600))
	require.NoError(os.Symlink(secret, filepath.Join(root, "files", "link.toml")))
	entry := func(path, id string) string {
		return fmt.Sprintf(`, "attachments": [{"path": %q, "id": %q}]`, path, id)
	}
	outsideRelative, err := filepath.Rel(root, secret)
	require.NoError(err)

	result, skipped, err := importLinesFrom(t, st, attachmentsDir, root,
		batchLine("chat-a", "a-1", "relative path", entry("files/photo.jpg", "one")),
		batchLine("chat-a", "a-2", "absolute path inside the root", entry(photo, "two")),
		batchLine("chat-a", "a-3", "relative path that climbs out", entry(outsideRelative, "three")),
		batchLine("chat-a", "a-4", "absolute path outside the root", entry(secret, "four")),
		batchLine("chat-a", "a-5", "symlink that leads outside", entry("files/link.toml", "five")),
	)
	require.NoError(err)
	assert.Equal(BatchResult{Created: 3, Invalid: 2, AttachmentsStored: 2, AttachmentsSkipped: 1}, result)
	require.Len(skipped, 3)
	assert.Equal([]int{3, 4, 5}, []int{skipped[0].line, skipped[1].line, skipped[2].line})
	require.ErrorIs(skipped[0].err, ErrValidation)
	require.ErrorIs(skipped[1].err, ErrValidation)
	require.ErrorIs(skipped[2].err, ErrAttachmentUnreadable)
	assert.Equal(3, countRows(t, st, `SELECT COUNT(*) FROM messages`), "the symlink's message is stored without its file")
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM attachments`))
	assert.Equal(1, countRows(t, st, `SELECT COUNT(DISTINCT content_hash) FROM attachments`), "only the photo was copied")

	// Without a root no file can be read.
	result, skipped, err = importLinesFrom(t, st, attachmentsDir, "",
		batchLine("chat-a", "a-6", "no root given", entry(photo, "six")))
	require.NoError(err)
	assert.Equal(BatchResult{Invalid: 1}, result)
	require.Len(skipped, 1)
	require.ErrorIs(skipped[0].err, ErrValidation)
}

func TestImportFileSkipsAnAttachmentIDTooLongToIndex(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	files := t.TempDir()
	require.NoError(os.WriteFile(filepath.Join(files, "photo.jpg"), []byte("synthetic jpeg bytes"), 0o600))

	result, skipped, err := importLinesFrom(t, st, t.TempDir(), files,
		batchLine("chat-a", "a-1", "id too long", fmt.Sprintf(
			`, "attachments": [{"path": "photo.jpg", "id": %q}]`, strings.Repeat("x", maxExternalIDChars+1))),
		batchLine("chat-a", "a-2", "the next line still imports", `, "attachments": [{"path": "photo.jpg", "id": "F1"}]`),
	)
	require.NoError(err)
	assert.Equal(BatchResult{Created: 1, Invalid: 1, AttachmentsStored: 1}, result)
	require.Len(skipped, 1)
	assert.Equal(1, skipped[0].line)
	require.ErrorIs(skipped[0].err, ErrValidation)
}

func TestStoreSourceTellsAnUnreadableFileFromAFailedStore(t *testing.T) {
	require := require.New(t)
	readErr := errors.New("synthetic read failure")

	_, err := storeSource(t.Context(), t.TempDir(), iotest.ErrReader(readErr), "photo.jpg")
	require.ErrorIs(err, ErrAttachmentUnreadable, "a read failure skips the file")
	require.ErrorIs(err, readErr)

	// No store directory: the copy cannot be written, which stops the import.
	_, err = storeSource(t.Context(), "", strings.NewReader("bytes"), "photo.jpg")
	require.Error(err)
	require.NotErrorIs(err, ErrAttachmentUnreadable)
}
