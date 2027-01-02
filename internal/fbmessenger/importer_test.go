package fbmessenger

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/testutil"
)

func importFixture(t *testing.T, st *store.Store, rootDir string) *ImportSummary {
	t.Helper()
	opts := ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        rootDir,
		Format:         formatAuto,
		AttachmentsDir: t.TempDir(),
	}
	summary, err := ImportDYI(t.Context(), st, opts)
	require.NoError(t, err, "ImportDYI(%s)", rootDir)
	return summary
}

func countMessages(tb testing.TB, st *store.Store, where string) int {
	tb.Helper()
	var n int
	q := "SELECT COUNT(*) FROM messages"
	if where != "" {
		q += " WHERE " + where
	}
	err := st.DB().QueryRowContext(tb.Context(), q).Scan(&n)
	require.NoError(tb, err, "count query")
	return n
}

func messageIDAt(t *testing.T, st *store.Store, thread string, index int) int64 {
	t.Helper()
	var id int64
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT m.id FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE c.source_conversation_id=? ORDER BY m.sent_at, m.id LIMIT 1 OFFSET ?`), thread, index).Scan(&id)
	require.NoError(t, err)
	return id
}

func assertSyntheticAttachmentKey(t *testing.T, got string) {
	t.Helper()
	assert.Regexp(t, `^fbmessenger:attachment:[0-9a-f]{64}$`, got, "synthetic attachment key")
	assert.NotRegexp(t, `^[0-9a-f]{64}$`, got, "synthetic attachment key must not look like a real SHA-256 content hash")
}

func TestImportDYI_JSONSimple(t *testing.T) {
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	summary := importFixture(t, st, "testdata/json_simple")
	// json_simple has 1 inbox thread (3 messages) + 1 archived thread (1 message) = 4
	assert.Equal(int64(4), summary.MessagesAdded, "MessagesAdded")
	assert.False(summary.HardErrors, "HardErrors")
	assert.Equal(4, countMessages(t, st, "message_type='fbmessenger'"), "messages count")
	assert.Equal(4, countMessages(t, st, "message_type='fbmessenger' AND sent_at IS NOT NULL"), "sent_at NULL rows exist")
	// Exactly one message_type present.
	rows, err := st.DB().QueryContext(t.Context(), "SELECT DISTINCT message_type FROM messages")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var types []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		types = append(types, s)
	}
	require.NoError(t, rows.Err(), "message_type rows")
	assert.Equal([]string{"fbmessenger"}, types)
}

func TestImportDYI_DirectChat(t *testing.T) {
	st := testutil.NewTestStore(t)
	_ = importFixture(t, st, "testdata/json_simple")
	var ct string
	err := st.DB().QueryRowContext(
		t.Context(),
		"SELECT conversation_type FROM conversations WHERE source_conversation_id='inbox/alice_ABC123'",
	).Scan(&ct)
	require.NoError(t, err)
	assert.Equal(t, "direct_chat", ct, "conv type")
	assert.Equal(t, activityrecord.DirectionInbound, testutil.MessageDirection(t, st, "café time?%"))
}

func TestImportDYI_GroupChat(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	_ = importFixture(t, st, "testdata/json_group")
	var ct string
	err := st.DB().QueryRowContext(
		t.Context(),
		"SELECT conversation_type FROM conversations WHERE source_conversation_id='inbox/crew_GRP123'",
	).Scan(&ct)
	require.NoError(err)
	assert.Equal("group_chat", ct, "conv type")
	// Three facebook.messenger participants (Taylor/Alice/Bob) plus the
	// self seed. The self seed and the slug-derived sender address match
	// ("test.user@facebook.messenger"), so they collapse to one row.
	var n int
	err = st.DB().QueryRowContext(
		t.Context(),
		"SELECT COUNT(*) FROM participants WHERE domain='facebook.messenger'",
	).Scan(&n)
	require.NoError(err)
	assert.GreaterOrEqual(n, 3, "participants(fb)")
	// Every message has at least one 'to' recipient.
	var badMsgs int
	err = st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM messages m
		WHERE m.conversation_id = (SELECT id FROM conversations WHERE source_conversation_id='inbox/crew_GRP123')
		AND NOT EXISTS (SELECT 1 FROM message_recipients r WHERE r.message_id = m.id AND r.recipient_type='to')
	`).Scan(&badMsgs)
	require.NoError(err)
	assert.Equal(0, badMsgs, "messages without 'to' recipients")
}

func TestImportDYI_Idempotent(t *testing.T) {
	for _, positional := range []bool{false, true} {
		t.Run(fmt.Sprintf("positional=%t", positional), func(t *testing.T) {
			st := testutil.NewTestStore(t)
			_ = importFixture(t, st, "testdata/json_simple")
			if positional {
				usePositionalKeys(t, st)
			}
			before := snapshotRowCounts(t, st)
			_ = importFixture(t, st, "testdata/json_simple")
			after := snapshotRowCounts(t, st)
			for k, v := range before {
				assert.Equal(t, v, after[k], "%s", k)
			}
		})
	}
}

func snapshotRowCounts(t *testing.T, st *store.Store) map[string]int {
	t.Helper()
	out := make(map[string]int)
	for _, tbl := range []string{"messages", "participants", "message_recipients", "attachments", "reactions", "conversations", "labels"} {
		var n int
		err := st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+tbl).Scan(&n)
		require.NoError(t, err, "count %s", tbl)
		out[tbl] = n
	}
	return out
}

// A thread containing both a valid numbered file and an unrecognized
// sibling (e.g. message_final.json) must import the valid file and
// report the bad sibling via MessagesSkipped rather than aborting the
// entire thread.
func TestImportDYI_UnnumberedSiblingSkipped(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	tmp := t.TempDir()
	threadPath := filepath.Join(tmp, "your_activity_across_facebook", "messages", "inbox", "mixnames_OK")
	require.NoError(os.MkdirAll(threadPath, 0755))
	good := `{"participants":[{"name":"A"},{"name":"B"}],"messages":[
{"sender_name":"A","timestamp_ms":1600000000000,"type":"Generic","content":"good message"}
],"title":"mix"}`
	require.NoError(os.WriteFile(filepath.Join(threadPath, "message_1.json"), []byte(good), 0644))
	require.NoError(os.WriteFile(filepath.Join(threadPath, "message_final.json"), []byte(`not json`), 0644))
	summary := importFixture(t, st, tmp)
	assert.False(summary.HardErrors, "HardErrors")
	assert.Equal(int64(1), summary.MessagesAdded, "MessagesAdded")
	assert.GreaterOrEqual(summary.FilesSkipped, int64(1), "FilesSkipped (bad sibling)")
	assert.Equal(int64(0), summary.MessagesSkipped, "MessagesSkipped (no message was rejected)")
	assert.Equal(int64(0), summary.ThreadsSkipped, "ThreadsSkipped")
	// Valid file must be imported.
	var n int
	err := st.DB().QueryRowContext(
		t.Context(),
		"SELECT COUNT(*) FROM conversations WHERE source_conversation_id='inbox/mixnames_OK'",
	).Scan(&n)
	require.NoError(err)
	assert.Equal(1, n, "conversation not imported")
}

func TestImportDYI_CorruptSkipped(t *testing.T) {
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	summary := importFixture(t, st, "testdata/corrupt")
	assert.False(summary.HardErrors, "HardErrors")
	assert.GreaterOrEqual(summary.ThreadsSkipped, int64(1), "ThreadsSkipped (corrupt thread)")
	assert.Equal(int64(0), summary.MessagesSkipped, "MessagesSkipped (only whole-thread skip)")
	// Good sibling message must still be imported.
	var n int
	err := st.DB().QueryRowContext(
		t.Context(),
		"SELECT COUNT(*) FROM conversations WHERE source_conversation_id='inbox/goodsibling_OK'",
	).Scan(&n)
	require.NoError(t, err)
	assert.Equal(1, n, "good sibling not imported")
}

func TestImportDYI_AttachmentStorage(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	attachDir := t.TempDir()
	opts := ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        "testdata/json_with_media",
		Format:         formatAuto,
		AttachmentsDir: attachDir,
	}
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(err)
	// Compute expected hash from fixture.
	png, err := os.ReadFile("testdata/json_with_media/your_activity_across_facebook/messages/inbox/bob_XYZ789/photos/tiny.png")
	require.NoError(err)
	wantHash := fmt.Sprintf("%x", sha256.Sum256(png))

	var contentHash, storagePath, role, roleSource, sourcePartKey string
	var size int64
	err = st.DB().QueryRowContext(
		t.Context(),
		`SELECT content_hash, storage_path, size, attachment_role,
		        role_source, COALESCE(source_part_key, '')
		 FROM attachments LIMIT 1`,
	).Scan(&contentHash, &storagePath, &size, &role, &roleSource, &sourcePartKey)
	require.NoError(err)
	assert.Equal(wantHash, contentHash, "content_hash")
	assert.NotEmpty(storagePath, "storage_path")
	assert.Equal(string(store.AttachmentRoleStandalone), role, "attachment_role")
	assert.Equal(string(store.AttachmentRoleSourceImporterSemantics), roleSource, "role_source")
	assert.NotEmpty(sourcePartKey, "source_part_key")
	absStorage := filepath.Join(attachDir, storagePath)
	got, err := os.ReadFile(absStorage)
	require.NoError(err, "stored file")
	assert.Equal(string(png), string(got), "stored bytes")
	assert.Equal(int64(len(png)), size, "size")
}

func TestImportDYI_AttachmentStorageReimportMigratesLegacyEmptyHashRow(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	attachDir := t.TempDir()
	opts := ImportOptions{
		Me:       "test.user@facebook.messenger",
		RootDir:  "testdata/json_with_media",
		Format:   formatAuto,
		NoResume: true,
	}
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	messageID := messageIDAt(t, st, "inbox/bob_XYZ789", 0)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("DELETE FROM attachments WHERE message_id = ?"), messageID)
	require.NoError(err, "delete current synthetic attachment")
	require.NoError(st.UpsertAttachment(t.Context(), messageID, "tiny.png", "image/png", "", "", 0), "seed legacy empty-hash attachment")

	opts.AttachmentsDir = attachDir
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	var count int
	err = st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM attachments WHERE message_id = ?"), messageID).Scan(&count)
	require.NoError(err, "count attachments")
	require.Equal(1, count, "legacy empty-hash row should not survive beside stored attachment")

	png, err := os.ReadFile("testdata/json_with_media/your_activity_across_facebook/messages/inbox/bob_XYZ789/photos/tiny.png")
	require.NoError(err)
	wantHash := fmt.Sprintf("%x", sha256.Sum256(png))

	var contentHash, storagePath string
	var size int64
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT content_hash, storage_path, size FROM attachments WHERE message_id = ?",
	), messageID).Scan(&contentHash, &storagePath, &size)
	require.NoError(err, "select stored attachment")
	assert.Equal(wantHash, contentHash, "content_hash")
	assert.NotEmpty(storagePath, "storage_path")
	assert.Equal(int64(len(png)), size, "size")
	got, err := os.ReadFile(filepath.Join(attachDir, storagePath))
	require.NoError(err, "stored file")
	assert.Equal(string(png), string(got), "stored bytes")
}

func TestImportDYI_AttachmentStorageReimportRemovesSyntheticPlaceholder(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	attachDir := t.TempDir()
	opts := ImportOptions{
		Me:       "test.user@facebook.messenger",
		RootDir:  "testdata/json_with_media",
		Format:   formatAuto,
		NoResume: true,
	}
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	messageID := messageIDAt(t, st, "inbox/bob_XYZ789", 0)

	var placeholderHash, placeholderPath string
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT content_hash, storage_path FROM attachments WHERE message_id = ?",
	), messageID).Scan(&placeholderHash, &placeholderPath)
	require.NoError(err, "select synthetic placeholder")
	assertSyntheticAttachmentKey(t, placeholderHash)
	assert.Empty(placeholderPath, "synthetic placeholder storage_path")

	opts.AttachmentsDir = attachDir
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	var count int
	err = st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM attachments WHERE message_id = ?"), messageID).Scan(&count)
	require.NoError(err, "count attachments")
	require.Equal(1, count, "synthetic placeholder should not survive beside stored attachment")

	var placeholderCount int
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT COUNT(*) FROM attachments WHERE message_id = ? AND content_hash = ?",
	), messageID, placeholderHash).Scan(&placeholderCount)
	require.NoError(err, "count synthetic placeholder")
	assert.Equal(0, placeholderCount, "synthetic placeholder should be removed")

	png, err := os.ReadFile("testdata/json_with_media/your_activity_across_facebook/messages/inbox/bob_XYZ789/photos/tiny.png")
	require.NoError(err)
	wantHash := fmt.Sprintf("%x", sha256.Sum256(png))

	var contentHash, storagePath string
	var size int64
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT content_hash, storage_path, size FROM attachments WHERE message_id = ?",
	), messageID).Scan(&contentHash, &storagePath, &size)
	require.NoError(err, "select stored attachment")
	assert.Equal(wantHash, contentHash, "content_hash")
	assert.NotEmpty(storagePath, "storage_path")
	assert.Equal(int64(len(png)), size, "size")
	got, err := os.ReadFile(filepath.Join(attachDir, storagePath))
	require.NoError(err, "stored file")
	assert.Equal(string(png), string(got), "stored bytes")
}

func TestImportDYI_AttachmentStorageFailureKeepsSyntheticPlaceholder(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	opts := ImportOptions{
		Me:       "test.user@facebook.messenger",
		RootDir:  "testdata/json_with_media",
		Format:   formatAuto,
		NoResume: true,
	}
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	messageID := messageIDAt(t, st, "inbox/bob_XYZ789", 0)

	var placeholderHash string
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT content_hash FROM attachments WHERE message_id = ?",
	), messageID).Scan(&placeholderHash)
	require.NoError(err, "select synthetic placeholder")
	assertSyntheticAttachmentKey(t, placeholderHash)

	png, err := os.ReadFile("testdata/json_with_media/your_activity_across_facebook/messages/inbox/bob_XYZ789/photos/tiny.png")
	require.NoError(err)
	wantHash := fmt.Sprintf("%x", sha256.Sum256(png))
	require.NoError(st.UpsertAttachment(t.Context(), messageID, "tiny.png", "image/png", "", wantHash, 0), "seed stale real-hash empty-path attachment")

	badAttachRoot := filepath.Join(t.TempDir(), "attachments-file")
	require.NoError(os.WriteFile(badAttachRoot, []byte("not a directory"), 0600), "write bad attachment root")
	opts.AttachmentsDir = badAttachRoot
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	var count int
	err = st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM attachments WHERE message_id = ?"), messageID).Scan(&count)
	require.NoError(err, "count attachments after failed storage")
	require.Equal(1, count, "failed storage should keep only the synthetic placeholder")

	var contentHash, storagePath string
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT content_hash, storage_path FROM attachments WHERE message_id = ?",
	), messageID).Scan(&contentHash, &storagePath)
	require.NoError(err, "select placeholder after failed storage")
	assert.Equal(placeholderHash, contentHash, "content_hash after failed storage")
	assert.Empty(storagePath, "storage_path after failed storage")

	var realHashRows int
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT COUNT(*) FROM attachments WHERE message_id = ? AND content_hash = ?",
	), messageID, wantHash).Scan(&realHashRows)
	require.NoError(err, "count real-hash rows after failed storage")
	assert.Equal(0, realHashRows, "failed storage must not record a real hash with empty storage_path")

	goodAttachRoot := t.TempDir()
	opts.AttachmentsDir = goodAttachRoot
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	err = st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM attachments WHERE message_id = ?"), messageID).Scan(&count)
	require.NoError(err, "count attachments after successful storage")
	require.Equal(1, count, "successful storage should replace the synthetic placeholder")

	var size int64
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT content_hash, storage_path, size FROM attachments WHERE message_id = ?",
	), messageID).Scan(&contentHash, &storagePath, &size)
	require.NoError(err, "select stored attachment after recovery")
	assert.Equal(wantHash, contentHash, "content_hash after recovery")
	assert.NotEmpty(storagePath, "storage_path after recovery")
	assert.Equal(int64(len(png)), size, "size after recovery")
	got, err := os.ReadFile(filepath.Join(goodAttachRoot, storagePath))
	require.NoError(err, "stored file after recovery")
	assert.Equal(string(png), string(got), "stored bytes after recovery")
}

func TestImportDYI_AttachmentStorageHashlessReimportRemovesStaleRealHashRow(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	opts := ImportOptions{
		Me:       "test.user@facebook.messenger",
		RootDir:  "testdata/json_with_media",
		Format:   formatAuto,
		NoResume: true,
	}
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	messageID := messageIDAt(t, st, "inbox/bob_XYZ789", 0)
	var placeholderHash string
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT content_hash FROM attachments WHERE message_id = ?",
	), messageID).Scan(&placeholderHash)
	require.NoError(err, "select synthetic placeholder")
	assertSyntheticAttachmentKey(t, placeholderHash)

	png, err := os.ReadFile("testdata/json_with_media/your_activity_across_facebook/messages/inbox/bob_XYZ789/photos/tiny.png")
	require.NoError(err)
	wantHash := fmt.Sprintf("%x", sha256.Sum256(png))
	require.NoError(st.UpsertAttachment(t.Context(), messageID, "tiny.png", "image/png", "", wantHash, 0), "seed stale real-hash empty-path attachment")

	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	var count int
	err = st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM attachments WHERE message_id = ?"), messageID).Scan(&count)
	require.NoError(err, "count attachments")
	require.Equal(1, count, "hashless reimport should keep only the synthetic placeholder")

	var contentHash, storagePath string
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT content_hash, storage_path FROM attachments WHERE message_id = ?",
	), messageID).Scan(&contentHash, &storagePath)
	require.NoError(err, "select placeholder")
	assert.Equal(placeholderHash, contentHash, "content_hash")
	assert.Empty(storagePath, "storage_path")
}

func TestImportDYI_AttachmentStorageFailureDoesNotAddPlaceholderBesideStoredAttachment(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	attachDir := t.TempDir()
	opts := ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        "testdata/json_with_media",
		Format:         formatAuto,
		AttachmentsDir: attachDir,
		NoResume:       true,
	}
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	messageID := messageIDAt(t, st, "inbox/bob_XYZ789", 0)
	png, err := os.ReadFile("testdata/json_with_media/your_activity_across_facebook/messages/inbox/bob_XYZ789/photos/tiny.png")
	require.NoError(err)
	wantHash := fmt.Sprintf("%x", sha256.Sum256(png))

	badAttachRoot := filepath.Join(t.TempDir(), "attachments-file")
	require.NoError(os.WriteFile(badAttachRoot, []byte("not a directory"), 0600), "write bad attachment root")
	opts.AttachmentsDir = badAttachRoot
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	var count int
	err = st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM attachments WHERE message_id = ?"), messageID).Scan(&count)
	require.NoError(err, "count attachments")
	require.Equal(1, count, "failed storage should not add a placeholder beside stored content")

	var contentHash, storagePath string
	var size int64
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT content_hash, storage_path, size FROM attachments WHERE message_id = ?",
	), messageID).Scan(&contentHash, &storagePath, &size)
	require.NoError(err, "select stored attachment")
	assert.Equal(wantHash, contentHash, "content_hash")
	assert.NotEmpty(storagePath, "storage_path")
	assert.Equal(int64(len(png)), size, "size")
}

func TestImportDYI_AttachmentStorageHashlessReimportDoesNotAddPlaceholderBesideStoredAttachment(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	attachDir := t.TempDir()
	opts := ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        "testdata/json_with_media",
		Format:         formatAuto,
		AttachmentsDir: attachDir,
		NoResume:       true,
	}
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	messageID := messageIDAt(t, st, "inbox/bob_XYZ789", 0)
	png, err := os.ReadFile("testdata/json_with_media/your_activity_across_facebook/messages/inbox/bob_XYZ789/photos/tiny.png")
	require.NoError(err)
	wantHash := fmt.Sprintf("%x", sha256.Sum256(png))

	opts.AttachmentsDir = ""
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	var count int
	err = st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM attachments WHERE message_id = ?"), messageID).Scan(&count)
	require.NoError(err, "count attachments")
	require.Equal(1, count, "hashless reimport should not add a placeholder beside stored content")

	var contentHash, storagePath string
	var size int64
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT content_hash, storage_path, size FROM attachments WHERE message_id = ?",
	), messageID).Scan(&contentHash, &storagePath, &size)
	require.NoError(err, "select stored attachment")
	assert.Equal(wantHash, contentHash, "content_hash")
	assert.NotEmpty(storagePath, "storage_path")
	assert.Equal(int64(len(png)), size, "size")
}

func TestImportDYI_AttachmentStorageReimportRepairsRealHashEmptyPathRow(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	attachDir := t.TempDir()
	opts := ImportOptions{
		Me:       "test.user@facebook.messenger",
		RootDir:  "testdata/json_with_media",
		Format:   formatAuto,
		NoResume: true,
	}
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	messageID := messageIDAt(t, st, "inbox/bob_XYZ789", 0)
	png, err := os.ReadFile("testdata/json_with_media/your_activity_across_facebook/messages/inbox/bob_XYZ789/photos/tiny.png")
	require.NoError(err)
	wantHash := fmt.Sprintf("%x", sha256.Sum256(png))

	_, err = st.DB().ExecContext(t.Context(), st.Rebind("DELETE FROM attachments WHERE message_id = ?"), messageID)
	require.NoError(err, "delete current synthetic attachment")
	require.NoError(st.UpsertAttachment(t.Context(), messageID, "tiny.png", "image/png", "", wantHash, 0), "seed real-hash empty-path attachment")

	opts.AttachmentsDir = attachDir
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	var count int
	err = st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM attachments WHERE message_id = ?"), messageID).Scan(&count)
	require.NoError(err, "count attachments")
	require.Equal(1, count, "real-hash empty-path row should be repaired, not duplicated")

	var contentHash, storagePath string
	var size int64
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT content_hash, storage_path, size FROM attachments WHERE message_id = ?",
	), messageID).Scan(&contentHash, &storagePath, &size)
	require.NoError(err, "select repaired attachment")
	assert.Equal(wantHash, contentHash, "content_hash")
	assert.NotEmpty(storagePath, "storage_path")
	assert.Equal(int64(len(png)), size, "size")
	got, err := os.ReadFile(filepath.Join(attachDir, storagePath))
	require.NoError(err, "stored file")
	assert.Equal(string(png), string(got), "stored bytes")
}

func TestImportDYI_AttachmentPathEscapeRejected(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	tmp := t.TempDir()
	// Build a fixture whose JSON references ../../etc/passwd.
	threadPath := filepath.Join(tmp, "your_activity_across_facebook", "messages", "inbox", "evil_ESC")
	require.NoError(os.MkdirAll(threadPath, 0755))
	body := `{"participants":[{"name":"A"},{"name":"B"}],"messages":[
{"sender_name":"A","timestamp_ms":1600000000000,"type":"Generic","photos":[{"uri":"../../etc/passwd"}]}
],"title":"x"}`
	require.NoError(os.WriteFile(filepath.Join(threadPath, "message_1.json"), []byte(body), 0644))

	summary, err := ImportDYI(t.Context(), st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        tmp,
		AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)
	assert.False(summary.HardErrors, "HardErrors")
	// Exactly one attachment row with empty storage_path and a synthetic
	// key that cannot be mistaken for a real content hash.
	var sp, ch string
	err = st.DB().QueryRowContext(t.Context(), "SELECT storage_path, content_hash FROM attachments LIMIT 1").Scan(&sp, &ch)
	require.NoError(err)
	assert.Empty(sp, "storage_path: path escape not rejected")
	assertSyntheticAttachmentKey(t, ch)
}

// TestImportDYI_AttachmentSymlinkRejected verifies that an attachment URI
// pointing at a symlink (e.g. a malicious DYI export that planted a
// symlink to a sensitive local file) is not followed: handleAttachment
// returns no storage_path/content_hash, so the symlink target is never
// copied into the attachment store.
func TestImportDYI_AttachmentSymlinkRejected(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	tmp := t.TempDir()
	threadPath := filepath.Join(tmp, "your_activity_across_facebook", "messages", "inbox", "evil_LNK")
	photosDir := filepath.Join(threadPath, "photos")
	require.NoError(os.MkdirAll(photosDir, 0755))
	// Create a "secret" file outside the attachment URI tree and a
	// symlink at the URI path that points at it. The URI itself stays
	// inside the export root, so the path-escape guard does not catch
	// it; only the symlink check does.
	secret := filepath.Join(t.TempDir(), "secret.txt")
	require.NoError(os.WriteFile(secret, []byte("password=hunter2"), 0600))
	link := filepath.Join(photosDir, "innocent.png")
	if err := os.Symlink(secret, link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	body := `{"participants":[{"name":"A"},{"name":"B"}],"messages":[
{"sender_name":"A","timestamp_ms":1600000000000,"type":"Generic","photos":[{"uri":"messages/inbox/evil_LNK/photos/innocent.png"}]}
],"title":"x"}`
	require.NoError(os.WriteFile(filepath.Join(threadPath, "message_1.json"), []byte(body), 0644))

	attachmentsDir := t.TempDir()
	summary, err := ImportDYI(t.Context(), st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        tmp,
		AttachmentsDir: attachmentsDir,
	})
	require.NoError(err)
	assert.False(summary.HardErrors, "HardErrors")
	var sp, ch string
	err = st.DB().QueryRowContext(t.Context(), "SELECT storage_path, content_hash FROM attachments LIMIT 1").Scan(&sp, &ch)
	require.NoError(err)
	assert.Empty(sp, "storage_path: symlinked attachment not rejected")
	assertSyntheticAttachmentKey(t, ch)
	// The synthetic hash must never be the hash of the secret's contents.
	leak := fmt.Sprintf("%x", sha256.Sum256([]byte("password=hunter2")))
	assert.NotEqual(leak, ch, "content_hash must never be the secret's content hash")
	// Defense in depth: assert nothing under attachmentsDir contains the
	// secret bytes, so even a future copy regression would be caught.
	_ = filepath.Walk(attachmentsDir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil //nolint:nilerr // skip unreadable entries and dirs; the walk is best-effort
		}
		data, _ := os.ReadFile(p)
		assert.NotContains(string(data), "hunter2", "symlink target leaked into attachments store at %s", p)
		return nil
	})
}

func TestImportDYI_MissingAttachment(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	tmp := t.TempDir()
	threadPath := filepath.Join(tmp, "your_activity_across_facebook", "messages", "inbox", "missing_MIS")
	require.NoError(os.MkdirAll(threadPath, 0755))
	body := `{"participants":[{"name":"A"},{"name":"B"}],"messages":[
{"sender_name":"A","timestamp_ms":1600000000000,"type":"Generic","photos":[{"uri":"messages/inbox/missing_MIS/photos/gone.png"}]}
],"title":"x"}`
	require.NoError(os.WriteFile(filepath.Join(threadPath, "message_1.json"), []byte(body), 0644))
	summary, err := ImportDYI(t.Context(), st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        tmp,
		AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)
	assert.False(summary.HardErrors, "HardErrors")
	var sp, ch string
	err = st.DB().QueryRowContext(t.Context(), "SELECT storage_path, content_hash FROM attachments LIMIT 1").Scan(&sp, &ch)
	require.NoError(err)
	assert.Empty(sp, "storage_path: missing attachment should have empty storage_path")
	assertSyntheticAttachmentKey(t, ch)
}

func TestImportDYI_MissingAttachmentReimportMigratesLegacyEmptyHashRow(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	tmp := t.TempDir()
	threadPath := filepath.Join(tmp, "your_activity_across_facebook", "messages", "inbox", "missing_MIS")
	require.NoError(os.MkdirAll(threadPath, 0755))
	body := `{"participants":[{"name":"A"},{"name":"B"}],"messages":[
{"sender_name":"A","timestamp_ms":1600000000000,"type":"Generic","photos":[{"uri":"messages/inbox/missing_MIS/photos/gone.png"}]}
],"title":"x"}`
	require.NoError(os.WriteFile(filepath.Join(threadPath, "message_1.json"), []byte(body), 0644))
	opts := ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        tmp,
		AttachmentsDir: t.TempDir(),
		NoResume:       true,
	}
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	messageID := messageIDAt(t, st, "inbox/missing_MIS", 0)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("DELETE FROM attachments WHERE message_id = ?"), messageID)
	require.NoError(err, "delete current synthetic attachment")
	require.NoError(st.UpsertAttachment(t.Context(), messageID, "gone.png", "", "", "", 0), "seed legacy empty-hash attachment")

	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	var count int
	err = st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM attachments WHERE message_id = ?"), messageID).Scan(&count)
	require.NoError(err, "count attachments")
	require.Equal(1, count, "legacy empty-hash row should not survive beside synthetic key")

	var sp, ch string
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT storage_path, content_hash FROM attachments WHERE message_id = ?",
	), messageID).Scan(&sp, &ch)
	require.NoError(err, "select migrated attachment")
	assert.Empty(sp, "storage_path")
	assertSyntheticAttachmentKey(t, ch)
}

// TestImportDYI_MultipleMissingAttachments verifies that a single message
// with multiple missing photos records one attachment row per photo, rather
// than collapsing them to a single hashless row. Each row gets a stable,
// distinct synthetic key that is not a real content hash while storage_path
// stays empty (no bytes copied).
func TestImportDYI_MultipleMissingAttachments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	tmp := t.TempDir()
	threadPath := filepath.Join(tmp, "your_activity_across_facebook", "messages", "inbox", "missing_MIS")
	require.NoError(os.MkdirAll(threadPath, 0755))
	body := `{"participants":[{"name":"A"},{"name":"B"}],"messages":[
{"sender_name":"A","timestamp_ms":1600000000000,"type":"Generic","photos":[{"uri":"messages/inbox/missing_MIS/photos/a.png"},{"uri":"messages/inbox/missing_MIS/photos/b.png"}]}
],"title":"x"}`
	require.NoError(os.WriteFile(filepath.Join(threadPath, "message_1.json"), []byte(body), 0644))
	summary, err := ImportDYI(t.Context(), st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        tmp,
		AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)
	assert.False(summary.HardErrors, "HardErrors")

	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM attachments").Scan(&count))
	assert.Equal(2, count, "both missing attachments should be recorded as distinct rows")

	rows, err := st.DB().QueryContext(t.Context(), "SELECT storage_path, content_hash FROM attachments ORDER BY id")
	require.NoError(err)
	defer func() { require.NoError(rows.Close(), "close attachment rows") }()
	var hashes []string
	for rows.Next() {
		var sp, ch string
		require.NoError(rows.Scan(&sp, &ch))
		assert.Empty(sp, "storage_path: missing attachment should have empty storage_path")
		assertSyntheticAttachmentKey(t, ch)
		hashes = append(hashes, ch)
	}
	require.NoError(rows.Err())
	require.Len(hashes, 2)
	assert.NotEqual(hashes[0], hashes[1], "the two synthetic hashes must be distinct")
}

// TestImportDYI_ReactionsFirstClass verifies reaction rows and the
// "[reacted: ...]" body-append independently of FTS5. The FTS5 MATCH
// half of the dual-path lives in importer_fts_test.go.
func TestImportDYI_ReactionsFirstClass(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	_ = importFixture(t, st, "testdata/json_simple")
	var n int
	err := st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM reactions r
		JOIN message_bodies b ON b.message_id = r.message_id
		WHERE b.body_text LIKE '%café%'
	`).Scan(&n)
	require.NoError(err)
	assert.Equal(2, n, "reactions")
	var bodyCount int
	err = st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM message_bodies WHERE body_text LIKE '%[reacted:%'`,
	).Scan(&bodyCount)
	require.NoError(err)
	assert.GreaterOrEqual(bodyCount, 1, "body with [reacted: suffix")
}

func TestImportDYI_NonTextMessageBodies(t *testing.T) {
	st := testutil.NewTestStore(t)
	importFixture(t, st, "testdata/json_nontext")
	want := []string{
		"[system] Sam left the chat",
		"[shared link] https://example.com/article\nExample share text",
		"[call: missed, 0s]",
		"[call: 3m 12s]",
		"[photo]",
		"[sticker]",
	}
	for i, expected := range want {
		id := messageIDAt(t, st, "inbox/sam_NONTXT", i)
		body, err := st.GetMessageBodyText(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, expected, body)
	}
}

// htmlMediaChat writes an HTML chat with one message per markup, all sent at the
// same minute, and returns what reads its stored files back.
func htmlMediaChat(t *testing.T, st *store.Store) func(markup ...string) []string {
	t.Helper()
	root, chat := messengerThreadDir(t)
	for _, name := range []string{"videos/v.mp4", "files/a.pdf"} {
		path := filepath.Join(chat, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte(name), 0644))
	}
	opts := ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: "html", AttachmentsDir: t.TempDir()}
	// Each result is "message ID: stored bytes".
	return func(markup ...string) []string {
		t.Helper()
		var page strings.Builder
		page.WriteString(`<div>Participants: Zoe, Test User</div>`)
		for _, m := range markup {
			page.WriteString(`<div>Zoe</div><div>` + m + `</div><div>Sep 13, 2020, 12:26 PM</div>`)
		}
		require.NoError(t, os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page.String()), 0644))
		_, err := ImportDYI(t.Context(), st, opts)
		require.NoError(t, err)
		rows, err := st.DB().QueryContext(t.Context(), `SELECT message_id, storage_path FROM attachments ORDER BY message_id, id`)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		var got []string
		for rows.Next() {
			var id int64
			var path string
			require.NoError(t, rows.Scan(&id, &path))
			data, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, path))
			require.NoError(t, err)
			got = append(got, fmt.Sprintf("%d: %s", id, data))
		}
		require.NoError(t, rows.Err())
		return got
	}
}

// A reimport must update messages archived before videos and files were read.
func TestImportDYI_HTMLMediaReimport(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	importChat := htmlMediaChat(t, st)
	require.Empty(importChat("", "a.pdf"))
	ids := []int64{messageIDAt(t, st, "inbox/alice_TEST", 0), messageIDAt(t, st, "inbox/alice_TEST", 1)}
	want := []string{fmt.Sprintf("%d: videos/v.mp4", ids[0]), fmt.Sprintf("%d: files/a.pdf", ids[1])}

	for range 2 {
		assert.Equal(want, importChat(`<video src="videos/v.mp4"></video>`, `<a href="files/a.pdf">a.pdf</a>`))
		assert.Equal(2, countMessages(t, st, ""))
	}
	for _, name := range []string{"v.mp4", "a.pdf"} {
		_, total, err := st.SearchMessagesQueryContext(t.Context(), search.Parse("filename:"+name), 0, 10)
		require.NoError(err)
		assert.EqualValues(1, total, name)
	}
}

func TestImportDYI_MixedFormatJSONWins(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	_ = importFixture(t, st, "testdata/mixed")
	// Exactly one conversation.
	var n int
	err := st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversations WHERE source_conversation_id='inbox/eve_MIX'").Scan(&n)
	require.NoError(err)
	assert.Equal(1, n, "conversations")
	// 2 messages, no __html_ prefix.
	err = st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&n)
	require.NoError(err)
	assert.Equal(2, n, "messages")
	err = st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages WHERE source_message_id LIKE '%html_%'").Scan(&n)
	require.NoError(err)
	assert.Equal(0, n, "html_ prefixed rows")
}

func TestImportDYI_FormatBoth(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	summary, err := ImportDYI(t.Context(), st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        "testdata/mixed",
		Format:         "both",
		AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)
	assert.False(summary.HardErrors, "HardErrors")
	var n int
	err = st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&n)
	require.NoError(err)
	assert.Equal(4, n, "messages")
	err = st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages WHERE source_message_id LIKE '%__html_%'").Scan(&n)
	require.NoError(err)
	assert.Equal(2, n, "html rows")
	// One conversation row, not two.
	err = st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversations WHERE source_conversation_id='inbox/eve_MIX'").Scan(&n)
	require.NoError(err)
	assert.Equal(1, n, "conversations")
}

func TestImportDYI_IsFromMe(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	_, err := ImportDYI(t.Context(), st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        "testdata/json_simple",
		Format:         formatAuto,
		AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)
	var ident string
	err = st.DB().QueryRowContext(
		t.Context(),
		"SELECT identifier FROM sources WHERE source_type='facebook_messenger'",
	).Scan(&ident)
	require.NoError(err)
	assert.Equal("test.user@facebook.messenger", ident, "identifier")
	// Messages authored by Test User should have is_from_me=1.
	var wesFromMe, aliceFromMe int
	err = st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM messages m
		WHERE m.is_from_me IS TRUE AND m.source_message_id LIKE 'inbox/alice_ABC123__%'
	`).Scan(&wesFromMe)
	require.NoError(err)
	assert.GreaterOrEqual(wesFromMe, 1, "wes is_from_me rows")
	err = st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM messages m
		WHERE m.is_from_me IS NOT TRUE AND m.source_message_id LIKE 'inbox/alice_ABC123__%'
	`).Scan(&aliceFromMe)
	require.NoError(err)
	assert.GreaterOrEqual(aliceFromMe, 1, "alice is_from_me=0 rows")
}

func TestImportDYI_LabelTaxonomy(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	_ = importFixture(t, st, "testdata/json_simple")
	// Messenger and Messenger / Inbox and Messenger / Archived must exist.
	for _, name := range []string{"Messenger", "Messenger / Inbox", "Messenger / Archived"} {
		var n int
		err := st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM labels WHERE name = ?"), name).Scan(&n)
		require.NoError(err)
		assert.Equal(1, n, "label %q count", name)
	}
	// Every inbox message has both Messenger and Messenger / Inbox labels.
	var n int
	err := st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM message_labels ml
		JOIN labels l ON l.id = ml.label_id
		JOIN messages m ON m.id = ml.message_id
		WHERE l.name = 'Messenger / Inbox'
		AND m.source_message_id LIKE 'inbox/alice_ABC123__%'
	`).Scan(&n)
	require.NoError(err)
	assert.Equal(3, n, "inbox labels on alice msgs")
	err = st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM message_labels ml
		JOIN labels l ON l.id = ml.label_id
		JOIN messages m ON m.id = ml.message_id
		WHERE l.name = 'Messenger / Archived'
		AND m.source_message_id LIKE 'archived_threads/zoe_ARCH__%'
	`).Scan(&n)
	require.NoError(err)
	assert.Equal(1, n, "archived labels on zoe msgs")
}

func TestImportDYI_WrongRoot(t *testing.T) {
	path := filepath.Join(writeMultiThreadFixture(t, 1), "your_activity_across_facebook", "messages")
	for _, tc := range []struct {
		name, root, format, want string
	}{
		{"wrong root", path, "", "no Messenger threads found in " + path},
		{"json", "testdata/html_simple", "json", "match format"},
		{"html", "testdata/json_simple", "html", "match format"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			_, err := ImportDYI(t.Context(), st, ImportOptions{Me: Address("Bob").Email, RootDir: tc.root, Format: tc.format})
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, filepath.Base(tc.root))
			sources, err := st.ListSourcesContext(t.Context(), "facebook_messenger")
			require.NoError(t, err)
			assert.Empty(t, sources)
		})
	}
}

func TestImportDYI_SelfParticipantSeeded(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "your_activity_across_facebook", "messages", "inbox", "ann_1")
	require.NoError(os.MkdirAll(dir, 0755))
	require.NoError(os.WriteFile(filepath.Join(dir, "message_1.json"), []byte("{"), 0600))
	summary, err := ImportDYI(t.Context(), st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        tmp,
		AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)
	assert.Equal(int64(1), summary.ThreadsSkipped)
	assert.Equal(int64(0), summary.MessagesProcessed, "MessagesProcessed")
	assert.False(summary.HardErrors, "HardErrors")
	var n int
	err = st.DB().QueryRowContext(
		t.Context(),
		st.Rebind("SELECT COUNT(*) FROM participants WHERE email_address = ? AND domain = 'facebook.messenger'"),
		"test.user@facebook.messenger",
	).Scan(&n)
	require.NoError(err)
	assert.Equal(1, n, "self participant count")
}

func TestImportDYI_MeAddressValidation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	for _, me := range []string{"user@example.com", "@facebook.messenger"} {
		_, err := ImportDYI(t.Context(), st, ImportOptions{
			Me:             me,
			RootDir:        "testdata/json_simple",
			AttachmentsDir: t.TempDir(),
		})
		require.Error(err)
		assert.Contains(err.Error(), "facebook.messenger", "error should mention facebook.messenger")
	}
	var n int
	err := st.DB().QueryRowContext(
		t.Context(),
		"SELECT COUNT(*) FROM sources WHERE source_type='facebook_messenger'",
	).Scan(&n)
	require.NoError(err)
	assert.Equal(0, n, "sources")
}

const (
	benchThreads           = 20
	benchMessagesPerThread = 250
)

// writeBenchExport generates BenchmarkImportDYI's export: direct and group
// threads with a photo on every 12th message, a reaction on every 5th, and
// some messages from someone who is no longer in the thread.
func writeBenchExport(b *testing.B) string {
	b.Helper()
	const inbox = "your_activity_across_facebook/messages/inbox"
	words := strings.Fields("lunch tomorrow maybe the garden train ticket photo river meeting late sorry great thanks dinner movie weekend")
	root := b.TempDir()
	for thread := range benchThreads {
		slug := fmt.Sprintf("thread_%03d", thread)
		photos := filepath.Join(root, inbox, slug, "photos")
		require.NoError(b, os.MkdirAll(photos, 0755))

		members := []string{"Test User", fmt.Sprintf("Friend %d", thread)}
		if thread%4 == 0 {
			members = append(members, "Alice", "Bob", "Carol", "Dave")
		}
		participants := make([]map[string]any, len(members))
		for i, name := range members {
			participants[i] = map[string]any{"name": name}
		}
		messages := make([]map[string]any, benchMessagesPerThread)
		for i := range messages {
			sender := members[i%len(members)]
			if thread%5 == 0 && i%50 == 49 {
				sender = "Departed Member"
			}
			message := map[string]any{
				"sender_name":  sender,
				"timestamp_ms": 1600000000000 + int64(thread)*1e9 + int64(i)*60000,
				"content":      fmt.Sprintf("%d %s", i, strings.Join(words[i%len(words):], " ")),
				"type":         "Generic",
			}
			if i%5 == 0 {
				message["reactions"] = []map[string]any{{"reaction": "+1", "actor": members[(i+1)%len(members)]}}
			}
			if i%12 == 0 {
				name := fmt.Sprintf("photo_%d.jpg", i)
				content := bytes.Repeat(fmt.Appendf(nil, "%s %s\n", slug, name), 1500)
				require.NoError(b, os.WriteFile(filepath.Join(photos, name), content, 0644))
				message["photos"] = []map[string]any{{"uri": path.Join(inbox, slug, "photos", name)}}
			}
			messages[i] = message
		}
		data, err := json.Marshal(map[string]any{"title": slug, "participants": participants, "messages": messages})
		require.NoError(b, err)
		require.NoError(b, os.WriteFile(filepath.Join(root, inbox, slug, "message_1.json"), data, 0644))
	}
	return root
}

// writeMultiThreadFixture lays out `n` inbox threads under a DYI root
// at tmp, each with a single short message. Threads are named
// "thread_{i}_OK" so that Discover sorts them deterministically.
func writeMultiThreadFixture(t *testing.T, n int) string {
	t.Helper()
	tmp := t.TempDir()
	for i := range n {
		name := fmt.Sprintf("thread_%02d_OK", i)
		threadPath := filepath.Join(tmp, "your_activity_across_facebook", "messages", "inbox", name)
		require.NoError(t, os.MkdirAll(threadPath, 0755))
		body := fmt.Sprintf(
			`{"participants":[{"name":"Test User"},{"name":"Friend %d"}],"messages":[`+
				`{"sender_name":"Friend %d","timestamp_ms":%d,"type":"Generic","content":"hello from %d"}`+
				`],"title":"Friend %d"}`,
			i, i, 1600000000000+int64(i)*60000, i, i,
		)
		require.NoError(t, os.WriteFile(filepath.Join(threadPath, "message_1.json"), []byte(body), 0644))
	}
	return tmp
}

func TestImportDYI_NewMessageDoesNotVersionThread(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := writeMultiThreadFixture(t, 1)
	require.Equal(t, int64(1), importFixture(t, st, root).MessagesAdded)

	file := filepath.Join(root, "your_activity_across_facebook/messages/inbox/thread_00_OK/message_1.json")
	body, err := os.ReadFile(file)
	require.NoError(t, err)
	reply := `{"sender_name":"Test User","timestamp_ms":1600000001000,"type":"Generic","content":"hello back"}`
	body = bytes.Replace(body, []byte(`],"title"`), []byte(`,`+reply+`],"title"`), 1)
	require.NoError(t, os.WriteFile(file, body, 0o644))
	importFixture(t, st, root)
	require.Equal(t, 2, countMessages(t, st, ""))

	var versions int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM message_raw_history").Scan(&versions))
	assert.Zero(t, versions)
}

// seedInterruptedImport records a stopped import that saved the given position.
// Unless saved names a root, it gets root and the threads root holds now.
func seedInterruptedImport(t *testing.T, st *store.Store, root string, saved fbmessengerCheckpoint) {
	t.Helper()
	require := require.New(t)
	if saved.RootDir == "" {
		threads, err := Discover(root)
		require.NoError(err)
		saved.RootDir = root
		saved.ThreadPrefix = threadPrefixes(threads)[saved.ThreadIndex]
	}
	src, err := st.GetOrCreateSource("facebook_messenger", "test.user@facebook.messenger")
	require.NoError(err)
	syncID, err := st.StartSync(src.ID, "import-messenger")
	require.NoError(err)
	token, err := json.Marshal(saved)
	require.NoError(err)
	require.NoError(st.UpdateSyncCheckpoint(syncID, &store.Checkpoint{PageToken: string(token)}))
	require.NoError(st.FailSync(syncID, "context canceled"))
}

// TestImportDYI_ResumeFromCheckpoint seeds a failed sync with a prior
// fbmessengerCheckpoint pointing past the first thread, then runs
// ImportDYI and verifies that (a) WasResumed is true and (b) the
// already-processed thread is skipped on the second run (while still
// present in the store from the first run so idempotence holds).
func TestImportDYI_ResumeFromCheckpoint(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	root := writeMultiThreadFixture(t, 3)

	// First run: import everything. This populates the DB and leaves
	// no checkpoint (CompleteSync clears cursor_before in practice
	// because we only read when there's an *active* run; a completed
	// run is fine to coexist).
	first := importFixture(t, st, root)
	assert.False(first.WasResumed, "first run WasResumed")
	require.Equal(int64(3), first.MessagesAdded, "first run MessagesAdded")
	require.Equal(3, first.ThreadsProcessed, "first run ThreadsProcessed")

	// Simulate an interrupted run with a checkpoint whose ThreadIndex == 2
	// (two threads already done).
	seedInterruptedImport(t, st, root, fbmessengerCheckpoint{
		ThreadIndex: 2, UnreadDates: 3, UnreadDateExample: "Jan 06, 2025 10:00:15 am",
	})

	// Second run: should detect the active checkpoint and resume,
	// processing only the 3rd thread.
	before := snapshotRowCounts(t, st)
	second := importFixture(t, st, root)
	after := snapshotRowCounts(t, st)

	assert.Equal(3, second.UnreadDates)
	assert.Equal("Jan 06, 2025 10:00:15 am", second.UnreadDateExample)
	assert.True(second.WasResumed, "second run WasResumed")
	assert.Equal(1, second.ThreadsProcessed, "second run ThreadsProcessed (only last thread)")
	// Idempotence: row counts must not change (source_message_id
	// dedupes the one re-imported thread if it were processed; but
	// here the resume skip means it is not touched at all).
	for k, v := range before {
		assert.Equal(v, after[k], "%s", k)
	}
	// All three threads must still be present.
	var n int
	err := st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM conversations WHERE source_conversation_id LIKE 'inbox/thread_%_OK'`,
	).Scan(&n)
	require.NoError(err)
	assert.Equal(3, n, "conversations")
}

// TestImportDYI_ResumeWrongRootRejected verifies that a prior
// checkpoint for a different RootDir is rejected.
func TestImportDYI_ResumeWrongRootRejected(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := writeMultiThreadFixture(t, 2)

	seedInterruptedImport(t, st, root, fbmessengerCheckpoint{RootDir: "/some/other/dir", ThreadIndex: 1})

	_, err := ImportDYI(t.Context(), st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        root,
		AttachmentsDir: t.TempDir(),
	})
	require.Error(err, "expected error for wrong root")
	assert.Contains(t, err.Error(), "different root")
}

// TestImportDYI_ResumeFromFailedSync verifies that a checkpoint saved
// before FailSync is still found on the next run, so interrupted imports
// can resume instead of restarting from scratch.
func TestImportDYI_ResumeFromFailedSync(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	root := writeMultiThreadFixture(t, 3)

	// First run: import everything.
	first := importFixture(t, st, root)
	require.Equal(int64(3), first.MessagesAdded, "first run MessagesAdded")

	// Simulate a failed (interrupted) sync: create a sync run, save a
	// checkpoint, then mark it failed — mimicking what happens when the
	// user hits Ctrl-C.
	seedInterruptedImport(t, st, root, fbmessengerCheckpoint{ThreadIndex: 2})

	// The next run must find the failed sync's checkpoint and resume.
	second := importFixture(t, st, root)
	assert.True(second.WasResumed, "second run WasResumed")
	assert.Equal(1, second.ThreadsProcessed, "second run ThreadsProcessed (only last thread)")
}

// TestImportDYI_ResumeFromFirstThreadCheckpoint verifies that a
// checkpoint saved while still processing the first thread
// (ThreadIndex == 0) is treated as resumable rather than ignored.
// source_message_id dedup covers the data path; this test asserts the
// UX-visible state (WasResumed true and cumulative counters carried
// forward) so a user-visible interrupt during thread 0 is reflected in
// the next run's summary.
func TestImportDYI_ResumeFromFirstThreadCheckpoint(t *testing.T) {
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	root := writeMultiThreadFixture(t, 2)

	// Seed a failed sync whose checkpoint is mid-first-thread.
	seedInterruptedImport(t, st, root, fbmessengerCheckpoint{MessagesProcessed: 1, MessagesAdded: 1})

	summary := importFixture(t, st, root)
	assert.True(summary.WasResumed, "WasResumed should be true for first-thread checkpoint")
	// Cumulative counters must carry over from the prior run.
	assert.Equal(int64(3), summary.MessagesProcessed, "one carried over and two processed now")
	assert.Equal(int64(3), summary.MessagesAdded, "one carried over and two added now")
}

func TestImportDYI_InvalidFormatRejected(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := writeMultiThreadFixture(t, 1)
	_, err := ImportDYI(t.Context(), st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        root,
		AttachmentsDir: t.TempDir(),
		Format:         "jsno",
	})
	require.Error(t, err, "expected error for invalid format")
	assert.Contains(t, err.Error(), "unknown --format")
}

// An import that cannot use the saved position reads the export from the start,
// so the saved totals must not be added to its own or use up its limit.
func TestImportDYI_UnusablePositionRestartsTotals(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed func(t *testing.T, st *store.Store, root string)
	}{
		{"position past the end of a shrunken export", func(t *testing.T, st *store.Store, root string) {
			t.Helper()
			extra := filepath.Join(root, "your_activity_across_facebook/messages/inbox/thread_02_OK")
			require.NoError(t, os.Mkdir(extra, 0o755))
			writeMessengerFile(t, extra, messengerJSON(""))
			seedInterruptedImport(t, st, root, fbmessengerCheckpoint{ThreadIndex: 3, MessagesProcessed: 2, MessagesAdded: 2})
			require.NoError(t, os.RemoveAll(extra))
		}},
		{"position saved without its threads by an earlier version", func(t *testing.T, st *store.Store, root string) {
			t.Helper()
			seedInterruptedImport(t, st, root, fbmessengerCheckpoint{RootDir: root, MessagesProcessed: 2, MessagesAdded: 2})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			root := writeMultiThreadFixture(t, 2)
			tc.seed(t, st, root)

			summary, err := ImportDYI(t.Context(), st, ImportOptions{
				Me: "test.user@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir(), Limit: 2,
			})
			require.NoError(err)
			assert.False(summary.WasResumed)
			assert.Equal(int64(2), summary.MessagesProcessed)
			assert.Equal(int64(2), summary.MessagesAdded)
			assert.Equal([]string{"hello from 0", "hello from 1"}, storedBodies(t, st))
		})
	}
}

// TestImportDYI_StaleFailedCheckpointIgnoredAfterCompletion verifies that a
// failed run's checkpoint is not used to resume a later import once a
// successful run has occurred since. Without the fix,
// GetLatestCheckpointedSync would still return the older failed run because
// its status filter (running/failed) excluded the more recent completed
// run, and a re-import would silently resume from the stale checkpoint
// and skip threads already covered by the successful run.
func TestImportDYI_StaleFailedCheckpointIgnoredAfterCompletion(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	root := writeMultiThreadFixture(t, 3)

	// Seed a failed sync with a checkpoint pointing past thread 0.
	seedInterruptedImport(t, st, root, fbmessengerCheckpoint{ThreadIndex: 2, MessagesProcessed: 2, MessagesAdded: 2})

	// Run a successful import after the failed run. This becomes the
	// latest sync, so a future re-import must NOT resume from the older
	// failed checkpoint.
	first := importFixture(t, st, root)
	require.Equal(int64(3), first.MessagesAdded, "first run MessagesAdded")

	second := importFixture(t, st, root)
	assert.False(second.WasResumed,
		"stale failed checkpoint resumed despite later completed run")
	assert.Equal(3, second.ThreadsProcessed,
		"ThreadsProcessed (full re-scan)")
}

// TestImportDYI_SynthesizedSenderLinkedToConversation verifies that when a
// message's sender_name is not in the thread's participants array (a
// system/orphan sender), the synthesized participant is still linked to the
// conversation via conversation_participants. Regression for the case where
// senderID was recorded on the message but not joined to the conversation,
// skewing participant-based analytics.
func TestImportDYI_SynthesizedSenderLinkedToConversation(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	tmp := t.TempDir()
	threadDir := filepath.Join(tmp, "your_activity_across_facebook", "messages", "inbox", "alice_ORPH")
	require.NoError(os.MkdirAll(threadDir, 0o755))
	fixture := map[string]any{
		"participants": []map[string]any{
			{"name": "Test User"},
			{"name": "Alice Example"},
		},
		"messages": []map[string]any{
			{
				"sender_name":  "Alice Example",
				"timestamp_ms": 1600000000000,
				"content":      "hi",
				"type":         "Generic",
			},
			{
				// Orphan sender: not in participants.
				"sender_name":  "Facebook User",
				"timestamp_ms": 1600000001000,
				"content":      "system message",
				"type":         "Generic",
			},
		},
		"title":                "Alice Example",
		"is_still_participant": true,
		"thread_type":          "Regular",
		"thread_path":          "inbox/alice_ORPH",
	}
	data, err := json.Marshal(fixture)
	require.NoError(err)
	require.NoError(os.WriteFile(filepath.Join(threadDir, "message_1.json"), data, 0o644))
	_, err = ImportDYI(t.Context(), st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        tmp,
		AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)

	// The synthesized "Facebook User" sender must be linked to the
	// conversation via conversation_participants, not just present as
	// sender_id on its message.
	var n int
	err = st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM conversation_participants cp
		JOIN participants p ON p.id = cp.participant_id
		WHERE cp.conversation_id = (
			SELECT id FROM conversations WHERE source_conversation_id = 'inbox/alice_ORPH'
		)
		AND p.email_address = 'facebook.user@facebook.messenger'
	`).Scan(&n)
	require.NoError(err)
	assert.Equal(t, 1, n, "orphan sender not linked to conversation")
}

// TestImportDYI_SenderIDPreservedOnReimport verifies that re-importing a
// thread whose message sender no longer resolves (e.g. the participant
// was renamed or the second import uses a different fixture) does not
// null-out the previously-recorded messages.sender_id, display name, or
// is_from_me flag. The importer reads any existing sender data and reuses
// it when the current run can't produce one.
func TestImportDYI_SenderIDPreservedOnReimport(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	tmp := t.TempDir()
	threadDir := filepath.Join(tmp, "your_activity_across_facebook", "messages", "inbox", "alice_PRES")
	require.NoError(os.MkdirAll(threadDir, 0o755))

	write := func(msg0Sender, msg1Sender string) {
		fixture := map[string]any{
			"participants": []map[string]any{
				{"name": "Test User"},
				{"name": "Alice Example"},
			},
			"messages": []map[string]any{
				{
					"sender_name":  msg0Sender,
					"timestamp_ms": 1600000000000,
					"content":      "from alice",
					"type":         "Generic",
				},
				{
					"sender_name":  msg1Sender,
					"timestamp_ms": 1600000001000,
					"content":      "from me",
					"type":         "Generic",
				},
			},
			"title":                "Alice Example",
			"is_still_participant": true,
			"thread_type":          "Regular",
			"thread_path":          "inbox/alice_PRES",
		}
		data, err := json.Marshal(fixture)
		require.NoError(err)
		require.NoError(os.WriteFile(filepath.Join(threadDir, "message_1.json"), data, 0o644))
	}

	// First import: message 0 from Alice, message 1 from Test User (self).
	write("Alice Example", "Test User")
	_, err := ImportDYI(t.Context(), st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        tmp,
		AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)

	type snap struct {
		senderID sql.NullInt64
		isFromMe bool
		fromName sql.NullString
		fromPID  sql.NullInt64
	}
	capture := func(messageID int64) snap {
		t.Helper()
		var s snap
		err := st.DB().QueryRowContext(
			t.Context(),
			st.Rebind(`SELECT sender_id, is_from_me FROM messages WHERE id = ?`),
			messageID,
		).Scan(&s.senderID, &s.isFromMe)
		require.NoError(err, "messages row for %d", messageID)
		err = st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT mr.display_name, mr.participant_id
			FROM message_recipients mr
			JOIN messages m ON m.id = mr.message_id
			WHERE m.id = ? AND mr.recipient_type = 'from'
		`), messageID).Scan(&s.fromName, &s.fromPID)
		require.NoError(err, "from recipient for %d", messageID)
		return s
	}

	aliceID := messageIDAt(t, st, "inbox/alice_PRES", 0)
	selfID := messageIDAt(t, st, "inbox/alice_PRES", 1)
	aliceBefore := capture(aliceID)
	selfBefore := capture(selfID)
	require.True(aliceBefore.senderID.Valid, "alice msg setup: senderID")
	require.False(aliceBefore.isFromMe, "alice msg setup: isFromMe")
	require.True(selfBefore.senderID.Valid, "self msg setup: senderID")
	require.True(selfBefore.isFromMe, "self msg setup: isFromMe")

	// Second import: both sender_names stripped so the current run can't
	// resolve them. The importer must preserve prior sender_id, is_from_me,
	// and message_recipients for both messages.
	write("", "")
	summary, err := ImportDYI(t.Context(), st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        tmp,
		AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)
	// Rehydrated self-authored messages must still count toward
	// FromMeCount so the CLI doesn't warn about a --me mismatch.
	assert.GreaterOrEqual(summary.FromMeCount, int64(1), "FromMeCount on rehydration")

	aliceAfter := capture(aliceID)
	selfAfter := capture(selfID)

	assert.True(aliceAfter.senderID.Valid, "alice sender_id not preserved")
	assert.Equal(aliceBefore.senderID.Int64, aliceAfter.senderID.Int64, "alice sender_id not preserved")
	assert.False(aliceAfter.isFromMe, "alice is_from_me flipped to true")
	assert.True(aliceAfter.fromName.Valid)
	assert.Equal("Alice Example", aliceAfter.fromName.String, "alice from display_name")
	assert.True(aliceAfter.fromPID.Valid, "alice from participant_id valid")
	assert.Equal(aliceBefore.senderID.Int64, aliceAfter.fromPID.Int64, "alice from participant_id not preserved")

	assert.True(selfAfter.senderID.Valid, "self sender_id not preserved")
	assert.Equal(selfBefore.senderID.Int64, selfAfter.senderID.Int64, "self sender_id not preserved")
	assert.True(selfAfter.isFromMe, "self is_from_me not preserved (flipped to false)")
	// The self participant is seeded with an empty participants.display_name,
	// so rehydration must fall back to the prior message_recipients display
	// name rather than clobbering it with "".
	assert.True(selfAfter.fromName.Valid)
	assert.Equal("Test User", selfAfter.fromName.String, "self from display_name")

	// The account owner must NOT appear in "to" for the self-authored
	// message — otherwise the dropped is_from_me flag would inflate
	// participant analytics and cause self-to-self recipient rows.
	var selfInTo int
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM message_recipients mr
		JOIN messages m ON m.id = mr.message_id
		WHERE m.id = ?
		  AND mr.recipient_type = 'to'
		  AND mr.participant_id = ?
	`), selfID, selfBefore.senderID.Int64).Scan(&selfInTo)
	require.NoError(err)
	assert.Equal(0, selfInTo, "self participant appeared in 'to' for self-authored message")
}

// TestImportDYI_ReimportRepairsConversationParticipant verifies that a
// conversation missing a participant row (the pre-fix state for databases
// imported before synthesized senders were linked) gets re-linked on a
// subsequent import via the sender_id-preservation rehydration path.
func TestImportDYI_ReimportRepairsConversationParticipant(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	tmp := t.TempDir()
	threadDir := filepath.Join(tmp, "your_activity_across_facebook", "messages", "inbox", "alice_REPAIR")
	require.NoError(os.MkdirAll(threadDir, 0o755))
	// The sender "Facebook User" is intentionally NOT in the participants
	// list, so the message goes through the synthesized-sender path. Only
	// the rehydration branch (not the thread-participants loop) would
	// re-link this participant on a later re-import.
	fixture := map[string]any{
		"participants": []map[string]any{
			{"name": "Test User"},
			{"name": "Alice Example"},
		},
		"messages": []map[string]any{
			{
				"sender_name":  "Facebook User",
				"timestamp_ms": 1600000000000,
				"content":      "system message",
				"type":         "Generic",
			},
		},
		"title":                "Alice Example",
		"is_still_participant": true,
		"thread_type":          "Regular",
		"thread_path":          "inbox/alice_REPAIR",
	}
	data, err := json.Marshal(fixture)
	require.NoError(err)
	writeFixture := func() {
		require.NoError(os.WriteFile(filepath.Join(threadDir, "message_1.json"), data, 0o644))
	}

	writeFixture()
	_, err = ImportDYI(t.Context(), st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        tmp,
		AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)
	var orphanID int64
	messageID := messageIDAt(t, st, "inbox/alice_REPAIR", 0)
	err = st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT sender_id FROM messages WHERE id = ?`), messageID,
	).Scan(&orphanID)
	require.NoError(err)

	// Simulate the pre-fix DB state: delete the synthesized sender's
	// conversation_participants row while leaving the message sender_id
	// intact. This is the scenario a database imported before synthesized
	// senders were linked would end up in.
	var convID int64
	err = st.DB().QueryRowContext(
		t.Context(),
		`SELECT id FROM conversations WHERE source_conversation_id = 'inbox/alice_REPAIR'`,
	).Scan(&convID)
	require.NoError(err)
	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind(`DELETE FROM conversation_participants WHERE conversation_id = ? AND participant_id = ?`),
		convID, orphanID,
	)
	require.NoError(err)

	// Re-import with sender_name stripped so the current run can't
	// synthesize the orphan — rehydration is the only path that can
	// recover the participant link.
	fixtureMsgs, ok := fixture["messages"].([]map[string]any)
	require.True(ok, "messages is []map[string]any")
	fixtureMsgs[0]["sender_name"] = ""
	data, err = json.Marshal(fixture)
	require.NoError(err)
	writeFixture()
	_, err = ImportDYI(t.Context(), st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        tmp,
		AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)

	var n int
	err = st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT COUNT(*) FROM conversation_participants WHERE conversation_id = ? AND participant_id = ?`),
		convID, orphanID,
	).Scan(&n)
	require.NoError(err)
	assert.Equal(t, 1, n, "conversation_participants not repaired on re-import")
}

// BenchmarkImportDYI times one import of a generated export into an empty
// SQLite archive, and a repeat of that import into the same archive.
func BenchmarkImportDYI(b *testing.B) {
	root := writeBenchExport(b)
	for _, bc := range []struct {
		name   string
		repeat bool
	}{{name: "First"}, {name: "Repeat", repeat: true}} {
		b.Run(bc.name, func(b *testing.B) {
			for b.Loop() {
				b.StopTimer()
				st, err := store.OpenForTest(b.Context(), filepath.Join(b.TempDir(), "archive.db"))
				require.NoError(b, err)
				require.NoError(b, st.InitSchema())
				opts := ImportOptions{Me: "test.user@facebook.messenger", RootDir: root, AttachmentsDir: b.TempDir()}
				if bc.repeat {
					_, err := ImportDYI(b.Context(), st, opts)
					require.NoError(b, err)
				}
				b.StartTimer()
				summary, err := ImportDYI(b.Context(), st, opts)
				b.StopTimer()
				require.NoError(b, err)
				assert.Zero(b, summary.Errors)
				assert.Equal(b, int64(benchThreads*benchMessagesPerThread), summary.MessagesProcessed)
				assert.Equal(b, benchThreads*benchMessagesPerThread, countMessages(b, st, ""))
				require.NoError(b, st.Close())
				b.StartTimer()
			}
		})
	}
}

func TestImportDYI_MessageRequestIsNotTheContactOfThatName(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	write := func(thread string) {
		t.Helper()
		reaction := ""
		if thread == "message_requests/alice_3" {
			reaction = `,"reactions":[{"reaction":"x","actor":"Alice Example"},{"reaction":"y","actor":"Bob Unlisted"}]`
		}
		dir := filepath.Join(root, "your_activity_across_facebook", "messages", thread)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.json"), []byte(`{"participants":[{"name":"Test User"},{"name":"Alice Example"}],
			"messages":[{"sender_name":"Test User","timestamp_ms":1600000060000,"content":"Who is this?","type":"Generic"`+reaction+`},
				{"sender_name":"Alice Example","timestamp_ms":1600000000000,"content":"Hello","type":"Generic"}],"title":"Alice Example"}`), 0o600))
	}
	threads := []string{"inbox/alice_1", "archived_threads/alice_2", "message_requests/alice_3", "filtered_threads/alice_4"}
	for _, thread := range threads {
		write(thread)
	}
	importFixture(t, st, root)
	senders := func(index int) []int64 {
		ids := make([]int64, len(threads))
		for i, thread := range threads {
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE id = ?`), messageIDAt(t, st, thread, index)).Scan(&ids[i]))
		}
		return ids
	}
	alice, me := senders(0), senders(1)
	assert.Equal(t, alice[0], alice[1], "the same contact")
	assert.NotEqual(t, alice[0], alice[2])
	assert.NotEqual(t, alice[0], alice[3])
	assert.NotEqual(t, alice[2], alice[3])
	assert.Equal(t, []int64{me[0], me[0], me[0], me[0]}, me, "the owner is the same in every thread")
	importFixture(t, st, root)
	assert.Equal(t, alice, senders(0), "a second import finds the same contacts")

	// An archive of an earlier version, which gave the request to the contact.
	// The export no longer has the first message.
	request := messageIDAt(t, st, threads[2], 0)
	for _, query := range []string{
		`UPDATE messages SET sender_id = ? WHERE sender_id = ?`,
		`UPDATE message_recipients SET participant_id = ? WHERE participant_id = ?`,
		`UPDATE conversation_participants SET participant_id = ? WHERE participant_id = ?`,
		`UPDATE reactions SET participant_id = ? WHERE participant_id = ?`,
	} {
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(query), alice[0], alice[2])
		require.NoError(t, err)
	}
	bob, err := st.EnsureParticipant("bob.unlisted@"+Domain, "Bob, renamed", Domain)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE reactions SET participant_id = ? WHERE reaction_value = 'y'`), bob)
	require.NoError(t, err)
	dir := filepath.Join(root, "your_activity_across_facebook", "messages", threads[2])
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.json"), []byte(`{"participants":[{"name":"Test User"},{"name":"Alice Example"}],
		"messages":[{"sender_name":"Test User","timestamp_ms":1600000060000,"content":"Who is this?","type":"Generic","reactions":[{"reaction":"x","actor":"Alice Example"},{"reaction":"y","actor":"Bob Unlisted"}]}],"title":"Alice Example"}`), 0o600))
	importFixture(t, st, root)
	assert.Equal(t, alice, senders(0))
	count := func(query string, args ...any) int {
		var n int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(query), args...).Scan(&n))
		return n
	}
	for _, table := range []string{"message_recipients", "reactions"} {
		assert.Zero(t, count(`SELECT COUNT(*) FROM `+table+` x JOIN messages m ON m.id = x.message_id WHERE x.participant_id = ?
			AND m.conversation_id = (SELECT conversation_id FROM messages WHERE id = ?)`, alice[0], request), table)
	}
	assert.Equal(t, 2, count(`SELECT COUNT(*) FROM reactions`), "each reaction is there once")
	assert.Zero(t, count(`SELECT COUNT(*) FROM reactions WHERE participant_id = ?`, bob), "also from people the thread does not list")
	assert.Equal(t, 2, count(`SELECT COUNT(*) FROM conversation_participants WHERE participant_id = ?`, alice[0]), "the contact keeps their own two chats")
	assert.Equal(t, 1, count(`SELECT COUNT(*) FROM conversation_participants WHERE participant_id = ?`, alice[2]))
}

func TestImportDYI_NonLatinOwnerAndSurnames(t *testing.T) {
	t.Run("non-Latin owner messages are outgoing", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		ownerAddr := Address("小林").Email
		writeThread := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "robin_1")
		require.NoError(os.MkdirAll(writeThread, 0755))
		// Encode UTF-8 as Facebook mojibake JSON strings.
		payload := `{"participants":[{"name":"\u00e5\u00b0\u008f\u00e6\u009e\u0097"},{"name":"Robin"}],"messages":[
			{"sender_name":"\u00e5\u00b0\u008f\u00e6\u009e\u0097","timestamp_ms":1600000000000,"content":"Ready?","type":"Generic"},
			{"sender_name":"Robin","timestamp_ms":1600000060000,"content":"Yes","type":"Generic"}
		],"title":"Robin"}`
		require.NoError(os.WriteFile(filepath.Join(writeThread, "message_1.json"), []byte(payload), 0600))

		summary, err := ImportDYI(t.Context(), st, ImportOptions{
			Me:             ownerAddr,
			RootDir:        root,
			AttachmentsDir: t.TempDir(),
		})
		require.NoError(err)
		assert.EqualValues(2, summary.MessagesAdded)
		assert.EqualValues(1, summary.FromMeCount)

		var fromMeReady, fromMeYes bool
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT is_from_me FROM messages WHERE snippet = 'Ready?'`).Scan(&fromMeReady))
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT is_from_me FROM messages WHERE snippet = 'Yes'`).Scan(&fromMeYes))
		assert.True(fromMeReady)
		assert.False(fromMeYes)
	})

	t.Run("distinct non-Latin surnames remain separate participants", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		threads := map[string]string{
			"alex_wang_1": `{"participants":[{"name":"Test User"},{"name":"Alex \u00e7\u008e\u008b"}],"messages":[{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"Dentist appointment","type":"Generic"}],"title":"Alex \u00e7\u008e\u008b"}`,
			"alex_li_2":   `{"participants":[{"name":"Test User"},{"name":"Alex \u00e6\u009d\u008e"}],"messages":[{"sender_name":"Alex \u00e6\u009d\u008e","timestamp_ms":1600000060000,"content":"Bookstore delivery","type":"Generic"}],"title":"Alex \u00e6\u009d\u008e"}`,
			"alex_chen_3": `{"participants":[{"name":"Test User"},{"name":"Alex Chen"}],"messages":[{"sender_name":"Alex Chen","timestamp_ms":1600000120000,"content":"School pickup","type":"Generic"}],"title":"Alex Chen"}`,
		}
		for dir, body := range threads {
			p := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", dir)
			require.NoError(os.MkdirAll(p, 0755))
			require.NoError(os.WriteFile(filepath.Join(p, "message_1.json"), []byte(body), 0600))
		}
		importFixture(t, st, root)

		var wangID, liID, chenID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Dentist appointment'`).Scan(&wangID))
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Bookstore delivery'`).Scan(&liID))
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'School pickup'`).Scan(&chenID))
		assert.NotEqual(wangID, liID)
		assert.NotEqual(wangID, chenID)
		assert.NotEqual(liID, chenID)
	})
}

func TestImportDYI_ExistingMixedScriptOwnerAndParticipantMigration(t *testing.T) {
	t.Run("legacy unhashed owner --me keeps outgoing ownership and switching --me migrates source", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "bob_1")
		require.NoError(os.MkdirAll(chat, 0755))
		payload := `{"participants":[{"name":"Alex \u00e7\u008e\u008b"},{"name":"Bob"}],"messages":[
			{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"Outgoing from Alex Wang","type":"Generic"},
			{"sender_name":"Bob","timestamp_ms":1600000060000,"content":"Reply from Bob","type":"Generic"}
		],"title":"Bob"}`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.json"), []byte(payload), 0600))

		// Re-importing with the legacy unhashed --me preserves outgoing ownership.
		legacyOpts := ImportOptions{Me: "alex@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir()}
		s1, err := ImportDYI(t.Context(), st, legacyOpts)
		require.NoError(err)
		assert.EqualValues(1, s1.FromMeCount)
		assert.Equal(2, countMessages(t, st, ""))

		// Switching --me to the new hashed address migrates the existing source in place.
		hashedOpts := ImportOptions{Me: Address("Alex 王").Email, RootDir: root, AttachmentsDir: t.TempDir()}
		s2, err := ImportDYI(t.Context(), st, hashedOpts)
		require.NoError(err)
		assert.EqualValues(1, s2.FromMeCount)
		assert.Equal(2, countMessages(t, st, ""), "switching --me must not duplicate messages")

		var srcCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sources WHERE source_type = 'facebook_messenger'`).Scan(&srcCount))
		assert.Equal(1, srcCount)
	})

	t.Run("legacy mixed-script participant migrates cleanly without extra members or duplicate reactions", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "alex_wang_1")
		require.NoError(os.MkdirAll(chat, 0755))
		payload := `{"participants":[{"name":"Test User"},{"name":"Alex \u00e7\u008e\u008b"}],"messages":[
			{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"Dentist appointment","type":"Generic","reactions":[{"reaction":"\u00e2\u009d\u00a4","actor":"Alex \u00e7\u008e\u008b"}]}
		],"title":"Alex \u00e7\u008e\u008b"}`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.json"), []byte(payload), 0600))

		importFixture(t, st, root)

		// Rewrite the archived contact back to the pre-hash alex@facebook.messenger address.
		legacyPID, err := st.EnsureParticipant("alex@facebook.messenger", "Alex 王", Domain)
		require.NoError(err)
		var newPID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM participants WHERE email_address = ?`), Address("Alex 王").Email).Scan(&newPID))
		for _, q := range []string{
			`UPDATE messages SET sender_id = ? WHERE sender_id = ?`,
			`UPDATE message_recipients SET participant_id = ?, email_address = 'alex@facebook.messenger' WHERE participant_id = ?`,
			`UPDATE conversation_participants SET participant_id = ? WHERE participant_id = ?`,
			`UPDATE reactions SET participant_id = ? WHERE participant_id = ?`,
		} {
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(q), legacyPID, newPID)
			require.NoError(err)
		}

		// Re-import must migrate cleanly to 2 members and 1 reaction.
		importFixture(t, st, root)
		var members, reactions int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversation_participants`).Scan(&members))
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&reactions))
		assert.Equal(2, members)
		assert.Equal(1, reactions)
	})
}

func TestImportDYI_OwnerMigrationIdentityAndUppercaseMe(t *testing.T) {
	t.Run("migrating owner to hashed address replaces confirmed identity and keeps replies inbound", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "bob_reply")
		require.NoError(os.MkdirAll(chat, 0755))
		payload := `{"participants":[{"name":"Alex \u00e7\u008e\u008b"},{"name":"Bob"}],"messages":[
			{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"Sent by Alex Wang","type":"Generic"},
			{"sender_name":"Bob","timestamp_ms":1600000060000,"content":"Reply from Bob","type":"Generic"}
		],"title":"Bob"}`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.json"), []byte(payload), 0600))

		_, err := ImportDYI(t.Context(), st, ImportOptions{Me: "alex@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir()})
		require.NoError(err)
		assert.Equal(activityrecord.DirectionInbound, testutil.MessageDirection(t, st, "Reply from Bob"))

		_, err = ImportDYI(t.Context(), st, ImportOptions{Me: Address("Alex 王").Email, RootDir: root, AttachmentsDir: t.TempDir()})
		require.NoError(err)
		assert.Equal(activityrecord.DirectionInbound, testutil.MessageDirection(t, st, "Reply from Bob"))
	})

	t.Run("unchanged uppercase --me reuses existing source without duplicates", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "upper_me")
		require.NoError(os.MkdirAll(chat, 0755))
		payload := `{"participants":[{"name":"Test User"},{"name":"Bob"}],"messages":[
			{"sender_name":"Test User","timestamp_ms":1600000000000,"content":"Hello","type":"Generic"}
		],"title":"Bob"}`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.json"), []byte(payload), 0600))

		// Pre-create source with uppercase identifier (as origin/main did).
		opts := ImportOptions{Me: "Test.User@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir()}
		_, err := ImportDYI(t.Context(), st, opts)
		require.NoError(err)
		_, err = ImportDYI(t.Context(), st, opts)
		require.NoError(err)
		var srcCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sources WHERE source_type = 'facebook_messenger'`).Scan(&srcCount))
		assert.Equal(1, srcCount)
		assert.Equal(1, countMessages(t, st, ""))
	})

	t.Run("source owner migration rolls back atomically on failure", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewSQLiteTestStore(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "bob_atomic")
		require.NoError(os.MkdirAll(chat, 0755))
		payload := `{"participants":[{"name":"Alex \u00e7\u008e\u008b"},{"name":"Bob"}],"messages":[
			{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"Sent by Alex Wang","type":"Generic"},
			{"sender_name":"Bob","timestamp_ms":1600000060000,"content":"Reply from Bob","type":"Generic"}
		],"title":"Bob"}`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.json"), []byte(payload), 0600))

		_, err := ImportDYI(t.Context(), st, ImportOptions{Me: "alex@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir()})
		require.NoError(err)

		// Force a failure late in the migration transaction (during account_identities cleanup).
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_identity_delete BEFORE DELETE ON account_identities BEGIN SELECT RAISE(ABORT, 'identity failure'); END`)
		require.NoError(err)

		_, err = ImportDYI(t.Context(), st, ImportOptions{Me: Address("Alex 王").Email, RootDir: root, AttachmentsDir: t.TempDir()})
		require.Error(err)

		// Source identifier, participant attribution, and confirmed identity must all remain at the legacy address.
		var identifier string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT identifier FROM sources WHERE source_type = 'facebook_messenger'`).Scan(&identifier))
		assert.Equal("alex@facebook.messenger", identifier)

		var senderEmail string
		require.NoError(st.DB().QueryRowContext(t.Context(), `
			SELECT p.email_address FROM messages m
			JOIN participants p ON p.id = m.sender_id
			WHERE m.snippet = 'Sent by Alex Wang'`).Scan(&senderEmail))
		assert.Equal("alex@facebook.messenger", senderEmail)

		var identAddr string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT address FROM account_identities`).Scan(&identAddr))
		assert.Equal("alex@facebook.messenger", identAddr)
	})

	t.Run("active sync or wrong checkpoint root does not rename legacy source", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "bob_sync")
		require.NoError(os.MkdirAll(chat, 0755))
		payload := `{"participants":[{"name":"Alex \u00e7\u008e\u008b"},{"name":"Bob"}],"messages":[
			{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"Sent by Alex Wang","type":"Generic"}
		],"title":"Bob"}`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.json"), []byte(payload), 0600))

		_, err := ImportDYI(t.Context(), st, ImportOptions{Me: "alex@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir()})
		require.NoError(err)

		src, err := st.GetSourceByIdentifier(t.Context(), "alex@facebook.messenger")
		require.NoError(err)
		activeSyncID, err := st.StartSyncContext(t.Context(), src.ID, "import-messenger")
		require.NoError(err)

		_, err = ImportDYI(t.Context(), st, ImportOptions{Me: Address("Alex 王").Email, RootDir: root, AttachmentsDir: t.TempDir()})
		require.Error(err)
		var identifier string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT identifier FROM sources WHERE id = ?`), src.ID).Scan(&identifier))
		assert.Equal("alex@facebook.messenger", identifier, "active-sync rejection must leave legacy source untouched")

		require.NoError(st.CompleteSyncContext(t.Context(), activeSyncID, ""))
	})

	t.Run("uppercase legacy source migrates and preserves manual signal and confirmed_at", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "bob_upper")
		require.NoError(os.MkdirAll(chat, 0755))
		payload := `{"participants":[{"name":"Alex \u00e7\u008e\u008b"},{"name":"Bob"}],"messages":[
			{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"Sent by Alex Wang","type":"Generic"}
		],"title":"Bob"}`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.json"), []byte(payload), 0600))

		_, err := ImportDYI(t.Context(), st, ImportOptions{Me: "Alex@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir()})
		require.NoError(err)
		src, err := st.GetSourceByIdentifier(t.Context(), "Alex@facebook.messenger")
		require.NoError(err)
		require.NoError(st.AddAccountIdentityContext(t.Context(), src.ID, "alex@facebook.messenger", "manual"))
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE account_identities SET confirmed_at = '2024-01-02 03:04:05' WHERE source_id = ?`), src.ID)
		require.NoError(err)

		_, err = ImportDYI(t.Context(), st, ImportOptions{Me: Address("Alex 王").Email, RootDir: root, AttachmentsDir: t.TempDir()})
		require.NoError(err)

		var srcCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sources WHERE source_type = 'facebook_messenger'`).Scan(&srcCount))
		assert.Equal(1, srcCount)
		assert.Equal(1, countMessages(t, st, ""))

		idents, err := st.ListAccountIdentitiesContext(t.Context(), src.ID)
		require.NoError(err)
		require.Len(idents, 1)
		assert.Equal(Address("Alex 王").Email, idents[0].Address)
		assert.Contains(idents[0].SourceSignal, "manual")
		assert.Equal(2024, idents[0].ConfirmedAt.Year())
	})

	t.Run("mixed-script stranger in message request is not classified as ASCII owner", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		reqDir := filepath.Join(root, "your_activity_across_facebook", "messages", "message_requests", "stranger_alex_wang_1")
		require.NoError(os.MkdirAll(reqDir, 0755))
		payload := `{"participants":[{"name":"Alex \u00e7\u008e\u008b"}],"messages":[
			{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"Stranger request","type":"Generic"}
		],"title":"Alex \u00e7\u008e\u008b"}`
		require.NoError(os.WriteFile(filepath.Join(reqDir, "message_1.json"), []byte(payload), 0600))

		s, err := ImportDYI(t.Context(), st, ImportOptions{Me: "alex@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir()})
		require.NoError(err)
		assert.Zero(s.FromMeCount, "stranger in message_requests must not be treated as ASCII owner")

		var senderEmail string
		require.NoError(st.DB().QueryRowContext(t.Context(), `
			SELECT p.email_address FROM messages m
			JOIN participants p ON p.id = m.sender_id
			WHERE m.snippet = 'Stranger request'`).Scan(&senderEmail))
		assert.Contains(senderEmail, requestMark)
	})

	t.Run("shortened group replay does not collapse two previously distinct mixed-script senders", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)
		fullRoot := t.TempDir()
		chat := filepath.Join(fullRoot, "your_activity_across_facebook", "messages", "inbox", "mixed_group_1")
		require.NoError(os.MkdirAll(chat, 0755))
		fullPayload := `{"participants":[{"name":"Test User"},{"name":"Alex \u00e7\u008e\u008b"},{"name":"Alex \u00e6\u009d\u008e"}],"messages":[
			{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"From Wang","type":"Generic"},
			{"sender_name":"Alex \u00e6\u009d\u008e","timestamp_ms":1600000060000,"content":"From Li","type":"Generic"}
		],"title":"Mixed Group"}`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.json"), []byte(fullPayload), 0600))
		importFixture(t, st, fullRoot)

		// Simulate pre-hash archive where both Alex 王 and Alex 李 shared alex@facebook.messenger.
		legacyPID, err := st.EnsureParticipant("alex@facebook.messenger", "Alex 王", Domain)
		require.NoError(err)
		for _, name := range []string{"Alex 王", "Alex 李"} {
			var pid int64
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM participants WHERE email_address = ?`), Address(name).Email).Scan(&pid))
			for _, q := range []string{
				`UPDATE messages SET sender_id = ? WHERE sender_id = ?`,
				`UPDATE message_recipients SET participant_id = ?, email_address = 'alex@facebook.messenger' WHERE participant_id = ?`,
			} {
				_, err := st.DB().ExecContext(t.Context(), st.Rebind(q), legacyPID, pid)
				require.NoError(err)
			}
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM conversation_participants WHERE participant_id = ?`), pid)
			require.NoError(err)
		}
		var convID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM conversations LIMIT 1`).Scan(&convID))
		require.NoError(st.EnsureConversationParticipantContext(t.Context(), convID, legacyPID, "member"))

		// Re-import a shortened export containing only Alex 王; Alex 李's archived
		// message must NOT be reassigned to Alex 王.
		shortRoot := t.TempDir()
		shortChat := filepath.Join(shortRoot, "your_activity_across_facebook", "messages", "inbox", "mixed_group_1")
		require.NoError(os.MkdirAll(shortChat, 0755))
		shortPayload := `{"participants":[{"name":"Test User"},{"name":"Alex \u00e7\u008e\u008b"}],"messages":[
			{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"From Wang","type":"Generic"}
		],"title":"Mixed Group"}`
		require.NoError(os.WriteFile(filepath.Join(shortChat, "message_1.json"), []byte(shortPayload), 0600))
		importFixture(t, st, shortRoot)

		var liSenderEmail string
		require.NoError(st.DB().QueryRowContext(t.Context(), `
			SELECT p.email_address FROM messages m
			JOIN participants p ON p.id = m.sender_id
			WHERE m.snippet = 'From Li'`).Scan(&liSenderEmail))
		assert.Equal("alex@facebook.messenger", liSenderEmail, "archived Alex Li message must not be collapsed into Alex Wang")
	})

	t.Run("adding a second mixed-script participant keeps archived owner outgoing and avoids misclassifying other contacts", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)

		// Step 1: Legacy archive owned by Alex 王 under alex@facebook.messenger.
		root1 := t.TempDir()
		chat1 := filepath.Join(root1, "your_activity_across_facebook", "messages", "inbox", "group_1")
		require.NoError(os.MkdirAll(chat1, 0755))
		require.NoError(os.WriteFile(filepath.Join(chat1, "message_1.json"), []byte(`{"participants":[{"name":"Alex \u00e7\u008e\u008b"},{"name":"Bob"}],"messages":[
			{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"Owner message","type":"Generic"}
		],"title":"Group"}`), 0600))
		_, err := ImportDYI(t.Context(), st, ImportOptions{Me: "alex@facebook.messenger", RootDir: root1, AttachmentsDir: t.TempDir()})
		require.NoError(err)

		// Step 2: Replay with Alex 李 added to the group and also in a separate thread without Alex 王.
		root2 := t.TempDir()
		chat2a := filepath.Join(root2, "your_activity_across_facebook", "messages", "inbox", "group_1")
		chat2b := filepath.Join(root2, "your_activity_across_facebook", "messages", "inbox", "other_2")
		require.NoError(os.MkdirAll(chat2a, 0755))
		require.NoError(os.MkdirAll(chat2b, 0755))
		require.NoError(os.WriteFile(filepath.Join(chat2a, "message_1.json"), []byte(`{"participants":[{"name":"Alex \u00e7\u008e\u008b"},{"name":"Alex \u00e6\u009d\u008e"},{"name":"Bob"}],"messages":[
			{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"Owner message","type":"Generic"},
			{"sender_name":"Alex \u00e6\u009d\u008e","timestamp_ms":1600000060000,"content":"Li in group","type":"Generic"}
		],"title":"Group"}`), 0600))
		require.NoError(os.WriteFile(filepath.Join(chat2b, "message_1.json"), []byte(`{"participants":[{"name":"Alex \u00e6\u009d\u008e"},{"name":"Bob"}],"messages":[
			{"sender_name":"Alex \u00e6\u009d\u008e","timestamp_ms":1600000120000,"content":"Li elsewhere","type":"Generic"}
		],"title":"Other"}`), 0600))

		_, err = ImportDYI(t.Context(), st, ImportOptions{Me: "alex@facebook.messenger", RootDir: root2, AttachmentsDir: t.TempDir()})
		require.NoError(err)

		var ownerFromMe, liGroupFromMe, liOtherFromMe bool
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT is_from_me FROM messages WHERE snippet = 'Owner message'`).Scan(&ownerFromMe))
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT is_from_me FROM messages WHERE snippet = 'Li in group'`).Scan(&liGroupFromMe))
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT is_from_me FROM messages WHERE snippet = 'Li elsewhere'`).Scan(&liOtherFromMe))
		assert.True(ownerFromMe, "archived owner must remain outgoing when another mixed-script contact joins")
		assert.False(liGroupFromMe)
		assert.False(liOtherFromMe, "different mixed-script contact must not be classified as owner")

		// Step 3: Switching --me to Alex 王's hashed address migrates cleanly without duplicating.
		_, err = ImportDYI(t.Context(), st, ImportOptions{Me: Address("Alex 王").Email, RootDir: root2, AttachmentsDir: t.TempDir()})
		require.NoError(err)
		assert.Equal(3, countMessages(t, st, ""))
	})

	t.Run("mixed-script owner with base slug 'user' migrates cleanly", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "user_wang_1")
		require.NoError(os.MkdirAll(chat, 0755))
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.json"), []byte(`{"participants":[{"name":"User \u00e7\u008e\u008b"},{"name":"Bob"}],"messages":[
			{"sender_name":"User \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"From User Wang","type":"Generic"}
		],"title":"Bob"}`), 0600))

		_, err := ImportDYI(t.Context(), st, ImportOptions{Me: "user@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir()})
		require.NoError(err)
		_, err = ImportDYI(t.Context(), st, ImportOptions{Me: Address("User 王").Email, RootDir: root, AttachmentsDir: t.TempDir()})
		require.NoError(err)

		var srcCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sources WHERE source_type = 'facebook_messenger'`).Scan(&srcCount))
		assert.Equal(1, srcCount)
		assert.Equal(1, countMessages(t, st, ""))
	})

	t.Run("separate chats for two colliding mixed-script contacts migrate cleanly without leftover members or doubled reactions", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		chatWang := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "alex_wang_sep")
		chatLi := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "alex_li_sep")
		require.NoError(os.MkdirAll(chatWang, 0755))
		require.NoError(os.MkdirAll(chatLi, 0755))
		require.NoError(os.WriteFile(filepath.Join(chatWang, "message_1.json"), []byte(`{"participants":[{"name":"Test User"},{"name":"Alex \u00e7\u008e\u008b"}],"messages":[
			{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"Wang chat","type":"Generic","reactions":[{"reaction":"\u00e2\u009d\u00a4","actor":"Alex \u00e7\u008e\u008b"}]}
		],"title":"Alex \u00e7\u008e\u008b"}`), 0600))
		require.NoError(os.WriteFile(filepath.Join(chatLi, "message_1.json"), []byte(`{"participants":[{"name":"Test User"},{"name":"Alex \u00e6\u009d\u008e"}],"messages":[
			{"sender_name":"Alex \u00e6\u009d\u008e","timestamp_ms":1600000060000,"content":"Li chat","type":"Generic","reactions":[{"reaction":"\u00e2\u009d\u00a4","actor":"Alex \u00e6\u009d\u008e"}]}
		],"title":"Alex \u00e6\u009d\u008e"}`), 0600))

		importFixture(t, st, root)

		// Simulate pre-hash archive where both chats shared one global
		// alex@facebook.messenger participant whose display_name is Alex 王.
		legacyPID, err := st.EnsureParticipant("alex@facebook.messenger", "Alex 王", Domain)
		require.NoError(err)
		for _, name := range []string{"Alex 王", "Alex 李"} {
			var pid int64
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM participants WHERE email_address = ?`), Address(name).Email).Scan(&pid))
			for _, q := range []string{
				`UPDATE messages SET sender_id = ? WHERE sender_id = ?`,
				`UPDATE message_recipients SET participant_id = ?, email_address = 'alex@facebook.messenger' WHERE participant_id = ?`,
				`UPDATE conversation_participants SET participant_id = ? WHERE participant_id = ?`,
				`UPDATE reactions SET participant_id = ? WHERE participant_id = ?`,
			} {
				_, err := st.DB().ExecContext(t.Context(), st.Rebind(q), legacyPID, pid)
				require.NoError(err)
			}
		}

		// Re-importing must migrate BOTH chats to their hashed participants with
		// 2 members per chat (4 total) and 1 reaction per chat (2 total).
		importFixture(t, st, root)
		var members, reactions, leftover int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversation_participants`).Scan(&members))
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&reactions))
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM conversation_participants WHERE participant_id = ?`), legacyPID).Scan(&leftover))
		assert.Equal(4, members)
		assert.Equal(2, reactions)
		assert.Zero(leftover)
	})

	t.Run("archived mixed-script owner stays outgoing in a chat with a plain ASCII namesake", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)

		// Step 1: Seed archived owner evidence for Alex 王 under legacy --me alex@facebook.messenger.
		root1 := t.TempDir()
		chatBob := filepath.Join(root1, "your_activity_across_facebook", "messages", "inbox", "bob_1")
		require.NoError(os.MkdirAll(chatBob, 0755))
		require.NoError(os.WriteFile(filepath.Join(chatBob, "message_1.json"), []byte(`{"participants":[{"name":"Alex \u00e7\u008e\u008b"},{"name":"Bob"}],"messages":[
			{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000000000,"content":"Owner to Bob","type":"Generic"}
		],"title":"Bob"}`), 0600))
		_, err := ImportDYI(t.Context(), st, ImportOptions{Me: "alex@facebook.messenger", RootDir: root1, AttachmentsDir: t.TempDir()})
		require.NoError(err)

		// Step 2: Import a chat between owner Alex 王 and a friend named plain Alex.
		root2 := t.TempDir()
		chatPlain := filepath.Join(root2, "your_activity_across_facebook", "messages", "inbox", "plain_alex_1")
		require.NoError(os.MkdirAll(chatPlain, 0755))
		require.NoError(os.WriteFile(filepath.Join(chatPlain, "message_1.json"), []byte(`{"participants":[{"name":"Alex \u00e7\u008e\u008b"},{"name":"Alex"}],"messages":[
			{"sender_name":"Alex \u00e7\u008e\u008b","timestamp_ms":1600000060000,"content":"Owner to plain Alex","type":"Generic"},
			{"sender_name":"Alex","timestamp_ms":1600000120000,"content":"Reply from plain Alex","type":"Generic"}
		],"title":"Alex"}`), 0600))
		_, err = ImportDYI(t.Context(), st, ImportOptions{Me: "alex@facebook.messenger", RootDir: root2, AttachmentsDir: t.TempDir()})
		require.NoError(err)

		var ownerFromMe bool
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT is_from_me FROM messages WHERE snippet = 'Owner to plain Alex'`).Scan(&ownerFromMe))
		assert.True(ownerFromMe, "archived mixed-script owner must remain outgoing in a chat with plain Alex")
	})

	t.Run("incoming-only archive migrates when switching --me to hashed address", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "bob_incoming_only")
		require.NoError(os.MkdirAll(chat, 0755))
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.json"), []byte(`{"participants":[{"name":"Alex \u00e7\u008e\u008b"},{"name":"Bob"}],"messages":[
			{"sender_name":"Bob","timestamp_ms":1600000000000,"content":"Hello Alex Wang","type":"Generic"}
		],"title":"Bob"}`), 0600))

		_, err := ImportDYI(t.Context(), st, ImportOptions{Me: "alex@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir()})
		require.NoError(err)

		_, err = ImportDYI(t.Context(), st, ImportOptions{Me: Address("Alex 王").Email, RootDir: root, AttachmentsDir: t.TempDir()})
		require.NoError(err)

		var srcCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sources WHERE source_type = 'facebook_messenger'`).Scan(&srcCount))
		assert.Equal(1, srcCount, "incoming-only archive must migrate in place instead of creating a second source")
		assert.Equal(1, countMessages(t, st, ""))

		var toEmail string
		require.NoError(st.DB().QueryRowContext(t.Context(), `
			SELECT p.email_address
			FROM message_recipients mr
			JOIN participants p ON p.id = mr.participant_id
			WHERE mr.recipient_type = 'to'
		`).Scan(&toEmail))
		assert.Equal(Address("Alex 王").Email, toEmail)
	})

	t.Run("shortened group re-import does not move reaction-only legacy participant without positive evidence", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)

		// Step 1: Initial group has Test User and Bob plus an unlisted reaction-only
		// actor Alex 李 (simulated as stored under legacy alex@facebook.messenger).
		root1 := t.TempDir()
		chat1 := filepath.Join(root1, "your_activity_across_facebook", "messages", "inbox", "group_rx_only")
		require.NoError(os.MkdirAll(chat1, 0755))
		require.NoError(os.WriteFile(filepath.Join(chat1, "message_1.json"), []byte(`{"participants":[{"name":"Test User"},{"name":"Bob"}],"messages":[
			{"sender_name":"Bob","timestamp_ms":1600000000000,"content":"Old message","type":"Generic","reactions":[{"reaction":"\u00e2\u009d\u00a4","actor":"Alex \u00e6\u009d\u008e"}]},
			{"sender_name":"Bob","timestamp_ms":1600000060000,"content":"Later message","type":"Generic"}
		],"title":"Group"}`), 0600))
		importFixture(t, st, root1)

		legacyPID, err := st.EnsureParticipant("alex@facebook.messenger", "Alex 李", Domain)
		require.NoError(err)
		var liPID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM participants WHERE email_address = ?`), Address("Alex 李").Email).Scan(&liPID))
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE reactions SET participant_id = ? WHERE participant_id = ?`), legacyPID, liPID)
		require.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversation_participants SET participant_id = ? WHERE participant_id = ?`), legacyPID, liPID)
		require.NoError(err)

		// Step 2: Shortened re-import omits the old reacted message and lists Alex 王.
		root2 := t.TempDir()
		chat2 := filepath.Join(root2, "your_activity_across_facebook", "messages", "inbox", "group_rx_only")
		require.NoError(os.MkdirAll(chat2, 0755))
		require.NoError(os.WriteFile(filepath.Join(chat2, "message_1.json"), []byte(`{"participants":[{"name":"Test User"},{"name":"Bob"},{"name":"Alex \u00e7\u008e\u008b"}],"messages":[
			{"sender_name":"Bob","timestamp_ms":1600000060000,"content":"Later message","type":"Generic"}
		],"title":"Group"}`), 0600))
		importFixture(t, st, root2)

		var rxEmail string
		require.NoError(st.DB().QueryRowContext(t.Context(), `
			SELECT p.email_address
			FROM reactions r
			JOIN participants p ON p.id = r.participant_id
			JOIN messages m ON m.id = r.message_id
			WHERE m.snippet LIKE 'Old message%'
		`).Scan(&rxEmail))
		assert.Equal("alex@facebook.messenger", rxEmail, "reaction-only legacy actor must not be reassigned to Alex 王 without positive recipient evidence")
	})
}
