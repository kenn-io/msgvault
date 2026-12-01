package importer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "archive.mbox")
	message := func(subject string) string {
		raw := email.NewMessage().From("Alice <alice@example.com>").To("Bob <bob@example.com>").Subject(subject).Body("Hello.\n").Bytes()
		return "From alice@example.com Mon Jan 1 12:00:00 2024\n" + string(raw) + "\n"
	}
	first := message("One")
	require.NoError(t, os.WriteFile(path, []byte(first), 0600))
	opts := MboxImportOptions{SourceType: "mbox", Identifier: "me@example.com", CheckpointInterval: 1}
	_, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	var runs int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
	require.Equal(t, 1, runs)

	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MessagesSkipped)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
	assert.Equal(t, 1, runs)

	require.NoError(t, os.WriteFile(path, []byte(first+message("Two")), 0600))
	summary, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MessagesSkipped)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
	assert.Equal(t, 2, runs)
}

func TestImportMbox_UnchangedAndChangedLabels(t *testing.T) {
	for _, tc := range []struct {
		name, sourceType string
		labels           []string
	}{
		{name: "label", sourceType: "mbox", labels: []string{"work"}},
		{name: "google groups", sourceType: "google-groups"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			path := filepath.Join(t.TempDir(), "archive.mbox")
			data := "From sender@example.com Mon Jan 1 00:00:00 2024\nFrom: sender@example.com\nX-Google-Groups: group\nX-Gmail-Labels: work\nSubject: One\n\nHello.\n"
			require.NoError(t, os.WriteFile(path, []byte(data), 0600))
			opts := MboxImportOptions{SourceType: tc.sourceType, Identifier: "me@example.com", Labels: tc.labels}
			_, err := ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			summary, err := ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			assert.Zero(t, summary.LabelsUpdated)
			var runs int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
			assert.Equal(t, 1, runs)

			_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_labels`)
			require.NoError(t, err)
			summary, err = ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			assert.Equal(t, int64(1), summary.LabelsUpdated)
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
			assert.Equal(t, 2, runs)
			var labels int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_labels`).Scan(&labels))
			assert.Greater(t, labels, 0)

			opts.Labels = append(opts.Labels, "later")
			_, err = ImportMbox(t.Context(), st, path, opts)
			require.NoError(t, err)
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
			assert.Equal(t, 3, runs)
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_labels`).Scan(&labels))
			assert.Greater(t, labels, 1)
		})
	}
}

func TestImportMbox_PostgresUnchangedManyLabels(t *testing.T) {
	st := testutil.NewTestStore(t)
	if !st.IsPostgreSQL() {
		t.Skip("requires PostgreSQL")
	}
	var explicit, group []string
	for i := range 100 {
		explicit = append(explicit, fmt.Sprintf("explicit-%d", i))
		group = append(group, fmt.Sprintf("group-%d", i))
	}
	var data strings.Builder
	for i := range 3 {
		_, _ = fmt.Fprintf(&data, "From sender@example.com Mon Jan 1 00:00:00 2024\nFrom: sender@example.com\nX-Google-Groups: group@example.com\nX-Gmail-Labels: %s\nSubject: %d\n\nBody\n\n", strings.Join(group, ","), i)
	}
	path := filepath.Join(t.TempDir(), "archive.mbox")
	require.NoError(t, os.WriteFile(path, []byte(data.String()), 0600))
	opts := MboxImportOptions{SourceType: "google-groups", Identifier: "group@example.com", Labels: explicit}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(3), summary.MessagesAdded)
	summary, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(3), summary.MessagesProcessed)
	assert.Equal(t, int64(3), summary.MessagesSkipped)
	assert.Zero(t, summary.MessagesAdded)
	assert.Zero(t, summary.MessagesUpdated)
	assert.Zero(t, summary.LabelsUpdated)
	var messages, labels, links, runs int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messages))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM labels`).Scan(&labels))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_labels`).Scan(&links))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
	assert.Equal(t, 3, messages)
	assert.Equal(t, 201, labels)
	assert.Equal(t, 603, links)
	assert.Equal(t, 1, runs)
}

func TestImportMbox_NoResumeAndReservedSource(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "archive.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From sender@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0600))
	opts := MboxImportOptions{SourceType: "mbox", Identifier: "me@example.com"}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	opts.NoResume = true
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	var runs int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
	assert.Equal(t, 1, runs)

	_, err = st.CreateSyncOperation(summary.SourceID, "pending-operation")
	require.NoError(t, err)
	opts.NoResume = false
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
	require.NoError(t, saveMboxCheckpoint(st, runID, path, int64(len(data)), 1, &store.Checkpoint{MessagesProcessed: 1}))
	require.NoError(t, st.FailSync(runID, "interrupted"))

	opts.NoResume = true
	summary, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.False(t, summary.WasResumed)
	assert.Equal(t, int64(1), summary.MessagesSkipped)
	_, err = st.GetLatestCheckpointedSyncByType(t.Context(), summary.SourceID, "import-mbox")
	assert.ErrorIs(t, err, store.ErrSyncRunNotFound)
	var runs int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
	assert.Equal(t, 3, runs)
	opts.NoResume = false
	summary, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.False(t, summary.WasResumed)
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

func TestImportMbox_IdenticalRawMessagesAreImportedSeparately(t *testing.T) {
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
	require.Equal(int64(2), summary.MessagesAdded, "MessagesAdded")
	require.Equal(int64(0), summary.MessagesSkipped, "MessagesSkipped")
	require.Equal(int64(0), summary.Errors, "Errors")

	var messageCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount), "count messages")
	require.Equal(2, messageCount, "messageCount")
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

	for i, noResume := range []bool{false, true} {
		if i > 0 {
			_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_raw`)
			require.NoError(err)
		}
		summary, err := ImportMbox(t.Context(), st, mboxPath, MboxImportOptions{
			SourceType:         "mbox",
			Identifier:         "me@example.com",
			NoResume:           noResume,
			CheckpointInterval: 1,
		})
		require.NoError(err, "ImportMbox")
		require.Equal(int64(0), summary.MessagesSkipped, "MessagesSkipped")
		require.Equal(int64(1), summary.MessagesUpdated)
		var runs int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
		require.Equal(i+1, runs)

		var rawCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*)
		FROM message_raw mr
		JOIN messages m ON m.id = mr.message_id
		WHERE m.source_id = ? AND m.source_message_id = ?
	`, src.ID, sourceMsgID).Scan(&rawCount), "count message_raw")
		require.Equal(1, rawCount, "rawCount")
	}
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

func TestImportMbox_ErrorsCauseSyncFailed(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	assert := assert.New(t)
	tmp := t.TempDir()

	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	_, err := st.DB().ExecContext(t.Context(), `DROP TABLE messages`)
	require.NoError(err, "drop messages")

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Hello").
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<msg1@example.com>").
		Body("Hi.\n").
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
	})
	require.NoError(err, "ImportMbox")
	assert.NotZero(summary.Errors, "expected errors > 0")

	var (
		status      string
		errorsCount int
	)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT status, errors_count FROM sync_runs ORDER BY started_at DESC LIMIT 1`).Scan(&status, &errorsCount), "select sync")
	require.Equal(store.SyncStatusFailed, status)
	assert.NotZero(errorsCount, "errorsCount")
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

func TestImportMbox_UnchangedReaderErrorRecorded(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "archive.mbox")
	data := "From sender@example.com Mon Jan 1 00:00:00 2024\nSubject: " + strings.Repeat("x", 256) + "\n\nLarge\n\n" +
		"From sender@example.com Mon Jan 1 00:00:01 2024\nSubject: One\n\nBody\n"
	require.NoError(t, os.WriteFile(path, []byte(data), 0600))
	opts := MboxImportOptions{SourceType: "mbox", Identifier: "me@example.com", MaxMessageBytes: 128}
	_, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MessagesSkipped)
	assert.Equal(t, int64(1), summary.Errors)
	assert.False(t, summary.HardErrors)
	var runs, recordedErrors int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
	assert.Equal(t, 2, runs)
	var status, cursor string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT status, errors_count, cursor_after FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&status, &recordedErrors, &cursor))
	assert.Equal(t, store.SyncStatusCompleted, status)
	assert.Equal(t, 1, recordedErrors)
	assert.Contains(t, cursor, "errors:1")
}

func TestImportMbox_CheckpointDoesNotAdvancePastFailedIngest(t *testing.T) {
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

	// Capture the offset after the first message: this is the safe resume point
	// if the second message fails to ingest.
	f, err := os.Open(mboxPath)
	require.NoError(err, "open mbox")
	r := mbox.NewReaderWithMaxMessageBytes(f, defaultMaxMboxMessageBytes)
	_, err = r.Next()
	if err != nil {
		_ = f.Close()
		require.NoError(err, "read first message")
	}
	wantOffset := r.NextFromOffset()
	_ = f.Close()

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

	_, err = ImportMbox(ctx, st, mboxPath, MboxImportOptions{
		SourceType:         "mbox",
		Identifier:         "me@example.com",
		NoResume:           true,
		CheckpointInterval: 1,
		IngestFunc:         ingestFn,
	})
	require.NoError(err, "ImportMbox")

	var (
		status string
		cursor string
	)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT status, cursor_before FROM sync_runs ORDER BY started_at DESC LIMIT 1`).Scan(&status, &cursor), "select sync")
	require.Equal(store.SyncStatusRunning, status)

	var cp mboxCheckpoint
	require.NoError(json.Unmarshal([]byte(cursor), &cp), "unmarshal checkpoint")
	require.Equal(wantOffset, cp.Offset, "checkpoint offset")

	var messageCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount), "count messages")
	require.Equal(2, messageCount, "messageCount")

	// Resume the interrupted sync and ensure already-ingested messages are not duplicated.
	_, err = ImportMbox(t.Context(), st, mboxPath, MboxImportOptions{
		SourceType:         "mbox",
		Identifier:         "me@example.com",
		NoResume:           false,
		CheckpointInterval: 1,
	})
	require.NoError(err, "ImportMbox (resume)")

	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount), "count messages (resume)")
	require.Equal(4, messageCount, "messageCount (resume)")

	for _, subj := range []string{"msg1", "msg2", "msg3", "msg4"} {
		var c int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE subject = ?`, subj).Scan(&c), "count subject %q", subj)
		assert.Equal(t, 1, c, "subject %q count", subj)
	}
}

func TestImportMbox_InvalidResumeOffsetBeyondEOF_FailsSync(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	tmp := t.TempDir()

	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	mboxData := "From sender@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"
	mboxPath := filepath.Join(tmp, "export.mbox")
	require.NoError(os.WriteFile(mboxPath, []byte(mboxData), 0600), "write mbox")
	absPath, err := filepath.Abs(mboxPath)
	require.NoError(err, "abs path")
	fi, err := os.Stat(absPath)
	require.NoError(err, "stat mbox")

	src, err := st.GetOrCreateSource("mbox", "me@example.com")
	require.NoError(err, "get/create source")
	syncID, err := st.StartSync(src.ID, "import-mbox")
	require.NoError(err, "start sync")

	cp := store.Checkpoint{}
	require.NoError(saveMboxCheckpoint(st, syncID, absPath, fi.Size()+1, 0, &cp), "save checkpoint")
	require.NoError(st.FailSync(syncID, "worker stopped"), "fail prior sync")

	_, err = ImportMbox(t.Context(), st, absPath, MboxImportOptions{
		SourceType: "mbox",
		Identifier: "me@example.com",
		NoResume:   false,
	})
	require.Error(err)
	require.ErrorContains(err, "beyond end of file")

	var status string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT status FROM sync_runs WHERE id = ?`, syncID).Scan(&status), "select sync")
	require.Equal(store.SyncStatusFailed, status)

	var messageCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount), "count messages")
	require.Equal(0, messageCount, "messageCount")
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

func TestImportMbox_ResumesCheckpointAfterWorkerExit(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	assert := assert.New(t)
	require := require.New(t)
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "msgvault.db")
	mboxPath := filepath.Join(tmp, "export.mbox")
	mboxData := []byte("From sender@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n")
	require.NoError(os.WriteFile(mboxPath, mboxData, 0o600))

	first := testutil.NewSQLiteTestStoreAt(t, dbPath)
	src, err := first.GetOrCreateSource("mbox", "user@example.com")
	require.NoError(err)
	runID, err := first.StartSync(src.ID, "import-mbox")
	require.NoError(err)
	require.NoError(saveMboxCheckpoint(
		first, runID, mboxPath, int64(len(mboxData)), 1,
		&store.Checkpoint{MessagesProcessed: 1, MessagesAdded: 1},
	))
	require.NoError(first.Close())

	second, err := store.Open(dbPath)
	require.NoError(err)
	t.Cleanup(func() { _ = second.Close() })
	summary, err := ImportMbox(t.Context(), second, mboxPath, MboxImportOptions{
		Identifier: "user@example.com",
	})
	require.NoError(err)
	assert.True(summary.WasResumed)
	assert.Equal(int64(len(mboxData)), summary.ResumedOffset)
}

func TestImportMbox_ResumeAfterReadErrorDuringBufferedIngest(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "archive.mbox")
	data := "From sender@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nFirst\n\n" +
		"From sender@example.com Mon Jan 1 00:00:01 2024\nSubject: " + strings.Repeat("x", 256) + "\n\nLarge\n\n" +
		"From sender@example.com Mon Jan 1 00:00:02 2024\nSubject: Two\n\nSecond\n"
	require.NoError(t, os.WriteFile(path, []byte(data), 0600))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts := MboxImportOptions{
		SourceType: "mbox", Identifier: "me@example.com", MaxMessageBytes: 128,
		IngestFunc: func(ctx context.Context, _ *store.Store, _ int64, _ string, _ string, _ []int64, _ string, _ string, _ *mbox.Message, _ *slog.Logger) error {
			cancel()
			return ctx.Err()
		},
	}
	_, err := ImportMbox(ctx, st, path, opts)
	require.NoError(t, err)
	opts.IngestFunc = nil
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(2), summary.MessagesAdded)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	assert.Equal(t, 2, count)
	var runs int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	var after int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&after))
	assert.Equal(t, runs+1, after)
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

func TestImportMbox_CancelAfterSkippedMessagesResumes(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "archive.mbox")
	var data strings.Builder
	for i := range 200 {
		_, _ = fmt.Fprintf(&data, "From sender@example.com Mon Jan 1 00:00:00 2024\nSubject: %d\n\nBody\n\n", i)
	}
	require.NoError(t, os.WriteFile(path, []byte(data.String()), 0600))
	opts := MboxImportOptions{SourceType: "mbox", Identifier: "me@example.com", MaxMessageBytes: 128}
	_, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	data.WriteString("From sender@example.com Mon Jan 1 00:00:01 2024\nSubject: " + strings.Repeat("x", 256) + "\n\nLarge\n\n")
	data.WriteString("From sender@example.com Mon Jan 1 00:00:02 2024\nSubject: Last\n\nBody\n")
	require.NoError(t, os.WriteFile(path, []byte(data.String()), 0600))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts.Logger = slog.New(&cancelOnLogMessageHandler{msg: "mbox read error", cancel: cancel, next: slog.NewTextHandler(io.Discard, nil)}) //nolint:sloglint // handler must be enabled to cancel
	summary, err := ImportMbox(ctx, st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(200), summary.MessagesSkipped)
	assert.Positive(t, summary.FinalOffset)

	opts.Logger = nil
	summary, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.True(t, summary.WasResumed)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	assert.Equal(t, 201, count)
}

func TestImportMbox_CheckpointAdvancesPastReaderErrors(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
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

	// Expected resume point is the next message separator after the read error.
	f, err := os.Open(mboxPath)
	require.NoError(err, "open mbox")
	r := mbox.NewReaderWithMaxMessageBytes(f, maxBytes)
	_, _ = r.Next() // first message is expected to exceed max size
	wantOffset := r.NextFromOffset()
	_ = f.Close()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	log := slog.New(&cancelOnLogMessageHandler{
		msg:    "mbox read error",
		cancel: cancel,
		// slog.DiscardHandler.Enabled() always returns false, which would
		// stop the wrapping handler's Handle (and thus cancel) from ever
		// firing. A real handler keeps Enabled() true so the cancel triggers.
		next: slog.NewTextHandler(io.Discard, nil), //nolint:sloglint // need an Enabled() handler so the cancel fires
	})

	_, err = ImportMbox(ctx, st, mboxPath, MboxImportOptions{
		SourceType:         "mbox",
		Identifier:         "me@example.com",
		NoResume:           true,
		CheckpointInterval: 1,
		MaxMessageBytes:    maxBytes,
		Logger:             log,
	})
	require.NoError(err, "ImportMbox")

	var (
		status string
		cursor string
	)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT status, cursor_before FROM sync_runs ORDER BY started_at DESC LIMIT 1`).Scan(&status, &cursor), "select sync")
	require.Equal(store.SyncStatusRunning, status)

	var cp mboxCheckpoint
	require.NoError(json.Unmarshal([]byte(cursor), &cp), "unmarshal checkpoint")
	require.Equal(wantOffset, cp.Offset, "checkpoint offset")
}
