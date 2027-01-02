//go:build cgo

package importer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func batchMboxFile(t *testing.T, messages ...[]byte) string {
	t.Helper()
	var buf strings.Builder
	for _, raw := range messages {
		buf.WriteString("From me@example.com Mon Jan 1 12:00:00 2024\n")
		buf.Write(raw)
		if raw[len(raw)-1] != '\n' {
			buf.WriteByte('\n')
		}
	}
	path := filepath.Join(t.TempDir(), "mail.mbox")
	require.NoError(t, os.WriteFile(path, []byte(buf.String()), 0o600))
	return path
}

func countMailCommits(t *testing.T, st *store.Store) func() (int, int) {
	t.Helper()
	st.DB().SetMaxOpenConns(1)
	conn, err := st.DB().Conn(t.Context())
	require.NoError(t, err)
	var commits, messageCommits int
	require.NoError(t, conn.Raw(func(raw any) error {
		c, ok := sqliteutil.SQLiteConnection(raw)
		if !ok {
			return fmt.Errorf("expected SQLite connection, got %T", raw)
		}
		var changed, inserted bool
		c.RegisterUpdateHook(func(op int, _, table string, _ int64) {
			// The sync fence updates messages_processed to itself even on a lookup.
			if table == "sync_runs" && op == sqlite3.SQLITE_UPDATE {
				return
			}
			changed = true
			if op == sqlite3.SQLITE_INSERT && table == "messages" {
				inserted = true
			}
		})
		c.RegisterCommitHook(func() int {
			if changed {
				commits++
				changed = false
			}
			if inserted {
				messageCommits++
				inserted = false
			}
			return 0
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	return func() (int, int) { return commits, messageCommits }
}

func TestImportMboxBatchCommit(t *testing.T) {
	st, _ := openTestStore(t)
	counts := countMailCommits(t, st)
	// Cross the 50-message transaction limit and flush the remainder at EOF.
	messages := make([][]byte, 51)
	for i := range messages {
		messages[i] = email.NewMessage().Subject(fmt.Sprintf("Message %d", i)).Bytes()
	}
	summary, err := ImportMbox(t.Context(), st, batchMboxFile(t, messages...), MboxImportOptions{Identifier: "me@example.com"})
	require.NoError(t, err)
	require.Equal(t, int64(len(messages)), summary.MessagesAdded)
	commits, messageCommits := counts()
	assert.Equal(t, 2, messageCommits)
	// Each new thread still commits separately. Allow fixed source and sync writes.
	assert.Less(t, commits, len(messages)+20)
}

func TestImportMboxBatchMatchesIndividual(t *testing.T) {
	path := batchMboxFile(t,
		email.NewMessage().From("me@example.com").To("bob@example.com").Cc("carol@example.com").Date("").
			Header("Message-ID", "<one@example.com>").Header("X-GM-THRID", "123").Header("X-Gmail-Labels", "Inbox, Blue").
			Body("needle").WithAttachment("hello.txt", "text/plain", []byte("hello")).WithAttachment("empty.txt", "text/plain", []byte{}).Bytes(),
		email.NewMessage().From("Alice <relay@example.com>").Header("X-Author", "alice").Header("X-GM-THRID", "123").
			Header("In-Reply-To", "<one@example.com>").Body("reply").Bytes(),
		[]byte("From: bob@example.com\nSubject: Broken\nContent-Type: multipart/mixed; boundary=absent\n\nno parts\n"))
	opts := MboxImportOptions{SourceType: "mbox", Identifier: "me@example.com", RelayedSenders: []mime.RelayedSenderRule{{Address: "relay@example.com", Header: "X-Author", IdentifierType: "example"}}}
	type archive struct {
		Messages map[string]*store.APIMessage
		Metadata map[string]store.MessageMetadataRecord
		Hits     []string
	}
	read := func(opts MboxImportOptions) archive {
		st := testutil.NewTestStore(t)
		opts.AttachmentsDir = t.TempDir()
		summary, err := ImportMbox(t.Context(), st, path, opts)
		require.NoError(t, err)
		require.Equal(t, int64(3), summary.MessagesAdded)
		require.Zero(t, summary.Errors)
		records, err := st.SourceMessageMetadata(t.Context(), summary.SourceID)
		require.NoError(t, err)
		require.Len(t, records, 3)
		result := archive{Messages: make(map[string]*store.APIMessage), Metadata: records}
		for key, record := range records {
			msg, err := st.GetMessageContext(t.Context(), record.ID)
			require.NoError(t, err)
			result.Messages[key] = msg
		}
		hits, _, err := st.SearchMessagesContext(t.Context(), "needle", 0, 10)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		result.Hits = append(result.Hits, hits[0].SourceMessageID)
		return result
	}
	batch := read(opts)
	opts.IngestFunc = mboxMessageIngester(nil, "", opts.RelayedSenders)
	assert.Equal(t, read(opts), batch)
}

func TestImportMboxBatchRejectedMessage(t *testing.T) {
	st, _ := openTestStore(t)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_message BEFORE INSERT ON messages WHEN NEW.subject = 'Reject' BEGIN SELECT RAISE(ABORT, 'rejected'); END`)
	require.NoError(t, err)
	path := batchMboxFile(t, email.NewMessage().Subject("First").Bytes(), email.NewMessage().Subject("Reject").Bytes(), email.NewMessage().Subject("Last").Bytes())
	summary, err := ImportMbox(t.Context(), st, path, MboxImportOptions{Identifier: "me@example.com"})
	require.NoError(t, err)
	assert.Equal(t, int64(2), summary.MessagesAdded)
	assert.Equal(t, int64(1), summary.Errors)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Contains(t, items[0].SourceMessageID, "2#")
	records, err := st.SourceMessageMetadata(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.Len(t, records, 2)
}

func TestImportMboxBatchCancel(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := batchMboxFile(t, email.NewMessage().Subject("First").Bytes(),
		email.NewMessage().Date("Mon, 01 Jan 1900 12:00:00 +0000").Bytes(), email.NewMessage().Subject("Last").Bytes())
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	opts := MboxImportOptions{Identifier: "me@example.com", CheckpointInterval: 3,
		Logger: slog.New(&cancelOnLogMessageHandler{msg: "ignored implausible email Date header", cancel: cancel, next: slog.NewTextHandler(io.Discard, nil)})} //nolint:sloglint // The cancellation handler needs warnings enabled.
	summary, err := ImportMbox(ctx, st, path, opts)
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, int64(bytes.LastIndex(data, []byte("\nFrom "))+1), summary.FinalOffset)
	run, err := st.GetLatestSyncContext(t.Context(), summary.SourceID, 0)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusCancelled, run.Status)
	records, err := st.SourceMessageMetadata(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, records, 2)
	assert.Equal(t, int64(2), run.MessagesAdded)
	assert.Equal(t, int64(2), run.MessagesProcessed)
	assert.Equal(t, run.MessagesAdded, summary.MessagesAdded)
	summary, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	records, err = st.SourceMessageMetadata(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.Len(t, records, 3)
}

func TestImportMboxBatchStartFailure(t *testing.T) {
	st, _ := openTestStore(t)
	_, err := st.DB().ExecContext(t.Context(), "CREATE TRIGGER reject_run BEFORE INSERT ON sync_runs BEGIN SELECT RAISE(ABORT, 'cannot start'); END")
	require.NoError(t, err)
	path := batchMboxFile(t, email.NewMessage().Subject("New thread").Bytes())
	_, err = ImportMbox(t.Context(), st, path, MboxImportOptions{Identifier: "me@example.com"})
	require.ErrorContains(t, err, "cannot start")
	var threads int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM conversations").Scan(&threads))
	assert.Zero(t, threads)
}

func TestMailImportBatchCommits(t *testing.T) {
	for _, kind := range []string{"emlx", "pst", "maildir", "eml"} {
		t.Run(kind, func(t *testing.T) {
			st, tmp := openTestStore(t)
			counts := countMailCommits(t, st)
			const owner = "owner@example.test"
			var err error
			switch kind {
			case "pst":
				_, err = ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{Identifier: owner})
			case "emlx":
				root := filepath.Join(tmp, "Inbox.mbox")
				mkMailboxDir(t, root, map[string][]byte{"1.emlx": email.NewMessage().Subject("first").Bytes(), "2.emlx": email.NewMessage().Subject("second").Bytes()})
				_, err = ImportEmlxDir(t.Context(), st, root, EmlxImportOptions{Identifier: owner})
			case "eml":
				root := filepath.Join(tmp, "Mail")
				dir := filepath.Join(root, "Inbox.mailbox")
				require.NoError(t, os.MkdirAll(dir, 0o700))
				writeTestEML(t, filepath.Join(dir, "a.eml"), "first")
				writeTestEML(t, filepath.Join(dir, "b.eml"), "second")
				_, err = ImportEMLDir(t.Context(), st, root, EMLImportOptions{Identifier: owner})
			case "maildir":
				root := filepath.Join(tmp, "Mail")
				email.Maildir(t, root)
				writeTestEML(t, filepath.Join(root, "new", "a"), "first")
				writeTestEML(t, filepath.Join(root, "new", "b"), "second")
				_, err = ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: owner})
			}
			require.NoError(t, err)
			_, commits := counts()
			var messages int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM messages").Scan(&messages))
			require.Greater(t, messages, 1)
			assert.Positive(t, commits)
			assert.Less(t, commits, messages)
		})
	}
}

func TestImportEMLBatchRejectedMessage(t *testing.T) {
	st, root := openTestStore(t)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_message BEFORE INSERT ON messages WHEN NEW.subject = 'Reject' BEGIN SELECT RAISE(ABORT, 'rejected'); END`)
	require.NoError(t, err)
	dir := filepath.Join(root, "Inbox.mailbox")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	for i, subject := range []string{"First", "Reject", "Last"} {
		writeTestEML(t, filepath.Join(dir, fmt.Sprintf("%d.eml", i)), subject)
	}
	var logs bytes.Buffer
	summary, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{Identifier: "me@example.com", Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	require.NoError(t, err)
	assert.Contains(t, logs.String(), "retrying individually")
	assert.Equal(t, int64(2), summary.MessagesAdded)
	assert.Equal(t, int64(1), summary.Errors)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.NotEmpty(t, items)
	for _, item := range items {
		assert.Equal(t, filepath.Join(dir, "1.eml"), strings.TrimSuffix(item.SourceMessageID, "#saving"))
	}
	var subjects string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT group_concat(subject ORDER BY subject) FROM messages").Scan(&subjects))
	assert.Equal(t, "First,Last", subjects)
}

func TestDirectoryBatchBoundary(t *testing.T) {
	for _, boundary := range []string{"duplicate", "oversized"} {
		t.Run(boundary, func(t *testing.T) {
			st, root := openTestStore(t)
			dir := filepath.Join(root, "Inbox.mailbox")
			require.NoError(t, os.MkdirAll(dir, 0o700))
			for i, subject := range []string{"first", "second", "first", "last", "end"} {
				writeTestEML(t, filepath.Join(dir, fmt.Sprintf("%d.eml", i)), subject)
			}
			if boundary == "oversized" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "2.eml"), make([]byte, 4097), 0o600))
			}
			counts := countMailCommits(t, st)
			summary, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{Identifier: "me@example.test", MaxMessageBytes: 4096})
			require.NoError(t, err)
			assert.Equal(t, int64(4), summary.MessagesAdded)
			_, commits := counts()
			assert.Equal(t, 2, commits)
		})
	}
}

func cancelMailWrite(t *testing.T, st *store.Store, afterCommit bool) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	st.DB().SetMaxOpenConns(1)
	conn, err := st.DB().Conn(ctx)
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		c, ok := sqliteutil.SQLiteConnection(raw)
		if !ok {
			return fmt.Errorf("expected SQLite connection, got %T", raw)
		}
		inserted := false
		c.RegisterUpdateHook(func(op int, _, table string, _ int64) {
			if op == sqlite3.SQLITE_INSERT && table == "messages" {
				inserted = true
				if !afterCommit {
					cancel()
				}
			}
		})
		c.RegisterCommitHook(func() int {
			if inserted {
				cancel()
			}
			return 0
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	return ctx
}

func TestPstCancelMixedBatch(t *testing.T) {
	st, _ := openTestStore(t)
	path := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "me@example.test", NoResume: true, CheckpointInterval: 1}
	_, err := ImportPst(cancelMailWrite(t, st, true), st, path, opts)
	require.NoError(t, err)
	opts.CheckpointInterval = 200
	summary, err := ImportPst(cancelMailWrite(t, st, true), st, path, opts)
	require.NoError(t, err)
	var messages int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM messages").Scan(&messages))
	require.Greater(t, messages, int64(1))
	assert.Equal(t, messages-1, summary.MessagesAdded)
	assert.Equal(t, messages-1, summary.MessagesProcessed)
	cp, err := st.GetLatestCheckpointedSyncByType(t.Context(), summary.SourceID, "import-pst")
	require.NoError(t, err)
	require.NotNil(t, cp)
	assert.Zero(t, cp.MessagesProcessed)
	assert.Zero(t, cp.MessagesAdded)
}

func TestMailBatchCancelWarning(t *testing.T) {
	for _, kind := range []string{"eml", "emlx", "pst"} {
		t.Run(kind, func(t *testing.T) {
			st, root := openTestStore(t)
			ctx := cancelMailWrite(t, st, false)
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, nil))
			const owner = "me@example.test"
			switch kind {
			case "eml":
				dir := filepath.Join(root, "Inbox.mailbox")
				require.NoError(t, os.MkdirAll(dir, 0o700))
				writeTestEML(t, filepath.Join(dir, "a.eml"), "first")
				writeTestEML(t, filepath.Join(dir, "b.eml"), "second")
				_, _ = ImportEMLDir(ctx, st, root, EMLImportOptions{Identifier: owner, Logger: log})
			case "emlx":
				dir := filepath.Join(root, "Inbox.mbox")
				mkMailboxDir(t, dir, map[string][]byte{"1.emlx": email.NewMessage().Subject("first").Bytes(), "2.emlx": email.NewMessage().Subject("second").Bytes()})
				_, _ = ImportEmlxDir(ctx, st, dir, EmlxImportOptions{Identifier: owner, Logger: log})
			case "pst":
				_, _ = ImportPst(ctx, st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{Identifier: owner, Logger: log})
			}
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			assert.NotContains(t, logs.String(), "retrying individually")
		})
	}
}

func TestEmlxBatchRefresh(t *testing.T) {
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "Inbox.mbox")
	raw := email.NewMessage().Subject("restored").Bytes()
	mkMailboxDir(t, root, map[string][]byte{"3.emlx": raw})
	opts := EmlxImportOptions{Identifier: "me@example.test"}
	_, err := ImportEmlxDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	// Keep the occurrence receipt so prefetch sees the missing target.
	_, err = st.DB().ExecContext(t.Context(), "DELETE FROM messages; DELETE FROM source_import_items WHERE provider='emlx-target'")
	require.NoError(t, err)
	mkMailboxDir(t, root, map[string][]byte{"1.emlx": raw, "2.emlx": email.NewMessage().Subject("new").Bytes()})
	summary, err := ImportEmlxDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(2), summary.MessagesAdded)
}

func TestDirectoryArchivedReads(t *testing.T) {
	st, root := openTestStore(t)
	files := []string{"a", "b", "c"}
	reads := 0
	layout := rawDirectoryLayout{
		sourceType: "eml",
		discover: func(string) ([]directoryMailbox, error) {
			return []directoryMailbox{{Path: root, Label: "Inbox", Files: files}}, nil
		},
		read: func(name string, _ int64) ([]byte, bool, error) {
			reads++
			return []byte("Subject: " + name + "\r\n\r\nbody"), false, nil
		},
	}
	for range 2 {
		reads = 0
		_, err := importRawDirectory(t.Context(), st, root, EMLImportOptions{Identifier: "me@example.test"}, layout)
		require.NoError(t, err)
		assert.Equal(t, len(files), reads)
	}
}

func TestEmlxBatchWarning(t *testing.T) {
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "Inbox.mbox")
	raw := []byte("Date: Tue, 1 Jan 2999 00:00:00 +0000\r\nSubject: future\r\n\r\nbody")
	mkMailboxDir(t, root, map[string][]byte{"1.emlx": raw})
	var logs bytes.Buffer
	_, err := ImportEmlxDir(t.Context(), st, root, EmlxImportOptions{Identifier: "me@example.test", Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(logs.String(), "ignored implausible email Date header"))
}
