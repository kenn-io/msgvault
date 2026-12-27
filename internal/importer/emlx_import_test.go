package importer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
)

// mkEmlx creates an .emlx file with the given MIME bytes.
func mkEmlx(t *testing.T, dir, name string, raw []byte) {
	t.Helper()
	data := fmt.Sprintf("%d\n%s", len(raw), raw)
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0600), "write emlx")
}

// mkMailboxDir creates an Apple Mail mailbox directory with .emlx files.
func mkMailboxDir(t *testing.T, base string, emlxFiles map[string][]byte) {
	t.Helper()
	msgDir := filepath.Join(base, "Messages")
	require.NoError(t, os.MkdirAll(msgDir, 0700), "mkdir")
	for name, raw := range emlxFiles {
		mkEmlx(t, msgDir, name, raw)
	}
}

func openTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err, "canonical fixture root")
	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	return st, tmp
}

func TestImportEmlxDir_SingleMailbox(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)

	root := filepath.Join(tmp, "Mail")
	mboxDir := filepath.Join(root, "Mailboxes", "Test.mbox")

	raw1 := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Hello").
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<msg1@example.com>").
		Body("Hi Bob.\n").
		Bytes()

	raw2 := email.NewMessage().
		From("Bob <bob@example.com>").
		To("Alice <alice@example.com>").
		Subject("Re: Hello").
		Date("Mon, 01 Jan 2024 13:00:00 +0000").
		Header("Message-ID", "<msg2@example.com>").
		Header("In-Reply-To", "<msg1@example.com>").
		Body("Reply.\n").
		Bytes()

	mkMailboxDir(t, mboxDir, map[string][]byte{
		"1.emlx": raw1,
		"2.emlx": raw2,
	})

	summary, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{
			Identifier:         "alice@example.com",
			NoResume:           true,
			CheckpointInterval: 1,
		},
	)
	require.NoError(err, "ImportEmlxDir")
	require.Equal(int64(2), summary.MessagesAdded, "MessagesAdded")
	require.Equal(1, summary.MailboxesImported, "MailboxesImported")

	var msgCount int
	err = st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&msgCount)
	require.NoError(err, "count messages")
	require.Equal(2, msgCount, "msgCount")

	// Verify labels were created and assigned.
	var labelCount int
	err = st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM labels WHERE name = 'Test'`).Scan(&labelCount)
	require.NoError(err, "count labels")
	require.Equal(1, labelCount, "labelCount")

	var msgLabelCount int
	err = st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_labels`).Scan(&msgLabelCount)
	require.NoError(err, "count message_labels")
	require.Equal(2, msgLabelCount, "msgLabelCount")
}

func TestImportEmlxDir_MultiMailboxLabels(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)

	root := filepath.Join(tmp, "Mail")

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Hello").
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<msg1@example.com>").
		Body("Hi Bob.\n").
		Bytes()

	// Same message in two different mailboxes.
	mkMailboxDir(t, filepath.Join(root, "Mailboxes", "Inbox.mbox"),
		map[string][]byte{"1.emlx": raw})
	mkMailboxDir(t, filepath.Join(root, "Mailboxes", "Archive.mbox"),
		map[string][]byte{"1.emlx": raw})

	summary, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{
			Identifier:         "alice@example.com",
			NoResume:           true,
			CheckpointInterval: 1,
		},
	)
	require.NoError(err, "ImportEmlxDir")

	// Only one message should be created (dedup by content hash).
	require.Equal(int64(1), summary.MessagesAdded, "MessagesAdded")

	// But it should have labels from both mailboxes.
	var msgCount int
	err = st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&msgCount)
	require.NoError(err, "count messages")
	require.Equal(1, msgCount, "msgCount")

	var labelNames []string
	rows, err := st.DB().QueryContext(t.Context(), `
		SELECT l.name FROM message_labels ml
		JOIN labels l ON l.id = ml.label_id
		JOIN messages m ON m.id = ml.message_id
		ORDER BY l.name
	`)
	require.NoError(err, "query labels")
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		require.NoError(rows.Scan(&name), "scan label")
		labelNames = append(labelNames, name)
	}
	require.NoError(rows.Err(), "rows error")

	require.Equal([]string{"Archive", "Inbox"}, labelNames)
}

func TestImportEmlxDir_EmptyMailbox(t *testing.T) {
	st, tmp := openTestStore(t)

	root := filepath.Join(tmp, "Mail")
	mboxDir := filepath.Join(root, "Empty.mbox")
	require.NoError(t, os.MkdirAll(filepath.Join(mboxDir, "Messages"), 0700), "mkdir")

	summary, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{
			Identifier: "test@example.com",
			NoResume:   true,
		},
	)
	require.NoError(t, err, "ImportEmlxDir")
	require.Equal(t, int64(0), summary.MessagesProcessed, "MessagesProcessed")
}

func TestImportEmlxDir_InvalidEmlxSoftError(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)

	root := filepath.Join(tmp, "Mail")
	mboxDir := filepath.Join(root, "Mailboxes", "Bad.mbox")
	msgDir := filepath.Join(mboxDir, "Messages")
	require.NoError(os.MkdirAll(msgDir, 0700), "mkdir")

	// Create a valid emlx.
	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Good").
		Body("ok\n").
		Bytes()
	mkEmlx(t, msgDir, "1.emlx", raw)

	// Create an invalid emlx.
	require.NoError(os.WriteFile(filepath.Join(msgDir, "2.emlx"), []byte("not-valid"), 0600),
		"write bad emlx")

	summary, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{
			Identifier:         "alice@example.com",
			NoResume:           true,
			CheckpointInterval: 1,
		},
	)
	require.NoError(err, "ImportEmlxDir")

	// The valid message should still be imported.
	require.Equal(int64(1), summary.MessagesAdded, "MessagesAdded")
	assert.NotZero(t, summary.Errors, "expected errors > 0")
}

func TestImportEmlxDir_ResumeFromCheckpoint(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)

	root := filepath.Join(tmp, "Mail")
	mboxDir := filepath.Join(root, "Mailboxes", "Test.mbox")

	raw1 := email.NewMessage().
		From("Alice <alice@example.com>").
		Subject("One").
		Body("first\n").
		Bytes()
	raw2 := email.NewMessage().
		From("Alice <alice@example.com>").
		Subject("Two").
		Body("second\n").
		Bytes()

	mkMailboxDir(t, mboxDir, map[string][]byte{
		"1.emlx": raw1,
		"2.emlx": raw2,
	})

	// First import: run to completion.
	_, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{
			Identifier:         "alice@example.com",
			NoResume:           true,
			CheckpointInterval: 1,
		},
	)
	require.NoError(err, "ImportEmlxDir (first)")

	// Second import: resume should skip already-imported messages.
	summary2, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{
			Identifier:         "alice@example.com",
			NoResume:           false,
			CheckpointInterval: 1,
		},
	)
	require.NoError(err, "ImportEmlxDir (resume)")

	// Already-imported messages should be skipped.
	require.Equal(int64(0), summary2.MessagesAdded, "MessagesAdded (resume)")

	var msgCount int
	err = st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&msgCount)
	require.NoError(err, "count messages")
	require.Equal(2, msgCount, "msgCount")
}

// A .partial.emlx holds a complete message body (only attachments are
// uncached by Apple Mail), so it must be imported like any other file.
func TestImportEmlxDir_PartialEmlxImported(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)

	root := filepath.Join(tmp, "Mail")
	mboxDir := filepath.Join(root, "Mailboxes", "Test.mbox")
	msgDir := filepath.Join(mboxDir, "Messages")
	require.NoError(os.MkdirAll(msgDir, 0700), "mkdir")

	raw1 := email.NewMessage().
		From("Alice <alice@example.com>").
		Subject("Hello").
		Header("Message-ID", "<msg1@example.com>").
		Body("hi\n").
		Bytes()
	mkEmlx(t, msgDir, "1.emlx", raw1)

	raw2 := email.NewMessage().
		From("Bob <bob@example.com>").
		Subject("Attachments not cached").
		Header("Message-ID", "<msg2@example.com>").
		Body("body only\n").
		Bytes()
	mkEmlx(t, msgDir, "2.partial.emlx", raw2)

	summary, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{
			Identifier:         "alice@example.com",
			NoResume:           true,
			CheckpointInterval: 1,
		},
	)
	require.NoError(err, "ImportEmlxDir")
	require.Equal(int64(2), summary.MessagesAdded, "MessagesAdded")
	require.Equal(int64(1), summary.PartialFiles, "PartialFiles")

	var subjects []string
	rows, err := st.DB().QueryContext(t.Context(), `SELECT subject FROM messages ORDER BY subject`)
	require.NoError(err, "query subjects")
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var s string
		require.NoError(rows.Scan(&s), "scan subject")
		subjects = append(subjects, s)
	}
	require.NoError(rows.Err(), "rows error")
	require.Equal([]string{"Attachments not cached", "Hello"}, subjects)
}

func TestImportEmlxDir_NoMailboxes(t *testing.T) {
	st, tmp := openTestStore(t)

	root := filepath.Join(tmp, "Mail")
	require.NoError(t, os.MkdirAll(root, 0700), "mkdir")

	summary, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{
			Identifier: "test@example.com",
			NoResume:   true,
		},
	)
	require.NoError(t, err, "ImportEmlxDir")
	require.Equal(t, 0, summary.MailboxesTotal, "MailboxesTotal")
}

func TestImportEmlxDir_OversizedFileRejected(t *testing.T) {
	st, tmp := openTestStore(t)

	root := filepath.Join(tmp, "Mail")
	mboxDir := filepath.Join(root, "Mailboxes", "Test.mbox")

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		Subject("Hello").
		Body("hi\n").
		Bytes()
	mkMailboxDir(t, mboxDir, map[string][]byte{"1.emlx": raw})

	summary, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{
			Identifier:         "alice@example.com",
			NoResume:           true,
			CheckpointInterval: 1,
			MaxMessageBytes:    10, // Tiny limit to trigger rejection.
		},
	)
	require.NoError(t, err, "ImportEmlxDir")
	require.Equal(t, int64(0), summary.MessagesAdded, "MessagesAdded")
	assert.NotZero(t, summary.Errors, "expected errors > 0 for oversized file")
}

func TestImportEmlxDir_CancelledLeavesRunning(t *testing.T) {
	st, tmp := openTestStore(t)

	root := filepath.Join(tmp, "Mail")
	mboxDir := filepath.Join(root, "Mailboxes", "Test.mbox")

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		Subject("Hello").
		Body("hi\n").
		Bytes()
	mkMailboxDir(t, mboxDir, map[string][]byte{"1.emlx": raw})

	// Cancel context before starting.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := ImportEmlxDir(ctx, st, root, EmlxImportOptions{
		Identifier:         "alice@example.com",
		NoResume:           true,
		CheckpointInterval: 1,
	})
	require.ErrorIs(t, err, context.Canceled, "ImportEmlxDir")

	// Sync run should still be in "running" state (not completed),
	// so resume can pick it up.
	var status string
	err = st.DB().QueryRowContext(
		t.Context(),
		`SELECT status FROM sync_runs ORDER BY started_at DESC LIMIT 1`,
	).Scan(&status)
	require.NoError(t, err, "select sync")
	require.Equal(t, store.SyncStatusRunning, status)
}

func TestImportEmlxDir_SameMailboxDuplicateFiles(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)

	root := filepath.Join(tmp, "Mail")
	mboxDir := filepath.Join(root, "Mailboxes", "Inbox.mbox")

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Hello").
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<msg1@example.com>").
		Body("Hi Bob.\n").
		Bytes()

	// Two different filenames with identical MIME content in one mailbox.
	mkMailboxDir(t, mboxDir, map[string][]byte{
		"1.emlx": raw,
		"2.emlx": raw,
	})

	summary, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{
			Identifier:         "alice@example.com",
			NoResume:           true,
			CheckpointInterval: 1,
		},
	)
	require.NoError(err, "ImportEmlxDir")

	require.Equal(int64(1), summary.MessagesAdded, "MessagesAdded")

	var msgCount int
	err = st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&msgCount)
	require.NoError(err, "count messages")
	require.Equal(1, msgCount, "msgCount")

	// Only one label mapping (Inbox), not duplicated.
	var mlCount int
	err = st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_labels`).Scan(&mlCount)
	require.NoError(err, "count message_labels")
	require.Equal(1, mlCount, "message_labels count")
}

func TestImportEmlxDir_Idempotent(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)

	root := filepath.Join(tmp, "Mail")
	mboxDir := filepath.Join(root, "Mailboxes", "Test.mbox")

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		Subject("Hello").
		Body("hi\n").
		Bytes()
	mkMailboxDir(t, mboxDir, map[string][]byte{"1.emlx": raw})

	_, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{
			Identifier: "alice@example.com",
			NoResume:   true,
		},
	)
	require.NoError(err, "ImportEmlxDir (first)")

	summary, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{
			Identifier: "alice@example.com",
			NoResume:   true,
		},
	)
	require.NoError(err, "ImportEmlxDir (second)")

	require.Equal(int64(0), summary.MessagesAdded, "MessagesAdded")

	var msgCount int
	err = st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&msgCount)
	require.NoError(err, "count messages")
	require.Equal(1, msgCount, "msgCount")
}

func TestImportEmlxDir_MailboxPathMismatchRechecksDiscovery(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, tmp := openTestStore(t)

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		Subject("Hello").
		Body("hi\n").
		Bytes()

	// Create root with a single mailbox at index 0.
	root := filepath.Join(tmp, "Mail")
	mboxDir := filepath.Join(root, "Mailboxes", "Inbox.mbox")
	mkMailboxDir(t, mboxDir, map[string][]byte{"1.emlx": raw})

	absRoot, err := filepath.Abs(root)
	require.NoError(err, "abs root")

	// Seed checkpoint with correct root but a different mailbox path
	// at index 0, simulating the mailbox tree changing between runs.
	src, err := st.GetOrCreateSource("apple-mail", "alice@example.com")
	require.NoError(err, "get/create source")
	syncID, err := st.StartSync(src.ID, "import-emlx")
	require.NoError(err, "start sync")
	require.NoError(saveEmlxCheckpoint(
		st, syncID, absRoot, 0,
		"/old/path/to/OtherMailbox.mbox", "",
		&store.Checkpoint{},
	), "save checkpoint")
	require.NoError(st.FailSync(syncID, "worker stopped"), "fail prior sync")

	summary, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{Identifier: "alice@example.com", CheckpointInterval: 1},
	)
	require.NoError(err)
	assert.True(summary.WasResumed)
	assert.Equal(int64(1), summary.MessagesAdded)
}

func TestImportEmlxDir_ObsoleteIndexRechecksDiscovery(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		Subject("Hello").
		Body("hi\n").
		Bytes()

	root := filepath.Join(tmp, "Mail")
	mboxDir := filepath.Join(root, "Mailboxes", "Inbox.mbox")
	mkMailboxDir(t, mboxDir, map[string][]byte{"1.emlx": raw})

	absRoot, err := filepath.Abs(root)
	require.NoError(err, "abs root")

	// Seed checkpoint with MailboxIndex = -1 (corrupted data).
	src, err := st.GetOrCreateSource("apple-mail", "alice@example.com")
	require.NoError(err, "get/create source")
	syncID, err := st.StartSync(src.ID, "import-emlx")
	require.NoError(err, "start sync")
	cpJSON, err := json.Marshal(emlxCheckpoint{
		RootDir:      absRoot,
		MailboxIndex: -1,
		LastFile:     "",
	})
	require.NoError(err, "marshal checkpoint")
	require.NoError(st.UpdateSyncCheckpoint(syncID, &store.Checkpoint{
		PageToken: string(cpJSON),
	}), "save checkpoint")
	require.NoError(st.FailSync(syncID, "worker stopped"), "fail prior sync")

	summary, err := ImportEmlxDir(t.Context(), st, root, EmlxImportOptions{Identifier: "alice@example.com"})
	require.NoError(err)
	assert.True(t, summary.WasResumed)
	assert.Equal(t, int64(1), summary.MessagesAdded)
}

func TestImportEmlxDir_RootMismatchDoesNotResume(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		Subject("Hello").
		Body("hi\n").
		Bytes()

	// Seed an active (running) sync with a checkpoint pointing to root A.
	src, err := st.GetOrCreateSource("apple-mail", "alice@example.com")
	require.NoError(err, "get/create source")
	syncID, err := st.StartSync(src.ID, "import-emlx")
	require.NoError(err, "start sync")
	absRootA, err := filepath.Abs(filepath.Join(tmp, "MailA"))
	require.NoError(err, "abs root A")
	require.NoError(saveEmlxCheckpoint(
		st, syncID, absRootA, 0, "", "", &store.Checkpoint{},
	), "save checkpoint")
	require.NoError(st.FailSync(syncID, "worker stopped"), "fail prior sync")

	// Create a mailbox at root B.
	rootB := filepath.Join(tmp, "MailB")
	mboxB := filepath.Join(rootB, "Mailboxes", "Other.mbox")
	mkMailboxDir(t, mboxB, map[string][]byte{"1.emlx": raw})

	// Receipts, not the interrupted root's position, decide what is complete,
	// so another root imports without carrying that run's counters.
	summary, err := ImportEmlxDir(
		t.Context(), st, rootB, EmlxImportOptions{
			Identifier:         "alice@example.com",
			CheckpointInterval: 1,
		},
	)
	require.NoError(err)
	assert.False(t, summary.WasResumed)
	assert.Equal(t, int64(1), summary.MessagesAdded)
}

func TestImportEmlxDir_CheckpointBlockedOnIngestFailure(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)

	root := filepath.Join(tmp, "Mail")
	mboxDir := filepath.Join(root, "Mailboxes", "Test.mbox")

	mkMsg := func(subject string) []byte {
		return email.NewMessage().
			From("Alice <alice@example.com>").
			To("Bob <bob@example.com>").
			Subject(subject).
			Date("Mon, 01 Jan 2024 12:00:00 +0000").
			Header("Message-ID",
				fmt.Sprintf("<%s@example.com>", subject)).
			Body("Hi.\n").
			Bytes()
	}

	mkMailboxDir(t, mboxDir, map[string][]byte{
		"1.emlx": mkMsg("msg1"),
		"2.emlx": mkMsg("msg2"),
		"3.emlx": mkMsg("msg3"),
	})

	// Inject failure on the second message.
	calls := 0
	injectFn := func(
		ctx context.Context, s *store.Store,
		sourceID int64, identifier, attachmentsDir string,
		labelIDs []int64, sourceMsgID, rawHash string,
		raw []byte, fallbackDate time.Time,
		log *slog.Logger,
	) error {
		calls++
		if calls == 2 {
			return errors.New("injected failure")
		}
		return IngestRawMessage(
			ctx, s, sourceID, identifier, attachmentsDir,
			labelIDs, sourceMsgID, rawHash,
			raw, fallbackDate, log,
			nil)
	}

	summary, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{
			Identifier:         "alice@example.com",
			NoResume:           true,
			CheckpointInterval: 1,
			IngestFunc:         injectFn,
		},
	)
	require.NoError(err, "ImportEmlxDir")
	require.True(summary.HardErrors, "expected HardErrors=true")
	// msg1 and msg3 should be ingested; msg2 failed.
	require.Equal(int64(2), summary.MessagesAdded, "MessagesAdded")

	// Verify the checkpoint cursor stayed at msg1 (did not advance
	// past the failed msg2).
	var cursor string
	err = st.DB().QueryRowContext(
		t.Context(),
		`SELECT cursor_before FROM sync_runs
		 ORDER BY started_at DESC LIMIT 1`,
	).Scan(&cursor)
	require.NoError(err, "select cursor")
	var cp emlxCheckpoint
	require.NoError(json.Unmarshal([]byte(cursor), &cp), "unmarshal checkpoint")
	require.Empty(cp.Phase, "failed file import must not enter reply resolution")
	require.Equal("1.emlx", filepath.Base(cp.LastFile),
		"checkpoint LastFile should not advance past failed msg2; got %q", cp.LastFile)

	// Resume should retry msg2 and succeed (no injected failure this time).
	summary2, err := ImportEmlxDir(
		t.Context(), st, root, EmlxImportOptions{
			Identifier:         "alice@example.com",
			NoResume:           false,
			CheckpointInterval: 1,
		},
	)
	require.NoError(err, "ImportEmlxDir (resume)")
	// msg2 should now be added; msg1 and msg3 already exist.
	require.Equal(int64(1), summary2.MessagesAdded, "MessagesAdded (resume)")

	var total int
	err = st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&total)
	require.NoError(err, "count messages")
	require.Equal(3, total, "total messages")
}

// Apple Mail keeps the attachment bytes of a .partial.emlx in a sibling
// Attachments/<num>/<part>/ directory. The importer must inline them so the
// message is stored with its attachment, and report how many it restored.
func TestImportEmlxDir_PartialAttachmentRestoredFromSiblingDir(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, tmp := openTestStore(t)

	root := filepath.Join(tmp, "Mail")
	mboxDir := filepath.Join(root, "Mailboxes", "Test.mbox")
	msgDir := filepath.Join(mboxDir, "Messages")
	require.NoError(os.MkdirAll(msgDir, 0700), "mkdir")

	pdf := []byte("%PDF-1.6\n%synthetic invoice\n")
	raw := strings.Join([]string{
		"From: Bob <bob@example.com>",
		"Subject: Invoice with cached attachment",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="=-b"`,
		"",
		"--=-b",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"see attached",
		"",
		"--=-b",
		"Content-Transfer-Encoding: base64",
		"Content-Disposition: attachment;",
		"\tfilename=\"invoice.pdf\"",
		"Content-Type: application/pdf;",
		"\tname=\"invoice.pdf\"",
		fmt.Sprintf("X-Apple-Content-Length: %d", len(pdf)*4/3),
		"",
		"",
		"--=-b--",
		"",
	}, "\n")
	raw = strings.Replace(raw, "--=-b--", "--=-b\nContent-Transfer-Encoding: base64\nContent-Disposition: attachment; filename=notes.txt\nContent-Type: text/plain\nX-Apple-Content-Length: 12\n\n\n--=-b--", 1)
	mkEmlx(t, msgDir, "3.partial.emlx", []byte(raw))
	// Import the placeholder first, as archives created before restoration did.
	opts := EmlxImportOptions{
		Identifier: "alice@example.com", AttachmentsDir: filepath.Join(tmp, "attachments"),
		NoResume: true,
	}
	summary, err := ImportEmlxDir(t.Context(), st, root, opts)
	require.NoError(err)
	require.Zero(summary.Errors)
	require.Equal(int64(1), summary.MessagesAdded)
	var originalID, conversationID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id, conversation_id FROM messages`).Scan(&originalID, &conversationID))
	labelID, err := st.EnsureLabel(t.Context(), summary.SourceID, "Saved", "Saved", "user")
	require.NoError(err)
	require.NoError(st.AddMessageLabels(t.Context(), originalID, []int64{labelID}))

	attDir := filepath.Join(mboxDir, "Attachments", "3", "2")
	require.NoError(os.MkdirAll(attDir, 0700), "mkdir attachments")
	require.NoError(os.WriteFile(filepath.Join(attDir, "invoice.pdf"), pdf, 0600), "write pdf")

	// A duplicate without a cached attachment must not hide the restored copy
	// later in the same batch.
	mkEmlx(t, msgDir, "2.partial.emlx", []byte(raw))
	notes := []byte("More notes.\n")
	// Runs 2 and 3 offer nothing the archive lacks, so they skip ingestion.
	updated := []int64{1, 1, 0, 0}
	parsedCounts := []int64{2, 2, 2, 2}
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		parsedCounts = []int64{2, 1, 1, 0}
	}
	for run, restored := range []int64{1, 1, 0, 0} {
		if run == 1 {
			secondDir := filepath.Join(mboxDir, "Attachments", "2", "3")
			require.NoError(os.MkdirAll(secondDir, 0700))
			require.NoError(os.WriteFile(filepath.Join(secondDir, "notes.txt"), notes, 0600))
		}
		if run == 2 {
			// Losing one cache file must not remove already archived bytes.
			require.NoError(os.Remove(filepath.Join(attDir, "invoice.pdf")))
		}
		summary, err = ImportEmlxDir(t.Context(), st, root, opts)
		require.NoError(err)
		require.Zero(summary.Errors)
		assert.Zero(summary.MessagesAdded)
		assert.Equal(updated[run], summary.MessagesUpdated, "run %d", run)
		assert.Equal(2-updated[run], summary.MessagesSkipped, "run %d", run)
		assert.Equal(parsedCounts[run], summary.PartialFiles)
		assert.Equal(restored, summary.AttachmentsRestored)
		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
		assert.Equal(1, count)
		var sourceMsgID string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT source_message_id FROM messages WHERE id = ?`, originalID).Scan(&sourceMsgID))
		assert.Equal(fmt.Sprintf("emlx-%x", sha256.Sum256([]byte(raw))), sourceMsgID)
		var currentConversationID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_id FROM messages WHERE id = ?`, originalID).Scan(&currentConversationID))
		assert.Equal(conversationID, currentConversationID)
		storedRaw, err := st.GetMessageRaw(originalID)
		require.NoError(err)
		parsed, err := mime.Parse(storedRaw)
		require.NoError(err)
		require.Len(parsed.Attachments, 2)
		assert.Equal(pdf, parsed.Attachments[0].Content)
		if run > 0 {
			assert.Equal(notes, parsed.Attachments[1].Content)
		}
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_labels WHERE message_id = ?`, originalID).Scan(&count))
		assert.Equal(2, count, "restoration preserves existing labels")
	}

	var filename string
	var size int64
	err = st.DB().QueryRowContext(t.Context(), `SELECT filename, size FROM attachments WHERE filename = 'invoice.pdf'`).Scan(&filename, &size)
	require.NoError(err, "query attachment")
	assert.Equal("invoice.pdf", filename)
	assert.Equal(int64(len(pdf)), size)
}

func TestImportEmlxDir_WarnsOnAttachmentReadFailure(t *testing.T) {
	for _, deniedRel := range []string{"Attachments/3/2/invoice.pdf", "Attachments/3/2", "Attachments"} {
		t.Run(deniedRel, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st, tmp := openTestStore(t)
			root := filepath.Join(tmp, "Test.mbox")
			raw := []byte("From: a@example.com\nContent-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/plain\n\nbody\n--b\nContent-Disposition: attachment; filename=invoice.pdf\nX-Apple-Content-Length: 12\n\n\n--b--\n")
			mkMailboxDir(t, root, map[string][]byte{"3.partial.emlx": raw})
			file := filepath.Join(root, "Attachments", "3", "2", "invoice.pdf")
			require.NoError(os.MkdirAll(filepath.Dir(file), 0700))
			require.NoError(os.WriteFile(file, []byte("%PDF-test"), 0600))
			denied := filepath.Join(root, filepath.FromSlash(deniedRel))
			require.NoError(os.Chmod(denied, 0))
			t.Cleanup(func() { require.NoError(os.Chmod(denied, 0700)) })
			if _, err := os.ReadFile(file); err == nil {
				t.Skip("requires a user subject to filesystem permissions")
			}
			var logs bytes.Buffer
			summary, err := ImportEmlxDir(t.Context(), st, root, EmlxImportOptions{
				Identifier: "a@example.com", Logger: slog.New(slog.NewTextHandler(&logs, nil)),
			})
			require.NoError(err)
			assert.Equal(int64(1), summary.MessagesAdded)
			assert.Zero(summary.AttachmentsRestored)
			assert.False(summary.HardErrors, "an unreadable cache file leaves the file pending, not a failed run")
			assert.Positive(summary.Errors)
			assert.Zero(countEmlxLedgerEntries(t, st, summary.SourceID, "emlx-occurrence", "imported"))
			assert.Contains(logs.String(), "level=WARN")
			assert.Contains(logs.String(), "permission denied")
		})
	}
}

func TestImportEmlxDir_ErrorDetailLimit(t *testing.T) {
	r, a := require.New(t), assert.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "Inbox.mbox")
	mkMailboxDir(t, root, nil)
	const failures = store.SyncRunItemErrorDisplayLimit + 1
	for i := range failures {
		r.NoError(os.WriteFile(filepath.Join(root, "Messages", fmt.Sprintf("%d.emlx", i+1)), nil, 0600))
	}
	summary, err := ImportEmlxDir(t.Context(), st, root, EmlxImportOptions{Identifier: "owner@example.test"})
	r.NoError(err)
	run, err := st.GetLatestSyncContext(t.Context(), summary.SourceID, 0)
	r.NoError(err)
	a.Equal(int64(failures), run.ErrorsCount)
	count, err := st.CountSyncRunItemsContext(t.Context(), run.ID, store.SyncRunItemStatusError)
	r.NoError(err)
	a.Equal(int64(store.SyncRunItemErrorDisplayLimit), count)
}

func TestImportEmlxDir_ErrorDetailFailure(t *testing.T) {
	r, a := require.New(t), assert.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "Inbox.mbox")
	mkMailboxDir(t, root, map[string][]byte{
		"1.emlx": email.NewMessage().Subject("First").Body("Before").Bytes(),
		"3.emlx": email.NewMessage().Subject("Last").Body("After").Bytes(),
	})
	r.NoError(os.WriteFile(filepath.Join(root, "Messages", "2.emlx"), nil, 0600))
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER block_details BEFORE INSERT ON sync_run_items
 BEGIN SELECT RAISE(ABORT, 'synthetic detail failure'); END`)
	r.NoError(err)
	summary, err := ImportEmlxDir(t.Context(), st, root, EmlxImportOptions{Identifier: "owner@example.test"})
	r.ErrorContains(err, "synthetic detail failure")
	a.Equal(int64(2), summary.MessagesAdded)
	run, err := st.GetLatestSyncContext(t.Context(), summary.SourceID, 0)
	r.NoError(err)
	a.Equal(store.SyncStatusFailed, run.Status)
	a.Contains(run.ErrorMessage.String, "2.emlx")
	a.Contains(run.ErrorMessage.String, "synthetic detail failure")
}
