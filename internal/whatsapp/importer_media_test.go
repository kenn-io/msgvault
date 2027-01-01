package whatsapp

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sqliteutil"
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
	imp := NewImporter(nil, nil)

	t.Run("stores media at canonical content-addressed path", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		opts := newOpts(t)
		rel, hash, size := imp.handleMediaFile(t.Context(), media("photo.jpg"), opts, &ImportSummary{})
		// Storage paths are slash-separated on every platform.
		assert.Equal(wantHash[:2]+"/"+wantHash, rel)
		assert.Equal(wantHash, hash)
		assert.Equal(int64(len(content)), size)

		got, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, wantHash[:2], wantHash))
		require.NoError(err)
		assert.Equal(content, got)
	})

	t.Run("prefers the original path when both files exist", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "Media")
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "Media"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "Media", "photo.jpg"), content, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "photo.jpg"), []byte("other photo"), 0o600))
		opts := ImportOptions{MediaDir: dir, AttachmentsDir: t.TempDir()}
		_, hash, _ := imp.handleMediaFile(t.Context(), media("Media/photo.jpg"), opts, &ImportSummary{})
		assert.Equal(t, wantHash, hash)
	})

	t.Run("falls back to filename when the stripped path is a directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "Media")
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "Images", "photo.jpg"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "photo.jpg"), content, 0o600))
		opts := ImportOptions{MediaDir: dir, AttachmentsDir: t.TempDir()}
		_, hash, _ := imp.handleMediaFile(t.Context(), media("Media/Images/photo.jpg"), opts, &ImportSummary{})
		assert.Equal(t, wantHash, hash)
	})

	t.Run("falls back to filename when the stripped path is a symlink", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "Media")
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "Images"), 0o700))
		flat := filepath.Join(dir, "photo.jpg")
		require.NoError(t, os.WriteFile(flat, content, 0o600))
		if err := os.Symlink(flat, filepath.Join(dir, "Images", "photo.jpg")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		opts := ImportOptions{MediaDir: dir, AttachmentsDir: t.TempDir()}
		_, hash, _ := imp.handleMediaFile(t.Context(), media("Media/Images/photo.jpg"), opts, &ImportSummary{})
		assert.Equal(t, wantHash, hash)
	})

	t.Run("tries the stripped path when the inner Media is a file", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "Media")
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "Images"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "Media"), nil, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "Images", "photo.jpg"), content, 0o600))
		opts := ImportOptions{MediaDir: dir, AttachmentsDir: t.TempDir()}
		_, hash, _ := imp.handleMediaFile(t.Context(), media("Media/Images/photo.jpg"), opts, &ImportSummary{})
		assert.Equal(t, wantHash, hash)
	})

	t.Run("does not follow a folder out of the media folder", func(t *testing.T) {
		opts := newOpts(t)
		outside := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600))
		if err := os.Symlink(outside, filepath.Join(opts.MediaDir, "docs")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		summary := &ImportSummary{}
		_, hash, _ := imp.handleMediaFile(t.Context(), media("docs/secret.txt"), opts, summary)
		assert.Empty(t, hash)
		assert.Zero(t, summary.MediaMissing)
		assert.EqualValues(t, 1, summary.Errors)
	})

	t.Run("returns empty for missing media file", func(t *testing.T) {
		opts := newOpts(t)
		summary := &ImportSummary{}
		rel, hash, size := imp.handleMediaFile(t.Context(), media("nope.jpg"), opts, summary)
		assert.Equal(t, int64(1), summary.MediaMissing)
		assert.Empty(t, rel)
		assert.Empty(t, hash)
		assert.Zero(t, size)
	})

	t.Run("counts failed lookups when media directory is a file", func(t *testing.T) {
		opts := newOpts(t)
		opts.MediaDir = filepath.Join(opts.MediaDir, "photo.jpg")
		summary := &ImportSummary{}
		imp.handleMediaFile(t.Context(), media("Images/photo.jpg"), opts, summary)
		assert.Zero(t, summary.MediaMissing)
		assert.EqualValues(t, 1, summary.Errors)
	})

	t.Run("returns empty for oversized media file", func(t *testing.T) {
		opts := newOpts(t)
		opts.MaxMediaFileSize = 4
		summary := &ImportSummary{}
		rel, hash, size := imp.handleMediaFile(t.Context(), media("photo.jpg"), opts, summary)
		assert.Zero(t, summary.MediaMissing)
		assert.Empty(t, rel)
		assert.Empty(t, hash)
		assert.Zero(t, size)
	})
}

func createStoredMediaFixture(t *testing.T) (string, ImportOptions) {
	t.Helper()
	require := require.New(t)

	mediaDir := filepath.Join(t.TempDir(), "Media")
	require.NoError(os.MkdirAll(filepath.Join(mediaDir, "WhatsApp Documents"), 0o700))
	attachmentsDir := t.TempDir()
	require.NoError(os.WriteFile(filepath.Join(mediaDir, "WhatsApp Documents", "report.pdf"), []byte("document bytes"), 0o600))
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
			(103, 10, 1, 'missing-media', NULL, 4000, 0, 'Receipt', 0, 0);
		INSERT INTO message_media VALUES
			(100, 'application/pdf', 0, 'Media/WhatsApp Documents/report.pdf', NULL, NULL, NULL, 'Signed lease'),
			(101, 'image/webp', 999, 'sticker.webp', 64, 48, NULL, NULL);
	`)
	require.NoError(err)
	require.NoError(waDB.Close())

	return waDBPath, ImportOptions{
		Phone: "+15555550100", MediaDir: mediaDir, AttachmentsDir: attachmentsDir,
	}
}

func TestImportMediaReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		loop, fallback            bool
		missing, copied, failures int64
	}{
		{name: "absent", missing: 1, copied: 1},
		{name: "unreadable", loop: true, copied: 1, failures: 1},
		{name: "readable fallback", loop: true, fallback: true, copied: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, opts := createStoredMediaFixture(t)
			report := filepath.Join(opts.MediaDir, "WhatsApp Documents", "report.pdf")
			require.NoError(t, os.Remove(report))
			if tc.loop {
				if err := os.Symlink("report.pdf", report); err != nil {
					t.Skip(err)
				}
			}
			if tc.fallback {
				require.NoError(t, os.WriteFile(filepath.Join(opts.MediaDir, "report.pdf"), []byte("report"), 0o600))
			}
			st := testutil.NewTestStore(t)
			summary, err := NewImporter(st, nil).Import(t.Context(), path, opts)
			require.NoError(t, err)
			assert.Equal(t, tc.missing, summary.MediaMissing)
			assert.Equal(t, tc.copied, summary.MediaCopied)
			assert.Equal(t, tc.failures, summary.Errors)
			count, items := testutil.LatestImportErrors(t, st, summary.SourceID)
			assert.Equal(t, summary.Errors, count)
			require.Len(t, items, int(tc.failures))
			if tc.failures > 0 {
				assert.Contains(t, items[0], filepath.FromSlash("Media/WhatsApp Documents/report.pdf")+": ")
			}
		})
	}
}

func TestImportReportsOversizedMedia(t *testing.T) {
	waDBPath, opts := createStoredMediaFixture(t)
	opts.MaxMediaFileSize = int64(len("sticker bytes"))
	st := testutil.NewTestStore(t)
	summary, err := NewImporter(st, nil).Import(t.Context(), waDBPath, opts)
	require.NoError(t, err)
	assert.EqualValues(t, 1, summary.MediaOversized)
	assert.EqualValues(t, 1, summary.MediaCopied)
	assert.Zero(t, summary.MediaMissing)
	assert.EqualValues(t, 1, summary.Errors)
	count, messages := testutil.LatestImportErrors(t, st, summary.SourceID)
	assert.Equal(t, summary.Errors, count)
	assert.Equal(t, []string{filepath.FromSlash("Media/WhatsApp Documents/report.pdf") + ": 14 bytes (max 13)"}, messages)
}

func TestImportReportsMediaCopyErrors(t *testing.T) {
	waDBPath, opts := createStoredMediaFixture(t)
	opts.AttachmentsDir = filepath.Join(t.TempDir(), "blocked")
	require.NoError(t, os.WriteFile(opts.AttachmentsDir, nil, 0o600))
	progress := &importProgressRecorder{}
	st := testutil.NewTestStore(t)
	summary, err := NewImporter(st, progress).Import(t.Context(), waDBPath, opts)
	require.NoError(t, err)
	assert.EqualValues(t, 2, summary.Errors)
	assert.Zero(t, summary.MediaCopied)
	assert.Zero(t, summary.MediaMissing)
	require.Len(t, progress.errors, 2)
	assert.Contains(t, progress.errors[0], "report.pdf")
	assert.Contains(t, progress.errors[0], "create attachments dir")
	count, messages := testutil.LatestImportErrors(t, st, summary.SourceID)
	assert.Equal(t, summary.Errors, count)
	assert.ElementsMatch(t, progress.errors, messages)
	for _, message := range messages {
		assert.NotContains(t, message, opts.AttachmentsDir)
	}
	assert.Contains(t, progress.errors[1], "sticker.webp")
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
	_, items := testutil.LatestImportErrors(t, st, summary.SourceID)
	require.Len(t, items, 1)
	assert.Contains(t, items[0], "report.pdf: ")
	assert.Contains(t, items[0], "count rejected")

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
	assert.Zero(summary.MediaMissing)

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
		UPDATE attachments SET media_type = '', width = NULL, height = NULL, source_part_key = NULL,
			attachment_role = 'unknown', role_source = 'unknown'
		WHERE filename = 'sticker.webp'`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `
        UPDATE attachments SET media_type = 'archived', source_part_key = NULL WHERE filename = 'report.pdf';
        INSERT INTO source_merge_preserved_attachments SELECT id FROM attachments WHERE filename = 'report.pdf'`)
	require.NoError(err)
	// Older imports counted type 90 messages even when no file was stored.
	_, err = st.DB().ExecContext(t.Context(), `
		UPDATE messages SET has_attachments = TRUE, attachment_count = 1
		WHERE source_message_id = 'missing-media'`)
	require.NoError(err)
	_, err = imp.Import(t.Context(), waDBPath, ImportOptions{Phone: "+15555550100"})
	require.NoError(err)
	var mediaType, role, roleSource string
	var width, height int
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT media_type, attachment_role, role_source, width, height FROM attachments
		WHERE filename = 'sticker.webp'`).Scan(&mediaType, &role, &roleSource, &width, &height))
	assert.Equal("unknown", role)
	assert.Equal("unknown", roleSource)
	assert.Equal(64, width)
	assert.Equal(48, height)
	assert.Equal("sticker", mediaType)
	var hasAttachments bool
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT has_attachments, attachment_count FROM messages
		WHERE source_message_id = 'missing-media'`).Scan(&hasAttachments, &count))
	assert.False(hasAttachments)
	assert.Zero(count)
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT media_type FROM attachments WHERE filename = 'report.pdf'").Scan(&mediaType))
	assert.Equal("archived", mediaType)

	_, err = imp.Import(t.Context(), waDBPath, opts)
	require.NoError(err)
	var keyed int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*), COUNT(source_part_key) FROM attachments WHERE filename = 'sticker.webp'").Scan(&count, &keyed))
	assert.Equal(1, count)
	assert.Equal(1, keyed)
}

func TestImportNewMessagesWithoutFiles(t *testing.T) {
	path, opts := createStoredMediaFixture(t)
	wa, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = wa.ExecContext(t.Context(), "DELETE FROM message_media; UPDATE message SET message_type = 0, text_data = 'Hello'")
	require.NoError(t, err)
	require.NoError(t, wa.Close())
	st := testutil.NewSQLiteTestStore(t)
	st.DB().SetMaxOpenConns(1)
	conn, err := st.DB().Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(driverConn any) error {
		sqlite, ok := sqliteutil.SQLiteConnection(driverConn)
		require.True(t, ok, "expected SQLite connection, got %T", driverConn)
		afterRaw := false
		sqlite.RegisterUpdateHook(func(_ int, _, table string, _ int64) {
			if table == "message_raw" {
				afterRaw = true
			}
		})
		sqlite.RegisterAuthorizer(func(action int, table, column, _ string) int {
			if action == sqlite3.SQLITE_INSERT && table == "messages" {
				afterRaw = false
			}
			if afterRaw && action == sqlite3.SQLITE_UPDATE && table == "messages" && column == "attachment_count" {
				return sqlite3.SQLITE_DENY
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	progress := &importProgressRecorder{}
	summary, err := NewImporter(st, progress).Import(t.Context(), path, ImportOptions{Phone: opts.Phone})
	require.NoError(t, err)
	require.Empty(t, progress.errors)
	assert.EqualValues(t, 3, summary.MessagesAdded)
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
		assert.ElementsMatch(t, []string{"location", "document-message", "sticker-message", "missing-document"}, ids)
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

func TestImportMediaCaptionSnippet(t *testing.T) {
	ctx := t.Context()
	long := strings.Repeat("界", 100)
	path := createGroupParticipantsImportFixture(t, func(db *sql.DB) {
		_, err := db.ExecContext(ctx, `
			UPDATE message SET text_data = NULL WHERE _id = 100;
			INSERT INTO message VALUES (300, 10, 0, 'video', 3, 1699999999000, 2, '', 0, 0);
			INSERT INTO message_media (message_row_id, mime_type, media_caption) VALUES
				(100, 'image/jpeg', 'Our new kitchen'),
				(200, 'image/jpeg', 'Extra caption'),
				(300, 'video/mp4', ?);`, long+"!")
		require.NoError(t, err)
	})
	st := testutil.NewTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+12025550123"
	imp := NewImporter(st, nil)
	check := func() {
		t.Helper()
		summary, err := imp.Import(ctx, path, opts)
		require.NoError(t, err)
		require.Zero(t, summary.Errors)
		for key, want := range map[string]string{
			"message-incoming":     "Our new kitchen",
			"message-second-group": "second group message",
			"video":                long,
		} {
			var got sql.NullString
			err := st.DB().QueryRowContext(ctx, st.Rebind("SELECT snippet FROM messages WHERE source_id = ? AND source_message_id = ?"), summary.SourceID, key).Scan(&got)
			require.NoError(t, err)
			assert.Equal(t, want, got.String, key)
		}
		var preview sql.NullString
		err = st.DB().QueryRowContext(ctx, st.Rebind(`SELECT last_message_preview FROM conversations WHERE source_id = ? AND title = ?`), summary.SourceID, "Example Group One").Scan(&preview)
		require.NoError(t, err)
		assert.Equal(t, "Our new kitchen", preview.String)
	}
	check()
	_, err := st.DB().ExecContext(ctx, "UPDATE messages SET snippet = NULL WHERE source_message_id = 'message-incoming'")
	require.NoError(t, err)
	check()
}

func TestImportMediaCacheRevision(t *testing.T) {
	ctx := t.Context()
	path, opts := createStoredMediaFixture(t)
	waDB, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = waDB.ExecContext(ctx, "UPDATE message_media SET width = 2147483648 WHERE message_row_id = 101")
	require.NoError(t, err)
	require.NoError(t, waDB.Close())
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	revision := func() int64 {
		t.Helper()
		n, err := st.DerivedDataRevisionContext(ctx)
		require.NoError(t, err)
		return n
	}
	run := func() int64 {
		t.Helper()
		summary, err := imp.Import(ctx, path, opts)
		require.NoError(t, err)
		require.Zero(t, summary.Errors)
		return revision()
	}
	initial := revision()
	assert.Equal(t, initial, run())
	assert.Equal(t, initial, run())
	_, err = st.DB().ExecContext(ctx, "UPDATE messages SET attachment_count = 0 WHERE source_message_id = 'document-message'")
	require.NoError(t, err)
	repaired := run()
	assert.Greater(t, repaired, initial)
	mediaDir := opts.MediaDir
	opts.MediaDir = ""
	_, err = st.DB().ExecContext(ctx, "UPDATE attachments SET media_type = 'gif' WHERE filename = 'sticker.webp'")
	require.NoError(t, err)
	relabelled := run()
	assert.Greater(t, relabelled, repaired)
	assert.Equal(t, relabelled, run())

	sticker := func() (ids []int64, role, roleSource string) {
		t.Helper()
		rows, err := st.DB().QueryContext(ctx, "SELECT id, attachment_role, role_source FROM attachments WHERE filename = 'sticker.webp'")
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		for rows.Next() {
			var id int64
			require.NoError(t, rows.Scan(&id, &role, &roleSource))
			ids = append(ids, id)
		}
		require.NoError(t, rows.Err())
		return ids, role, roleSource
	}
	before, _, _ := sticker()
	require.Len(t, before, 1)
	_, err = st.DB().ExecContext(ctx, "UPDATE attachments SET attachment_role = 'standalone', role_source = 'importer_semantics' WHERE filename = 'sticker.webp'")
	require.NoError(t, err)
	assert.Greater(t, run(), relabelled)
	_, role, roleSource := sticker()
	assert.Equal(t, "sticker", role)
	assert.Equal(t, "provider_explicit", roleSource)
	opts.MediaDir = mediaDir
	run()
	after, _, _ := sticker()
	assert.Equal(t, before, after)
}

func TestImportUnreadableChatRows(t *testing.T) {
	path, opts := createStoredMediaFixture(t)
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	createReactionTables(t, db)
	_, err = db.ExecContext(t.Context(), `
		UPDATE message_media SET file_size = 'bad' WHERE message_row_id = 100;
		INSERT INTO message_add_on VALUES (1, 100, NULL, 1);
		INSERT INTO message_add_on_reaction VALUES (1, '👍', 'bad');`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	st := testutil.NewTestStore(t)
	summary, err := NewImporter(st, nil).Import(t.Context(), path, opts)
	require.NoError(t, err)
	count, items := testutil.LatestImportErrors(t, st, summary.SourceID)
	assert.EqualValues(t, 2, count)
	details := strings.Join(items, "\n")
	assert.Contains(t, details, "15555550101@s.whatsapp.net: scan media:")
	assert.Contains(t, details, "15555550101@s.whatsapp.net: scan reaction:")
}

func TestImportCannotSaveFinalCounts(t *testing.T) {
	path, opts := createStoredMediaFixture(t)
	opts.MaxMediaFileSize = 1
	st := testutil.NewSQLiteTestStore(t)
	_, err := st.DB().ExecContext(t.Context(), `
		CREATE TRIGGER reject_counts BEFORE UPDATE OF errors_count ON sync_runs
		WHEN NEW.errors_count > 0
		BEGIN SELECT RAISE(ABORT, 'counts rejected'); END;`)
	require.NoError(t, err)
	summary, err := NewImporter(st, nil).Import(t.Context(), path, opts)
	require.ErrorContains(t, err, "counts rejected")
	run, err := st.GetLatestSync(summary.SourceID)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Equal(t, store.SyncStatusFailed, run.Status)
}

func TestImportCannotRecordFailures(t *testing.T) {
	path, opts := createStoredMediaFixture(t)
	opts.MaxMediaFileSize = 1
	st := testutil.NewSQLiteTestStore(t)
	_, err := st.DB().ExecContext(t.Context(), `
		CREATE TRIGGER reject_item BEFORE INSERT ON sync_run_items
		BEGIN SELECT RAISE(ABORT, 'item rejected'); END;`)
	require.NoError(t, err)
	summary, err := NewImporter(st, nil).Import(t.Context(), path, opts)
	require.ErrorContains(t, err, "item rejected")
	run, err := st.GetLatestSync(summary.SourceID)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Equal(t, store.SyncStatusFailed, run.Status)
	assert.EqualValues(t, 2, run.ErrorsCount)
}
