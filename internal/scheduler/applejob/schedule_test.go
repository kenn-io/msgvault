package applejob

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/imessage"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func runIMessage(ctx context.Context, st *store.Store, cfg *config.Config) error {
	r := Runtime{
		Logger: slog.New(slog.DiscardHandler),
		Migrate: func(ctx context.Context, s *store.Store) error {
			_, err := s.RunStartupMigrationsContext(ctx, cfg.Identity.Addresses)
			return err
		},
	}
	return r.RunIMessage(ctx, st, cfg.IMessage.DBPath, time.Now().Format(time.DateOnly),
		imessage.WithImessageLogger(r.Logger), imessage.WithAttachments(cfg.AttachmentsDir(), "", cfg.IMessage.MediaPolicy()))
}

func TestScheduledIMessageIncremental(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false
	path, chat := testutil.NewIMessageChatDB(t)
	cfg.IMessage.DBPath = path
	_, err := chat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
		INSERT INTO message (guid,date,text) VALUES
			('msg-1', 725760000, 'original'),
			('msg-2', 725760000, 'original'),
			('msg-3', 725760000, 'original')`)
	require.NoError(err)
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := t.Context()
	src, err := ResolveIMessageSource(t.Context(), st)
	require.NoError(err)
	run := func(want int64) {
		t.Helper()
		require.NoError(runIMessage(ctx, st, cfg))
		latest, err := st.GetLatestSync(src.ID)
		require.NoError(err)
		assert.Equal(want, latest.MessagesProcessed)
	}
	require.NoError(runIMessage(ctx, st, cfg))

	before, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	require.True(before.SyncCursor.Valid)
	client, err := imessage.NewClient(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	summary, err := ImportIMessage(t.Context(), st, client, src.ID)
	require.NoError(err)
	assert.Equal(3, summary.MessagesImported+summary.Skipped)
	after, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	assert.Equal(before.SyncCursor, after.SyncCursor)

	_, err = chat.ExecContext(t.Context(), `UPDATE message SET text='retry edit' WHERE ROWID=1; INSERT INTO message (guid,date,text) VALUES ('msg-4',100,'retry')`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_imessage BEFORE INSERT ON messages WHEN NEW.source_message_id = '4' BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`)
	require.NoError(err)
	run(1)
	after, err = st.GetSourceByID(src.ID)
	require.NoError(err)
	assert.Equal(before.SyncCursor, after.SyncCursor)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_imessage`)
	require.NoError(err)
	run(1)
	run(0)
	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT snippet FROM messages WHERE source_message_id='1'`).Scan(&body))
	assert.Equal("original", body)
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_message_id='4'`).Scan(&count))
	assert.Equal(1, count)

	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_edit BEFORE UPDATE ON messages WHEN OLD.source_message_id = '1' BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`)
	require.NoError(err)
	src, err = st.GetSourceByID(src.ID)
	require.NoError(err)
	var cursor imessage.SyncCursor
	require.NoError(json.Unmarshal([]byte(src.SyncCursor.String), &cursor))
	cursor.FullReadDay = "2000-01-01"
	encoded, err := json.Marshal(cursor)
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncCursor(src.ID, string(encoded)))
	run(4)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_edit`)
	require.NoError(err)
	run(4)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT snippet FROM messages WHERE source_message_id='1'`).Scan(&body))
	assert.Equal("retry edit", body)
	run(0)
}

func TestScheduledIMessageCursorIdentity(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false
	path, chat := testutil.NewIMessageChatDB(t)
	cfg.IMessage.DBPath = path
	_, err := chat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT); CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER); INSERT INTO message (guid, date, text) VALUES ('first', 700000000, 'first')`)
	require.NoError(t, err)
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := t.Context()
	src, err := ResolveIMessageSource(t.Context(), st)
	require.NoError(t, err)
	run := func(want int64) {
		t.Helper()
		require.NoError(t, runIMessage(ctx, st, cfg))
		latest, err := st.GetLatestSync(src.ID)
		require.NoError(t, err)
		assert.Equal(t, want, latest.MessagesProcessed)
	}
	run(1)
	run(0)
	require.NoError(t, st.UpdateSourceSyncCursor(src.ID, `{invalid`))
	run(1)
	previousRun, err := st.GetLatestSync(src.ID)
	require.NoError(t, err)
	for _, cursor := range []string{
		`{"version":4,"full_read_day":"` + time.Now().Format(time.DateOnly) + `","rowid":1,"guid":"first"}`,
		`{"version":4,"rowid":"new format"}`,
	} {
		require.NoError(t, st.UpdateSourceSyncCursor(src.ID, cursor))
		require.ErrorContains(t, runIMessage(ctx, st, cfg), "unsupported iMessage cursor version 4")
		after, err := st.GetSourceByID(src.ID)
		require.NoError(t, err)
		assert.Equal(t, cursor, after.SyncCursor.String)
		lastRun, err := st.GetLatestSync(src.ID)
		require.NoError(t, err)
		assert.Equal(t, "failed", lastRun.Status)
		assert.Greater(t, lastRun.ID, previousRun.ID)
		previousRun = lastRun
	}
}

func TestScheduledIMessageRefusesReplacedChatDB(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false

	pathA, chatA := testutil.NewIMessageChatDB(t)
	_, err := chatA.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
		INSERT INTO message (guid, date, text) VALUES ('guid-a-1', 700000000, 'first from A'), ('guid-a-2', 700000001, 'second from A')`)
	require.NoError(err)
	cfg.IMessage.DBPath = pathA

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := t.Context()
	require.NoError(runIMessage(ctx, st, cfg))

	src, err := ResolveIMessageSource(t.Context(), st)
	require.NoError(err)
	var savedCursor imessage.SyncCursor
	require.True(src.SyncCursor.Valid)
	require.NoError(json.Unmarshal([]byte(src.SyncCursor.String), &savedCursor))
	assert.Equal(imessage.CursorVersion, savedCursor.Version)
	assert.Equal(int64(1), savedCursor.FirstROWID)
	assert.Equal("guid-a-1", savedCursor.FirstGUID)
	assert.Equal(int64(2), savedCursor.ROWID)
	assert.Equal("guid-a-2", savedCursor.GUID)
	cursorBefore := src.SyncCursor.String

	// Build a different chat.db with overlapping ROWIDs and different GUIDs.
	pathB, chatB := testutil.NewIMessageChatDB(t)
	_, err = chatB.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
		INSERT INTO message (guid, date, text) VALUES ('guid-b-1', 710000000, 'first from B'), ('guid-b-2', 710000001, 'second from B')`)
	require.NoError(err)
	cfg.IMessage.DBPath = pathB

	err = runIMessage(ctx, st, cfg)
	require.ErrorIs(err, imessage.ErrSourceIdentityMismatch)
	assert.Contains(err.Error(), "guid-a-1")
	assert.Contains(err.Error(), "guid-b-1")

	failedRun, err := st.GetLatestSync(src.ID)
	require.NoError(err)
	assert.Equal(store.SyncStatusFailed, failedRun.Status)
	assert.Zero(failedRun.MessagesAdded)
	assert.Zero(failedRun.MessagesUpdated)

	afterSrc, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	assert.Equal(cursorBefore, afterSrc.SyncCursor.String)

	var body1 string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT b.body_text FROM messages m JOIN message_bodies b ON b.message_id = m.id WHERE m.source_message_id = '1'`).Scan(&body1))
	assert.Equal("first from A", body1)

	// Pointing back to the original chat.db resumes cleanly.
	cfg.IMessage.DBPath = pathA
	require.NoError(runIMessage(ctx, st, cfg))
	okRun, err := st.GetLatestSync(src.ID)
	require.NoError(err)
	assert.Equal(store.SyncStatusCompleted, okRun.Status)
}

func TestScheduledIMessageUpgradesVersion2CursorAndGuardsReplacedDB(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false

	pathA, chatA := testutil.NewIMessageChatDB(t)
	_, err := chatA.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
		INSERT INTO message (guid, date, text) VALUES ('guid-a-1', 700000000, 'from A')`)
	require.NoError(err)
	cfg.IMessage.DBPath = pathA

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := t.Context()
	src, err := ResolveIMessageSource(t.Context(), st)
	require.NoError(err)

	v2Cursor, err := json.Marshal(imessage.SyncCursor{
		Version:     2,
		FullReadDay: time.Now().Format(time.DateOnly),
		ROWID:       1,
		GUID:        "guid-a-1",
	})
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncCursor(src.ID, string(v2Cursor)))

	// Even with only a v2 cursor (no archived messages yet), a different DB at ROWID 1 is refused.
	pathB, chatB := testutil.NewIMessageChatDB(t)
	_, err = chatB.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
		INSERT INTO message (guid, date, text) VALUES ('guid-b-1', 710000000, 'from B')`)
	require.NoError(err)
	cfg.IMessage.DBPath = pathB
	require.ErrorIs(runIMessage(ctx, st, cfg), imessage.ErrSourceIdentityMismatch)

	// Running against the matching DB A upgrades the v2 cursor to v3 with FirstROWID/FirstGUID.
	cfg.IMessage.DBPath = pathA
	require.NoError(runIMessage(ctx, st, cfg))
	updatedSrc, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	var upgraded imessage.SyncCursor
	require.NoError(json.Unmarshal([]byte(updatedSrc.SyncCursor.String), &upgraded))
	assert.Equal(imessage.CursorVersion, upgraded.Version)
	assert.Equal(int64(1), upgraded.FirstROWID)
	assert.Equal("guid-a-1", upgraded.FirstGUID)
}

func TestScheduledIMessageEmptyChatDBPreservesCursorAndDailyFullRead(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Analytics.AutoBuildCache = false

	pathA, chatA := testutil.NewIMessageChatDB(t)
	_, err := chatA.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);
		INSERT INTO message (guid, date, text) VALUES ('guid-a-1', 700000000, 'original text')`)
	require.NoError(err)
	cfg.IMessage.DBPath = pathA

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	ctx := t.Context()
	require.NoError(runIMessage(ctx, st, cfg))

	src, err := ResolveIMessageSource(t.Context(), st)
	require.NoError(err)
	// Simulate a new day where the daily full read has not run yet.
	var priorCursor imessage.SyncCursor
	require.NoError(json.Unmarshal([]byte(src.SyncCursor.String), &priorCursor))
	priorCursor.FullReadDay = "2000-01-01"
	encodedPrior, err := json.Marshal(priorCursor)
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncCursor(src.ID, string(encodedPrior)))

	// First run of the day reads an empty chat.db; cursor must stay untouched so
	// restoring the database still runs today's full read.
	emptyPath, emptyChat := testutil.NewIMessageChatDB(t)
	_, err = emptyChat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
		CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER)`)
	require.NoError(err)
	cfg.IMessage.DBPath = emptyPath
	require.NoError(runIMessage(ctx, st, cfg))

	afterEmpty, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	assert.Equal(string(encodedPrior), afterEmpty.SyncCursor.String)

	// Restore chatA with an edit on ROWID 1; the pending daily full read must pick it up.
	_, err = chatA.ExecContext(t.Context(), `UPDATE message SET text = 'edited after restore' WHERE ROWID = 1`)
	require.NoError(err)
	cfg.IMessage.DBPath = pathA
	require.NoError(runIMessage(ctx, st, cfg))

	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT b.body_text FROM messages m JOIN message_bodies b ON b.message_id = m.id WHERE m.source_message_id = '1'`).Scan(&body))
	assert.Equal("edited after restore", body)

	afterRestore, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	var restoredCursor imessage.SyncCursor
	require.NoError(json.Unmarshal([]byte(afterRestore.SyncCursor.String), &restoredCursor))
	assert.Equal(time.Now().Format(time.DateOnly), restoredCursor.FullReadDay)
	assert.Equal(int64(1), restoredCursor.FirstROWID)
	assert.Equal("guid-a-1", restoredCursor.FirstGUID)

	// An empty chat.db also preserves an older v2 cursor without dropping ROWID/GUID.
	v2Raw := `{"version":2,"full_read_day":"2000-01-01","rowid":1,"guid":"guid-a-1"}`
	require.NoError(st.UpdateSourceSyncCursor(src.ID, v2Raw))
	cfg.IMessage.DBPath = emptyPath
	require.NoError(runIMessage(ctx, st, cfg))
	afterV2Empty, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	assert.Equal(v2Raw, afterV2Empty.SyncCursor.String)
}

// Evidence of a passed identity check is saved only when the archive holds
// messages that overlap chat.db.
func TestScheduledIMessageEvidenceGate(t *testing.T) {
	setup := func(t *testing.T, seed string) (*config.Config, *store.Store, *store.Source) {
		t.Helper()
		cfg := config.NewDefaultConfig()
		cfg.Data.DataDir = t.TempDir()
		cfg.Analytics.AutoBuildCache = false
		path, chat := testutil.NewIMessageChatDB(t)
		cfg.IMessage.DBPath = path
		_, err := chat.ExecContext(t.Context(), `CREATE TABLE attachment (filename TEXT);
			CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);`+seed)
		require.NoError(t, err)
		st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
		src, err := ResolveIMessageSource(t.Context(), st)
		require.NoError(t, err)
		return cfg, st, src
	}
	cursorOf := func(t *testing.T, st *store.Store, srcID int64) imessage.SyncCursor {
		t.Helper()
		after, err := st.GetSourceByID(srcID)
		require.NoError(t, err)
		cursor, _, err := imessage.ParseSyncCursor(after.SyncCursor.String)
		require.NoError(t, err)
		return cursor
	}

	t.Run("import then repeat saves evidence", func(t *testing.T) {
		cfg, st, src := setup(t, `INSERT INTO message (guid, date, text) VALUES ('first', 700000000, 'first')`)
		ctx := t.Context()
		require.NoError(t, runIMessage(ctx, st, cfg)) // imports
		require.NoError(t, runIMessage(ctx, st, cfg)) // writes nothing
		cursor := cursorOf(t, st, src.ID)
		assert.NotEmpty(t, cursor.CheckedDigest)
		assert.Positive(t, cursor.ArchiveRevision)
	})

	t.Run("anchor-only match saves no evidence and writes nothing", func(t *testing.T) {
		cfg, st, src := setup(t, `INSERT INTO message (ROWID, guid, date, text) VALUES
			(1, 'g-1', 700000001, 'one'), (2, 'anchor-2', 700000002, 'two'), (100, 'g-100', 700000100, 'hundred')`)
		ctx := t.Context()

		// Legacy archived payloads lack a GUID; the one readable GUID sits at ROWID 500,
		// which this chat.db lacks, so no archived GUID overlaps chat.db.
		conversationID, err := st.EnsureConversationWithType(src.ID, "chat", "direct_chat", "")
		require.NoError(t, err)
		for rowID, payload := range map[string]string{"600": `{"text":"old"}`, "500": `{"guid":"archived-500"}`} {
			_, err = st.PersistMessage(&store.MessagePersistData{
				Message: &store.Message{
					SourceID: src.ID, SourceMessageID: rowID, ConversationID: conversationID, MessageType: "imessage",
				},
				RawMIME:   []byte(payload),
				RawFormat: "imessage_json",
			})
			require.NoError(t, err)
		}
		require.NoError(t, st.UpdateSourceSyncCursor(src.ID, fmt.Sprintf(
			`{"version":3,"full_read_day":%q,"rowid":100,"guid":"g-100","first_rowid":2,"first_guid":"anchor-2"}`,
			time.Now().Format(time.DateOnly))))

		require.NoError(t, runIMessage(ctx, st, cfg))
		assert.Empty(t, cursorOf(t, st, src.ID).CheckedDigest)
		var count int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
		assert.Equal(t, 2, count)
	})
}
