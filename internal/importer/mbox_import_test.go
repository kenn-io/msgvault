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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		wantNames                []string
	}{
		{name: "unchanged", sourceType: "mbox", runs: 1},
		{name: "stored HTML text", sourceType: "mbox", change: "stored text", runs: 1},
		{name: "appended", sourceType: "mbox", change: "append", runs: 2},
		// An archive imported before the header was read gains its labels.
		{name: "header labels deleted", sourceType: "mbox", change: "delete labels", runs: 2, updated: 1, wantNames: []string{"work", "home"}},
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
			data := "From sender@example.com Mon Jan 1 00:00:00 2024\nFrom: sender@example.com\nX-Google-Groups: group\nX-Gmail-Labels: work,home\nSubject: One\n\nHello.\n"
			opts := MboxImportOptions{SourceType: tc.sourceType, Identifier: "me@example.com", Labels: tc.labels, CheckpointInterval: 1}
			if tc.change == "stored text" {
				data = strings.Replace(data, "\n\nHello.", "\nContent-Type: text/html\n\n<b>Hello.</b>", 1)
				opts.NoResume = true
			}
			if tc.change == "reader error" {
				data = "From sender@example.com Mon Jan 1 00:00:00 2024\nSubject: " + strings.Repeat("x", 256) + "\n\nLarge\n\n" + data
				opts.MaxMessageBytes = 128
			}
			require.NoError(t, os.WriteFile(path, []byte(data), 0600))
			_, err := ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			switch tc.change {
			case "stored text":
				_, err = st.DB().ExecContext(t.Context(), "UPDATE message_bodies SET body_text = '*Hello.*'")
				require.NoError(t, err)
				_, err = st.DB().ExecContext(t.Context(), "UPDATE messages SET embed_gen = 7, embedding_revision = 3")
				require.NoError(t, err)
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
			if tc.change == "stored text" {
				var body string
				var count, gen, revision int
				require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&count))
				assert.Equal(t, 1, count)
				require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT body_text FROM message_bodies").Scan(&body))
				assert.Equal(t, "*Hello.*", body)
				require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT embed_gen, embedding_revision FROM messages").Scan(&gen, &revision))
				assert.Equal(t, 7, gen)
				assert.Equal(t, 3, revision)
			}
			if tc.wantNames != nil {
				rows, err := st.DB().QueryContext(t.Context(), `SELECT l.name FROM message_labels ml JOIN labels l ON l.id = ml.label_id`)
				require.NoError(t, err)
				defer func() { require.NoError(t, rows.Close()) }()
				var names []string
				for rows.Next() {
					var name string
					require.NoError(t, rows.Scan(&name))
					names = append(names, name)
				}
				require.NoError(t, rows.Err())
				assert.ElementsMatch(t, tc.wantNames, names)
			}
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

func TestImportMbox_ReimportCountsLabelWriteFailure(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger")
	assert, require := assert.New(t), require.New(t)
	st, dir := openTestStore(t)
	path := filepath.Join(dir, "takeout.mbox")
	require.NoError(os.WriteFile(path, []byte("From sender@example.com Mon Jan 1 00:00:00 2024\nFrom: sender@example.com\nX-Gmail-Labels: Sent\nSubject: One\n\nHello.\n"), 0600))
	opts := MboxImportOptions{Identifier: "me@example.com"}
	_, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_labels`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_message_labels BEFORE INSERT ON message_labels BEGIN SELECT RAISE(FAIL, 'label failed'); END`)
	require.NoError(err)

	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(err)
	assert.Equal(int64(1), summary.Errors)
	assert.Zero(summary.LabelsUpdated)
	assert.True(summary.HardErrors)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	assert.EqualValues(1, unresolved.Messages)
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
	require.NoError(t, saveMboxCheckpoint(t.Context(), st, runID, path, path, &store.Checkpoint{MessagesProcessed: 1}))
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
	require := require.New(t)
	tmp := t.TempDir()

	st := testutil.NewTestStore(t)

	mboxPath := filepath.Join(tmp, "not-mbox.txt")
	require.NoError(os.WriteFile(mboxPath, []byte("this is not an mbox file\n"), 0600), "write file")

	opts := MboxImportOptions{Identifier: "me@example.com"}
	_, err := ImportMbox(t.Context(), st, mboxPath, opts)
	require.ErrorContains(err, "separators")

	var status string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT status FROM sync_runs ORDER BY started_at DESC LIMIT 1`).Scan(&status), "select status")
	require.Equal(store.SyncStatusFailed, status)

	inbox := filepath.Join(tmp, "Inbox")
	message := "From a@example.com Mon Jan 1 00:00:00 2024\nFrom: a@example.com\nSubject: Hello\n\nBody\n"
	require.NoError(os.WriteFile(inbox, []byte(message), 0o600))
	summary, err := ImportMbox(t.Context(), st, inbox, opts)
	require.NoError(err)
	require.EqualValues(1, summary.MessagesAdded)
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

	// Fix the attachments directory and retry the incomplete message.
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
	require.Zero(summary.MessagesAdded)
	require.Zero(summary.MessagesSkipped)
	require.Equal(int64(1), summary.MessagesUpdated)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attachmentCount))
	require.Equal(1, attachmentCount)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Zero(unresolved.Messages)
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
	require.Equal(store.SyncStatusCancelled, status)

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

func TestImportMboxThenImportAnotherFile(t *testing.T) {
	for _, scenario := range []string{"abandoned", "canceled", "failure after cancel", "failure then cancel"} {
		t.Run(scenario, func(t *testing.T) {
			testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
			st, dir := openTestStore(t)
			first, second := filepath.Join(dir, "first.mbox"), filepath.Join(dir, "second.mbox")
			message := func(subject string) string {
				return fmt.Sprintf("From a@example.com Mon Jan 1 00:00:00 2024\nFrom: a@example.com\nTo: owner@example.com\nSubject: %s\n\nBody\n\n", subject)
			}
			require.NoError(t, os.WriteFile(first, []byte(message("first")+message("remaining")), 0o600))
			require.NoError(t, os.WriteFile(second, []byte(message("second")), 0o600))
			opts := MboxImportOptions{Identifier: "owner@example.com", CheckpointInterval: 1}
			if scenario == "abandoned" {
				src, err := st.GetOrCreateSource("mbox", opts.Identifier)
				require.NoError(t, err)
				execution, err := st.AcquireSyncExecutionContext(t.Context(), src.ID)
				require.NoError(t, err)
				id, err := execution.StartSyncContext(t.Context(), "import-mbox", "")
				require.NoError(t, err)
				require.NoError(t, saveMboxCheckpoint(t.Context(), st, id, first, first, &store.Checkpoint{MessagesAdded: 42}))
				require.NoError(t, execution.Release())
				_, err = st.RecoverSyncRunsContext(t.Context(), time.Now())
				require.NoError(t, err)
			} else {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				calls := 0
				opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
					calls++
					if scenario == "failure then cancel" && calls == 1 {
						return errors.New("disk full")
					}
					if scenario != "canceled" || calls == 2 {
						cancel()
						return context.Canceled
					}
					return ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, msg, log)
				}
				summary, err := ImportMbox(ctx, st, first, opts)
				require.NoError(t, err)
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				if scenario == "canceled" {
					require.False(t, summary.HardErrors)
				}
				if scenario == "failure after cancel" {
					opts.IngestFunc = func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
						return errors.New("disk full")
					}
					summary, err = ImportMbox(t.Context(), st, first, opts)
					require.NoError(t, err)
					require.True(t, summary.HardErrors)
				}
			}
			opts.IngestFunc = nil
			summary, err := ImportMbox(t.Context(), st, second, opts)
			if scenario == "failure after cancel" {
				require.ErrorContains(t, err, "different file")
				return
			}
			require.NoError(t, err)
			if scenario == "abandoned" {
				require.False(t, summary.WasResumed)
				require.EqualValues(t, 1, summary.MessagesAdded)
			}
			if scenario == "canceled" {
				_, err = ImportMbox(t.Context(), st, first, opts)
				require.NoError(t, err)
				var count int
				require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
				require.Equal(t, 3, count)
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

// Earlier versions archived the blank line that ends an mbox entry, so their
// keys and saving markers hash it too.
func TestImportMbox_RecognizesMailArchivedWithEntryBlankLine(t *testing.T) {
	const separator = "From a@example.com Mon Jan 1 12:00:00 2024"
	for _, eol := range []string{"\n", "\r\n"} {
		message := strings.ReplaceAll("From: a@example.com\nSubject: Old\n\nOld mail.\n", "\n", eol)
		sum := sha256.Sum256([]byte(message + eol))
		oldHash := hex.EncodeToString(sum[:])
		oldKey := "mbox-" + oldHash + "-1"
		entry := separator + eol + message + eol
		newEntry := separator + eol + "Subject: New" + eol + eol + "New mail." + eol + eol
		for _, tc := range []struct {
			name                    string
			archived, raw, marker   bool
			failed                  bool
			added, updated, skipped int64
		}{
			{name: "archived", archived: true, raw: true, added: 1, skipped: 2},
			{name: "archived in a file with a failure", archived: true, raw: true, failed: true, added: 1, updated: 2},
			{name: "archived without raw MIME", archived: true, added: 1, updated: 1, skipped: 1},
			{name: "interrupted while saving", archived: true, raw: true, marker: true, added: 1, updated: 1, skipped: 1},
			{name: "interrupted before saving", marker: true, added: 2, skipped: 1},
		} {
			t.Run(fmt.Sprintf("%s %q", tc.name, eol), func(t *testing.T) {
				require, assert := require.New(t), assert.New(t)
				st := testutil.NewTestStore(t)
				// The importer names a file by its resolved path, and macOS
				// temporary directories are behind a symlink.
				dir, err := filepath.EvalSymlinks(t.TempDir())
				require.NoError(err)
				path := filepath.Join(dir, "export.mbox")
				src, err := st.GetOrCreateSource("mbox", "me@example.com")
				require.NoError(err)
				var oldConversation int64
				if tc.archived {
					require.NoError(ingestRawEmail(t.Context(), st, src.ID, "me@example.com", "", nil, oldKey, oldHash,
						&mbox.Message{FromLine: separator, Raw: []byte(message + eol)}, slog.New(slog.DiscardHandler)))
					require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_id FROM messages`).Scan(&oldConversation))
				}
				if tc.archived && !tc.raw {
					_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_raw`)
					require.NoError(err)
				}
				if tc.marker {
					run, err := st.StartSync(src.ID, "import-mbox")
					require.NoError(err)
					require.NoError(st.RecordSyncRunItem(store.SyncRunItem{
						SyncRunID: run, SourceMessageID: `mbox:"old.mbox"#1#` + oldHash + "#saving",
						Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "mbox_ingest",
					}))
					require.NoError(st.FailSync(run, "interrupted"))
				}
				if tc.failed {
					run, err := st.StartSync(src.ID, "import-mbox")
					require.NoError(err)
					require.NoError(st.RecordSyncRunItem(store.SyncRunItem{
						SyncRunID: run, SourceMessageID: "mbox:" + strconv.Quote(path) + "#1",
						Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "mbox_ingest",
					}))
					require.NoError(st.FailSync(run, "failed"))
				}
				importFile := func() *MboxImportSummary {
					t.Helper()
					summary, err := ImportMbox(t.Context(), st, path, MboxImportOptions{Identifier: "me@example.com"})
					require.NoError(err)
					require.Zero(summary.Errors)
					return summary
				}

				// The old mail is listed twice, after mail that is new.
				require.NoError(os.WriteFile(path, []byte(newEntry+entry+entry), 0o600))
				summary := importFile()
				assert.Equal(tc.added, summary.MessagesAdded, "added")
				assert.Equal(tc.updated, summary.MessagesUpdated, "updated")
				assert.Equal(tc.skipped, summary.MessagesSkipped, "skipped")

				var count int
				require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
				assert.Equal(2, count)
				if tc.archived {
					var key string
					var conversation int64
					require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT source_message_id, conversation_id FROM messages WHERE subject = 'Old'`).Scan(&key, &conversation))
					assert.Equal(oldKey, key)
					assert.Equal(oldConversation, conversation)
				}
				// Archived mail keeps its bytes. Other mail leaves out the blank line.
				oldRaw := message
				if tc.archived {
					oldRaw += eol
				}
				newRaw := "Subject: New" + eol + eol + "New mail." + eol
				assert.ElementsMatch([]string{newRaw, oldRaw}, archivedRawMessages(t, st))
				unresolved, err := st.SummarizeUnresolved(t.Context(), src.ID)
				require.NoError(err)
				assert.Zero(unresolved.Messages)

				summary = importFile()
				assert.Zero(summary.MessagesAdded, "added by a second import")
				assert.EqualValues(3, summary.MessagesSkipped, "skipped by a second import")
			})
		}
	}
}

// The bytes of the second message equal the first one plus its entry's blank
// line, which is how earlier versions archived the first one.
func TestImportMbox_MessagesThatDifferInLastBlankLineAreBothArchived(t *testing.T) {
	const separator = "From a@example.com Mon Jan 1 12:00:00 2024\n"
	const first = "Subject: Same\n\nSame mail.\n"
	const second = first + "\n"
	for _, tc := range []struct {
		name  string
		files [][]string
	}{
		{"first then second", [][]string{{first, second}}},
		{"second then first", [][]string{{second, first}}},
		{"first then second in another file", [][]string{{first}, {second}}},
		{"second then first in another file", [][]string{{second}, {first}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			var added int64
			// Importing everything again must add nothing.
			for _, messages := range append(tc.files, tc.files...) {
				path := filepath.Join(t.TempDir(), "mail.mbox")
				require.NoError(t, os.WriteFile(path, []byte(separator+strings.Join(messages, "\n"+separator)+"\n"), 0o600))
				summary, err := ImportMbox(t.Context(), st, path, MboxImportOptions{Identifier: "me@example.com"})
				require.NoError(t, err)
				added += summary.MessagesAdded
			}
			assert.EqualValues(t, 2, added)
			assert.ElementsMatch(t, []string{first, second}, archivedRawMessages(t, st))
		})
	}
}

// An earlier version left a saving marker, whose hash covers the entry's blank
// line. It must last until the message has its attachment.
func TestImportMbox_OldSavingMarkerStaysUntilMessageIsComplete(t *testing.T) {
	const separator = "From a@example.com Mon Jan 1 12:00:00 2024\n"
	message := strings.TrimRight(string(email.NewMessage().From("a@example.com").To("b@example.com").Subject("Files").
		Body("body").WithAttachment("a.txt", "text/plain", []byte("attachment")).Bytes()), "\n") + "\n"
	setup := func(t *testing.T, oldRaw string) (st *store.Store, sourceID int64, importFile func(raw, attachmentsDir string) *MboxImportSummary) {
		t.Helper()
		st, dir := testutil.NewTestStore(t), t.TempDir()
		src, err := st.GetOrCreateSource("mbox", "me@example.com")
		require.NoError(t, err)
		run, err := st.StartSync(src.ID, "import-mbox")
		require.NoError(t, err)
		require.NoError(t, st.RecordSyncRunItem(store.SyncRunItem{
			SyncRunID: run, SourceMessageID: fmt.Sprintf(`mbox:"old.mbox"#1#%x#saving`, sha256.Sum256([]byte(oldRaw))),
			Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "mbox_ingest+attachment",
		}))
		require.NoError(t, st.FailSync(run, "interrupted"))
		return st, src.ID, func(raw, attachmentsDir string) *MboxImportSummary {
			t.Helper()
			path := filepath.Join(dir, "export.mbox")
			require.NoError(t, os.WriteFile(path, []byte(separator+raw), 0o600))
			summary, err := ImportMbox(t.Context(), st, path, MboxImportOptions{Identifier: "me@example.com", AttachmentsDir: attachmentsDir})
			require.NoError(t, err)
			return summary
		}
	}
	assertState := func(t *testing.T, st *store.Store, sourceID, unresolved, attachments int64) {
		t.Helper()
		summary, err := st.SummarizeUnresolved(t.Context(), sourceID)
		require.NoError(t, err)
		assert.Equal(t, unresolved, summary.Messages, "unresolved")
		var count int64
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&count))
		assert.Equal(t, attachments, count, "attachments")
	}

	for _, tc := range []struct{ name, oldRaw, raw string }{
		{"entry with a blank line", message + "\n", message + "\n"},
		{"last entry without a blank line", message, message},
		{"last entry that got a blank line later", message, message + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, sourceID, importFile := setup(t, tc.oldRaw)
			blocked := filepath.Join(t.TempDir(), "blocked")
			require.NoError(t, os.WriteFile(blocked, []byte("not a directory"), 0o600))
			// The first retry saves the message but not its attachment.
			require.Positive(t, importFile(tc.raw, blocked).Errors)
			require.Equal(t, []string{message}, archivedRawMessages(t, st))
			assertState(t, st, sourceID, 1, 0)

			summary := importFile(tc.raw, t.TempDir())
			assert.Zero(t, summary.Errors)
			assert.EqualValues(t, 1, summary.MessagesUpdated)
			assertState(t, st, sourceID, 0, 1)
		})
	}

	t.Run("a newer copy does not replace the incomplete one", func(t *testing.T) {
		st, sourceID, importFile := setup(t, message+"\n")
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(message+"\n")))
		require.NoError(t, ingestRawEmail(t.Context(), st, sourceID, "me@example.com", "", nil, "mbox-"+hash+"-1", hash,
			&mbox.Message{FromLine: separator, Raw: []byte(message + "\n")}, slog.New(slog.DiscardHandler)))
		_, err := st.DB().ExecContext(t.Context(), `DELETE FROM attachments`)
		require.NoError(t, err)

		attachmentsDir := t.TempDir()
		require.EqualValues(t, 1, importFile(message, attachmentsDir).MessagesAdded)
		assertState(t, st, sourceID, 1, 1)
		require.EqualValues(t, 1, importFile(message+"\n", attachmentsDir).MessagesUpdated)
		assertState(t, st, sourceID, 0, 2)
		assert.ElementsMatch(t, []string{message, message + "\n"}, archivedRawMessages(t, st))
	})
}

// The failed message equals the other one plus its entry's blank line, so
// their hashes match where an earlier version hashed that line too.
func TestImportMbox_SavingAnotherMessageKeepsPendingSave(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	st, dir := testutil.NewTestStore(t), t.TempDir()
	const separator = "From a@example.com Mon Jan 1 12:00:00 2024\n"
	const saved = "Subject: Same\n\nSame mail.\n"
	const failed = saved + "\n"
	importMessage := func(name, message string, ingest func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error) int64 {
		t.Helper()
		path := filepath.Join(dir, name)
		require.NoError(os.WriteFile(path, []byte(separator+message+"\n"), 0o600))
		summary, err := ImportMbox(t.Context(), st, path, MboxImportOptions{Identifier: "me@example.com", NoResume: true, IngestFunc: ingest})
		require.NoError(err)
		unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
		require.NoError(err)
		return unresolved.Messages
	}

	assert.EqualValues(1, importMessage("failed.mbox", failed, func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
		return errors.New("disk full")
	}))
	assert.EqualValues(1, importMessage("saved.mbox", saved, nil), "after saving the other message")
	require.Equal([]string{saved}, archivedRawMessages(t, st))
	assert.Zero(importMessage("failed.mbox", failed, nil), "after saving the failed message")
	assert.ElementsMatch([]string{saved, failed}, archivedRawMessages(t, st))
}

func archivedRawMessages(t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `SELECT id FROM messages`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	raws, err := st.GetMessageRawsContext(t.Context(), ids)
	require.NoError(t, err)
	var messages []string
	for _, raw := range raws {
		messages = append(messages, string(raw))
	}
	return messages
}

// A mail program adds the blank line after the last entry only when it appends
// the next message.
func TestImportMbox_AppendingAfterLastEntryAddsOnlyNewMail(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "mail.mbox")
	const first = "From a@example.com Mon Jan 1 12:00:00 2024\nSubject: First\n\nFirst mail.\n"
	const second = "From a@example.com Mon Jan 1 12:00:01 2024\nSubject: Second\n\nSecond mail.\n"
	for _, data := range []string{first, first + "\n" + second} {
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
		summary, err := ImportMbox(t.Context(), st, path, MboxImportOptions{Identifier: "me@example.com"})
		require.NoError(t, err)
		assert.EqualValues(t, 1, summary.MessagesAdded)
	}
}

func TestImportMbox_UnresolvedFailuresSettleOnRerun(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	tmp := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmp, "msgvault.db"))
	mboxPath := filepath.Join(tmp, "export.mbox")
	require.NoError(os.WriteFile(mboxPath, []byte(strings.Join([]string{
		"From sender@example.com Mon Jan 1 00:00:00 2024", "Subject: " + strings.Repeat("a", 200), "", "Body1", "",
		"From sender@example.com Mon Jan 1 00:00:01 2024", "Subject: Two", "", "Body2", "",
	}, "\n")), 0600))
	opts := MboxImportOptions{Identifier: "me@example.com", MaxMessageBytes: 64,
		IngestFunc: func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
			return errors.New("disk full")
		}}
	summary, err := ImportMbox(t.Context(), st, mboxPath, opts)
	require.NoError(err)
	unresolvedSummary, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	groups := unresolvedSummary.Groups
	require.Equal([]store.UnresolvedItemGroup{
		{Cause: store.UnresolvedCauseTooLarge, Count: 1, Examples: []string{"export.mbox, message 1"}},
		{Cause: store.UnresolvedCauseSave, Count: 1, Examples: []string{"export.mbox, message 2"}},
	}, groups)

	opts.MaxMessageBytes, opts.IngestFunc = 0, nil
	_, err = ImportMbox(t.Context(), st, mboxPath, opts)
	require.NoError(err)
	unresolvedSummary, err = st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	groups = unresolvedSummary.Groups
	require.Empty(groups)
}

func TestImportMbox_FailureRecordingErrorFailsRun(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to fail item writes")
	for _, kind := range []string{"read", "ingest"} {
		t.Run(kind, func(t *testing.T) {
			st, tmp := openTestStore(t)
			path := filepath.Join(tmp, "export.mbox")
			require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
			_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_failure BEFORE INSERT ON sync_run_items WHEN NEW.status = 'error' BEGIN SELECT RAISE(FAIL, 'ledger unavailable'); END`)
			require.NoError(t, err)
			opts := MboxImportOptions{Identifier: "me@example.com"}
			if kind == "read" {
				opts.MaxMessageBytes = 1
			} else {
				opts.IngestFunc = func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
					return errors.New("ingest failed")
				}
			}
			summary, err := ImportMbox(t.Context(), st, path, opts)
			require.ErrorContains(t, err, "ledger unavailable")
			latest, err := st.GetLatestSync(summary.SourceID)
			require.NoError(t, err)
			assert.Equal(t, store.SyncStatusFailed, latest.Status)
		})
	}
}

// A rerun with any error settles nothing, even positions it imported.
func TestImportMbox_RunWithErrorsSettlesNothing(t *testing.T) {
	st, tmp := openTestStore(t)
	path := filepath.Join(tmp, "export.mbox")
	message := func(subject string) string {
		return "From sender@example.com Mon Jan 1 00:00:00 2024\nSubject: " + subject + "\n\nBody\n\n"
	}
	require.NoError(t, os.WriteFile(path, []byte(message(strings.Repeat("a", 200))+message(strings.Repeat("b", 200))), 0o600))
	opts := MboxImportOptions{Identifier: "me@example.com", MaxMessageBytes: 64}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(message("repaired")+message(strings.Repeat("b", 200))), 0o600))
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Equal(t, []store.UnresolvedItemGroup{{Cause: store.UnresolvedCauseTooLarge, Count: 2, Examples: []string{"export.mbox, message 1", "export.mbox, message 2"}}}, unresolved.Groups)
}

func TestImportMbox_RepairedZipSettlesOnlyItsOwnFailure(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	tmp := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmp, "msgvault.db"))
	oldMember := filepath.Join(tmp, "old", "mail.mbox")
	newMember := filepath.Join(tmp, "new", "mail.mbox")
	other := filepath.Join(tmp, "other.mbox")
	for _, path := range []string{oldMember, newMember, other} {
		require.NoError(os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: "+strings.Repeat("x", 200)+"\n\nBody\n"), 0o600))
	}
	opts := MboxImportOptions{Identifier: "me@example.com", Export: filepath.Join(tmp, "export.zip"), Member: "Inbox/mail.mbox", MaxMessageBytes: 64}
	summary, err := ImportMbox(t.Context(), st, oldMember, opts)
	require.NoError(err)
	otherOpts := MboxImportOptions{Identifier: opts.Identifier, MaxMessageBytes: 64}
	_, err = ImportMbox(t.Context(), st, other, otherOpts)
	require.NoError(err)
	opts.MaxMessageBytes = 0
	// A member with the same file name at another path leaves the failure.
	opts.Member = "Sent/mail.mbox"
	_, err = ImportMbox(t.Context(), st, newMember, opts)
	require.NoError(err)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Equal(int64(2), unresolved.Messages)
	// The same member from a replaced ZIP settles only its own failure.
	opts.Member = "Inbox/mail.mbox"
	_, err = ImportMbox(t.Context(), st, newMember, opts)
	require.NoError(err)
	unresolved, err = st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	require.Equal(int64(1), unresolved.Messages)
	require.Equal([]string{"other.mbox, message 1"}, unresolved.Groups[0].Examples)
}

func TestImportMbox_GoogleGroupsLabelFailureSettlesOnRetry(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger")
	st, dir := openTestStore(t)
	path := filepath.Join(dir, "input.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nFrom: a@example.com\nX-Google-Groups: group\nX-Gmail-Labels: work\nSubject: One\n\nBody\n"), 0600))
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_labels BEFORE INSERT ON labels BEGIN SELECT RAISE(FAIL, 'label failed'); END`)
	require.NoError(t, err)
	opts := MboxImportOptions{SourceType: "google-groups", Identifier: "group@example.com", NoResume: true}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.EqualValues(t, 1, unresolved.Messages)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_labels`)
	require.NoError(t, err)
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	unresolved, err = st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Zero(t, unresolved.Messages)
}

func TestImportMbox_AttachmentRetry(t *testing.T) {
	entry := func(subject string, attachment bool) string {
		msg := email.NewMessage().From("a@example.com").To("b@example.com").Subject(subject).Body("body")
		if attachment {
			msg = msg.WithAttachment("a.txt", "text/plain", []byte("attachment"))
		}
		return "From a@example.com Mon Jan 1 00:00:00 2024\n" + strings.TrimRight(string(msg.Bytes()), "\n") + "\n\n"
	}
	setup := func(t *testing.T) (*store.Store, string, string, MboxImportOptions) {
		t.Helper()
		st, dir := openTestStore(t)
		blocked := filepath.Join(dir, "blocked")
		require.NoError(t, os.WriteFile(blocked, []byte("x"), 0o600))
		path := filepath.Join(dir, "export.mbox")
		require.NoError(t, os.WriteFile(path, []byte(entry("A", true)+entry("B", false)), 0o600))
		opts := MboxImportOptions{Identifier: "me@example.com", NoResume: true, AttachmentsDir: blocked}
		_, err := ImportMbox(t.Context(), st, path, opts)
		require.NoError(t, err)
		return st, dir, path, opts
	}
	t.Run("reordered file keeps the failure", func(t *testing.T) {
		st, _, path, opts := setup(t)
		require.NoError(t, os.WriteFile(path, []byte(entry("B", false)+entry("A", true)), 0o600))
		summary, err := ImportMbox(t.Context(), st, path, opts)
		require.NoError(t, err)
		unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
		require.NoError(t, err)
		require.Len(t, unresolved.Groups, 1)
		assert.Equal(t, store.UnresolvedCauseAttachments, unresolved.Groups[0].Cause)
	})
	t.Run("another failure in between keeps the failure", func(t *testing.T) {
		st, _, path, opts := setup(t)
		failing := opts
		failing.IngestFunc = func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
			return errors.New("disk full")
		}
		_, err := ImportMbox(t.Context(), st, path, failing)
		require.NoError(t, err)
		summary, err := ImportMbox(t.Context(), st, path, opts)
		require.NoError(t, err)
		unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
		require.NoError(t, err)
		assert.Contains(t, unresolved.Groups, store.UnresolvedItemGroup{Cause: store.UnresolvedCauseAttachments, Count: 1, Examples: []string{"export.mbox, message 1"}})
	})
	t.Run("retry keeps labels", func(t *testing.T) {
		st, dir, path, opts := setup(t)
		var messageID, sourceID int64
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id, source_id FROM messages WHERE subject = 'A'`).Scan(&messageID, &sourceID))
		label, err := st.EnsureLabel(t.Context(), sourceID, "Kept", "Kept", "user")
		require.NoError(t, err)
		require.NoError(t, st.AddMessageLabels(t.Context(), messageID, []int64{label}))
		opts.AttachmentsDir = filepath.Join(dir, "attachments")
		_, err = ImportMbox(t.Context(), st, path, opts)
		require.NoError(t, err)
		unresolved, err := st.SummarizeUnresolved(t.Context(), sourceID)
		require.NoError(t, err)
		assert.Empty(t, unresolved.Groups)
		labels, err := st.MessageLabelIDsContext(t.Context(), messageID)
		require.NoError(t, err)
		assert.Contains(t, labels, label)
	})
}

func TestImportMbox_ZipFailureNamesMemberPath(t *testing.T) {
	st, tmp := openTestStore(t)
	extracted := filepath.Join(tmp, "cache", "mail_1a2b3c4d.mbox")
	require.NoError(t, os.MkdirAll(filepath.Dir(extracted), 0o700))
	require.NoError(t, os.WriteFile(extracted, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: "+strings.Repeat("x", 200)+"\n\nBody\n"), 0o600))
	summary, err := ImportMbox(t.Context(), st, extracted, MboxImportOptions{Identifier: "me@example.com", Export: filepath.Join(tmp, "export.zip"), Member: "Inbox/mail.mbox", MaxMessageBytes: 64})
	require.NoError(t, err)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Equal(t, []string{"export.zip › Inbox/mail.mbox, message 1"}, unresolved.Groups[0].Examples)
}

func TestImportMbox_StandaloneFileCannotClearZipMember(t *testing.T) {
	st, tmp := openTestStore(t)
	member := filepath.Join(tmp, "cache", "mail.mbox")
	standalone := filepath.Join(tmp, "export.zip!Inbox", "mail.mbox")
	for _, path := range []string{member, standalone} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	}
	require.NoError(t, os.WriteFile(member, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: "+strings.Repeat("x", 200)+"\n\nBody\n"), 0o600))
	require.NoError(t, os.WriteFile(standalone, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: Clean\n\nBody\n"), 0o600))
	summary, err := ImportMbox(t.Context(), st, member, MboxImportOptions{Identifier: "me@example.com", Export: filepath.Join(tmp, "export.zip"), Member: "Inbox/mail.mbox", MaxMessageBytes: 64})
	require.NoError(t, err)
	_, err = ImportMbox(t.Context(), st, standalone, MboxImportOptions{Identifier: "me@example.com", NoResume: true})
	require.NoError(t, err)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, unresolved.Messages)
}

func TestImportMbox_InterruptedSaveRepair(t *testing.T) {
	for _, scenario := range []string{"reordered", "renamed", "zip failure"} {
		t.Run(scenario, func(t *testing.T) {
			st, dir := testutil.NewTestStore(t), t.TempDir()
			entry := func(subject string, attach bool) string {
				msg := email.NewMessage().From("a@example.com").To("b@example.com").Subject(subject).Body(subject)
				if attach {
					msg = msg.WithAttachment("a.txt", "text/plain", []byte("attachment"))
				}
				return "From a@example.com Mon Jan 1 00:00:00 2024\n" + strings.TrimRight(string(msg.Bytes()), "\n") + "\n\n"
			}
			path := filepath.Join(dir, "export#old.mbox")
			a, b := entry("uniquerepairneedle", true), entry("other", false)
			data := a
			if scenario == "reordered" {
				data += b
			}
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			opts := MboxImportOptions{Identifier: "me@example.com", NoResume: true, AttachmentsDir: filepath.Join(dir, "attachments")}
			if scenario == "zip failure" {
				opts.Export, opts.Member = filepath.Join(dir, "export.zip"), "mail/inbox.mbox"
			}
			crash := opts
			crash.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labels []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
				require.NoError(t, ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labels, sourceMsgID, rawHash, msg, log))
				_, err := st.DB().ExecContext(ctx, `DELETE FROM attachments`)
				require.NoError(t, err)
				_, err = st.DB().ExecContext(ctx, `UPDATE messages SET has_attachments = false, attachment_count = 0`)
				require.NoError(t, err)
				clearIndex := `DELETE FROM messages_fts`
				if st.IsPostgreSQL() {
					clearIndex = `UPDATE messages SET search_fts = NULL`
				}
				_, err = st.DB().ExecContext(ctx, clearIndex)
				require.NoError(t, err)
				panic("interrupted")
			}
			require.Panics(t, func() { _, _ = ImportMbox(t.Context(), st, path, crash) })
			var sourceID int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT source_id FROM messages WHERE subject = 'uniquerepairneedle'`).Scan(&sourceID))
			switch scenario {
			case "reordered":
				other := filepath.Join(dir, "other.mbox")
				require.NoError(t, os.WriteFile(other, []byte(entry("third", false)), 0o600))
				_, err := ImportMbox(t.Context(), st, other, opts)
				require.NoError(t, err)
				moved := strings.Replace(a, "Mon Jan 1 00:00:00 2024", "Tue Jan 2 00:00:00 2024", 1)
				require.NoError(t, os.WriteFile(path, []byte(b+moved), 0o600))
			case "renamed":
				renamed := filepath.Join(dir, "renamed.mbox")
				require.NoError(t, os.Rename(path, renamed))
				path = renamed
			case "zip failure":
				blocked := filepath.Join(dir, "blocked")
				require.NoError(t, os.WriteFile(blocked, []byte("not a directory"), 0o600))
				failing := opts
				failing.AttachmentsDir = blocked
				summary, err := ImportMbox(t.Context(), st, path, failing)
				require.NoError(t, err)
				require.Positive(t, summary.Errors)
				items, err := st.ListUnresolvedSyncItemErrors(t.Context(), sourceID)
				require.NoError(t, err)
				require.Len(t, items, 1)
				require.True(t, strings.HasSuffix(items[0].SourceMessageID, "#saving"))
				require.Contains(t, items[0].ErrorKind, "attachment")
			}
			summary, err := ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			assert.EqualValues(t, 1, summary.MessagesUpdated)
			if scenario == "reordered" {
				assert.EqualValues(t, 1, summary.MessagesAdded)
			}
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&count))
			assert.Equal(t, 1, count)
			var hasAttachments bool
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT has_attachments, attachment_count FROM messages WHERE subject = 'uniquerepairneedle'`).Scan(&hasAttachments, &count))
			assert.True(t, hasAttachments)
			assert.Equal(t, 1, count)
			_, hits, err := st.SearchMessages("uniquerepairneedle", 0, 10)
			require.NoError(t, err)
			assert.EqualValues(t, 1, hits)
			unresolved, err := st.SummarizeUnresolved(t.Context(), sourceID)
			require.NoError(t, err)
			assert.Zero(t, unresolved.Messages)
		})
	}
}

func TestImportMbox_InterruptedRepairAppliesLabelsBeforeResolving(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger")
	st, dir := openTestStore(t)
	path := filepath.Join(dir, "export.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: Label repair\n\nBody\n"), 0o600))
	opts := MboxImportOptions{Identifier: "me@example.com", NoResume: true}
	crash := opts
	crash.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labels []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
		require.NoError(t, ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labels, sourceMsgID, rawHash, msg, log))
		panic("interrupted")
	}
	require.Panics(t, func() { _, _ = ImportMbox(t.Context(), st, path, crash) })
	var sourceID, messageID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT source_id, id FROM messages`).Scan(&sourceID, &messageID))
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_repair_labels BEFORE INSERT ON message_labels BEGIN SELECT RAISE(FAIL, 'label failed'); END`)
	require.NoError(t, err)
	opts.Labels = []string{"New label"}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	require.Positive(t, summary.Errors)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), sourceID)
	require.NoError(t, err)
	var markerFound bool
	for _, item := range items {
		markerFound = markerFound || strings.HasSuffix(item.SourceMessageID, "#saving")
	}
	require.True(t, markerFound)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_repair_labels`)
	require.NoError(t, err)
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	label, err := st.EnsureLabel(t.Context(), sourceID, "New label", "New label", "user")
	require.NoError(t, err)
	labels, err := st.MessageLabelIDsContext(t.Context(), messageID)
	require.NoError(t, err)
	assert.Contains(t, labels, label)
	unresolved, err := st.SummarizeUnresolved(t.Context(), sourceID)
	require.NoError(t, err)
	assert.Zero(t, unresolved.Messages)
}

func TestImportMbox_InterruptedRepairPreservesMissingDates(t *testing.T) {
	for _, tc := range []struct{ name, original, changed string }{
		{"dated", "Mon Jan 1 00:00:00 2024", "Tue Jan 2 00:00:00 2024"},
		{"undated", "Mon Jan 1 00:00:00 XYZ 2024", "Mon Jan 1 00:00:00 XYZ 2024"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, dir := openTestStore(t)
			path := filepath.Join(dir, "export.mbox")
			data := "From a@example.com " + tc.original + "\nFrom: a@example.com\nDate: invalid\nSubject: Date repair\n\nBody\n"
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			opts := MboxImportOptions{Identifier: "me@example.com", NoResume: true}
			crash := opts
			crash.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labels []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
				require.NoError(t, ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labels, sourceMsgID, rawHash, msg, log))
				panic("interrupted")
			}
			require.Panics(t, func() { _, _ = ImportMbox(t.Context(), st, path, crash) })
			var sourceID int64
			var sentBefore, internalBefore sql.NullTime
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT source_id, sent_at, internal_date FROM messages`).Scan(&sourceID, &sentBefore, &internalBefore))
			_, hasDate := mbox.ParseFromSeparatorDateStrict("From a@example.com " + tc.original)
			assert.Equal(t, tc.name == "dated", hasDate)
			require.NoError(t, os.WriteFile(path, []byte(strings.Replace(data, tc.original, tc.changed, 1)), 0o600))
			_, err := ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			var sentAfter, internalAfter sql.NullTime
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT sent_at, internal_date FROM messages`).Scan(&sentAfter, &internalAfter))
			assert.Equal(t, sentBefore, sentAfter)
			assert.Equal(t, internalBefore, internalAfter)
			unresolved, err := st.SummarizeUnresolved(t.Context(), sourceID)
			require.NoError(t, err)
			assert.Zero(t, unresolved.Messages)
		})
	}
}

func TestImportMbox_InterruptedImagesStayPending(t *testing.T) {
	for _, missing := range []string{"attachments directory", "remote images"} {
		t.Run(missing, func(t *testing.T) {
			st, dir := testutil.NewTestStore(t), t.TempDir()
			path := filepath.Join(dir, "images.mbox")
			data := "From a@example.com Mon Jan 1 00:00:00 2024\nFrom: a@example.com\nTo: b@example.com\nSubject: Images\nContent-Type: text/html\n\n<img src=\"http://images.example/chart\">\n"
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			opts := MboxImportOptions{Identifier: "me@example.com", NoResume: true, AttachmentsDir: filepath.Join(dir, "attachments"), RemoteImages: imageServerFetcher(t)}
			crash := opts
			crash.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labels []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
				require.NoError(t, ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labels, sourceMsgID, rawHash, msg, log))
				panic("interrupted")
			}
			require.Panics(t, func() { _, _ = ImportMbox(t.Context(), st, path, crash) })
			var sourceID int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT source_id FROM messages`).Scan(&sourceID))
			incomplete := opts
			if missing == "attachments directory" {
				incomplete.AttachmentsDir = ""
			} else {
				incomplete.RemoteImages = nil
			}
			_, err := ImportMbox(t.Context(), st, path, incomplete)
			require.NoError(t, err)
			items, err := st.ListUnresolvedSyncItemErrors(t.Context(), sourceID)
			require.NoError(t, err)
			require.NotEmpty(t, items)
			var markerFound bool
			for _, item := range items {
				markerFound = markerFound || strings.HasSuffix(item.SourceMessageID, "#saving")
			}
			require.True(t, markerFound)
			unresolved, err := st.SummarizeUnresolved(t.Context(), sourceID)
			require.NoError(t, err)
			assert.True(t, unresolved.PendingImages)
			_, err = ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			unresolved, err = st.SummarizeUnresolved(t.Context(), sourceID)
			require.NoError(t, err)
			assert.Zero(t, unresolved.Messages)
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&count))
			assert.Equal(t, 1, count)
		})
	}
}

func TestImportMbox_SkipsMailDeletedInThunderbird(t *testing.T) {
	st, tmp := testutil.NewTestStore(t), t.TempDir()
	path := filepath.Join(tmp, "export.mbox")
	const envelope = "From alice@example.com Mon Jan 1 12:00:00 2024\n"
	const deletedMark = "X-Mozilla-Status: 0009\nX-Mozilla-Status2: 00000000\n"
	data := envelope + deletedMark + "From: alice@example.com\nSubject: Deleted\nX-Gmail-Labels: Removed\n\nBye\n" +
		envelope + "X-Mozilla-Status: 0001\nX-Mozilla-Status2: 00000000\nFrom: alice@example.com\nSubject: Live\n\nHello\n" +
		envelope + "From: alice@example.com\n" + deletedMark + "Subject: Mark sent by someone else\n\nHello\n"
	require.NoError(t, os.WriteFile(path, []byte(data), 0600))
	opts := MboxImportOptions{
		SourceType: "mbox", Identifier: "alice@example.com", NoResume: true, AttachmentsDir: filepath.Join(tmp, "attachments"),
	}
	src, err := st.GetOrCreateSource(opts.SourceType, opts.Identifier)
	require.NoError(t, err)

	// An older importer recorded the marker but stopped before writing the message.
	msg, err := mbox.NewReader(strings.NewReader(data)).Next()
	require.NoError(t, err)
	runID, err := st.StartSync(src.ID, "import-mbox")
	require.NoError(t, err)
	markerID := fmt.Sprintf("mbox:%q#1#%x#saving", path, sha256.Sum256(msg.Raw))
	require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{
		SyncRunID: runID, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "mbox_ingest",
		SourceMessageID: markerID,
	}))
	require.NoError(t, st.FailSync(runID, "interrupted"))

	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(3), summary.MessagesProcessed)
	assert.Zero(t, summary.MessagesSkipped)
	assert.Equal(t, int64(1), summary.MessagesDeleted)
	assert.Equal(t, int64(2), summary.MessagesAdded)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM labels WHERE name = 'Removed'").Scan(&count))
	assert.Zero(t, count)
	var subject string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*), MIN(subject) FROM messages").Scan(&count, &subject))
	assert.Equal(t, 2, count)
	assert.Equal(t, "Live", subject)

	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestImportMbox_FailedLookupDoesNotSkipDeletedMail(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	path := filepath.Join(t.TempDir(), "export.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 12:00:00 2024\nX-Mozilla-Status: 0009\nX-Mozilla-Status2: 00000000\nSubject: One\n\nBody\n"), 0600))
	_, err := st.DB().ExecContext(t.Context(), `ALTER TABLE message_raw RENAME TO hidden_message_raw`)
	require.NoError(t, err)

	ingested := 0
	summary, err := ImportMbox(t.Context(), st, path, MboxImportOptions{
		Identifier: "me@example.com",
		IngestFunc: func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
			ingested++
			return nil
		},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(2), summary.Errors, "the batch and single lookups both fail")
	assert.Zero(t, summary.MessagesDeleted)
	assert.Equal(t, 1, ingested)
}

func TestImportMbox_LeadingUTF8BOMPreservesFirstMessage(t *testing.T) {
	st, tmp := openTestStore(t)
	path := filepath.Join(tmp, "bom.mbox")
	data := "\xef\xbb\xbfFrom alice@example.com Mon Jan 1 12:00:00 2024\n" +
		"From: Alice <alice@example.com>\n" +
		"To: Bob <bob@example.com>\n" +
		"Subject: First With BOM\n" +
		"Message-ID: <bom-first@example.com>\n\n" +
		"First body.\n\n" +
		"From bob@example.com Mon Jan 1 13:00:00 2024\n" +
		"From: Bob <bob@example.com>\n" +
		"To: Alice <alice@example.com>\n" +
		"Subject: Second\n" +
		"Message-ID: <bom-second@example.com>\n\n" +
		"Second body.\n"
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))

	summary, err := ImportMbox(t.Context(), st, path, MboxImportOptions{
		Identifier: "bob@example.com",
		NoResume:   true,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(2), summary.MessagesAdded)

	rows, err := st.DB().QueryContext(t.Context(), `SELECT subject FROM messages ORDER BY subject`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var subjects []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		subjects = append(subjects, s)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"First With BOM", "Second"}, subjects)
}
