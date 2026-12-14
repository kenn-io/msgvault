package store_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func subsetAttachmentHash(seed string) string {
	digest := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(digest[:])
}

func writeSubsetAttachment(t *testing.T, attachmentsDir, hash string) {
	t.Helper()
	path := filepath.Join(attachmentsDir, hash[:2], hash)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("synthetic attachment "+hash), 0o600))
}

func TestCopySubsetReportsOmittedAttachmentFiles(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	sourceDir := t.TempDir()
	sourcePath := filepath.Join(sourceDir, "msgvault.db")
	source := testutil.NewSQLiteTestStoreAt(t, sourcePath)
	account, err := source.GetOrCreateSource("gmail", "subset@example.test")
	require.NoError(err)
	conversation, err := source.EnsureConversation(
		ctx, account.ID, "subset-thread", "Subset thread")
	require.NoError(err)
	selected, err := source.UpsertMessage(&store.Message{
		ConversationID:  conversation,
		SourceID:        account.ID,
		SourceMessageID: "selected",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)
	unselected, err := source.UpsertMessage(&store.Message{
		ConversationID:  conversation,
		SourceID:        account.ID,
		SourceMessageID: "unselected",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)

	hashA := subsetAttachmentHash("selected-a")
	hashB := subsetAttachmentHash("selected-b")
	hashC := subsetAttachmentHash("selected-c")
	hashUnselected := subsetAttachmentHash("unselected")
	for _, hash := range []string{hashA, hashB, hashC, hashUnselected} {
		writeSubsetAttachment(t, filepath.Join(sourceDir, "attachments"), hash)
	}
	for _, attachment := range []struct {
		messageID int64
		filename  string
		hash      string
	}{
		{selected, "a.bin", hashA},
		{selected, "b.bin", hashB},
		{selected, "c.bin", hashC},
		{unselected, "unselected.bin", hashUnselected},
	} {
		require.NoError(source.UpsertAttachment(
			ctx, attachment.messageID, attachment.filename, "application/octet-stream",
			attachment.hash[:2]+"/"+attachment.hash, attachment.hash, 24))
	}
	// A thumbnail may reference the same physical file as another selected
	// row. The omitted-file count must report that hash only once.
	_, err = source.DB().ExecContext(ctx, source.Rebind(`UPDATE attachments
		SET thumbnail_hash = ?, thumbnail_path = ?
		WHERE message_id = ? AND filename = 'b.bin'`), hashA, hashA[:2]+"/"+hashA, selected)
	require.NoError(err)
	// These rows have local-looking metadata but no archived bytes, so they
	// are not part of the omitted-file count.
	require.NoError(source.UpsertAttachment(
		ctx, selected, "legacy.bin", "application/octet-stream", "legacy/legacy.bin", "", 12))
	require.NoError(source.UpsertAttachment(
		ctx, selected, "remote.bin", "application/octet-stream",
		"https://files.example.test/remote.bin", subsetAttachmentHash("remote"), 12))
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	result, err := store.CopySubset(ctx, sourcePath, destinationDir, 1, false)
	require.NoError(err)
	assert.Equal(int64(3), result.OmittedAttachmentFiles)

	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	rows, err := destination.DB().QueryContext(ctx, destination.Rebind(`
		SELECT id, filename, content_hash FROM attachments
		WHERE message_id = ? AND content_hash IS NOT NULL
		  AND storage_path NOT LIKE 'http://%'
		  AND storage_path NOT LIKE 'https://%'
		ORDER BY id`), selected)
	require.NoError(err)
	var attachments []query.AttachmentInfo
	for rows.Next() {
		var attachment query.AttachmentInfo
		require.NoError(rows.Scan(&attachment.ID, &attachment.Filename, &attachment.ContentHash))
		attachments = append(attachments, attachment)
	}
	require.NoError(rows.Close())
	require.NoError(rows.Err())
	require.Len(attachments, 3)

	exported := export.AttachmentsToDir(
		t.TempDir(), filepath.Join(destinationDir, "attachments"), attachments)
	assert.Empty(exported.Files)
	assert.Len(exported.Errors, 3)
	for _, message := range exported.Errors {
		assert.Contains(message, "attachment file not found")
	}
	_, err = os.Stat(filepath.Join(destinationDir, "attachments"))
	assert.ErrorIs(err, os.ErrNotExist)
}
