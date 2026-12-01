package importer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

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

func TestImportMaildirResumeAfterMailboxRemoved(t *testing.T) {
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	email.Maildir(t, root)
	for _, box := range []string{".B", ".C"} {
		dir := filepath.Join(root, box)
		email.Maildir(t, dir)
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, ".B", "new", "message"), []byte("Subject: B\r\n\r\nbody"), 0o600))
	writeTestEML(t, filepath.Join(root, ".C", "new", "message"), "C")
	opts := MaildirImportOptions{Identifier: "resume@example.test", MaxMessageBytes: 64}
	first, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	require.True(t, first.HardErrors)
	assert.Equal(t, int64(1), first.MessagesAdded)
	require.NoError(t, os.RemoveAll(filepath.Join(root, ".B")))
	opts.MaxMessageBytes = 0
	resumed, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.True(t, resumed.WasResumed)
	assert.Equal(t, int64(1), resumed.MessagesAdded)
	again, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Zero(t, again.MessagesAdded)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	assert.Equal(t, 2, count)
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

func TestImportMaildirResumeAfterLastMailboxRemoved(t *testing.T) {
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	mailbox := filepath.Join(root, "Inbox")
	email.Maildir(t, mailbox)
	require.NoError(t, os.WriteFile(filepath.Join(mailbox, "new", "message"), []byte("Subject: One\r\n\r\nbody"), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	opts := MaildirImportOptions{Identifier: "resume@example.test"}
	_, err := ImportMaildir(ctx, st, root, opts)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, os.RemoveAll(mailbox))
	resumed, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.True(t, resumed.WasResumed)
	assert.Zero(t, resumed.MessagesAdded)
	latest, err := st.GetLatestSync(resumed.SourceID)
	require.NoError(t, err)
	assert.Equal(t, "completed", latest.Status)
	opts.NoResume = true
	_, err = ImportMaildir(t.Context(), st, root, opts)
	assert.ErrorContains(t, err, "no Maildir mailboxes")
}
