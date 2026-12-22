package whatsapp

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func execAppleFixture(tb testing.TB, path, statements string) {
	tb.Helper()
	db, err := sql.Open("sqlite3", path)
	require.NoError(tb, err)
	_, err = db.ExecContext(tb.Context(), statements)
	require.NoError(tb, err)
	require.NoError(tb, db.Close())
}

var appleRerunSentinel = time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)

// markAppleMessagesUnwritten stamps every message so a later rewrite shows up
// as a changed last_modified value.
func markAppleMessagesUnwritten(t *testing.T, st *store.Store) {
	t.Helper()
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET last_modified = ?`), appleRerunSentinel)
	require.NoError(t, err)
}

// rewrittenAppleMessages lists the source IDs whose last_modified moved off
// the sentinel since markAppleMessagesUnwritten.
func rewrittenAppleMessages(t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `SELECT source_message_id, last_modified FROM messages ORDER BY source_message_id`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var rewritten []string
	for rows.Next() {
		var id string
		var modified time.Time
		require.NoError(t, rows.Scan(&id, &modified))
		if !modified.Equal(appleRerunSentinel) {
			rewritten = append(rewritten, id)
		}
	}
	require.NoError(t, rows.Err())
	return rewritten
}

func appleBodyText(t *testing.T, st *store.Store, sourceMessageID string) string {
	t.Helper()
	var body string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(mb.body_text, '')
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.source_message_id = ?
	`), sourceMessageID).Scan(&body))
	return body
}

func appleSearchIDs(t *testing.T, st *store.Store, query string) []string {
	t.Helper()
	results, _, err := st.SearchMessages(query, 0, 50)
	require.NoError(t, err)
	ids := make([]string, 0, len(results))
	for _, result := range results {
		ids = append(ids, result.SourceMessageID)
	}
	return ids
}

// appleSearchMatches reports whether a message's search document is exactly
// this body and sender.
func appleSearchMatches(t *testing.T, st *store.Store, sourceMessageID, body, sender string) bool {
	t.Helper()
	var id int64
	require.NoError(t, st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`), sourceMessageID,
	).Scan(&id))
	matches, err := st.MessageContentMatchesContext(
		t.Context(), id, sql.NullString{String: body, Valid: true},
		store.FTSDoc{Body: body, FromAddr: sender},
	)
	require.NoError(t, err)
	return matches
}

func appleTestOptions() ImportOptions {
	return ImportOptions{Phone: "+15555550100", DisplayName: "Test Owner", BatchSize: 2}
}

type afterFirstAppleMessage struct {
	NullProgress

	write func()
}

func (p afterFirstAppleMessage) OnProgress(processed, _, _ int64) {
	if processed == 1 {
		p.write()
	}
}

func TestImportAppleWALSnapshot(t *testing.T) {
	chatDBPath := createAppleMarkerFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	// Read the direct chat first, with direct-in and direct-out on separate pages.
	execAppleFixture(t, chatDBPath, `PRAGMA journal_mode=WAL; `+appleDirectChatFirst)
	opts := appleTestOptions()
	opts.BatchSize = 1
	st := testutil.NewTestStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	progress := afterFirstAppleMessage{write: func() {
		execAppleFixture(t, chatDBPath, `
			UPDATE ZWAMESSAGE SET ZTEXT = 'edited between pages', Z_OPT = Z_OPT + 1
			WHERE ZSTANZAID = 'direct-out';
		`)
	}}
	_, err := NewImporter(st, progress).Import(ctx, chatDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, "outbound prototype text", appleBodyText(t, st, "direct-out"))

	// The saved marker must leave the concurrent edit for the next import.
	second, err := NewImporter(st, nil).Import(ctx, chatDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), second.MessagesUpdated)
	assert.Equal(t, "edited between pages", appleBodyText(t, st, "direct-out"))
}

func TestImportAppleRerunSkipsUnchangedMessages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	chatDBPath := createAppleChatFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	// A sub-microsecond fraction must not read as a change on PostgreSQL.
	execAppleFixture(t, chatDBPath, `UPDATE ZWAMESSAGE SET ZMESSAGEDATE = 700000001.1234567 WHERE Z_PK = 2`)

	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	first, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	require.Equal(int64(4), first.MessagesAdded)
	markAppleMessagesUnwritten(t, st)

	second, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(0), second.MessagesAdded)
	assert.Equal(second.MessagesProcessed, second.MessagesSkipped)
	assert.Empty(rewrittenAppleMessages(t, st))
	assertStoreCount(t, st.DB(), "messages", 4)
}

func TestImportAppleRerunUpdatesEditedMessage(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	prefix := strings.Repeat("a", 100)
	chatDBPath := createAppleChatFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	execAppleFixture(t, chatDBPath, `UPDATE ZWAMESSAGE SET ZTEXT = '`+prefix+` originaltail' WHERE Z_PK = 1`)

	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	first, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	labelID, err := st.EnsureLabel(t.Context(), first.SourceID, "kept", "Kept", "user")
	require.NoError(err)
	var messageID int64
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT id FROM messages WHERE source_message_id = 'direct-in'`,
	).Scan(&messageID))
	require.NoError(st.AddMessageLabels(t.Context(), messageID, []int64{labelID}))
	markAppleMessagesUnwritten(t, st)

	// The edit lands past the snippet, and the message is years old.
	execAppleFixture(t, chatDBPath, `UPDATE ZWAMESSAGE SET ZTEXT = '`+prefix+` editedtail' WHERE Z_PK = 1`)
	second, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(1), second.MessagesUpdated)
	run, err := st.GetLatestSync(first.SourceID)
	require.NoError(err)
	assert.Equal(int64(1), run.MessagesUpdated)
	assert.Zero(second.MessagesAdded)
	assert.Equal([]string{"direct-in"}, rewrittenAppleMessages(t, st))
	assert.Equal(prefix+" editedtail", appleBodyText(t, st, "direct-in"))
	raw, err := st.GetMessageRaw(messageID)
	require.NoError(err)
	assert.Contains(string(raw), "editedtail")
	assert.Equal([]string{"direct-in"}, appleSearchIDs(t, st, "editedtail"))
	assert.Empty(appleSearchIDs(t, st, "originaltail"))
	var labels int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT COUNT(*) FROM message_labels WHERE message_id = ? AND label_id = ?`), messageID, labelID,
	).Scan(&labels))
	assert.Equal(1, labels)
}

func TestImportAppleRerunReattributesLIDSenders(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	chatDBPath := createAppleChatFixture(t)
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	_, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	markAppleMessagesUnwritten(t, st)

	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	second, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(2), second.MessagesUpdated)
	assert.Zero(second.MessagesAdded)
	assert.Equal([]string{"group-in", "lid-in"}, rewrittenAppleMessages(t, st))

	attribution := func(sourceMessageID string) (string, string) {
		var conversation string
		var phone sql.NullString
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT c.source_conversation_id, p.phone_number
			FROM messages m
			JOIN conversations c ON c.id = m.conversation_id
			LEFT JOIN participants p ON p.id = m.sender_id
			WHERE m.source_message_id = ?
		`), sourceMessageID).Scan(&conversation, &phone))
		return conversation, phone.String
	}
	conversation, phone := attribution("lid-in")
	assert.Equal("15555550102@s.whatsapp.net", conversation)
	assert.Equal("+15555550102", phone)
	conversation, phone = attribution("group-in")
	assert.Equal("120363000000000000@g.us", conversation)
	assert.Equal("+15555550103", phone)
	assert.True(appleSearchMatches(t, st, "group-in", "group prototype text", "Bob Test +15555550103"))

	third, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(0), third.MessagesAdded)
}

// installAppleRawWriteFailure makes the real database reject raw payload
// writes until the returned release function removes the trigger.
func installAppleRawWriteFailure(t *testing.T, st *store.Store) func() {
	t.Helper()
	require := require.New(t)

	if st.IsPostgreSQL() {
		_, err := st.DB().ExecContext(t.Context(), `CREATE FUNCTION fail_apple_raw_write()
			RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				RAISE EXCEPTION 'forced raw write failure';
			END;
			$$`)
		require.NoError(err, "create PostgreSQL failure function")
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_apple_raw_write
			BEFORE INSERT ON message_raw
			FOR EACH ROW EXECUTE FUNCTION fail_apple_raw_write()`)
		require.NoError(err, "create PostgreSQL failure trigger")
		// Cleanup runs after t.Context() is canceled.
		release := func() {
			_, err := st.DB().ExecContext(context.WithoutCancel(t.Context()), `DROP TRIGGER IF EXISTS fail_apple_raw_write ON message_raw`)
			require.NoError(err, "drop PostgreSQL failure trigger")
			_, err = st.DB().ExecContext(context.WithoutCancel(t.Context()), `DROP FUNCTION IF EXISTS fail_apple_raw_write()`)
			require.NoError(err, "drop PostgreSQL failure function")
		}
		t.Cleanup(release)
		return release
	}

	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_apple_raw_write
		BEFORE INSERT ON message_raw
		FOR EACH ROW BEGIN
			SELECT RAISE(ABORT, 'forced raw write failure');
		END`)
	require.NoError(err, "create SQLite failure trigger")
	// Cleanup runs after t.Context() is canceled.
	release := func() {
		_, err := st.DB().ExecContext(context.WithoutCancel(t.Context()), `DROP TRIGGER IF EXISTS fail_apple_raw_write`)
		require.NoError(err, "drop SQLite failure trigger")
	}
	t.Cleanup(release)
	return release
}

func TestImportAppleFailedWriteLeavesNoPartialMessage(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	chatDBPath := createAppleChatFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	_, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)

	// A new message whose raw write fails leaves no message, body or raw row.
	execAppleFixture(t, chatDBPath, `
		INSERT INTO ZWAMESSAGE VALUES
			(20, 1, NULL, 'direct-new', 0, 700000020, 'new prototype text', 0, '15555550101@s.whatsapp.net');
	`)
	release := installAppleRawWriteFailure(t, st)
	_, err = importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.ErrorContains(err, "persist Apple message")
	var newRows int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM messages WHERE source_message_id = 'direct-new'`,
	).Scan(&newRows))
	assert.Zero(newRows)
	assertStoreCount(t, st.DB(), "message_bodies", 4)
	assertStoreCount(t, st.DB(), "message_raw", 4)
	release()
	inserted, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(1), inserted.MessagesAdded)
	assert.Equal("new prototype text", appleBodyText(t, st, "direct-new"))

	// An edit whose raw write fails keeps the previous version intact.
	execAppleFixture(t, chatDBPath, `UPDATE ZWAMESSAGE SET ZTEXT = 'edited outbound text' WHERE Z_PK = 2`)
	release = installAppleRawWriteFailure(t, st)
	_, err = importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.ErrorContains(err, "persist Apple message")
	var snippet string
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT snippet FROM messages WHERE source_message_id = 'direct-out'`,
	).Scan(&snippet))
	assert.Equal("outbound prototype text", snippet)
	assert.Equal("outbound prototype text", appleBodyText(t, st, "direct-out"))
	assert.Equal([]string{"direct-out"}, appleSearchIDs(t, st, "outbound"))
	release()
	edited, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(1), edited.MessagesUpdated)
	assert.Zero(edited.MessagesAdded)
	assert.Equal("edited outbound text", appleBodyText(t, st, "direct-out"))
}

func TestImportAppleRerunRepairsPartialWrites(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	chatDBPath := createAppleChatFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	_, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)

	// Earlier releases wrote the search entry and body in separate commits, so
	// an interrupted run could leave either one behind the rest of the message.
	ids := make(map[string]int64)
	for _, sourceID := range []string{"group-in", "direct-in", "lid-in"} {
		var id int64
		require.NoError(st.DB().QueryRowContext(
			t.Context(),
			st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`), sourceID,
		).Scan(&id))
		ids[sourceID] = id
	}
	require.NoError(st.UpsertFTS(ids["group-in"], "", "group prototype text", "", "", ""))
	require.NoError(st.UpsertMessageBody(
		ids["direct-in"], sql.NullString{String: "stale body", Valid: true}, sql.NullString{},
	))
	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE message_raw SET raw_data = ?, compression = 'zlib' WHERE message_id = ?`),
		[]byte("not zlib"), ids["lid-in"],
	)
	require.NoError(err)
	require.False(appleSearchMatches(t, st, "group-in", "group prototype text", "Bob Test +15555550103"))
	markAppleMessagesUnwritten(t, st)

	summary, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(3), summary.MessagesUpdated)
	assert.Zero(summary.MessagesAdded)
	assert.Equal([]string{"direct-in", "group-in", "lid-in"}, rewrittenAppleMessages(t, st))
	raw, err := st.GetMessageRaw(ids["lid-in"])
	require.NoError(err)
	assert.Contains(string(raw), "lid prototype text")
	assert.True(appleSearchMatches(t, st, "group-in", "group prototype text", "Bob Test +15555550103"))
	assert.Equal("direct prototype text", appleBodyText(t, st, "direct-in"))

	again, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(0), again.MessagesAdded)
}

func TestImportAppleRerunFollowsChatMove(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	chatDBPath := createAppleChatFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	_, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)

	// Chat 3 is scanned before chat 1, so the moved row is seen there first.
	execAppleFixture(t, chatDBPath, `UPDATE ZWAMESSAGE SET ZCHATSESSION = 3 WHERE Z_PK = 2`)
	moved, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(1), moved.MessagesUpdated)
	assert.Zero(moved.MessagesAdded)

	var conversation string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT c.source_conversation_id
		FROM messages m JOIN conversations c ON c.id = m.conversation_id
		WHERE m.source_message_id = 'direct-out'
	`).Scan(&conversation))
	assert.Equal("15555550102@s.whatsapp.net", conversation)

	again, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(0), again.MessagesAdded)
}

func TestImportAppleRerunSkipsIdentityAttributedMessage(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	chatDBPath := createAppleChatFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	first, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(first.SourceID, "+15555550101", "manual"))
	var fromMe bool
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT is_from_me FROM messages WHERE source_message_id = 'direct-in'`,
	).Scan(&fromMe))
	require.True(fromMe, "identity confirmation marks the incoming message as the account's")

	second, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(0), second.MessagesAdded)
}

func TestImportAppleRerunRefreshesNamesWithoutWrites(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	chatDBPath := createApplePushNameFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	execAppleFixture(t, chatDBPath, `DELETE FROM ZWAPROFILEPUSHNAME WHERE Z_PK = 2`)
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	_, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	markAppleMessagesUnwritten(t, st)

	execAppleFixture(t, chatDBPath, `
		INSERT INTO ZWAPROFILEPUSHNAME (Z_PK, Z_ENT, Z_OPT, ZJID, ZPUSHNAME)
		VALUES (2, 1, 1, '15555550104@s.whatsapp.net', 'Push Name Only')
	`)
	summary, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(0), summary.MessagesAdded)
	if st.IsPostgreSQL() {
		// The search entry is a column of the message row there.
		assert.Equal([]string{"push-name-only"}, rewrittenAppleMessages(t, st))
	} else {
		assert.Empty(rewrittenAppleMessages(t, st))
	}
	assert.True(appleSearchMatches(t, st, "push-name-only", "sender profile text", "Push Name Only +15555550104"))
	var name string
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COALESCE(display_name, '') FROM participants WHERE phone_number = '+15555550104'`,
	).Scan(&name))
	assert.Equal("Push Name Only", name)
}

func TestImportAppleLimitSkipsUnchangedPrefix(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	chatDBPath := createAppleChatFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	execAppleFixture(t, chatDBPath, `
		INSERT INTO ZWAMESSAGE VALUES
			(11, 1, NULL, 'extra-1', 0, 700000011, 'extra one', 0, '15555550101@s.whatsapp.net'),
			(12, 1, NULL, 'extra-2', 0, 700000012, 'extra two', 0, '15555550101@s.whatsapp.net'),
			(13, 1, NULL, 'extra-3', 0, 700000013, 'extra three', 0, '15555550101@s.whatsapp.net'),
			(14, 1, NULL, 'late-1', 0, 700000014, 'late one', 0, '15555550101@s.whatsapp.net'),
			(15, 1, NULL, 'late-2', 0, 700000015, 'late two', 0, '15555550101@s.whatsapp.net');
	`)
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	limited := appleTestOptions()
	limited.Limit = 1

	// A limited first import reaches a different message on each run.
	for run := 1; run <= 2; run++ {
		summary, err := importer.Import(t.Context(), chatDBPath, limited)
		require.NoError(err)
		assert.Equal(int64(1), summary.MessagesAdded)
		assertStoreCount(t, st.DB(), "messages", run)
	}
	_, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assertStoreCount(t, st.DB(), "messages", 9)

	execAppleFixture(t, chatDBPath, `
		UPDATE ZWAMESSAGE SET ZTEXT = 'late one edited' WHERE Z_PK = 14;
		UPDATE ZWAMESSAGE SET ZTEXT = 'late two edited' WHERE Z_PK = 15;
	`)
	first, err := importer.Import(t.Context(), chatDBPath, limited)
	require.NoError(err)
	assert.Equal(int64(1), first.MessagesUpdated)
	assert.Zero(first.MessagesAdded)
	assert.GreaterOrEqual(first.MessagesSkipped, int64(7))
	assert.Equal("late one edited", appleBodyText(t, st, "late-1"))
	assert.Equal("late two", appleBodyText(t, st, "late-2"))

	second, err := importer.Import(t.Context(), chatDBPath, limited)
	require.NoError(err)
	assert.Equal(int64(1), second.MessagesUpdated)
	assert.Zero(second.MessagesAdded)
	assert.Equal("late two edited", appleBodyText(t, st, "late-2"))

	final, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(0), final.MessagesAdded)
}

func appleStoredSourceIDs(t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `SELECT source_message_id FROM messages ORDER BY source_message_id`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var ids []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

// The importable fixture messages direct-in, direct-out, group-in and lid-in
// are sent at Core Data seconds 700000000.25, ...01, ...02 and ...04.
func appleFixtureTime(seconds int64) time.Time {
	return time.Unix(seconds+appleEpochOffset, 0)
}

func TestImportAppleDateWindowThenFullImport(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	chatDBPath := createAppleMarkerFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)

	windowed := appleTestOptions()
	windowed.After = appleFixtureTime(700000002)
	first, err := importer.Import(t.Context(), chatDBPath, windowed)
	require.NoError(err)
	assert.Equal(int64(2), first.MessagesAdded)
	assert.Equal([]string{"group-in", "lid-in"}, appleStoredSourceIDs(t, st))
	markAppleMessagesUnwritten(t, st)

	full, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(2), full.MessagesAdded)
	assert.Equal([]string{"direct-in", "direct-out"}, rewrittenAppleMessages(t, st))
	assert.Equal(
		[]string{"direct-in", "direct-out", "group-in", "lid-in"},
		appleStoredSourceIDs(t, st),
	)
	var deleted int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM messages WHERE deleted_from_source_at IS NOT NULL`,
	).Scan(&deleted))
	assert.Equal(0, deleted)

	again, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(0), again.MessagesAdded)

	// The result matches an import that never used a window.
	reference := testutil.NewTestStore(t)
	_, err = NewImporter(reference, nil).Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	senders := func(s *store.Store) []string {
		rows, err := s.DB().QueryContext(t.Context(), `
			SELECT m.source_message_id || '|' || c.source_conversation_id || '|' || COALESCE(p.phone_number, '')
			FROM messages m
			JOIN conversations c ON c.id = m.conversation_id
			LEFT JOIN participants p ON p.id = m.sender_id
			ORDER BY m.source_message_id`)
		require.NoError(err)
		defer func() { require.NoError(rows.Close()) }()
		var out []string
		for rows.Next() {
			var row string
			require.NoError(rows.Scan(&row))
			out = append(out, row)
		}
		require.NoError(rows.Err())
		return out
	}
	assert.Equal(senders(reference), senders(st))
}

func TestImportAppleBeforeWindowIsExclusiveAndDoesNotRemove(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	chatDBPath := createAppleChatFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)

	_, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	markAppleMessagesUnwritten(t, st)

	windowed := appleTestOptions()
	windowed.Before = appleFixtureTime(700000002)
	summary, err := importer.Import(t.Context(), chatDBPath, windowed)
	require.NoError(err)
	assert.Equal(int64(0), summary.MessagesAdded)
	assert.Equal(int64(2), summary.MessagesProcessed)
	assert.Empty(rewrittenAppleMessages(t, st))
	assertStoreCount(t, st.DB(), "messages", 4)
}

func TestImportAppleDateWindowSkipsUndatedMessage(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	chatDBPath := createAppleChatFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	execAppleFixture(t, chatDBPath, `UPDATE ZWAMESSAGE SET ZMESSAGEDATE = NULL WHERE Z_PK = 1`)
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)

	windowed := appleTestOptions()
	windowed.Before = appleFixtureTime(800000000)
	_, err := importer.Import(t.Context(), chatDBPath, windowed)
	require.NoError(err)
	assert.Equal([]string{"direct-out", "group-in", "lid-in"}, appleStoredSourceIDs(t, st))

	full, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal(int64(1), full.MessagesAdded)
	assert.Equal(
		[]string{"direct-in", "direct-out", "group-in", "lid-in"},
		appleStoredSourceIDs(t, st),
	)
}

func TestImportAndroidRejectsDateWindow(t *testing.T) {
	waDBPath := createGroupParticipantsImportFixture(t, func(*sql.DB) {})
	st := testutil.NewTestStore(t)

	opts := DefaultOptions()
	opts.Phone = "+15555550100"
	opts.After = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	_, err := NewImporter(st, nil).Import(t.Context(), waDBPath, opts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "only supported for Apple")
	assertStoreCount(t, st.DB(), "messages", 0)
}

func TestImportAppleNameRefreshReachesOtherSources(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	chatDBPath := createApplePushNameFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	// Another account archived the same nameless sender first.
	execAppleFixture(t, chatDBPath, `ALTER TABLE ZWAPROFILEPUSHNAME RENAME TO HIDDENPUSHNAME`)
	other := appleTestOptions()
	other.Phone = "+15555550199"
	_, err := importer.Import(t.Context(), chatDBPath, other)
	require.NoError(err)
	require.Empty(appleSearchIDs(t, st, "Push Name Only"))

	execAppleFixture(t, chatDBPath, `ALTER TABLE HIDDENPUSHNAME RENAME TO ZWAPROFILEPUSHNAME`)
	_, err = importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal([]string{"push-name-only", "push-name-only"}, appleSearchIDs(t, st, "Push Name Only"), "one message in each account")
}

func TestImportAppleRetryIndexesNameSavedByFailedRun(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	chatDBPath := createApplePushNameFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	execAppleFixture(t, chatDBPath, appleMarkerSchema+`
		INSERT INTO Z_METADATA VALUES (1, 'store-uuid-a', NULL);
		DELETE FROM ZWAPROFILEPUSHNAME WHERE Z_PK = 2;
	`)
	summary, err := importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)

	execAppleFixture(t, chatDBPath, `
		INSERT INTO ZWAPROFILEPUSHNAME (Z_PK, Z_ENT, Z_OPT, ZJID, ZPUSHNAME)
		VALUES (2, 1, 1, '15555550104@s.whatsapp.net', 'Push Name Only')
	`)
	// The failed run saved the name and stopped before refreshing the index.
	failed, err := st.StartSync(summary.SourceID, "whatsapp_apple_import")
	require.NoError(err)
	_, err = st.EnsureParticipantByPhone(t.Context(), "+15555550104", "Push Name Only", "whatsapp")
	require.NoError(err)
	require.NoError(st.FailSync(failed, "interrupted"))
	require.Empty(appleSearchIDs(t, st, "Push Name Only"))

	_, err = importer.Import(t.Context(), chatDBPath, appleTestOptions())
	require.NoError(err)
	assert.Equal([]string{"push-name-only"}, appleSearchIDs(t, st, "Push Name Only"))
}
