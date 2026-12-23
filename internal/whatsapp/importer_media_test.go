package whatsapp

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestHandleMediaFile(t *testing.T) {
	content := []byte("whatsapp media bytes")
	sum := sha256.Sum256(content)
	wantHash := hex.EncodeToString(sum[:])

	newOpts := func(t *testing.T) ImportOptions {
		t.Helper()
		mediaDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(mediaDir, "photo.jpg"), content, 0o600))
		return ImportOptions{MediaDir: mediaDir, AttachmentsDir: t.TempDir()}
	}
	media := func(rel string) waMedia {
		return waMedia{FilePath: sql.NullString{String: rel, Valid: true}}
	}
	imp := &Importer{}

	t.Run("stores media at canonical content-addressed path", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		opts := newOpts(t)
		rel, hash, size := imp.handleMediaFile(t.Context(), media("photo.jpg"), opts)
		// Storage paths are slash-separated on every platform.
		assert.Equal(wantHash[:2]+"/"+wantHash, rel)
		assert.Equal(wantHash, hash)
		assert.Equal(int64(len(content)), size)

		got, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, wantHash[:2], wantHash))
		require.NoError(err)
		assert.Equal(content, got)
	})

	t.Run("returns empty for missing media file", func(t *testing.T) {
		opts := newOpts(t)
		rel, hash, size := imp.handleMediaFile(t.Context(), media("nope.jpg"), opts)
		assert.Empty(t, rel)
		assert.Empty(t, hash)
		assert.Zero(t, size)
	})

	t.Run("returns empty for oversized media file", func(t *testing.T) {
		opts := newOpts(t)
		opts.MaxMediaFileSize = 4
		rel, hash, size := imp.handleMediaFile(t.Context(), media("photo.jpg"), opts)
		assert.Empty(t, rel)
		assert.Empty(t, hash)
		assert.Zero(t, size)
	})
}

func createStoredMediaFixture(t *testing.T) (string, ImportOptions) {
	t.Helper()
	require := require.New(t)

	mediaDir := t.TempDir()
	attachmentsDir := t.TempDir()
	require.NoError(os.WriteFile(filepath.Join(mediaDir, "report.pdf"), []byte("document bytes"), 0o600))
	require.NoError(os.WriteFile(filepath.Join(mediaDir, "sticker.webp"), []byte("sticker bytes"), 0o600))

	waDBPath := filepath.Join(t.TempDir(), "msgstore.db")
	waDB, err := sql.Open("sqlite3", waDBPath)
	require.NoError(err)
	_, err = waDB.ExecContext(t.Context(), `
		PRAGMA journal_mode=WAL;
		CREATE TABLE jid (
			_id INTEGER PRIMARY KEY, user TEXT, server TEXT, raw_string TEXT
		);
		CREATE TABLE chat (
			_id INTEGER PRIMARY KEY, jid_row_id INTEGER UNIQUE, hidden INTEGER,
			subject TEXT, sort_timestamp INTEGER
		);
		CREATE TABLE message (
			_id INTEGER PRIMARY KEY, chat_row_id INTEGER, from_me INTEGER,
			key_id TEXT, sender_jid_row_id INTEGER, timestamp INTEGER,
			message_type INTEGER, text_data TEXT, status INTEGER, starred INTEGER
		);
		CREATE TABLE message_media (
			message_row_id INTEGER PRIMARY KEY, mime_type TEXT, file_size INTEGER,
			file_path TEXT, width INTEGER, height INTEGER, media_duration INTEGER
		);
		INSERT INTO jid VALUES
			(1, '15555550101', 's.whatsapp.net', '15555550101@s.whatsapp.net');
		INSERT INTO chat VALUES (10, 1, 0, NULL, 2000);
		INSERT INTO message VALUES
			(100, 10, 1, 'document-message', NULL, 1000, 9, 'Signed lease', 0, 0),
			(101, 10, 1, 'sticker-message', NULL, 2000, 20, NULL, 0, 0),
			(103, 10, 1, 'missing-media', NULL, 4000, 1, 'Receipt', 0, 0);
		INSERT INTO message_media VALUES
			(100, 'application/pdf', 0, 'report.pdf', NULL, NULL, NULL),
			(101, 'image/webp', 999, 'sticker.webp', NULL, NULL, NULL);
	`)
	require.NoError(err)
	require.NoError(waDB.Close())

	return waDBPath, ImportOptions{
		Phone: "+15555550100", MediaDir: mediaDir, AttachmentsDir: attachmentsDir,
	}
}

func TestImportCountsAttachmentAfterMetadataFailure(t *testing.T) {
	waDBPath, opts := createStoredMediaFixture(t)
	st := testutil.NewSQLiteTestStore(t)
	_, err := st.DB().ExecContext(t.Context(), `
		CREATE TRIGGER reject_document_metadata BEFORE UPDATE OF width ON attachments
		WHEN OLD.filename = 'report.pdf'
		BEGIN SELECT RAISE(ABORT, 'metadata rejected'); END;`)
	require.NoError(t, err)

	progress := &importProgressRecorder{}
	summary, err := NewImporter(st, progress).Import(t.Context(), waDBPath, opts)
	require.NoError(t, err)
	assert.EqualValues(t, 1, summary.Errors)
	require.Len(t, progress.errors, 1)
	assert.Contains(t, progress.errors[0], "document-message")
	assert.Contains(t, progress.errors[0], "metadata rejected")

	var marked bool
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `
		SELECT has_attachments, attachment_count FROM messages
		WHERE source_message_id = 'document-message'`).Scan(&marked, &count))
	assert.True(t, marked)
	assert.Equal(t, 1, count)
}

func TestImportClassifiesStoredMediaAttachments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	waDBPath, opts := createStoredMediaFixture(t)
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	summary, err := imp.Import(t.Context(), waDBPath, opts)
	require.NoError(err)
	var documentID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT id FROM messages WHERE source_message_id = 'document-message'`).Scan(&documentID))
	body, err := st.GetMessageBodyText(t.Context(), documentID)
	require.NoError(err)
	assert.Equal("Signed lease", body)

	assert.Equal(int64(2), summary.AttachmentsFound)
	assert.Equal(int64(2), summary.MediaCopied)

	rows, err := st.DB().QueryContext(t.Context(), `
		SELECT a.filename, a.media_type, a.attachment_role, a.role_source, a.size,
		       COALESCE(a.source_part_key, '')
		FROM attachments a
		ORDER BY a.filename`)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()

	type attachmentRole struct {
		filename, mediaType, role, roleSource, sourcePartKey string
		size                                                 int64
	}
	var got []attachmentRole
	for rows.Next() {
		var item attachmentRole
		require.NoError(rows.Scan(&item.filename, &item.mediaType, &item.role, &item.roleSource, &item.size, &item.sourcePartKey))
		got = append(got, item)
	}
	require.NoError(rows.Err())
	require.Len(got, 2)
	assert.Equal(attachmentRole{
		filename: "report.pdf", mediaType: "document", role: string(store.AttachmentRoleStandalone),
		roleSource:    string(store.AttachmentRoleSourceImporterSemantics),
		sourcePartKey: "whatsapp:media",
		size:          int64(len("document bytes")),
	}, got[0])
	assert.Equal(attachmentRole{
		filename: "sticker.webp", mediaType: "sticker", role: string(store.AttachmentRoleSticker),
		roleSource:    string(store.AttachmentRoleSourceProviderExplicit),
		sourcePartKey: "whatsapp:media",
		size:          int64(len("sticker bytes")),
	}, got[1])

	// Older imports left stored stickers unlabelled.
	_, err = st.DB().ExecContext(t.Context(), `
		UPDATE attachments SET media_type = ''
		WHERE filename = 'sticker.webp'`)
	require.NoError(err)
	// Older imports counted images even when no file was stored.
	_, err = st.DB().ExecContext(t.Context(), `
		UPDATE messages SET has_attachments = TRUE, attachment_count = 1
		WHERE source_message_id = 'missing-media'`)
	require.NoError(err)
	_, err = imp.Import(t.Context(), waDBPath, ImportOptions{Phone: "+15555550100"})
	require.NoError(err)
	var mediaType string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT media_type FROM attachments WHERE filename = 'sticker.webp'`).Scan(&mediaType))
	assert.Equal("sticker", mediaType)
	var hasAttachments bool
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT has_attachments, attachment_count FROM messages
		WHERE source_message_id = 'missing-media'`).Scan(&hasAttachments, &count))
	assert.False(hasAttachments)
	assert.Zero(count)
}
