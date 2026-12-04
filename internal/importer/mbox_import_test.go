package importer

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/importer/mboxzip"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestImportMbox_IngestsMessagesThreadsAndAttachments(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	tmp := t.TempDir()

	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	attachmentsDir := filepath.Join(tmp, "attachments")

	raw1 := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Hello").
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<msg1@example.com>").
		Body("Hi Bob.\n").
		WithAttachment("a.txt", "text/plain", []byte("hello")).
		Bytes()

	raw2 := email.NewMessage().
		From("Bob <bob@example.com>").
		To("Alice <alice@example.com>").
		Subject("Re: Hello").
		Date("Mon, 01 Jan 2024 13:00:00 +0000").
		Header("Message-ID", "<msg2@example.com>").
		Header("In-Reply-To", "<msg1@example.com>").
		Header("References", "<msg1@example.com>").
		Body("Reply.\n").
		Bytes()

	mboxData := strings.Builder{}
	mboxData.WriteString("From alice@example.com Mon Jan 1 12:00:00 2024\n")
	mboxData.Write(raw1)
	if !strings.HasSuffix(string(raw1), "\n") {
		mboxData.WriteString("\n")
	}
	mboxData.WriteString("From bob@example.com Mon Jan 1 13:00:00 2024\n")
	mboxData.Write(raw2)
	if !strings.HasSuffix(string(raw2), "\n") {
		mboxData.WriteString("\n")
	}

	mboxPath := filepath.Join(tmp, "hey-export.mbox")
	require.NoError(os.WriteFile(mboxPath, []byte(mboxData.String()), 0600), "write mbox")

	summary, err := ImportMbox(t.Context(), st, mboxPath, MboxImportOptions{
		SourceType:         "hey",
		Identifier:         "me@hey.com",
		Labels:             []string{"hey"},
		NoResume:           true,
		CheckpointInterval: 1,
		AttachmentsDir:     attachmentsDir,
	})
	require.NoError(err, "ImportMbox")
	require.Equal(int64(2), summary.MessagesAdded, "MessagesAdded")

	// Verify counts.
	var (
		sourceCount       int
		conversationCount int
		messageCount      int
		rawCount          int
		labelCount        int
		msgLabelCount     int
		attachmentCount   int
	)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sources WHERE source_type = 'hey' AND identifier = 'me@hey.com'`).Scan(&sourceCount), "count sources")
	require.Equal(1, sourceCount, "sourceCount")
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversations`).Scan(&conversationCount), "count conversations")
	require.Equal(1, conversationCount, "conversationCount")
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount), "count messages")
	require.Equal(2, messageCount, "messageCount")
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_raw`).Scan(&rawCount), "count message_raw")
	require.Equal(2, rawCount, "rawCount")
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM labels WHERE name = 'hey'`).Scan(&labelCount), "count labels")
	require.Equal(1, labelCount, "labelCount")
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_labels`).Scan(&msgLabelCount), "count message_labels")
	require.Equal(2, msgLabelCount, "msgLabelCount")
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attachmentCount), "count attachments")
	require.Equal(1, attachmentCount, "attachmentCount")

	// Verify attachment file exists.
	var storagePath string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT storage_path FROM attachments LIMIT 1`).Scan(&storagePath), "select storage_path")
	require.NotEmpty(storagePath, "storage_path empty")
	_, err = os.Stat(filepath.Join(attachmentsDir, filepath.FromSlash(storagePath)))
	require.NoError(err, "attachment file missing")
}

func TestImportMbox_NoAttachmentsStillRecordsAttachmentMetadata(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	tmp := t.TempDir()

	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Hello").
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<msg1@example.com>").
		Body("Hi Bob.\n").
		WithAttachment("a.txt", "text/plain", []byte("hello")).
		Bytes()

	var mboxData strings.Builder
	mboxData.WriteString("From alice@example.com Mon Jan 1 12:00:00 2024\n")
	mboxData.Write(raw)
	if !strings.HasSuffix(string(raw), "\n") {
		mboxData.WriteString("\n")
	}

	mboxPath := filepath.Join(tmp, "export.mbox")
	require.NoError(os.WriteFile(mboxPath, []byte(mboxData.String()), 0600), "write mbox")

	summary, err := ImportMbox(t.Context(), st, mboxPath, MboxImportOptions{
		SourceType:         "mbox",
		Identifier:         "me@example.com",
		NoResume:           true,
		CheckpointInterval: 1,
		AttachmentsDir:     "",
	})
	require.NoError(err, "ImportMbox")
	require.Equal(int64(1), summary.MessagesAdded, "MessagesAdded")

	var attachmentRows int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attachmentRows), "count attachments")
	require.Equal(0, attachmentRows, "attachmentRows")

	var (
		hasAttachments  bool
		attachmentCount int
	)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT has_attachments, attachment_count FROM messages WHERE subject = 'Hello' LIMIT 1`).Scan(&hasAttachments, &attachmentCount), "select message attachment metadata")
	require.True(hasAttachments, "has_attachments")
	require.Equal(1, attachmentCount, "attachment_count")
}

// TestImportMboxPersistsListID catches an offline MIME import that parses the
// List-Id header but drops it before the shared message persistence boundary.
func TestImportMboxPersistsListID(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	assert := assert.New(t)
	require := require.New(t)
	tmp := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmp, "msgvault.db"))

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("List announcement").
		Header("List-Id", "Example <announce.example.org>").
		Body("Body text.\n").
		Bytes()
	mboxPath := filepath.Join(tmp, "list-id.mbox")
	mboxData := "From alice@example.com Mon Jan 1 12:00:00 2024\n" + string(raw)
	require.NoError(os.WriteFile(mboxPath, []byte(mboxData), 0600), "write mbox")

	_, err := ImportMbox(t.Context(), st, mboxPath, MboxImportOptions{
		SourceType: "mbox",
		Identifier: "owner@example.com",
		NoResume:   true,
	})
	require.NoError(err, "import mbox")

	var listID sql.NullString
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT list_id FROM messages`).Scan(&listID),
		"read imported list ID")
	assert.True(listID.Valid, "list ID should be present")
	assert.Equal("<announce.example.org>", listID.String, "list ID")
}

func TestImportMbox_UnchangedAndAppended(t *testing.T) {
	for _, tc := range []struct {
		name, sourceType, change string
		labels                   []string
		runs                     int
		updated                  int64
	}{
		{name: "unchanged", sourceType: "mbox", runs: 1},
		{name: "appended", sourceType: "mbox", change: "append", runs: 2},
		{name: "labels unchanged", sourceType: "mbox", labels: []string{"work"}, runs: 1},
		{name: "labels deleted", sourceType: "mbox", labels: []string{"work"}, change: "delete labels", runs: 2, updated: 1},
		{name: "label added", sourceType: "mbox", labels: []string{"work"}, change: "add label", runs: 2, updated: 1},
		{name: "google groups labels unchanged", sourceType: "google-groups", runs: 1},
		{name: "google groups labels deleted", sourceType: "google-groups", change: "delete labels", runs: 2, updated: 1},
		{name: "google groups label added", sourceType: "google-groups", change: "add label", runs: 2, updated: 1},
		{name: "reader error still records a run", sourceType: "mbox", change: "reader error", runs: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			path := filepath.Join(t.TempDir(), "archive.mbox")
			data := "From sender@example.com Mon Jan 1 00:00:00 2024\nFrom: sender@example.com\nX-Google-Groups: group\nX-Gmail-Labels: work\nSubject: One\n\nHello.\n"
			opts := MboxImportOptions{SourceType: tc.sourceType, Identifier: "me@example.com", Labels: tc.labels, CheckpointInterval: 1}
			if tc.change == "reader error" {
				data = "From sender@example.com Mon Jan 1 00:00:00 2024\nSubject: " + strings.Repeat("x", 256) + "\n\nLarge\n\n" + data
				opts.MaxMessageBytes = 128
			}
			require.NoError(t, os.WriteFile(path, []byte(data), 0600))
			_, err := ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			switch tc.change {
			case "append":
				require.NoError(t, os.WriteFile(path, []byte(data+"From other@example.com Mon Jan 1 00:00:01 2024\nSubject: Two\n\nSecond\n"), 0600))
			case "delete labels":
				_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_labels`)
				require.NoError(t, err)
			case "add label":
				opts.Labels = append(opts.Labels, "later")
			}
			summary, err := ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			assert.Equal(t, tc.updated, summary.LabelsUpdated)
			var runs int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
			assert.Equal(t, tc.runs, runs)
			if tc.change == "append" {
				assert.Equal(t, int64(1), summary.MessagesAdded)
			}
			if tc.change == "reader error" {
				var count int
				require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT errors_count FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&count))
				assert.Equal(t, 1, count)
			}
		})
	}
}

func TestImportMbox_UnchangedRejectsReservedOperation(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "archive.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From sender@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0600))
	opts := MboxImportOptions{SourceType: "mbox", Identifier: "me@example.com"}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	_, err = st.CreateSyncOperation(summary.SourceID, "pending-operation")
	require.NoError(t, err)
	_, err = ImportMbox(t.Context(), st, path, opts)
	assert.ErrorIs(t, err, store.ErrSyncAlreadyActive)
}

func TestImportMbox_NoResumeSupersedesCheckpoint(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "archive.mbox")
	data := []byte("From sender@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n")
	require.NoError(t, os.WriteFile(path, data, 0600))
	opts := MboxImportOptions{SourceType: "mbox", Identifier: "me@example.com"}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	runID, err := st.StartSync(summary.SourceID, "import-mbox")
	require.NoError(t, err)
	require.NoError(t, saveMboxCheckpoint(st, runID, path, path, &store.Checkpoint{MessagesProcessed: 1}))
	require.NoError(t, st.FailSync(runID, "interrupted"))

	opts.NoResume = true
	summary, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.False(t, summary.WasResumed)
	_, err = st.GetLatestCheckpointedSyncByType(t.Context(), summary.SourceID, "import-mbox")
	require.ErrorIs(t, err, store.ErrSyncRunNotFound)
	var runs int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
	assert.Equal(t, 3, runs)
}

func TestImportMbox_IsIdempotentAcrossPathChanges(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	tmp := t.TempDir()

	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	raw1 := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("One").
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<msg1@example.com>").
		Body("Msg1.\n").
		Bytes()

	raw2 := email.NewMessage().
		From("Bob <bob@example.com>").
		To("Alice <alice@example.com>").
		Subject("Two").
		Date("Mon, 01 Jan 2024 13:00:00 +0000").
		Header("Message-ID", "<msg2@example.com>").
		Body("Msg2.\n").
		Bytes()

	var mboxData strings.Builder
	mboxData.WriteString("From alice@example.com Mon Jan 1 12:00:00 2024\n")
	mboxData.Write(raw1)
	if !strings.HasSuffix(string(raw1), "\n") {
		mboxData.WriteString("\n")
	}
	mboxData.WriteString("From bob@example.com Mon Jan 1 13:00:00 2024\n")
	mboxData.Write(raw2)
	if !strings.HasSuffix(string(raw2), "\n") {
		mboxData.WriteString("\n")
	}

	dir1 := filepath.Join(tmp, "a")
	dir2 := filepath.Join(tmp, "b")
	require.NoError(os.MkdirAll(dir1, 0700), "mkdir dir1")
	require.NoError(os.MkdirAll(dir2, 0700), "mkdir dir2")

	mboxPath1 := filepath.Join(dir1, "export.mbox")
	mboxPath2 := filepath.Join(dir2, "export.mbox")
	require.NoError(os.WriteFile(mboxPath1, []byte(mboxData.String()), 0600), "write mbox1")
	require.NoError(os.WriteFile(mboxPath2, []byte(mboxData.String()), 0600), "write mbox2")

	_, err := ImportMbox(t.Context(), st, mboxPath1, MboxImportOptions{
		SourceType:         "mbox",
		Identifier:         "me@example.com",
		NoResume:           true,
		CheckpointInterval: 1,
	})
	require.NoError(err, "ImportMbox")

	var messageCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount), "count messages")
	require.Equal(2, messageCount, "messageCount")

	_, err = ImportMbox(t.Context(), st, mboxPath2, MboxImportOptions{
		SourceType:         "mbox",
		Identifier:         "me@example.com",
		NoResume:           true,
		CheckpointInterval: 1,
	})
	require.NoError(err, "ImportMbox (second path)")

	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount), "count messages (second path)")
	require.Equal(2, messageCount, "messageCount (second path)")
}

func TestParseFromLineDate_NamedTimezone(t *testing.T) {
	got, ok := parseFromLineDate("From sender@example.com Mon Jan 1 00:00:00 MST 2024")
	require.True(t, ok)
	require.Equal(t, 2024, got.Year())
}

func TestImportMbox_InvalidInput_ReturnsErrorAndFailsSync(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	tmp := t.TempDir()

	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	mboxPath := filepath.Join(tmp, "not-mbox.txt")
	require.NoError(os.WriteFile(mboxPath, []byte("this is not an mbox file\n"), 0600), "write file")

	_, err := ImportMbox(t.Context(), st, mboxPath, MboxImportOptions{
		SourceType:         "mbox",
		Identifier:         "me@example.com",
		NoResume:           true,
		CheckpointInterval: 1,
	})
	require.Error(err)

	var status string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT status FROM sync_runs ORDER BY started_at DESC LIMIT 1`).Scan(&status), "select status")
	require.Equal(store.SyncStatusFailed, status)
}

func TestImportMbox_IdenticalRawMessagesAreImportedOnce(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	tmp := t.TempDir()

	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Dup").
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<dup@example.com>").
		Body("Same.\n").
		Bytes()

	var mboxData strings.Builder
	mboxData.WriteString("From alice@example.com Mon Jan 1 12:00:00 2024\n")
	mboxData.Write(raw)
	if !strings.HasSuffix(string(raw), "\n") {
		mboxData.WriteString("\n")
	}
	mboxData.WriteString("From alice@example.com Mon Jan 1 12:00:01 2024\n")
	mboxData.Write(raw)
	if !strings.HasSuffix(string(raw), "\n") {
		mboxData.WriteString("\n")
	}

	mboxPath := filepath.Join(tmp, "dup.mbox")
	require.NoError(os.WriteFile(mboxPath, []byte(mboxData.String()), 0600), "write mbox")

	summary, err := ImportMbox(t.Context(), st, mboxPath, MboxImportOptions{
		SourceType:         "mbox",
		Identifier:         "me@example.com",
		NoResume:           true,
		CheckpointInterval: 1,
	})
	require.NoError(err, "ImportMbox")
	require.Equal(int64(2), summary.MessagesProcessed, "MessagesProcessed")
	require.Equal(int64(1), summary.MessagesAdded, "MessagesAdded")
	require.Equal(int64(1), summary.MessagesSkipped, "MessagesSkipped")
	require.Equal(int64(0), summary.Errors, "Errors")

	var messageCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount), "count messages")
	require.Equal(1, messageCount, "messageCount")
}

func TestImportMbox_RerunRepairsMissingRawInsteadOfSkipping(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	tmp := t.TempDir()

	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Hello").
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<msg1@example.com>").
		Body("Hi Bob.\n").
		Bytes()

	var mboxData strings.Builder
	mboxData.WriteString("From alice@example.com Mon Jan 1 12:00:00 2024\n")
	mboxData.Write(raw)
	if !strings.HasSuffix(string(raw), "\n") {
		mboxData.WriteString("\n")
	}

	mboxPath := filepath.Join(tmp, "export.mbox")
	require.NoError(os.WriteFile(mboxPath, []byte(mboxData.String()), 0600), "write mbox")

	// Create a partial ingest: message row exists, but no message_raw row.
	src, err := st.GetOrCreateSource("mbox", "me@example.com")
	require.NoError(err, "get/create source")
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread1", "Thread")
	require.NoError(err, "ensure conversation")

	sum := sha256.Sum256(raw)
	rawHash := hex.EncodeToString(sum[:])

	sourceMsgID := fmt.Sprintf("mbox-%s-%d", rawHash, int64(1))
	_, err = st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: sourceMsgID,
		MessageType:     "email",
	})
	require.NoError(err, "upsert message")

	summary, err := ImportMbox(t.Context(), st, mboxPath, MboxImportOptions{
		SourceType:         "mbox",
		Identifier:         "me@example.com",
		NoResume:           false,
		CheckpointInterval: 1,
	})
	require.NoError(err, "ImportMbox")
	require.Equal(int64(0), summary.MessagesSkipped, "MessagesSkipped")

	var rawCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `
	SELECT COUNT(*)
	FROM message_raw mr
	JOIN messages m ON m.id = mr.message_id
	WHERE m.source_id = ? AND m.source_message_id = ?
`, src.ID, sourceMsgID).Scan(&rawCount), "count message_raw")
	require.Equal(1, rawCount, "rawCount")
}

func TestImportMbox_RerunRetriesAttachmentsAfterStoreFailure(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	tmp := t.TempDir()

	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	attachmentsDir := filepath.Join(tmp, "attachments")
	// Force attachment storage errors by making the attachments path a file.
	require.NoError(os.WriteFile(attachmentsDir, []byte("not a dir"), 0600), "write attachments sentinel")

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Hello").
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<msg1@example.com>").
		Body("Hi Bob.\n").
		WithAttachment("a.txt", "text/plain", []byte("hello")).
		Bytes()

	var mboxData strings.Builder
	mboxData.WriteString("From alice@example.com Mon Jan 1 12:00:00 2024\n")
	mboxData.Write(raw)
	if !strings.HasSuffix(string(raw), "\n") {
		mboxData.WriteString("\n")
	}

	mboxPath := filepath.Join(tmp, "export.mbox")
	require.NoError(os.WriteFile(mboxPath, []byte(mboxData.String()), 0600), "write mbox")

	// Attachment storage is best-effort: the ingest succeeds even
	// though the attachment file couldn't be written to disk.
	_, err := ImportMbox(t.Context(), st, mboxPath, MboxImportOptions{
		SourceType:         "mbox",
		Identifier:         "me@example.com",
		NoResume:           true,
		CheckpointInterval: 1,
		AttachmentsDir:     attachmentsDir,
	})
	require.NoError(err, "ImportMbox")

	// Message + raw MIME are committed inside the atomic transaction.
	var rawCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_raw`).Scan(&rawCount), "count message_raw")
	require.Equal(1, rawCount, "rawCount")

	// Attachment was not stored because disk write failed, but the
	// attachment count correction updated the metadata to reflect this.
	var attachmentCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attachmentCount), "count attachments")
	require.Equal(0, attachmentCount, "attachmentCount")

	// Metadata was corrected to reflect zero stored attachments.
	var hasAttachments bool
	var metaCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT has_attachments, attachment_count FROM messages LIMIT 1`,
	).Scan(&hasAttachments, &metaCount), "select attachment metadata")
	require.False(hasAttachments, "has_attachments should be false")
	require.Equal(0, metaCount, "attachment_count")

	// Fix the attachments dir, rerun — the message is already
	// ingested so it's skipped, but verify no errors.
	require.NoError(os.Remove(attachmentsDir), "remove attachments file")
	require.NoError(os.MkdirAll(attachmentsDir, 0700), "mkdir attachments dir")

	summary, err := ImportMbox(t.Context(), st, mboxPath, MboxImportOptions{
		SourceType:         "mbox",
		Identifier:         "me@example.com",
		NoResume:           true,
		CheckpointInterval: 1,
		AttachmentsDir:     attachmentsDir,
	})
	require.NoError(err, "ImportMbox (rerun)")
	require.Equal(int64(1), summary.MessagesSkipped, "MessagesSkipped")
}

func TestImportMbox_ResolveFailureFailsSyncAndRerunImports(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	path := filepath.Join(t.TempDir(), "export.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 12:00:00 2024\nFrom: a@example.com\nSubject: One\n\nBody\n"), 0600))
	_, err := st.DB().ExecContext(t.Context(), `ALTER TABLE messages RENAME TO hidden_messages`)
	require.NoError(t, err)
	opts := MboxImportOptions{Identifier: "me@example.com"}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.Errors)
	var status string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT status FROM sync_runs ORDER BY started_at DESC LIMIT 1`).Scan(&status))
	assert.Equal(t, store.SyncStatusFailed, status)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Contains(t, items[0].ErrorMessage, "resolve mbox message ID")
	_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE hidden_messages RENAME TO messages`)
	require.NoError(t, err)
	summary, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestImportMbox_ResolveFailureRecordingError(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	path := filepath.Join(t.TempDir(), "export.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 12:00:00 2024\nFrom: a@example.com\nSubject: One\n\nBody\n"), 0600))
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_item_record BEFORE INSERT ON sync_run_items BEGIN SELECT RAISE(FAIL, 'item record unavailable'); END`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE messages RENAME TO hidden_messages`)
	require.NoError(t, err)
	_, err = ImportMbox(t.Context(), st, path, MboxImportOptions{Identifier: "me@example.com"})
	require.ErrorContains(t, err, "record mbox item outcome")
	assert.ErrorContains(t, err, "item record unavailable")
}

func TestImportMbox_SoftErrorsDoNotFailSync(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	assert := assert.New(t)
	tmp := t.TempDir()

	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	maxBytes := int64(64)

	mboxData := strings.Join([]string{
		"From sender@example.com Mon Jan 1 00:00:00 2024",
		"Subject: " + strings.Repeat("a", 200),
		"",
		"Body1",
		"",
		"From sender@example.com Mon Jan 1 00:00:01 2024",
		"Subject: Two",
		"",
		"Body2",
		"",
	}, "\n")

	mboxPath := filepath.Join(tmp, "export.mbox")
	require.NoError(os.WriteFile(mboxPath, []byte(mboxData), 0600), "write mbox")

	summary, err := ImportMbox(t.Context(), st, mboxPath, MboxImportOptions{
		SourceType:         "mbox",
		Identifier:         "me@example.com",
		NoResume:           true,
		CheckpointInterval: 1,
		MaxMessageBytes:    maxBytes,
	})
	require.NoError(err, "ImportMbox")
	assert.NotZero(summary.Errors, "expected errors > 0")
	assert.False(summary.HardErrors, "expected no hard errors")

	var (
		status      string
		errorsCount int
	)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT status, errors_count FROM sync_runs ORDER BY started_at DESC LIMIT 1`).Scan(&status, &errorsCount), "select sync")
	require.Equal(store.SyncStatusCompleted, status)
	assert.NotZero(errorsCount, "errorsCount")
}

func TestImportMbox_ResumeAfterFailedIngestAndCancel(t *testing.T) {
	for _, tc := range []struct {
		name                                        string
		failAt, cancelAt, initialCount, wantSkipped int
	}{
		{name: "after failed ingest", failAt: 2, cancelAt: 3, initialCount: 2, wantSkipped: 2},
		{name: "after last ingest", cancelAt: 4, initialCount: 4, wantSkipped: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			tmp := t.TempDir()

			st := testutil.NewTestStore(t)

			raw := func(subject string) []byte {
				return email.NewMessage().
					From("Alice <alice@example.com>").
					To("Bob <bob@example.com>").
					Subject(subject).
					Date("Mon, 01 Jan 2024 12:00:00 +0000").
					Header("Message-ID", fmt.Sprintf("<%s@example.com>", subject)).
					Body("Hi.\n").
					Bytes()
			}

			var mboxData strings.Builder
			mboxData.WriteString("From alice@example.com Mon Jan 1 12:00:00 2024\n")
			mboxData.Write(raw("msg1"))
			if !strings.HasSuffix(mboxData.String(), "\n") {
				mboxData.WriteString("\n")
			}
			mboxData.WriteString("From alice@example.com Mon Jan 1 12:00:01 2024\n")
			mboxData.Write(raw("msg2"))
			if !strings.HasSuffix(mboxData.String(), "\n") {
				mboxData.WriteString("\n")
			}
			mboxData.WriteString("From alice@example.com Mon Jan 1 12:00:02 2024\n")
			mboxData.Write(raw("msg3"))
			if !strings.HasSuffix(mboxData.String(), "\n") {
				mboxData.WriteString("\n")
			}
			mboxData.WriteString("From alice@example.com Mon Jan 1 12:00:03 2024\n")
			mboxData.Write(raw("msg4"))
			if !strings.HasSuffix(mboxData.String(), "\n") {
				mboxData.WriteString("\n")
			}

			mboxPath := filepath.Join(tmp, "export.mbox")
			require.NoError(os.WriteFile(mboxPath, []byte(mboxData.String()), 0600), "write mbox")

			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)

			calls := 0
			ingestFn := func(ctx context.Context, st *store.Store, sourceID int64, identifier string, attachmentsDir string, labelIDs []int64, sourceMsgID string, rawHash string, msg *mbox.Message, log *slog.Logger) error {
				calls++
				switch calls {
				case tc.failAt:
					return errors.New("boom")
				}
				if err := ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, msg, log); err != nil {
					return err
				}
				if calls == tc.cancelAt {
					cancel()
				}
				return nil
			}

			_, err := ImportMbox(ctx, st, mboxPath, MboxImportOptions{
				SourceType:         "mbox",
				Identifier:         "me@example.com",
				NoResume:           true,
				CheckpointInterval: 1,
				IngestFunc:         ingestFn,
			})
			require.NoError(err, "ImportMbox")

			var status string
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT status FROM sync_runs ORDER BY started_at DESC LIMIT 1`).Scan(&status), "select sync")
			require.Equal(store.SyncStatusRunning, status)

			var messageCount int
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount), "count messages")
			require.Equal(tc.initialCount, messageCount, "messageCount")

			// Resume the interrupted sync and ensure already-ingested messages are not duplicated.
			summary, err := ImportMbox(t.Context(), st, mboxPath, MboxImportOptions{
				SourceType:         "mbox",
				Identifier:         "me@example.com",
				NoResume:           false,
				CheckpointInterval: 1,
			})
			require.NoError(err, "ImportMbox (resume)")
			require.True(summary.WasResumed)
			assert.EqualValues(t, tc.wantSkipped, summary.MessagesSkipped)

			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount), "count messages (resume)")
			require.Equal(4, messageCount, "messageCount (resume)")

			for _, subj := range []string{"msg1", "msg2", "msg3", "msg4"} {
				var c int
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE subject = ?`), subj).Scan(&c), "count subject %q", subj)
				assert.Equal(t, 1, c, "subject %q count", subj)
			}
		})
	}
}

func TestImportMbox_RejectsLiveSyncOwner(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	mboxPath := filepath.Join(tmp, "export.mbox")
	require.NoError(os.WriteFile(mboxPath, []byte(
		"From sender@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n",
	), 0o600))
	src, err := st.GetOrCreateSource("mbox", "user@example.com")
	require.NoError(err)
	_, err = st.StartSync(src.ID, "import-mbox")
	require.NoError(err)

	_, err = ImportMbox(t.Context(), st, mboxPath, MboxImportOptions{
		Identifier: "user@example.com",
	})

	require.ErrorIs(err, store.ErrSyncAlreadyActive)
}

func TestImportMbox_HardIngestErrorLeavesNoMessages(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	tmp := t.TempDir()

	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	raw1 := email.NewMessage().
		From("Alice <alice@example.com>").
		Subject("File1").
		Body("body1\n").
		Bytes()

	writeMbox := func(name string, raw []byte) string {
		var buf strings.Builder
		buf.WriteString("From alice@example.com Mon Jan 1 12:00:00 2024\n")
		buf.Write(raw)
		if !strings.HasSuffix(buf.String(), "\n") {
			buf.WriteString("\n")
		}
		p := filepath.Join(tmp, name)
		require.NoError(os.WriteFile(p, []byte(buf.String()), 0600), "write mbox %s", name)
		return p
	}

	path1 := writeMbox("file1.mbox", raw1)

	// Inject ingest failure to cause HardErrors on file1.
	failIngest := func(_ context.Context, _ *store.Store, _ int64, _ string, _ string, _ []int64, _ string, _ string, _ *mbox.Message, _ *slog.Logger) error {
		return errors.New("injected failure")
	}

	sum1, err := ImportMbox(t.Context(), st, path1, MboxImportOptions{
		SourceType:         "mbox",
		Identifier:         "me@example.com",
		NoResume:           true,
		CheckpointInterval: 1,
		IngestFunc:         failIngest,
	})
	require.NoError(err, "ImportMbox file1")
	require.True(sum1.HardErrors, "expected HardErrors=true for file1")

	var msgCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&msgCount), "count messages")
	require.Equal(0, msgCount, "msgCount (file1 failed)")
}

type cancelOnLogMessageHandler struct {
	msg    string
	cancel func()
	next   slog.Handler
}

func (h *cancelOnLogMessageHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *cancelOnLogMessageHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == h.msg {
		h.cancel()
	}
	if err := h.next.Handle(ctx, r); err != nil {
		return fmt.Errorf("delegate slog handler: %w", err)
	}
	return nil
}

func (h *cancelOnLogMessageHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &cancelOnLogMessageHandler{
		msg:    h.msg,
		cancel: h.cancel,
		next:   h.next.WithAttrs(attrs),
	}
}

func (h *cancelOnLogMessageHandler) WithGroup(name string) slog.Handler {
	return &cancelOnLogMessageHandler{
		msg:    h.msg,
		cancel: h.cancel,
		next:   h.next.WithGroup(name),
	}
}

func TestImportMbox_ReorderedExportAddsNoDuplicates(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "export.mbox")
	message := func(subject string) []byte {
		return email.NewMessage().From("a@example.com").To("b@example.com").Subject(subject).Body(subject + "\n").Bytes()
	}
	a, b, n := message("A"), message("B"), message("New")
	write := func(messages ...[]byte) {
		t.Helper()
		var data strings.Builder
		for _, raw := range messages {
			data.WriteString("From a@example.com Mon Jan 1 12:00:00 2024\n")
			data.Write(raw)
			if !strings.HasSuffix(string(raw), "\n") {
				data.WriteByte('\n')
			}
		}
		require.NoError(t, os.WriteFile(path, []byte(data.String()), 0600))
	}
	importFile := func() *MboxImportSummary {
		t.Helper()
		summary, err := ImportMbox(t.Context(), st, path, MboxImportOptions{Identifier: "me@example.com"})
		require.NoError(t, err)
		require.Zero(t, summary.Errors)
		return summary
	}
	write(a, b)
	require.Equal(t, int64(2), importFile().MessagesAdded)
	write(b, a)
	importFile()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	assert.Equal(t, 2, count)
	write(n, b, a)
	assert.Equal(t, int64(1), importFile().MessagesAdded)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	assert.Equal(t, 3, count)
}

func TestImportMboxUnresolvedItemsClearAfterRetry(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "groups.mbox")
	raw := "From user@example.com Mon Jan 1 12:00:00 2024\nFrom: user@example.com\nSubject: Example\n\nBody\n"
	require.NoError(t, os.WriteFile(path, []byte(raw), 0600))
	opts := MboxImportOptions{SourceType: "google-groups", Identifier: "group@example.com", NoResume: true}
	opts.IngestFunc = func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
		return errors.New("ingest failed")
	}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	total, items, err := st.ListUnresolvedSyncItems(t.Context(), summary.SourceID, 0, 100, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, items, 1)
	opts.IngestFunc = nil
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	total, _, err = st.ListUnresolvedSyncItems(t.Context(), summary.SourceID, 0, 100, false)
	require.NoError(t, err)
	assert.Zero(t, total)
}

func TestImportMboxReadErrorIdentityAcrossExtraction(t *testing.T) {
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	first := "From user@example.com Mon Jan 1 12:00:00 2024\nFrom: user@example.com\nSubject: First\n\n"
	second := "From user@example.com Mon Jan 1 12:00:01 2024\nFrom: user@example.com\nSubject: Second\n\n"
	writeZip := func(path, data string) {
		t.Helper()
		f, err := os.Create(path)
		require.NoError(t, err)
		zw := zip.NewWriter(f)
		w, err := zw.Create("mail.mbox")
		require.NoError(t, err)
		_, err = w.Write([]byte(data))
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		require.NoError(t, f.Close())
	}
	extract := func(path, cache string) string {
		t.Helper()
		files, err := mboxzip.ResolveMboxExport(path, filepath.Join(dir, cache), nil)
		require.NoError(t, err)
		require.Len(t, files, 1)
		return files[0]
	}
	opts := MboxImportOptions{SourceType: "google-groups", Identifier: "group@example.com", NoResume: true, MaxMessageBytes: 120, Export: filepath.Join(dir, "export.zip")}
	writeZip(opts.Export, first+strings.Repeat("x", 20)+"\n"+second+strings.Repeat("y", 200)+"\n")
	firstPath := extract(opts.Export, "first")
	summary, err := ImportMbox(t.Context(), st, firstPath, opts)
	require.NoError(t, err)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Contains(t, items[0].ErrorMessage, opts.Export)
	assert.Contains(t, items[0].ErrorMessage, filepath.Base(firstPath))
	assert.Contains(t, items[0].ErrorMessage, "message 2")
	other := opts
	other.Export = filepath.Join(dir, "other.zip")
	writeZip(other.Export, first+strings.Repeat("z", 200)+"\n")
	_, err = ImportMbox(t.Context(), st, extract(other.Export, "other"), other)
	require.NoError(t, err)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 2)
	otherID := items[len(items)-1].SourceMessageID
	renamed := filepath.Join(dir, "renamed.zip")
	require.NoError(t, os.Rename(opts.Export, renamed))
	opts.Export = renamed
	_, err = ImportMbox(t.Context(), st, firstPath, opts)
	require.NoError(t, err)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 2)
	writeZip(opts.Export, first+"Short\n"+second+strings.Repeat("y", 200)+"\n")
	_, err = ImportMbox(t.Context(), st, extract(opts.Export, "second"), opts)
	require.NoError(t, err)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 2)
	writeZip(opts.Export, first+"Short\n"+second+"Repaired body\n")
	_, err = ImportMbox(t.Context(), st, extract(opts.Export, "repaired"), opts)
	require.NoError(t, err)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, otherID, items[0].SourceMessageID)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ? AND subject = ?`), summary.SourceID, "Second").Scan(&count))
	assert.Equal(t, 1, count)
}

func TestImportMboxReconcilesReadErrorsAfterMessagesRemoved(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "mail.mbox")
	first := "From user@example.com Mon Jan 1 12:00:00 2024\nFrom: user@example.com\nSubject: First\n\n"
	second := "From user@example.com Mon Jan 1 12:00:01 2024\nFrom: user@example.com\nSubject: Second\n\n"
	opts := MboxImportOptions{Identifier: "user@example.com", NoResume: true, MaxMessageBytes: 120}
	require.NoError(t, os.WriteFile(path, []byte(first+strings.Repeat("x", 200)+"\n"+second+strings.Repeat("y", 200)+"\n"), 0600))
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.NoError(t, os.WriteFile(path, []byte(second+"Repaired\n"), 0600))
	ctx, cancel := context.WithCancel(t.Context())
	opts.IngestFunc = func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
		cancel()
		return context.Canceled
	}
	_, err = ImportMbox(ctx, st, path, opts)
	require.NoError(t, err)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.Len(t, items, 3)
	opts.IngestFunc = nil
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestImportMboxRetriesStoredMessageWithIngestError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels []string
		want   []string
	}{
		{name: "different", labels: []string{"three"}, want: []string{"one", "two", "three"}},
		{name: "none", want: []string{"one", "two"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			path := filepath.Join(t.TempDir(), "mail.mbox")
			require.NoError(t, os.WriteFile(path, []byte("From user@example.com Mon Jan 1 12:00:00 2024\nFrom: user@example.com\nSubject: Example\n\nBody\n"), 0600))
			opts := MboxImportOptions{SourceType: "gmail", Identifier: "user@example.com", NoResume: true, Labels: []string{"one", "two"}}
			opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
				require.NoError(t, ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, msg, log))
				return errors.New("unfinished processing")
			}
			summary, err := ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			items, err := st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
			require.NoError(t, err)
			require.Len(t, items, 1)
			run, err := st.StartSync(summary.SourceID, "incremental")
			require.NoError(t, err)
			require.NoError(t, st.CompleteSync(run, ""))
			total, items, err := st.ListUnresolvedSyncItems(t.Context(), summary.SourceID, 0, 10, false)
			require.NoError(t, err)
			assert.Equal(t, int64(1), total)
			require.Len(t, items, 1)
			var retried bool
			opts.Labels = tc.labels
			opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
				retried = true
				return ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, msg, log)
			}
			_, err = ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			assert.True(t, retried)
			total, items, err = st.ListUnresolvedSyncItems(t.Context(), summary.SourceID, 0, 10, false)
			require.NoError(t, err)
			assert.Zero(t, total)
			assert.Empty(t, items)
			var messageID int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&messageID))
			labels, err := st.MessageLabelIDsContext(t.Context(), messageID)
			require.NoError(t, err)
			want := make([]int64, 0, len(tc.want))
			for _, name := range tc.want {
				id, err := st.EnsureLabel(t.Context(), summary.SourceID, name, name, "user")
				require.NoError(t, err)
				want = append(want, id)
			}
			assert.ElementsMatch(t, want, labels)
		})
	}
}

func TestImportMboxRetryLabelLookupFailure(t *testing.T) {
	testutil.SkipIfPostgres(t, "renames a SQLite table to fail the label lookup")
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "mail.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From user@example.com Mon Jan 1 12:00:00 2024\nFrom: user@example.com\nSubject: Example\n\nBody\n"), 0600))
	opts := MboxImportOptions{Identifier: "user@example.com", NoResume: true, Labels: []string{"one"}}
	opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
		require.NoError(t, ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, msg, log))
		return errors.New("unfinished processing")
	}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE message_labels RENAME TO unavailable_message_labels`)
	require.NoError(t, err)
	opts.Labels = nil
	opts.IngestFunc = nil
	retry, err := ImportMbox(t.Context(), st, path, opts)
	_, restoreErr := st.DB().ExecContext(t.Context(), `ALTER TABLE unavailable_message_labels RENAME TO message_labels`)
	require.NoError(t, restoreErr)
	require.NoError(t, err)
	assert.True(t, retry.HardErrors)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Contains(t, items[0].ErrorMessage, "load labels for retry")
	var status string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT status FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&status))
	assert.Equal(t, "failed", status)
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.Empty(t, items)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_labels`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestImportMboxRetryExistenceLookupFailure(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses SQLite authorizer to fail the existence lookup")
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "mail.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From user@example.com Mon Jan 1 12:00:00 2024\nFrom: user@example.com\nSubject: Example\n\nBody\n"), 0600))
	opts := MboxImportOptions{Identifier: "user@example.com", NoResume: true}
	opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
		require.NoError(t, ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, msg, log))
		return errors.New("unfinished processing")
	}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	st.DB().SetMaxOpenConns(1)
	conn, err := st.DB().Conn(t.Context())
	require.NoError(t, err)
	rawSeen, afterRaw := false, false
	require.NoError(t, conn.Raw(func(driverConn any) error {
		sqliteConn, ok := driverConn.(*sqlite3.SQLiteConn)
		require.True(t, ok)
		sqliteConn.RegisterAuthorizer(func(action int, table, _, _ string) int {
			if action == sqlite3.SQLITE_SELECT && rawSeen {
				afterRaw = true
			}
			if action == sqlite3.SQLITE_READ && table == "message_raw" {
				rawSeen = true
			}
			if action == sqlite3.SQLITE_READ && table == "messages" && afterRaw {
				return sqlite3.SQLITE_DENY
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	called := false
	opts.IngestFunc = func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
		called = true
		return nil
	}
	_, importErr := ImportMbox(t.Context(), st, path, opts)
	conn, err = st.DB().Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(driverConn any) error {
		sqliteConn, ok := driverConn.(*sqlite3.SQLiteConn)
		require.True(t, ok)
		sqliteConn.RegisterAuthorizer(nil)
		return nil
	}))
	require.NoError(t, conn.Close())
	require.ErrorContains(t, importErr, "find message for retry")
	assert.False(t, called)
	latest, err := st.GetLatestSync(summary.SourceID)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusFailed, latest.Status)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.Len(t, items, 1)
}
