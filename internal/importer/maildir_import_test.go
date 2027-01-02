package importer

import (
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestImportMaildirPreservesRawAndMergesFolders(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	email.Maildir(t, root)
	email.Maildir(t, filepath.Join(root, ".Archive"))
	raw := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: Maildir message\r\nMessage-ID: <one@example.com>\r\n\r\nArchive me.\r\n")
	seenName := "one:2,S"
	if runtime.GOOS == "windows" {
		// Colons select alternate data streams on Windows, not regular files.
		seenName = "one-seen"
	}
	for _, path := range []string{"new/one", filepath.Join(".Archive", "cur", seenName)} {
		require.NoError(os.WriteFile(filepath.Join(root, path), raw, 0600))
	}
	require.NoError(os.WriteFile(filepath.Join(root, "tmp", "pending"), []byte("Subject: incomplete\r\n\r\n"), 0600))
	opts := MaildirImportOptions{Identifier: "alice@example.com"}
	summary, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(err)
	assert.Equal(int64(1), summary.MessagesAdded)
	assert.Equal(int64(1), summary.MessagesSkipped)
	var sourceType, rawFormat string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT s.source_type, mr.raw_format FROM messages m JOIN sources s ON s.id=m.source_id JOIN message_raw mr ON mr.message_id=m.id`).Scan(&sourceType, &rawFormat))
	assert.Equal("maildir", sourceType)
	assert.Equal("mime", rawFormat)
	var messageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&messageID))
	storedRaw, err := st.GetMessageRaw(messageID)
	require.NoError(err)
	assert.Equal(raw, storedRaw)
	rows, err := st.DB().QueryContext(t.Context(), `SELECT l.name FROM message_labels ml JOIN labels l ON l.id=ml.label_id ORDER BY l.name`)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	var labels []string
	for rows.Next() {
		var name string
		require.NoError(rows.Scan(&name))
		labels = append(labels, name)
	}
	require.NoError(rows.Err())
	assert.Equal([]string{"Archive", "INBOX", "UNREAD"}, labels)
	require.NoError(os.Rename(filepath.Join(root, "new/one"), filepath.Join(root, "cur", seenName)))
	second, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(err)
	assert.Zero(second.MessagesAdded)
	assert.Equal(int64(2), second.MessagesSkipped)
	got, err := os.ReadFile(filepath.Join(root, "cur", seenName))
	require.NoError(err)
	assert.Equal(raw, got)
}

func TestImportMaildirCancellationAndResume(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	email.Maildir(t, root)
	require.NoError(os.WriteFile(filepath.Join(root, "new/one"), []byte("Subject: resume\r\n\r\nbody"), 0600))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	first, err := ImportMaildir(ctx, st, root, MaildirImportOptions{Identifier: "alice@example.com"})
	require.ErrorIs(err, context.Canceled)
	require.NotNil(first)
	second, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: "alice@example.com"})
	require.NoError(err)
	assert.True(second.WasResumed)
	assert.Equal(int64(1), second.MessagesAdded)
}

func TestImportMaildirEmptyAndOversized(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	email.Maildir(t, root)
	opts := MaildirImportOptions{Identifier: "alice@example.com", MaxMessageBytes: 16}
	empty, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(err)
	assert.Zero(empty.MessagesAdded)
	require.NoError(os.WriteFile(filepath.Join(root, "new/large"), []byte("Subject: too large\r\n\r\nthis message exceeds the limit"), 0600))
	result, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(err)
	assert.True(result.HardErrors)
	assert.Equal(int64(1), result.Errors)
	assert.Zero(result.MessagesAdded)
}

func TestImportMaildirStoresAttachment(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	email.Maildir(t, root)
	raw := email.NewMessage().WithAttachment("sample.txt", "text/plain", []byte("synthetic attachment")).Bytes()
	require.NoError(os.WriteFile(filepath.Join(root, "cur/message"), raw, 0600))
	attachments := filepath.Join(tmp, "attachments")
	result, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: "alice@example.com", AttachmentsDir: attachments})
	require.NoError(err)
	assert.Equal(int64(1), result.MessagesAdded)
	var path string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT storage_path FROM attachments`).Scan(&path))
	stored, err := os.ReadFile(filepath.Join(attachments, path))
	require.NoError(err)
	assert.Equal([]byte("synthetic attachment"), stored)
}

func TestImportMaildirRecoveredFailureIsSuccessful(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	email.Maildir(t, root)
	require.NoError(os.WriteFile(filepath.Join(root, "new/one"), []byte("Subject: retry\r\n\r\nbody"), 0600))
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_maildir_insert BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT,'transient import failure'); END`)
	require.NoError(err)
	opts := MaildirImportOptions{Identifier: "alice@example.com"}
	first, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(err)
	require.True(first.HardErrors)
	assert.Equal(int64(1), first.Errors)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_maildir_insert`)
	require.NoError(err)
	recovered, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(err)
	require.True(recovered.WasResumed)
	assert.Equal(int64(1), recovered.MessagesAdded)
	run, err := st.GetLatestSync(recovered.SourceID)
	require.NoError(err)
	assert.Equal("completed", run.Status)
	assert.Zero(run.ErrorsCount, "a fully recovered scan must be classified as successful")
}

func TestImportMaildirFolderNamedLikeFlagLabel(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	email.Maildir(t, root)
	email.Maildir(t, filepath.Join(root, ".TRASH"))
	trashedName := "one:2,T"
	if runtime.GOOS == "windows" {
		trashedName = "one-trashed"
	}
	raw := []byte("From: alice@example.com\r\nSubject: trashed\r\n\r\nbody\r\n")
	require.NoError(os.WriteFile(filepath.Join(root, ".TRASH", "cur", trashedName), raw, 0600))
	summary, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: "alice@example.com"})
	require.NoError(err)
	assert.Equal(int64(1), summary.MessagesAdded)
	assert.Zero(summary.Errors)
	assert.False(summary.HardErrors)
	rows, err := st.DB().QueryContext(t.Context(), `SELECT l.name FROM message_labels ml JOIN labels l ON l.id=ml.label_id ORDER BY l.name`)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	var labels []string
	for rows.Next() {
		var name string
		require.NoError(rows.Scan(&name))
		labels = append(labels, name)
	}
	require.NoError(rows.Err())
	assert.Equal([]string{"TRASH", "UNREAD"}, labels)
}

func TestImportMaildirJointAuthorDirectionUsesSender(t *testing.T) {
	cases := []struct {
		name   string
		sender string
		from   string
		want   bool
	}{
		{"owner sender, owner listed first", "Sender: owner@example.org\r\n", "owner@example.org, alex@example.org", true},
		{"owner sender, owner listed second", "Sender: owner@example.org\r\n", "alex@example.org, owner@example.org", true},
		{"other sender, owner listed second", "Sender: alex@example.org\r\n", "alex@example.org, owner@example.org", false},
		{"no sender, owner listed second", "", "alex@example.org, owner@example.org", false},
		{"owner sender, owner not an author", "Sender: owner@example.org\r\n", "alex@example.org", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, tmp := openTestStore(t)
			root := filepath.Join(tmp, "mail")
			email.Maildir(t, root)
			raw := "From: " + tc.from + "\r\n" + tc.sender +
				"To: robin@example.org\r\nSubject: Joint note\r\nMessage-ID: <joint@example.org>\r\n\r\nbody\r\n"
			require.NoError(t, os.WriteFile(filepath.Join(root, "cur", "joint"), []byte(raw), 0600))
			_, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: "owner@example.org"})
			require.NoError(t, err)
			var fromMe bool
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT is_from_me FROM messages`).Scan(&fromMe))
			assert.Equal(t, tc.want, fromMe)
		})
	}
}

func TestImportMaildirDecompressesDovecotFormats(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	email.Maildir(t, root)

	gzipRaw := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: Gzip Dovecot\r\nMessage-ID: <gz@example.com>\r\n\r\nHello from gzip.\r\n")
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, err := gzw.Write(gzipRaw)
	require.NoError(err)
	require.NoError(gzw.Close())

	zstdRaw := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: Zstd Dovecot\r\nMessage-ID: <zst@example.com>\r\n\r\nHello from zstd.\r\n")
	enc, err := zstd.NewWriter(nil)
	require.NoError(err)
	zstdCompressed := enc.EncodeAll(zstdRaw, nil)
	require.NoError(enc.Close())

	bzip2Raw := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: Bzip2 Dovecot\r\nMessage-ID: <bz2@example.com>\r\n\r\nHello from bzip2.\r\n")
	bzip2Compressed := []byte{
		0x42, 0x5a, 0x68, 0x39, 0x31, 0x41, 0x59, 0x26, 0x53, 0x59, 0x31, 0x30, 0x2b, 0xb6, 0x00, 0x00,
		0x13, 0xdf, 0x80, 0x00, 0x12, 0x40, 0x03, 0x10, 0x15, 0x55, 0x62, 0x0c, 0x00, 0x3b, 0xb6, 0xdf,
		0x50, 0x20, 0x00, 0x74, 0x23, 0x50, 0x83, 0x46, 0x9a, 0x06, 0x80, 0xd1, 0xa3, 0x4c, 0xd4, 0x1a,
		0x26, 0x91, 0xb4, 0x80, 0x00, 0x00, 0xd0, 0xd0, 0xc1, 0x2c, 0x89, 0x0e, 0x03, 0xc3, 0xcc, 0x33,
		0x9d, 0x1a, 0x65, 0xd0, 0x8d, 0xaa, 0xe7, 0x52, 0xcd, 0x55, 0xed, 0xc4, 0xe8, 0x16, 0x19, 0x78,
		0x91, 0x29, 0xbe, 0x4c, 0x0e, 0x0e, 0x17, 0x14, 0x64, 0x22, 0x73, 0xf3, 0xd8, 0x06, 0x49, 0x6f,
		0x2d, 0xfa, 0x14, 0x36, 0x9c, 0xc1, 0x28, 0x26, 0x55, 0x5e, 0x46, 0x48, 0x28, 0x38, 0xbb, 0x07,
		0x37, 0xb5, 0xab, 0x34, 0xa8, 0x30, 0xd1, 0xf8, 0xbb, 0x92, 0x29, 0xc2, 0x84, 0x81, 0x89, 0x81,
		0x5d, 0xb0,
	}

	require.NoError(os.WriteFile(filepath.Join(root, "cur", "msg-gz"), gzBuf.Bytes(), 0o600))
	require.NoError(os.WriteFile(filepath.Join(root, "cur", "msg-zst"), zstdCompressed, 0o600))
	require.NoError(os.WriteFile(filepath.Join(root, "cur", "msg-bz2"), bzip2Compressed, 0o600))

	opts := MaildirImportOptions{Identifier: "bob@example.com"}
	summary, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(err)
	assert.Equal(int64(3), summary.MessagesAdded)
	assert.Zero(summary.Errors)
	assert.False(summary.HardErrors)

	wantBySubject := map[string]struct {
		body string
		raw  []byte
	}{
		"Gzip Dovecot":  {"Hello from gzip.\r\n", gzipRaw},
		"Zstd Dovecot":  {"Hello from zstd.\r\n", zstdRaw},
		"Bzip2 Dovecot": {"Hello from bzip2.\r\n", bzip2Raw},
	}

	rows, err := st.DB().QueryContext(t.Context(), `
		SELECT m.id, m.subject, mb.body_text
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id`)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	seen := 0
	for rows.Next() {
		var (
			id      int64
			subject string
			body    string
		)
		require.NoError(rows.Scan(&id, &subject, &body))
		want, ok := wantBySubject[subject]
		require.True(ok, "unexpected subject %q", subject)
		assert.Equal(want.body, body)
		storedRaw, err := st.GetMessageRaw(id)
		require.NoError(err)
		assert.Equal(want.raw, storedRaw)
		seen++
	}
	require.NoError(rows.Err())
	assert.Equal(3, seen)

	// Re-importing the same compressed files is idempotent.
	second, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(err)
	assert.Zero(second.MessagesAdded)
	assert.Equal(int64(3), second.MessagesSkipped)
}

func TestImportMaildirCompressedFailuresDoNotStoreGarbage(t *testing.T) {
	t.Run("oversized decompressed payload", func(t *testing.T) {
		st, tmp := openTestStore(t)
		root := filepath.Join(tmp, "mail")
		email.Maildir(t, root)

		var gzBuf bytes.Buffer
		gzw := gzip.NewWriter(&gzBuf)
		_, err := gzw.Write([]byte("Subject: Bomb\r\n\r\n" + strings.Repeat("A", 4096)))
		require.NoError(t, err)
		require.NoError(t, gzw.Close())
		require.NoError(t, os.WriteFile(filepath.Join(root, "new", "bomb"), gzBuf.Bytes(), 0o600))

		result, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{
			Identifier:      "bob@example.com",
			MaxMessageBytes: 128,
		})
		require.NoError(t, err)
		assert.True(t, result.HardErrors)
		assert.Equal(t, int64(1), result.Errors)
		assert.Zero(t, result.MessagesAdded)
	})

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"corrupt gzip", []byte{0x1f, 0x8b, 0x08, 0x00, 0xff, 0xff, 0xff}},
		{"corrupt zstd", []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x00, 0x00}},
		{"truncated bzip2", []byte("BZh9")},
		{"corrupt bzip2", []byte{'B', 'Z', 'h', '9', 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}},
		{"unsupported xz", []byte{0xfd, '7', 'z', 'X', 'Z', 0x00, 0x01, 0x02}},
		{"unsupported lz4", []byte{0x04, 0x22, 0x4d, 0x18, 0x01, 0x02}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, tmp := openTestStore(t)
			root := filepath.Join(tmp, "mail")
			email.Maildir(t, root)
			require.NoError(t, os.WriteFile(filepath.Join(root, "cur", "bad"), tc.data, 0o600))

			result, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{
				Identifier: "bob@example.com",
			})
			require.NoError(t, err)
			assert.True(t, result.HardErrors)
			assert.Equal(t, int64(1), result.Errors)
			assert.Zero(t, result.MessagesAdded)
		})
	}

	t.Run("ordinary header starting with BZh9 is not mistaken for bzip2", func(t *testing.T) {
		st, tmp := openTestStore(t)
		root := filepath.Join(tmp, "mail")
		email.Maildir(t, root)
		raw := []byte("BZh9: custom-header\r\nFrom: alice@example.com\r\nSubject: Plain BZh9 header\r\n\r\nBody.\r\n")
		require.NoError(t, os.WriteFile(filepath.Join(root, "cur", "plain-bzh"), raw, 0o600))

		result, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{
			Identifier: "bob@example.com",
		})
		require.NoError(t, err)
		assert.False(t, result.HardErrors)
		assert.Zero(t, result.Errors)
		assert.Equal(t, int64(1), result.MessagesAdded)
	})
}
