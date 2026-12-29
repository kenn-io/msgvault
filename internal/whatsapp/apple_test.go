package whatsapp

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestDetectDatabaseKind(t *testing.T) {
	tests := []struct {
		name    string
		schema  string
		want    databaseKind
		wantErr string
	}{
		{
			name: "Android",
			schema: `
				CREATE TABLE message (_id INTEGER);
				CREATE TABLE jid (_id INTEGER);
				CREATE TABLE chat (_id INTEGER);
			`,
			want: databaseKindAndroid,
		},
		{
			name: "Apple",
			schema: `
				CREATE TABLE ZWAMESSAGE (Z_PK INTEGER);
				CREATE TABLE ZWACHATSESSION (Z_PK INTEGER);
			`,
			want: databaseKindApple,
		},
		{
			name:    "Unknown",
			schema:  `CREATE TABLE unrelated (id INTEGER);`,
			want:    databaseKindUnknown,
			wantErr: "expected Android message/jid/chat tables or Apple",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)

			db, err := sql.Open("sqlite3", ":memory:")
			require.NoError(err)
			defer func() { require.NoError(db.Close()) }()
			_, err = db.ExecContext(t.Context(), tt.schema)
			require.NoError(err)

			got, err := detectDatabaseKind(t.Context(), db)
			if tt.wantErr != "" {
				require.ErrorContains(err, tt.wantErr)
			} else {
				require.NoError(err)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestOpenReadOnlyDatabase(t *testing.T) {
	require := require.New(t)

	missingPath := filepath.Join(t.TempDir(), "missing.sqlite")
	_, err := openReadOnlyDatabase(t.Context(), missingPath)
	require.Error(err)
	_, err = os.Stat(missingPath)
	require.ErrorIs(err, os.ErrNotExist)

	path := filepath.Join(t.TempDir(), "source # data.sqlite")
	createDSN, err := sqliteDatabaseDSN(path, "")
	require.NoError(err)
	db, err := sql.Open("sqlite3", createDSN)
	require.NoError(err)
	defer func() { require.NoError(db.Close()) }()
	var journalMode string
	require.NoError(db.QueryRowContext(t.Context(), `PRAGMA journal_mode=WAL`).Scan(&journalMode))
	require.Equal("wal", strings.ToLower(journalMode))
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE source_rows (id INTEGER PRIMARY KEY);
		INSERT INTO source_rows (id) VALUES (1);
	`)
	require.NoError(err)

	readOnly, err := openReadOnlyDatabase(t.Context(), path)
	require.NoError(err)
	defer func() { require.NoError(readOnly.Close()) }()
	var count int
	require.NoError(readOnly.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM source_rows`).Scan(&count))
	assert.Equal(t, 1, count)

	_, err = readOnly.ExecContext(t.Context(), `INSERT INTO source_rows (id) VALUES (2)`)
	require.Error(err)
}

func TestImportApplePreservesCountersAfterCheckpointFailure(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	chatDBPath := createAppleChatFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	st := testutil.NewSQLiteTestStore(t)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_checkpoint BEFORE UPDATE OF cursor_before ON sync_runs
		WHEN NEW.status = 'running'
		BEGIN SELECT RAISE(ABORT, 'synthetic checkpoint failure'); END`)
	require.NoError(err)
	summary, err := NewImporter(st, nil).Import(t.Context(), chatDBPath, appleTestOptions())
	require.ErrorContains(err, "synthetic checkpoint failure")
	require.NotNil(summary)
	require.Equal(int64(1), summary.MessagesProcessed)
	require.Equal(int64(1), summary.MessagesAdded)
	src, err := st.GetSourceByTypeAndIdentifier(t.Context(), "whatsapp", "+15555550100")
	require.NoError(err)
	run, err := st.GetLatestSync(src.ID)
	require.NoError(err)
	assert.Equal("failed", run.Status)
	assert.Equal(int64(1), run.MessagesProcessed)
	assert.Equal(int64(1), run.MessagesAdded)
	assert.Equal(int64(1), run.ErrorsCount)
}

func TestImportAppleTextMessages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	chatDBPath := createAppleChatFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))

	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	opts := ImportOptions{
		Phone:       "+15555550100",
		DisplayName: "Test Owner",
		BatchSize:   2,
	}

	summary, err := importer.Import(t.Context(), chatDBPath, opts)
	require.NoError(err)
	assert.Equal(int64(3), summary.ChatsProcessed)
	assert.Equal(int64(9), summary.MessagesProcessed)
	assert.Equal(int64(4), summary.MessagesAdded)
	assert.Equal(int64(5), summary.MessagesSkipped)
	assert.Equal(int64(4), summary.Participants)
	assert.Equal(int64(1), summary.Errors)

	assertStoreCount(t, st.DB(), "messages", 4)
	assertStoreCount(t, st.DB(), "conversations", 3)
	assertStoreCount(t, st.DB(), "participants", 4)
	assertStoreCount(t, st.DB(), "message_bodies", 4)
	assertStoreCount(t, st.DB(), "message_raw", 4)

	type conversationRecord struct {
		kind  string
		title sql.NullString
	}
	conversations := func() map[string]conversationRecord {
		result := make(map[string]conversationRecord)
		rows, err := st.DB().QueryContext(t.Context(), `
			SELECT source_conversation_id, conversation_type, title
			FROM conversations
		`)
		require.NoError(err)
		defer func() { require.NoError(rows.Close()) }()
		for rows.Next() {
			var sourceID, kind string
			var title sql.NullString
			require.NoError(rows.Scan(&sourceID, &kind, &title))
			result[sourceID] = conversationRecord{kind: kind, title: title}
		}
		require.NoError(rows.Err())
		return result
	}()
	assert.Equal("direct_chat", conversations["15555550101@s.whatsapp.net"].kind)
	assert.Equal("direct_chat", conversations["15555550102@s.whatsapp.net"].kind)
	assert.Equal("group_chat", conversations["120363000000000000@g.us"].kind)
	assert.Equal("Test Group", conversations["120363000000000000@g.us"].title.String)

	type messageRecord struct {
		phone    sql.NullString
		fromMe   bool
		sentAt   sql.NullTime
		bodyText string
	}
	messages := func() map[string]messageRecord {
		result := make(map[string]messageRecord)
		rows, err := st.DB().QueryContext(t.Context(), `
			SELECT m.source_message_id, p.phone_number, m.is_from_me, m.sent_at,
			       COALESCE(mb.body_text, '')
			FROM messages m
			LEFT JOIN participants p ON p.id = m.sender_id
			LEFT JOIN message_bodies mb ON mb.message_id = m.id
		`)
		require.NoError(err)
		defer func() { require.NoError(rows.Close()) }()
		for rows.Next() {
			var sourceID string
			var record messageRecord
			require.NoError(rows.Scan(
				&sourceID, &record.phone, &record.fromMe,
				&record.sentAt, &record.bodyText,
			))
			result[sourceID] = record
		}
		require.NoError(rows.Err())
		return result
	}()

	assert.Equal("+15555550101", messages["direct-in"].phone.String)
	assert.False(messages["direct-in"].fromMe)
	assert.Equal("+15555550100", messages["direct-out"].phone.String)
	assert.True(messages["direct-out"].fromMe)
	assert.Equal("+15555550103", messages["group-in"].phone.String)
	assert.Equal("+15555550102", messages["lid-in"].phone.String)
	assert.Equal("group prototype text", messages["group-in"].bodyText)
	assert.Equal(
		time.Unix(appleEpochOffset+700000000, 250000000).UTC(),
		messages["direct-in"].sentAt.Time.UTC(),
	)

	var rawFormats int
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM message_raw WHERE raw_format = 'whatsapp_apple_json'
	`).Scan(&rawFormats))
	assert.Equal(4, rawFormats)

	results, total, err := st.SearchMessages("group prototype", 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), total)
	require.Len(results, 1)
	assert.Equal("group-in", results[0].SourceMessageID)

	var adminRole string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT cp.role
		FROM conversation_participants cp
		JOIN conversations c ON c.id = cp.conversation_id
		JOIN participants p ON p.id = cp.participant_id
		WHERE c.source_conversation_id = '120363000000000000@g.us'
		  AND p.phone_number = '+15555550103'
	`).Scan(&adminRole))
	assert.Equal("admin", adminRole)

	secondSummary, err := importer.Import(t.Context(), chatDBPath, opts)
	require.NoError(err)
	assert.Equal(int64(0), secondSummary.MessagesAdded)
	assertStoreCount(t, st.DB(), "messages", 4)
	assertStoreCount(t, st.DB(), "conversations", 3)
	assertStoreCount(t, st.DB(), "message_bodies", 4)
	assertStoreCount(t, st.DB(), "message_raw", 4)
}

func TestImportAppleSkipsInactiveGroupMembers(t *testing.T) {
	require := require.New(t)

	chatDBPath := createAppleChatFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))
	execAppleFixture(t, chatDBPath, `
		ALTER TABLE ZWAGROUPMEMBER ADD COLUMN ZISACTIVE INTEGER;
		UPDATE ZWAGROUPMEMBER SET ZISACTIVE = 1 WHERE Z_PK = 10;
		INSERT INTO ZWAGROUPMEMBER
			(Z_PK, ZCHATSESSION, ZMEMBERJID, ZCONTACTNAME, ZFIRSTNAME, ZISADMIN, ZISACTIVE)
		VALUES
			(12, 2, '15555550105@s.whatsapp.net', 'Never Joined', 'Never', 0, 0),
			(13, 2, '15555550106@s.whatsapp.net', 'Unknown State', 'Unknown', 0, NULL);
	`)

	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	_, err := importer.Import(t.Context(), chatDBPath, ImportOptions{
		Phone: "+15555550100", DisplayName: "Test Owner", BatchSize: 2,
	})
	require.NoError(err)

	members := map[string]bool{}
	rows, err := st.DB().QueryContext(t.Context(), `
		SELECT p.phone_number
		FROM conversation_participants cp
		JOIN conversations c ON c.id = cp.conversation_id
		JOIN participants p ON p.id = cp.participant_id
		WHERE c.source_conversation_id = '120363000000000000@g.us'
	`)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	for rows.Next() {
		var phone string
		require.NoError(rows.Scan(&phone))
		members[phone] = true
	}
	require.NoError(rows.Err())

	require.True(members["+15555550103"], "active member is kept")
	require.True(members["+15555550106"], "a NULL ZISACTIVE is treated as active")
	require.False(members["+15555550105"], "inactive roster row is not a member")

	var phantom int
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM participants WHERE phone_number = '+15555550105'
	`).Scan(&phantom))
	require.Zero(phantom, "no participant is created for an inactive roster row")
}

func TestImportAppleType7TextMessages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	chatDBPath := createAppleType7Fixture(t)
	st := testutil.NewTestStore(t)
	summary, err := NewImporter(st, nil).Import(t.Context(), chatDBPath, ImportOptions{
		Phone:       "+15555550100",
		DisplayName: "Test Owner",
		BatchSize:   2,
	})
	require.NoError(err)
	assert.Equal(int64(7), summary.MessagesProcessed)
	assert.Equal(int64(3), summary.MessagesAdded)
	assert.Equal(int64(4), summary.MessagesSkipped)
	assert.Equal(int64(0), summary.Errors)

	type messageRecord struct {
		id     int64
		fromMe bool
		body   string
	}
	messages := make(map[string]messageRecord)
	rows, err := st.DB().QueryContext(t.Context(), `
		SELECT id, source_message_id, is_from_me
		FROM messages
		ORDER BY source_message_id
	`)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	for rows.Next() {
		var sourceMessageID string
		var record messageRecord
		require.NoError(rows.Scan(&record.id, &sourceMessageID, &record.fromMe))
		record.body, err = st.GetMessageBodyText(t.Context(), record.id)
		require.NoError(err)
		messages[sourceMessageID] = record
	}
	require.NoError(rows.Err())
	assert.Len(messages, 3)
	assert.False(messages["type7-direct-in"].fromMe)
	assert.Equal("apple type seven inbound body", messages["type7-direct-in"].body)
	assert.True(messages["type7-direct-out"].fromMe)
	assert.Equal("apple type seven outbound body", messages["type7-direct-out"].body)
	assert.Equal("apple type zero body", messages["type0-direct-in"].body)
	for _, sourceMessageID := range []string{"type1-image", "type8-unknown", "type7-blank", "   "} {
		assert.NotContains(messages, sourceMessageID)
	}

	var messageID int64
	var rawFormat string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT m.id, mr.raw_format
		FROM messages m
		JOIN message_raw mr ON mr.message_id = m.id
		WHERE m.source_message_id = 'type7-direct-in'
	`).Scan(&messageID, &rawFormat))
	assert.Equal("whatsapp_apple_json", rawFormat)
	raw, err := st.GetMessageRaw(messageID)
	require.NoError(err)
	var rawMessage struct {
		MessageType int `json:"message_type"`
	}
	require.NoError(json.Unmarshal(raw, &rawMessage))
	assert.Equal(7, rawMessage.MessageType)

	results, total, err := st.SearchMessages("apple type seven inbound body", 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), total)
	require.Len(results, 1)
	assert.Equal("type7-direct-in", results[0].SourceMessageID)
	t.Logf(
		"type literals accepted=[0 7] rejected=[1 8] invalid=[blank text blank stanza]; batch_size=2; summary processed=%d added=%d skipped=%d errors=%d; stored=%v; raw_format=%s raw_message_type=%d; fts_total=%d",
		summary.MessagesProcessed, summary.MessagesAdded, summary.MessagesSkipped,
		summary.Errors, messages, rawFormat, rawMessage.MessageType, total,
	)
}

func TestImportAppleType7DuplicateStanzas(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	chatDBPath := createAppleType7DuplicateFixture(t)
	st := testutil.NewTestStore(t)
	summary, err := NewImporter(st, nil).Import(t.Context(), chatDBPath, ImportOptions{
		Phone:       "+15555550100",
		DisplayName: "Test Owner",
		BatchSize:   2,
	})
	require.NoError(err)
	assert.Equal(int64(5), summary.MessagesProcessed)
	assert.Equal(int64(1), summary.MessagesAdded)
	assert.Equal(int64(4), summary.MessagesSkipped)
	assert.Equal(int64(1), summary.Errors)
	count, _ := testutil.LatestImportErrors(t, st, summary.SourceID)
	assert.Equal(summary.Errors, count)

	var sourceMessageIDs []string
	rows, err := st.DB().QueryContext(t.Context(), `SELECT source_message_id FROM messages ORDER BY source_message_id`)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	for rows.Next() {
		var sourceMessageID string
		require.NoError(rows.Scan(&sourceMessageID))
		sourceMessageIDs = append(sourceMessageIDs, sourceMessageID)
	}
	require.NoError(rows.Err())
	assert.Equal([]string{"unique-type7"}, sourceMessageIDs)
	t.Logf(
		"duplicate literals type7/type7 and type0/type7 across chats; batch_size=2; summary processed=%d added=%d skipped=%d errors=%d; stored=%v",
		summary.MessagesProcessed, summary.MessagesAdded, summary.MessagesSkipped,
		summary.Errors, sourceMessageIDs,
	)
}

func TestAppleMappingFallbacks(t *testing.T) {
	assert := assert.New(t)

	assert.Empty(applePhoneForJID("999999999999999@lid", nil))
	assert.Equal("999999999999999@lid", canonicalAppleJID("999999999999999@lid", nil))
	assert.False(isImportableAppleChat("status@broadcast"))
	assert.False(isImportableAppleChat("123@newsletter"))

	longText := sql.NullString{String: strings.Repeat("x", 101), Valid: true}
	assert.Len([]rune(appleMessageSnippet(longText).String), 100)
	assert.False(appleMessageTimestamp(appleTimestampValue{}).Valid)

	var timestamp appleTimestampValue
	require.NoError(t, timestamp.Scan(time.Unix(700000000, 250000000).UTC()))
	assert.Equal(
		time.Unix(appleEpochOffset+700000000, 250000000).UTC(),
		appleMessageTimestamp(timestamp).Time,
	)
}

func TestImportApplePushNames(t *testing.T) {
	need := require.New(t)
	check := assert.New(t)

	chatDBPath := createApplePushNameFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))

	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	_, err := importer.Import(t.Context(), chatDBPath, ImportOptions{
		Phone:       "+15555550100",
		DisplayName: "Test Owner",
	})
	need.NoError(err)

	names := make(map[string]string)
	rows, err := st.DB().QueryContext(t.Context(), `
		SELECT phone_number, COALESCE(display_name, '')
		FROM participants
		WHERE phone_number IN ('+15555550103', '+15555550104')
	`)
	need.NoError(err)
	defer func() { need.NoError(rows.Close()) }()
	for rows.Next() {
		var phone, name string
		need.NoError(rows.Scan(&phone, &name))
		names[phone] = name
	}
	need.NoError(rows.Err())
	check.Equal("Push Roster Only", names["+15555550103"])
	check.Equal("Push Name Only", names["+15555550104"])
	before, after := testutil.SearchAroundFTSRebuild(t, st, "Push Roster Only", "Push Name Only")
	check.Len(before, 2, "every sender term matches after import")
	check.Equal(before, after)
	provenance := func(source store.Provenance) (count int) {
		need.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`SELECT COUNT(*) FROM participant_contact_observations WHERE original_value = 'Push Name Only' AND source = ?`,
		), source).Scan(&count))
		return count
	}
	check.Zero(provenance(store.ProvenanceVCardImport), "a push name did not come from a vCard")
	check.Equal(1, provenance(store.ProvenanceArchiveObservation))

	var messageCount int
	need.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM messages`,
	).Scan(&messageCount))
	check.Equal(5, messageCount)
	var senderPhone string
	need.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT p.phone_number
		FROM messages m
		JOIN participants p ON p.id = m.sender_id
		WHERE m.source_message_id = 'push-name-only'
	`).Scan(&senderPhone))
	check.Equal("+15555550104", senderPhone)

	t.Run("message_pushname_not_used", func(t *testing.T) {
		var badNameCount int
		require.NoError(t, st.DB().QueryRowContext(
			t.Context(),
			`SELECT COUNT(*) FROM participants WHERE display_name = 'IAA='`,
		).Scan(&badNameCount))
		assert.Zero(t, badNameCount)
	})
}

func TestImportApplePushNameFallbacks(t *testing.T) {
	check := assert.New(t)
	need := require.New(t)
	chatDBPath := createApplePushNameFallbackFixture(t)
	createAppleLIDFixture(t, filepath.Dir(chatDBPath))

	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	_, err := importer.Import(t.Context(), chatDBPath, ImportOptions{
		Phone:       "+15555550100",
		DisplayName: "Test Owner",
	})
	need.NoError(err)

	names := make(map[string]string)
	rows, err := st.DB().QueryContext(t.Context(), `
		SELECT phone_number, COALESCE(display_name, '')
		FROM participants
		WHERE phone_number IN (
			'+15555550101', '+15555550103', '+15555550105',
			'+15555550106', '+15555550107', '+15555550108'
		)
	`)
	need.NoError(err)
	defer func() { need.NoError(rows.Close()) }()
	for rows.Next() {
		var phone, name string
		need.NoError(rows.Scan(&phone, &name))
		names[phone] = name
	}
	need.NoError(rows.Err())
	check.Equal("Alice Test", names["+15555550101"])
	check.Equal("Bob Test", names["+15555550103"])
	check.Empty(names["+15555550105"])
	check.Empty(names["+15555550106"])
	check.Equal("Later Legacy", names["+15555550107"])
	check.Equal("Push Direct", names["+15555550108"])

	var unmatched int
	need.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM participants WHERE phone_number = '+15555550199'`,
	).Scan(&unmatched))
	check.Zero(unmatched)

	var unresolved int
	need.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM participants WHERE display_name = 'Ignored Unresolved LID'`,
	).Scan(&unresolved))
	check.Zero(unresolved)
}

func TestImportApplePushNameErrors(t *testing.T) {
	t.Run("absent_profile_table", func(t *testing.T) {
		chatDBPath := createAppleChatFixture(t)
		createAppleLIDFixture(t, filepath.Dir(chatDBPath))

		st := testutil.NewTestStore(t)
		_, err := NewImporter(st, nil).Import(t.Context(), chatDBPath, ImportOptions{
			Phone:       "+15555550100",
			DisplayName: "Test Owner",
		})
		assert.NoError(t, err)
	})

	t.Run("malformed_profile_table", func(t *testing.T) {
		check := assert.New(t)
		need := require.New(t)
		chatDBPath := createAppleChatFixture(t)
		db, err := sql.Open("sqlite3", chatDBPath)
		need.NoError(err)
		_, err = db.ExecContext(t.Context(), `
			CREATE TABLE ZWAPROFILEPUSHNAME (
				Z_PK INTEGER PRIMARY KEY,
				ZJID TEXT
			);
		`)
		need.NoError(err)
		need.NoError(db.Close())

		st := testutil.NewTestStore(t)
		_, err = NewImporter(st, nil).Import(t.Context(), chatDBPath, ImportOptions{
			Phone:       "+15555550100",
			DisplayName: "Test Owner",
		})
		need.Error(err)
		check.ErrorContains(err, "ZWAPROFILEPUSHNAME")
	})
}

// appleFixtureSchema is the ChatStorage.sqlite subset the Apple importer reads.
const appleFixtureSchema = `
		CREATE TABLE ZWACHATSESSION (
			Z_PK INTEGER PRIMARY KEY,
			ZCONTACTJID TEXT,
			ZPARTNERNAME TEXT,
			ZSESSIONTYPE INTEGER,
			ZLASTMESSAGEDATE TIMESTAMP
		);
		CREATE TABLE ZWAGROUPMEMBER (
			Z_PK INTEGER PRIMARY KEY,
			ZCHATSESSION INTEGER,
			ZMEMBERJID TEXT,
			ZCONTACTNAME TEXT,
			ZFIRSTNAME TEXT,
			ZISADMIN INTEGER
		);
		CREATE TABLE ZWAMESSAGE (
			Z_PK INTEGER PRIMARY KEY,
			ZCHATSESSION INTEGER,
			ZGROUPMEMBER INTEGER,
			ZSTANZAID TEXT,
			ZISFROMME INTEGER,
			ZMESSAGEDATE TIMESTAMP,
			ZTEXT TEXT,
			ZMESSAGETYPE INTEGER,
			ZFROMJID TEXT
		);
`

func createAppleChatFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ChatStorage.sqlite")
	execAppleFixture(t, path, appleFixtureSchema+`
		INSERT INTO ZWACHATSESSION VALUES
			(1, '15555550101@s.whatsapp.net', 'Alice Test', 0, 700000002),
			(2, '120363000000000000@g.us', 'Test Group', 1, 700000010),
			(3, '999999999999999@lid', 'LID Test', 0, 700000020),
			(4, 'status@broadcast', 'Status', 3, 700000030);

		INSERT INTO ZWAGROUPMEMBER VALUES
			(10, 2, '888888888888888@lid', 'Bob Test', 'Bob', 1);

		INSERT INTO ZWAMESSAGE VALUES
			(1, 1, NULL, 'direct-in', 0, 700000000.25, 'direct prototype text', 0, '15555550101@s.whatsapp.net'),
			(2, 1, NULL, 'direct-out', 1, 700000001, 'outbound prototype text', 0, ''),
			(3, 2, 10, 'group-in', 0, 700000002, 'group prototype text', 0, '120363000000000000@g.us'),
			(4, 2, 10, 'group-image', 0, 700000003, 'image caption', 1, '120363000000000000@g.us'),
			(5, 3, NULL, 'lid-in', 0, 700000004, 'lid prototype text', 0, '999999999999999@lid'),
			(6, 4, NULL, 'status-text', 0, 700000005, 'ignored status text', 0, 'status@broadcast'),
			(7, 1, NULL, 'duplicate-text', 0, 700000006, 'first duplicate', 0, '15555550101@s.whatsapp.net'),
			(8, 2, 10, 'duplicate-text', 0, 700000007, 'second duplicate', 0, '120363000000000000@g.us'),
			(9, 1, NULL, '   ', 0, 700000008, 'missing stanza', 0, '15555550101@s.whatsapp.net'),
			(10, 1, NULL, 'empty-text', 0, 700000009, '   ', 0, '15555550101@s.whatsapp.net');
	`)
	return path
}

func createAppleType7Fixture(t *testing.T) string {
	t.Helper()
	path := createAppleChatFixture(t)
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		DELETE FROM ZWAMESSAGE;
		DELETE FROM ZWAGROUPMEMBER;
		DELETE FROM ZWACHATSESSION;

		INSERT INTO ZWACHATSESSION VALUES
			(1, '15555550101@s.whatsapp.net', 'Alice Test', 0, 700000010);

		INSERT INTO ZWAMESSAGE VALUES
			(1, 1, NULL, 'type7-direct-in', 0, 700000000, 'apple type seven inbound body', 7, '15555550101@s.whatsapp.net'),
			(2, 1, NULL, 'type7-direct-out', 1, 700000001, 'apple type seven outbound body', 7, ''),
			(3, 1, NULL, 'type0-direct-in', 0, 700000002, 'apple type zero body', 0, '15555550101@s.whatsapp.net'),
			(4, 1, NULL, 'type1-image', 0, 700000003, 'image caption', 1, '15555550101@s.whatsapp.net'),
			(5, 1, NULL, 'type8-unknown', 0, 700000004, 'unknown type body', 8, '15555550101@s.whatsapp.net'),
			(6, 1, NULL, 'type7-blank', 0, 700000005, '   ', 7, '15555550101@s.whatsapp.net'),
			(7, 1, NULL, '   ', 0, 700000006, 'type seven missing stanza', 7, '15555550101@s.whatsapp.net');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	return path
}

func createAppleType7DuplicateFixture(t *testing.T) string {
	t.Helper()
	path := createAppleChatFixture(t)
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		DELETE FROM ZWAMESSAGE;
		DELETE FROM ZWAGROUPMEMBER;
		DELETE FROM ZWACHATSESSION;

		INSERT INTO ZWACHATSESSION VALUES
			(1, '15555550101@s.whatsapp.net', 'Alice Test', 0, 700000010),
			(2, '15555550102@s.whatsapp.net', 'Bob Test', 0, 700000010);

		INSERT INTO ZWAMESSAGE VALUES
			(1, 1, NULL, 'duplicate-type7', 0, 700000000, 'first type seven duplicate', 7, '15555550101@s.whatsapp.net'),
			(2, 2, NULL, 'duplicate-type7', 0, 700000001, 'second type seven duplicate', 7, '15555550102@s.whatsapp.net'),
			(3, 1, NULL, 'duplicate-mixed', 0, 700000002, 'type zero duplicate', 0, '15555550101@s.whatsapp.net'),
			(4, 2, NULL, 'duplicate-mixed', 0, 700000003, 'type seven duplicate', 7, '15555550102@s.whatsapp.net'),
			(5, 1, NULL, 'unique-type7', 0, 700000004, 'unique type seven body', 7, '15555550101@s.whatsapp.net');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	return path
}

func createAppleLIDFixture(t *testing.T, dir string) {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "LID.sqlite"))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE ZWAZACCOUNT (
			ZIDENTIFIER TEXT,
			ZPHONENUMBER TEXT
		);
		INSERT INTO ZWAZACCOUNT VALUES
			('999999999999999@lid', '15555550102'),
			('888888888888888@lid', '15555550103');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
}

func createApplePushNameFixture(t *testing.T) string {
	t.Helper()
	path := createAppleChatFixture(t)
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		ALTER TABLE ZWAMESSAGE ADD COLUMN ZPUSHNAME TEXT;
		UPDATE ZWAGROUPMEMBER
		SET ZCONTACTNAME = '', ZFIRSTNAME = ''
		WHERE Z_PK = 10;
		INSERT INTO ZWAGROUPMEMBER
			(Z_PK, ZCHATSESSION, ZMEMBERJID, ZCONTACTNAME, ZFIRSTNAME, ZISADMIN)
		VALUES (11, NULL, '15555550104@s.whatsapp.net', '', '', 0);
		INSERT INTO ZWAMESSAGE
			(Z_PK, ZCHATSESSION, ZGROUPMEMBER, ZSTANZAID, ZISFROMME,
			 ZMESSAGEDATE, ZTEXT, ZMESSAGETYPE, ZFROMJID, ZPUSHNAME)
		VALUES
			(11, 2, 11, 'push-name-only', 0, 700000011,
			 'sender profile text', 0, '120363000000000000@g.us', 'IAA=');
		CREATE TABLE ZWAPROFILEPUSHNAME (
			Z_PK INTEGER PRIMARY KEY,
			Z_ENT INTEGER,
			Z_OPT INTEGER,
			ZJID TEXT,
			ZPUSHNAME TEXT
		);
		INSERT INTO ZWAPROFILEPUSHNAME (Z_PK, Z_ENT, Z_OPT, ZJID, ZPUSHNAME)
		VALUES
			(1, 1, 1, '888888888888888@lid', 'Push Roster Only'),
			(2, 1, 1, '15555550104@s.whatsapp.net', 'Push Name Only'),
			(3, 1, 1, '888888888888888@lid', 'Later Roster Name');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	return path
}

func createApplePushNameFallbackFixture(t *testing.T) string {
	t.Helper()
	path := createAppleChatFixture(t)
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO ZWACHATSESSION
			(Z_PK, ZCONTACTJID, ZPARTNERNAME, ZSESSIONTYPE, ZLASTMESSAGEDATE)
		VALUES
			(5, '120363000000000001@g.us', 'Future Group', 1, 700000100),
			(6, '15555550107@s.whatsapp.net', 'Later Legacy', 0, 700000050),
			(7, '15555550108@s.whatsapp.net', '', 0, 700000040);
		INSERT INTO ZWAGROUPMEMBER
			(Z_PK, ZCHATSESSION, ZMEMBERJID, ZCONTACTNAME, ZFIRSTNAME, ZISADMIN)
		VALUES
			(11, 2, '15555550105@s.whatsapp.net', '', '', 0),
			(12, 2, '15555550106@s.whatsapp.net', '', '', 0),
			(13, 5, '15555550107@s.whatsapp.net', '', '', 0),
			(14, 2, '777777777777777@lid', '', '', 0);
		CREATE TABLE ZWAPROFILEPUSHNAME (
			Z_PK INTEGER PRIMARY KEY,
			Z_ENT INTEGER,
			Z_OPT INTEGER,
			ZJID TEXT,
			ZPUSHNAME TEXT
		);
		INSERT INTO ZWAPROFILEPUSHNAME (Z_PK, Z_ENT, Z_OPT, ZJID, ZPUSHNAME)
		VALUES
			(1, 1, 1, '888888888888888@lid', 'Profile Bob'),
			(2, 1, 1, '15555550105@s.whatsapp.net', '   '),
			(3, 1, 1, '15555550106@s.whatsapp.net', ''),
			(4, 1, 1, '15555550107@s.whatsapp.net', 'Push Early'),
			(5, 1, 1, '15555550101@s.whatsapp.net', 'Ignored Direct'),
			(6, 1, 1, '15555550199@s.whatsapp.net', 'Unmatched'),
			(7, 1, 1, '15555550108@s.whatsapp.net', 'Push Direct'),
			(8, 1, 1, '777777777777777@lid', 'Ignored Unresolved LID');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	return path
}

func assertStoreCount(t *testing.T, db *sql.DB, table string, want int) {
	t.Helper()
	var got int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&got))
	assert.Equal(t, want, got, table)
}

func TestImportAppleSkippedChatWarningsRecorded(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	path := createAppleType7DuplicateFixture(t)
	execAppleFixture(t, path, appleMarkerSchema+`INSERT INTO Z_METADATA VALUES (1, 'store-uuid-a', NULL);`)
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	opts := ImportOptions{Phone: "+15555550100", BatchSize: 2}
	summary, err := importer.Import(t.Context(), path, opts)
	require.NoError(err)
	require.Positive(summary.MessagesProcessed)
	summary, err = importer.Import(t.Context(), path, opts)
	require.NoError(err)
	assert.Zero(summary.MessagesProcessed)
	assert.Equal(int64(1), summary.Errors)
	run, err := st.GetLatestSync(summary.SourceID)
	require.NoError(err)
	assert.Equal(int64(1), run.ErrorsCount)
}

func TestAppleNamesRetainExactSourceProvenanceAfterColdBeeperSighting(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	path := createAppleMarkerFixture(t)
	createAppleLIDFixture(t, filepath.Dir(path))
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	summary, err := imp.Import(t.Context(), path, appleTestOptions())
	requirements.NoError(err)
	var participantID int64
	var nativeName string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id, display_name FROM participants WHERE phone_number='+15555550101'`).Scan(&participantID, &nativeName))
	beeper, err := st.GetOrCreateSource("beeper", "synthetic-account")
	requirements.NoError(err)
	room, err := st.EnsureConversationWithType(beeper.ID, "cold", "direct_chat", "")
	requirements.NoError(err)
	requirements.NoError(st.SetConversationPolicyOverride(t.Context(), beeper.ID, "cold", "cold"))
	_, err = st.UpsertMessage(&store.Message{SourceID: beeper.ID, ConversationID: room, SourceMessageID: "cold-sighting", MessageType: "beeper", SenderID: sql.NullInt64{Int64: participantID, Valid: true}})
	requirements.NoError(err)
	check := func() {
		var count int
		requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM participants p WHERE p.id=? AND `+store.FullParticipantNameWhere("p.id", "?")), participantID, nativeName, nativeName).Scan(&count))
		assertions.Equal(1, count, "native Apple name remains independently eligible")
		requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM participant_contact_observations WHERE participant_id=? AND source_id=? AND address_kind='display_name' AND normalized_value=? AND source='archive_observation'`), participantID, summary.SourceID, nativeName).Scan(&count))
		assertions.Equal(1, count, "exact name is qualified by its native source")
	}
	check()
	// Simulate a pre-provenance import with old markers. Reimport must restore
	// source evidence even when no messages have changed.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM participant_contact_observations WHERE source_id=?`), summary.SourceID)
	requirements.NoError(err)
	var cursor string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sync_cursor FROM sources WHERE id=?`), summary.SourceID).Scan(&cursor))
	var state appleChatMarkerState
	require.NoError(t, json.Unmarshal([]byte(cursor), &state))
	state.Version = 2 // the last marker layout released before names carried their source
	legacyCursor, err := json.Marshal(state)
	requirements.NoError(err)
	cursor = string(legacyCursor)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET sync_cursor=? WHERE id=?`), cursor, summary.SourceID)
	requirements.NoError(err)
	_, err = imp.Import(t.Context(), path, appleTestOptions())
	require.NoError(t, err)
	check()
}

func TestAppleReimportUnderReleasedMarkersRestoresProfileOnlySenderName(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	path := createApplePushNameFixture(t)
	execAppleFixture(t, path, appleMarkerSchema+`INSERT INTO Z_METADATA VALUES (1, 'store-uuid-a', NULL);`)
	createAppleLIDFixture(t, filepath.Dir(path))
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	summary, err := imp.Import(t.Context(), path, appleTestOptions())
	require.NoError(err)
	nameEvidence := func() int {
		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*)
			FROM participant_contact_observations o JOIN participants p ON p.id = o.participant_id
			WHERE p.phone_number = '+15555550104' AND o.source_id = ? AND o.address_kind = 'display_name'
			AND o.normalized_value = 'Push Name Only'`), summary.SourceID).Scan(&count))
		return count
	}
	require.Equal(1, nameEvidence(), "the sender's name comes only from their WhatsApp profile")

	// An archive imported by a release that kept no name provenance has
	// version 2 markers and no name evidence. The upgrade backfill reads only
	// archived payloads, which never held profile names.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM participant_contact_observations WHERE source_id = ?`), summary.SourceID)
	require.NoError(err)
	var cursor string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sync_cursor FROM sources WHERE id = ?`), summary.SourceID).Scan(&cursor))
	var state appleChatMarkerState
	require.NoError(json.Unmarshal([]byte(cursor), &state))
	state.Version = 2
	released, err := json.Marshal(state)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET sync_cursor = ? WHERE id = ?`), string(released), summary.SourceID)
	require.NoError(err)

	again, err := imp.Import(t.Context(), path, appleTestOptions())
	require.NoError(err)
	assert.Zero(again.MessagesAdded)
	assert.Equal(1, nameEvidence())
}
