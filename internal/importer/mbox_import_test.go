package importer

import (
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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
	"go.kenn.io/msgvault/internal/testutil/storetest"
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
	_, err = st.DB().ExecContext(t.Context(), `ALTER TABLE hidden_messages RENAME TO messages`)
	require.NoError(t, err)
	summary, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MessagesAdded)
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
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	tmp := t.TempDir()

	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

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
		case 2:
			return errors.New("boom")
		}
		if err := ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, msg, log); err != nil {
			return err
		}
		if calls == 3 {
			// Cancel after successfully ingesting a message following the failure, to mimic
			// an interrupted run with work already done past the failure.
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
	require.Equal(2, messageCount, "messageCount")

	// Resume the interrupted sync and ensure already-ingested messages are not duplicated.
	summary, err := ImportMbox(t.Context(), st, mboxPath, MboxImportOptions{
		SourceType:         "mbox",
		Identifier:         "me@example.com",
		NoResume:           false,
		CheckpointInterval: 1,
	})
	require.NoError(err, "ImportMbox (resume)")
	require.True(summary.WasResumed)

	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount), "count messages (resume)")
	require.Equal(4, messageCount, "messageCount (resume)")

	for _, subj := range []string{"msg1", "msg2", "msg3", "msg4"} {
		var c int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE subject = ?`, subj).Scan(&c), "count subject %q", subj)
		assert.Equal(t, 1, c, "subject %q count", subj)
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
	groups, err := st.SummarizeUnresolvedItems(t.Context(), sum1.SourceID, true)
	require.NoError(err)
	require.Len(groups, 1)
	require.Equal("not_stored", groups[0].Cause)
	require.Equal([]string{path1 + ", message 1"}, groups[0].Examples)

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

func TestImportMboxReadFailureRecovers(t *testing.T) {
	for _, member := range []bool{false, true} {
		t.Run(fmt.Sprintf("member=%t", member), func(t *testing.T) {
			st := testutil.NewTestStore(t)
			path := filepath.Join(t.TempDir(), "mail.mbox")
			header := "From user@example.com Mon Jan 1 12:00:00 2024\nFrom: user@example.com\nSubject: Example\n\n"
			opts := MboxImportOptions{Identifier: "user@example.com", NoResume: true, MaxMessageBytes: 120}
			if member {
				opts.Export = filepath.Join(filepath.Dir(path), "export.zip")
			}
			original := header + strings.Repeat("x", 200) + "\n" + header + strings.Repeat("y", 200) + "\n"
			require.NoError(t, os.WriteFile(path, []byte(original), 0600))
			summary, err := ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			unresolved := func() []store.UnresolvedItemGroup {
				t.Helper()
				groups, err := st.SummarizeUnresolvedItems(t.Context(), summary.SourceID, true)
				require.NoError(t, err)
				return groups
			}
			groups := unresolved()
			require.Len(t, groups, 1)
			assert.Equal(t, "too_large", groups[0].Cause)
			assert.Equal(t, int64(2), groups[0].Count)
			other := filepath.Join(filepath.Dir(path), "other.mbox")
			require.NoError(t, os.WriteFile(other, []byte(header+"Body\n"), 0600))
			_, err = ImportMbox(t.Context(), st, other, opts)
			require.NoError(t, err)
			require.Len(t, unresolved(), 1, "a different file cannot clear this read error")
			_, err = ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			assert.Equal(t, int64(2), unresolved()[0].Count)
			require.NoError(t, os.WriteFile(path, []byte(header+"Body\n"+header+strings.Repeat("y", 200)+"\n"), 0600))
			_, err = ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			assert.Equal(t, int64(2), unresolved()[0].Count, "partial rereads retain prior failures")
			ctx, cancel := context.WithCancel(t.Context())
			opts.IngestFunc = func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
				cancel()
				return nil
			}
			var partial strings.Builder
			partial.WriteString(original)
			for i := range 201 {
				fmt.Fprintf(&partial, "%sBody %d\n", header, i)
			}
			require.NoError(t, os.WriteFile(path, []byte(partial.String()), 0600))
			_, _ = ImportMbox(ctx, st, path, opts)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			assert.Equal(t, int64(2), unresolved()[0].Count, "an interrupted reread keeps the previous failures")
			opts.IngestFunc = nil
			require.NoError(t, os.WriteFile(path, []byte(header+"Body\n"), 0600))
			_, err = ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			assert.Empty(t, unresolved())
		})
	}
}

func TestImportMboxRetriesStoredMessageWithIngestError(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "mail.mbox")
	raw := []byte("From user@example.com Mon Jan 1 12:00:00 2024\nFrom: user@example.com\nMessage-ID: <one@example.com>\nSubject: Example\n\nBody\n")
	require.NoError(t, os.WriteFile(path, raw, 0600))
	opts := MboxImportOptions{SourceType: "gmail", Identifier: "user@example.com", NoResume: true, Labels: []string{"one", "two"}, Export: filepath.Join(filepath.Dir(path), "export.zip"), Member: "a.mbox"}
	opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
		require.NoError(t, ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, msg, log))
		return errors.New("unfinished processing")
	}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	items, err := st.ListUnresolvedDirectoryItemErrors(t.Context(), summary.SourceID, "import-mbox")
	require.NoError(t, err)
	require.Len(t, items, 1)
	other := filepath.Join(filepath.Dir(path), "other.mbox")
	require.NoError(t, os.WriteFile(other, []byte(strings.Replace(string(raw), "one@example.com", "two@example.com", 1)), 0600))
	opts.IngestFunc = ingestRawEmail
	otherOpts := opts
	otherOpts.Member = "b.mbox"
	_, err = ImportMbox(t.Context(), st, other, otherOpts)
	require.NoError(t, err)
	before, err := st.SummarizeUnresolvedItems(t.Context(), summary.SourceID, false)
	require.NoError(t, err)
	require.Len(t, before, 1, "another file cannot settle this failure")
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	opts.IngestFunc = func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
		calls++
		if calls == 1 {
			return errors.New("new failure")
		}
		cancel()
		return nil
	}
	var partial strings.Builder
	partial.Write(raw)
	for i := range 201 {
		fmt.Fprintf(&partial, "From user@example.com Mon Jan 1 12:00:00 2024\nSubject: %d\n\nBody\n", i)
	}
	require.NoError(t, os.WriteFile(path, []byte(partial.String()), 0600))
	_, _ = ImportMbox(ctx, st, path, opts)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	items, err = st.ListUnresolvedDirectoryItemErrors(t.Context(), summary.SourceID, "import-mbox")
	require.NoError(t, err)
	assert.Contains(t, items[0].ErrorMessage, "mbox-message-id:")
	require.NoError(t, os.WriteFile(path, raw, 0600))
	opts.IngestFunc = ingestRawEmail
	retry, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), retry.MessagesUpdated, "retry processes the stored message")
	groups, err := st.SummarizeUnresolvedItems(t.Context(), summary.SourceID, false)
	require.NoError(t, err)
	assert.Empty(t, groups)
}
func TestImportMboxCrossFileRecovery(t *testing.T) {
	for _, duplicate := range []bool{false, true} {
		t.Run(fmt.Sprintf("duplicate=%t", duplicate), func(t *testing.T) {
			st := testutil.NewTestStore(t)
			dir := t.TempDir()
			original := filepath.Join(dir, "original.mbox")
			other := filepath.Join(dir, "other.mbox")
			message := "From user@example.com Mon Jan 1 12:00:00 2024\nFrom: user@example.com\nMessage-ID: <one@example.com>\nSubject: One\n\nBody\n"
			data := message
			if duplicate {
				data += strings.Replace(message, "Subject: One", "Subject: Two", 1)
			}
			require.NoError(t, os.WriteFile(original, []byte(data), 0600))
			require.NoError(t, os.WriteFile(other, []byte(message), 0600))
			opts := MboxImportOptions{Identifier: "user@example.com", NoResume: true}
			opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
				require.NoError(t, ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, msg, log))
				return errors.New("failed")
			}
			summary, err := ImportMbox(t.Context(), st, original, opts)
			require.NoError(t, err)
			opts.IngestFunc = nil
			retry, err := ImportMbox(t.Context(), st, other, opts)
			require.NoError(t, err)
			items, err := st.ListUnresolvedDirectoryItemErrors(t.Context(), summary.SourceID, "import-mbox")
			require.NoError(t, err)
			if duplicate {
				assert.Len(t, items, 2)
			} else {
				assert.Equal(t, int64(1), retry.MessagesUpdated)
				assert.Empty(t, items)
			}
		})
	}
}

func TestGCRetiresOnlyPurgedMboxErrors(t *testing.T) {
	f := storetest.New(t)
	st := f.Store
	path := filepath.Join(t.TempDir(), "mail.mbox")
	message := "From user@example.com Mon Jan 1 12:00:00 2024\nFrom: user@example.com\nSubject: %s\n\nBody\n"
	data := fmt.Sprintf(message, "purged") + fmt.Sprintf(message, "retained") + fmt.Sprintf(message, "shared")
	require.NoError(t, os.WriteFile(path, []byte(data), 0600))
	var keys []string
	opts := MboxImportOptions{SourceType: f.Source.SourceType, Identifier: f.Source.Identifier, IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, dir string, labels []int64, sourceMsgID, hash string, msg *mbox.Message, log *slog.Logger) error {
		require.NoError(t, ingestRawEmail(ctx, st, sourceID, identifier, dir, labels, sourceMsgID, hash, msg, log))
		keys = append(keys, sourceMsgID)
		return errors.New("injected failure")
	}}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	items, err := st.ListUnresolvedDirectoryItemErrors(t.Context(), summary.SourceID, "import-mbox")
	require.NoError(t, err)
	require.Len(t, items, 3)
	f.NewMessage().WithSourceMessageID(strings.TrimSuffix(keys[2], "-3")+"-4").Create(t, st)
	require.NoError(t, st.MarkMessageDeleted(summary.SourceID, keys[0]))
	require.NoError(t, st.MarkMessageDeleted(summary.SourceID, keys[2]))
	plan, err := st.PlanGCContext(t.Context(), store.GCFilter{})
	require.NoError(t, err)
	_, err = st.ExecuteGCContext(t.Context(), plan)
	require.NoError(t, err)
	after, err := st.ListUnresolvedDirectoryItemErrors(t.Context(), summary.SourceID, "import-mbox")
	require.NoError(t, err)
	require.Len(t, after, 2)
	assert.ElementsMatch(t, []string{items[1].SourceMessageID, items[2].SourceMessageID}, []string{after[0].SourceMessageID, after[1].SourceMessageID})
}
