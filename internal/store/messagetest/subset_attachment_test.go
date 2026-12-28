package messagetest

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

func writeSubsetAttachment(t *testing.T, attachmentsDir, content string) string {
	t.Helper()
	hash := subsetAttachmentHash(content)
	path := filepath.Join(attachmentsDir, hash[:2], hash)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return hash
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

	attachmentsDir := filepath.Join(sourceDir, "attachments")
	hashA := writeSubsetAttachment(t, attachmentsDir, "selected-a")
	hashB := writeSubsetAttachment(t, attachmentsDir, "selected-b")
	hashThumb := writeSubsetAttachment(t, attachmentsDir, "thumbnail")
	hashAlias := writeSubsetAttachment(t, attachmentsDir, "legacy-alias")
	hashUnselected := writeSubsetAttachment(t, attachmentsDir, "unselected")
	for _, attachment := range []struct {
		messageID int64
		filename  string
		hash      string
		size      int
	}{
		{selected, "a.bin", hashA, len("selected-a")},
		{selected, "b.bin", hashB, len("selected-b")},
		{unselected, "unselected.bin", hashUnselected, len("unselected")},
	} {
		require.NoError(source.UpsertAttachment(
			ctx, attachment.messageID, attachment.filename, "application/octet-stream",
			attachment.hash[:2]+"/"+attachment.hash, attachment.hash, attachment.size))
	}
	// One thumbnail names its own file; the other reuses a content file.
	_, err = source.DB().ExecContext(ctx, source.Rebind(`UPDATE attachments
		SET thumbnail_hash = ?, thumbnail_path = ?
		WHERE message_id = ? AND filename = 'a.bin'`), hashThumb, hashThumb[:2]+"/"+hashThumb, selected)
	require.NoError(err)
	_, err = source.DB().ExecContext(ctx, source.Rebind(`UPDATE attachments
		SET thumbnail_hash = ?, thumbnail_path = ?
		WHERE message_id = ? AND filename = 'b.bin'`), hashA, hashA[:2]+"/"+hashA, selected)
	require.NoError(err)
	// Older releases could store a CAS alias without a hash. The copied row
	// must be normalized before the omitted files are counted.
	for _, name := range []string{"trg_attachments_archived_bytes_hash_insert", "trg_attachments_archived_bytes_hash_update"} {
		_, err = source.DB().ExecContext(ctx, `DROP TRIGGER `+name)
		require.NoError(err)
	}
	_, err = source.DB().ExecContext(ctx, source.Rebind(`
		INSERT INTO attachments (message_id, filename, size, storage_path, attachment_state, source_attachment_id)
		VALUES (?, 'alias.bin', ?, ?, 'stored', 'slack:F1'),
		       (?, 'remote.bin', 0, 'https://files.example.test/remote.bin', 'pending', NULL)`),
		selected, len("legacy-alias"), hashAlias[:2]+"/"+hashAlias, selected)
	require.NoError(err)
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	result, err := store.CopySubset(ctx, sourcePath, destinationDir, 1, false)
	require.NoError(err)
	assert.Equal(int64(4), result.OmittedAttachmentFiles,
		"count the thumbnail and normalized legacy alias, deduplicating reused files")

	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	rows, err := destination.DB().QueryContext(ctx, destination.Rebind(`
		SELECT id, filename, content_hash FROM attachments
		WHERE message_id = ? AND `+store.ContentBearingAttachmentPredicate+`
		ORDER BY id`), selected)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	var attachments []query.AttachmentInfo
	for rows.Next() {
		var attachment query.AttachmentInfo
		require.NoError(rows.Scan(&attachment.ID, &attachment.Filename, &attachment.ContentHash))
		attachments = append(attachments, attachment)
	}
	require.NoError(rows.Err())
	require.Len(attachments, 3)

	sourceExport := export.AttachmentsToDir(t.TempDir(), attachmentsDir, attachments)
	require.Len(sourceExport.Files, 3)
	require.Empty(sourceExport.Errors)

	exported := export.AttachmentsToDir(
		t.TempDir(), filepath.Join(destinationDir, "attachments"), attachments)
	assert.Empty(exported.Files)
	assert.Len(exported.Errors, 3)
}
