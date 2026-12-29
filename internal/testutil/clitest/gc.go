package clitest

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// SeedGCCommandArchive creates source-deleted, active and dedup-hidden messages.
func SeedGCCommandArchive(t *testing.T) (deletedID, activeID, dedupID int64, cfg *config.Config) {
	t.Helper()
	require := require.New(t)
	dataDir := t.TempDir()
	cfg = &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
	}

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	source, err := st.GetOrCreateSource("gmail", "gc@example.test")
	require.NoError(err, "GetOrCreateSource")
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "gc-thread", "GC")
	require.NoError(err, "EnsureConversation")
	insert := func(sourceMessageID string) int64 {
		id, insertErr := st.UpsertMessage(&store.Message{
			ConversationID:  conversationID,
			SourceID:        source.ID,
			SourceMessageID: sourceMessageID,
			MessageType:     store.MessageTypeEmail,
		})
		require.NoError(insertErr, "UpsertMessage %s", sourceMessageID)
		return id
	}
	deletedID = insert("gc-command-deleted")
	activeID = insert("gc-command-active")
	dedupID = insert("gc-command-dedup")
	require.NoError(st.MarkMessageDeleted(source.ID, "gc-command-deleted"),
		"MarkMessageDeleted")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE messages
		SET deleted_at = CURRENT_TIMESTAMP, delete_batch_id = 'gc-command-batch'
		WHERE id = ?
	`), dedupID)
	require.NoError(err, "mark dedup-only row")
	require.NoError(st.UpsertMessageBody(deletedID,
		sql.NullString{String: strings.Repeat("deleted payload ", 100_000), Valid: true},
		sql.NullString{}), "store deleted payload")
	require.NoError(st.Close(), "close seed store")
	return deletedID, activeID, dedupID, cfg
}

// SeedGCLooseBlob writes a loose content-addressed blob file and attaches it
// to messageID, returning the blob's filesystem path.
func SeedGCLooseBlob(t *testing.T, cfg *config.Config, messageID int64, hash string) string {
	t.Helper()
	SeedGCAttachmentRow(t, cfg, messageID, hash)
	fullPath := filepath.Join(
		cfg.AttachmentsDir(), hash[:2], hash,
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755), "create blob dir")
	require.NoError(t, os.WriteFile(fullPath, []byte("gc blob "+hash), 0o600),
		"write loose blob")
	return fullPath
}

// SeedGCAttachmentRow adds a reference to a loose blob.
func SeedGCAttachmentRow(t *testing.T, cfg *config.Config, messageID int64, hash string) {
	t.Helper()
	st, err := store.OpenForTest(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err, "open store for attachment seed")
	defer func() { _ = st.Close() }()
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO attachments (message_id, filename, content_hash, storage_path)
		VALUES (?, ?, ?, ?)
	`), messageID, "blob.bin", hash, hash[:2]+"/"+hash)
	require.NoError(t, err, "insert attachment row")
}

// GCMessageExists checks the live archive or a backup for a message.
func GCMessageExists(t *testing.T, dbPath string, messageID int64) bool {
	t.Helper()
	st, err := store.OpenForTest(t.Context(), dbPath)
	require.NoError(t, err, "open GC archive")
	defer func() { _ = st.Close() }()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE id = ?`), messageID).Scan(&count),
		"count GC message")
	return count == 1
}
