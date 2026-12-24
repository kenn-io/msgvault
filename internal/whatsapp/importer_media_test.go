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
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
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
			file_path TEXT, width INTEGER, height INTEGER, media_duration INTEGER, media_caption TEXT
		);
		INSERT INTO jid VALUES
			(1, '15555550101', 's.whatsapp.net', '15555550101@s.whatsapp.net');
		INSERT INTO chat VALUES (10, 1, 0, NULL, 2000);
		INSERT INTO message VALUES
			(100, 10, 1, 'document-message', NULL, 1000, 9, NULL, 0, 0),
			(101, 10, 1, 'sticker-message', NULL, 2000, 20, NULL, 0, 0),
			(103, 10, 1, 'missing-media', NULL, 4000, 1, 'Receipt', 0, 0);
		INSERT INTO message_media VALUES
			(100, 'application/pdf', 0, 'report.pdf', NULL, NULL, NULL, 'Signed lease'),
			(101, 'image/webp', 999, 'sticker.webp', 64, 48, NULL, NULL);
	`)
	require.NoError(err)
	require.NoError(waDB.Close())

	return waDBPath, ImportOptions{
		Phone: "+15555550100", MediaDir: mediaDir, AttachmentsDir: attachmentsDir,
	}
}

func TestImportRollsBackAttachmentAfterCountFailure(t *testing.T) {
	waDBPath, opts := createStoredMediaFixture(t)
	st := testutil.NewSQLiteTestStore(t)
	_, err := st.DB().ExecContext(t.Context(), `
		CREATE TRIGGER reject_document_count BEFORE UPDATE OF attachment_count ON messages
		WHEN OLD.source_message_id = 'document-message' AND NEW.attachment_count > 0
		BEGIN SELECT RAISE(ABORT, 'count rejected'); END;`)
	require.NoError(t, err)

	progress := &importProgressRecorder{}
	summary, err := NewImporter(st, progress).Import(t.Context(), waDBPath, opts)
	require.NoError(t, err)
	assert.EqualValues(t, 1, summary.Errors)
	require.Len(t, progress.errors, 1)
	assert.Contains(t, progress.errors[0], "document-message")
	assert.Contains(t, progress.errors[0], "count rejected")

	var marked bool
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `
		SELECT has_attachments, attachment_count FROM messages
		WHERE source_message_id = 'document-message'`).Scan(&marked, &count))
	assert.False(t, marked)
	assert.Zero(t, count)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM attachments WHERE filename = 'report.pdf'").Scan(&count))
	assert.Zero(t, count)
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

func TestImportMediaSearchAfterReimport(t *testing.T) {
	ctx := t.Context()
	path, opts := createStoredMediaFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(opts.MediaDir, "map.jpg"), []byte("map"), 0o600))
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		INSERT INTO message VALUES
			(104, 10, 1, 'location', NULL, 5000, 5, NULL, 0, 0),
			(105, 10, 1, 'missing-document', NULL, 6000, 9, NULL, 0, 0),
			(106, 10, 1, 'contact', NULL, 7000, 4, NULL, 0, 0);
		INSERT INTO message_media (message_row_id, file_path) VALUES (104, 'map.jpg'), (105, 'missing.pdf');`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, nil)
	check := func() {
		t.Helper()
		summary, err := imp.Import(ctx, path, opts)
		require.NoError(t, err)
		require.Zero(t, summary.Errors)
		has := true
		results, err := query.NewSQLiteEngine(st.DB()).Search(ctx, &search.Query{HasAttachment: &has}, 10, 0)
		require.NoError(t, err)
		var ids []string
		for _, result := range results {
			ids = append(ids, result.SourceMessageID)
		}
		assert.ElementsMatch(t, []string{"location", "document-message", "sticker-message"}, ids)
	}
	check()
	_, err = st.DB().ExecContext(ctx, `
		UPDATE attachments SET media_type = 'voice_note' WHERE filename = 'map.jpg';
		UPDATE messages SET has_attachments = TRUE, attachment_count = 1 WHERE source_message_id = 'contact';
		INSERT INTO attachments (message_id, source_part_key, media_type, storage_path, content_hash, attachment_role, role_source)
		SELECT message_id, 'other', 'image', 'other.jpg', 'other-hash', 'standalone', 'importer_semantics'
		FROM attachments WHERE filename = 'map.jpg';`)
	require.NoError(t, err)
	opts.MediaDir = ""
	check()
	var count int
	require.NoError(t, st.DB().QueryRowContext(ctx, `
		SELECT attachment_count FROM messages WHERE source_message_id = 'location'`).Scan(&count))
	assert.Equal(t, 2, count)
	require.NoError(t, st.DB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM attachments WHERE (filename = 'map.jpg' AND media_type IS NULL)
		OR (source_part_key = 'other' AND media_type = 'image')`).Scan(&count))
	assert.Equal(t, 2, count)
}
