package whatsapp

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportDirectChatLidSender(t *testing.T) {
	path := createGroupParticipantsImportFixture(t, func(db *sql.DB) {
		_, err := db.ExecContext(t.Context(), `
			CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
			INSERT INTO jid VALUES
				(6, '987654321012345', 'lid', '987654321012345@lid'),
				(7, '987654321012346', 'lid', '987654321012346@lid');
			INSERT INTO jid_map VALUES (6, 4);
			CREATE TABLE group_participants (gjid TEXT, jid TEXT, admin INTEGER);
			INSERT INTO group_participants VALUES
				('120255501234567-987654321@g.us', '987654321012345@lid', 1),
				('120255501234567-987654321@g.us', '987654321012346@lid', 0);
			INSERT INTO chat VALUES (30, 6, 0, NULL, 3000), (40, 7, 0, NULL, 4000);
			INSERT INTO message VALUES
				(300, 30, 0, 'explicit', 6, 1700000002000, 0, 'first', 0, 0),
				(301, 30, 0, 'implicit', NULL, 1700000003000, 0, 'second', 0, 0),
				(400, 40, 0, 'unmapped', NULL, 1700000004000, 0, 'third', 0, 0),
				(401, 40, 0, 'phone', 3, 1700000005000, 0, 'fourth', 0, 0);
		`)
		require.NoError(t, err)
	})
	st := testutil.NewTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+12025550123"
	summary, err := NewImporter(st, nil).Import(t.Context(), path, opts)
	require.NoError(t, err)
	require.Zero(t, summary.Errors)

	for key, want := range map[string]string{"explicit": "+12025550125", "implicit": "+12025550125", "unmapped": ""} {
		var phone sql.NullString
		err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT p.phone_number FROM messages m LEFT JOIN participants p ON p.id = m.sender_id
			WHERE m.source_id = ? AND m.source_message_id = ?`), summary.SourceID, key).Scan(&phone)
		require.NoError(t, err)
		assert.Equal(t, want, phone.String, key)
	}
	var invented int
	err = st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participants WHERE phone_number IN ('+987654321012345', '+987654321012346')`).Scan(&invented)
	require.NoError(t, err)
	assert.Zero(t, invented)

	var admins int
	err = st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM conversation_participants cp JOIN participants p ON p.id = cp.participant_id
		WHERE cp.role = 'admin' AND p.phone_number = '+12025550125'`).Scan(&admins)
	require.NoError(t, err)
	assert.Equal(t, 1, admins)

	if st.FTS5Available() && !st.IsPostgreSQL() {
		var hits int
		err = st.DB().QueryRowContext(t.Context(), `
			SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'from_addr:12025550125'`).Scan(&hits)
		require.NoError(t, err)
		assert.Equal(t, 2, hits)
	}

	assertMember := func(key, phone string) {
		t.Helper()
		var members int
		err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COUNT(*) FROM conversation_participants cp
			JOIN participants p ON p.id = cp.participant_id
			JOIN messages m ON m.conversation_id = cp.conversation_id
			WHERE m.source_message_id = ? AND p.phone_number = ?`), key, phone).Scan(&members)
		require.NoError(t, err)
		assert.Equal(t, 1, members, key)
	}
	assertMember("phone", "+12025550124")
	assertMember("implicit", "+12025550125")

	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM jid_map`)
	require.NoError(t, db.Close())
	require.NoError(t, err)
	summary, err = NewImporter(st, nil).Import(t.Context(), path, opts)
	require.NoError(t, err)
	require.Zero(t, summary.Errors)
	assertMember("implicit", "+12025550125")
}

func whatsappMessageTier(t *testing.T, st *store.Store, sourceID int64, sourceMsgID string) (string, string) {
	t.Helper()
	var convKey, tier string
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT c.source_conversation_id, COALESCE(p.effective_tier, 'full')
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		LEFT JOIN conversation_policy p ON p.conversation_id = m.conversation_id
		WHERE m.source_id = ? AND m.source_message_id = ?`), sourceID, sourceMsgID).Scan(&convKey, &tier)
	require.NoError(t, err)
	return convKey, tier
}

func TestImportDirectChatPhoneToLidKeepsColdPolicy(t *testing.T) {
	const (
		phoneJID = "12025550125@s.whatsapp.net"
		lidJID   = "987654321012345@lid"
	)
	for _, tc := range []struct {
		name             string
		savedOverride    bool
		withJidMap       bool
		includeOldMsg    bool
		wantConvKey      string
		wantConvCount    int
		wantMessagesMove bool
	}{
		{
			name:          "mapped lid with old and new messages reuses saved cold conversation",
			savedOverride: true,
			withJidMap:    true,
			includeOldMsg: true,
			wantConvKey:   phoneJID,
			wantConvCount: 1,
		},
		{
			name:          "mapped lid with old and new messages reuses configured cold conversation",
			savedOverride: false,
			withJidMap:    true,
			includeOldMsg: true,
			wantConvKey:   phoneJID,
			wantConvCount: 1,
		},
		{
			name:          "mapped lid with only new message still lands in existing cold conversation",
			savedOverride: true,
			withJidMap:    true,
			includeOldMsg: false,
			wantConvKey:   phoneJID,
			wantConvCount: 1,
		},
		{
			name:             "unmapped lid carries saved cold override when moving messages",
			savedOverride:    true,
			withJidMap:       false,
			includeOldMsg:    true,
			wantConvKey:      lidJID,
			wantConvCount:    2,
			wantMessagesMove: true,
		},
		{
			name:             "unmapped lid carries configured cold override when moving messages",
			savedOverride:    false,
			withJidMap:       false,
			includeOldMsg:    true,
			wantConvKey:      lidJID,
			wantConvCount:    2,
			wantMessagesMove: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			opts := DefaultOptions()
			opts.Phone = "+12025550123"

			backup1 := filepath.Join(t.TempDir(), "msgstore-1.db")
			db1, err := sql.Open("sqlite3", backup1)
			require.NoError(t, err)
			_, err = db1.ExecContext(t.Context(), `
				CREATE TABLE jid (_id INTEGER PRIMARY KEY, user TEXT, server TEXT, raw_string TEXT);
				CREATE TABLE chat (_id INTEGER PRIMARY KEY, jid_row_id INTEGER UNIQUE, hidden INTEGER, subject TEXT, sort_timestamp INTEGER);
				CREATE TABLE message (_id INTEGER PRIMARY KEY, chat_row_id INTEGER, from_me INTEGER, key_id TEXT, sender_jid_row_id INTEGER, timestamp INTEGER, message_type INTEGER, text_data TEXT, status INTEGER, starred INTEGER);
				CREATE TABLE message_media (message_row_id INTEGER PRIMARY KEY, mime_type TEXT, media_caption TEXT, file_size INTEGER, file_path TEXT, width INTEGER, height INTEGER, media_duration INTEGER);
				INSERT INTO jid VALUES (4, '12025550125', 's.whatsapp.net', '12025550125@s.whatsapp.net');
				INSERT INTO chat VALUES (10, 4, 0, NULL, 1000);
				INSERT INTO message VALUES (100, 10, 0, 'msg-old', 4, 1700000001000, 0, 'first private message', 0, 0);
			`)
			require.NoError(t, err)
			require.NoError(t, db1.Close())

			summary, err := NewImporter(st, nil).Import(t.Context(), backup1, opts)
			require.NoError(t, err)
			require.Zero(t, summary.Errors)

			settings := conversationpolicy.DefaultSettings()
			if tc.savedOverride {
				require.NoError(t, st.SetConversationPolicyOverride(t.Context(), summary.SourceID, phoneJID, conversationpolicy.Cold))
			} else {
				settings.Overrides = []conversationpolicy.Override{{
					SourceType:       "whatsapp",
					SourceIdentifier: opts.Phone,
					ConversationID:   phoneJID,
					Tier:             conversationpolicy.Cold,
				}}
				_, err = st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
				require.NoError(t, err)
			}
			convKey, tier := whatsappMessageTier(t, st, summary.SourceID, "msg-old")
			require.Equal(t, phoneJID, convKey)
			require.Equal(t, "cold", tier)

			backup2 := filepath.Join(t.TempDir(), "msgstore-2.db")
			db2, err := sql.Open("sqlite3", backup2)
			require.NoError(t, err)
			_, err = db2.ExecContext(t.Context(), `
				CREATE TABLE jid (_id INTEGER PRIMARY KEY, user TEXT, server TEXT, raw_string TEXT);
				CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
				CREATE TABLE chat (_id INTEGER PRIMARY KEY, jid_row_id INTEGER UNIQUE, hidden INTEGER, subject TEXT, sort_timestamp INTEGER);
				CREATE TABLE message (_id INTEGER PRIMARY KEY, chat_row_id INTEGER, from_me INTEGER, key_id TEXT, sender_jid_row_id INTEGER, timestamp INTEGER, message_type INTEGER, text_data TEXT, status INTEGER, starred INTEGER);
				CREATE TABLE message_media (message_row_id INTEGER PRIMARY KEY, mime_type TEXT, media_caption TEXT, file_size INTEGER, file_path TEXT, width INTEGER, height INTEGER, media_duration INTEGER);
				INSERT INTO jid VALUES
					(4, '12025550125', 's.whatsapp.net', '12025550125@s.whatsapp.net'),
					(6, '987654321012345', 'lid', '987654321012345@lid');
				INSERT INTO chat VALUES (30, 6, 0, NULL, 2000);
			`)
			require.NoError(t, err)
			if tc.withJidMap {
				_, err = db2.ExecContext(t.Context(), `INSERT INTO jid_map VALUES (6, 4)`)
				require.NoError(t, err)
			}
			if tc.includeOldMsg {
				_, err = db2.ExecContext(t.Context(), `INSERT INTO message VALUES (100, 30, 0, 'msg-old', 6, 1700000001000, 0, 'first private message', 0, 0)`)
				require.NoError(t, err)
			}
			_, err = db2.ExecContext(t.Context(), `INSERT INTO message VALUES (101, 30, 0, 'msg-new', 6, 1700000002000, 0, 'second private message', 0, 0)`)
			require.NoError(t, err)
			require.NoError(t, db2.Close())

			summary2, err := NewImporter(st, nil).Import(t.Context(), backup2, opts)
			require.NoError(t, err)
			require.Zero(t, summary2.Errors)

			var convCount int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM conversations WHERE source_id = ?`), summary.SourceID).Scan(&convCount))
			assert.Equal(t, tc.wantConvCount, convCount)

			gotOldConv, gotOldTier := whatsappMessageTier(t, st, summary.SourceID, "msg-old")
			gotNewConv, gotNewTier := whatsappMessageTier(t, st, summary.SourceID, "msg-new")
			assert.Equal(t, "cold", gotOldTier)
			assert.Equal(t, "cold", gotNewTier)
			assert.Equal(t, tc.wantConvKey, gotNewConv)
			if tc.includeOldMsg {
				assert.Equal(t, tc.wantConvKey, gotOldConv)
			} else {
				assert.Equal(t, phoneJID, gotOldConv)
			}

			_, err = st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
			require.NoError(t, err)
			_, gotOldTierAfter := whatsappMessageTier(t, st, summary.SourceID, "msg-old")
			_, gotNewTierAfter := whatsappMessageTier(t, st, summary.SourceID, "msg-new")
			assert.Equal(t, "cold", gotOldTierAfter, "policy refresh keeps old message cold")
			assert.Equal(t, "cold", gotNewTierAfter, "policy refresh keeps new message cold")
		})
	}
}

func TestImportMappedLidKeepsColdPolicyForNewMessagesOnly(t *testing.T) {
	const lidJID, phoneJID = "987654321012345@lid", "12025550125@s.whatsapp.net"
	const tables = `
		CREATE TABLE jid (_id INTEGER PRIMARY KEY, user TEXT, server TEXT, raw_string TEXT);
		CREATE TABLE chat (_id INTEGER PRIMARY KEY, jid_row_id INTEGER UNIQUE, hidden INTEGER, subject TEXT, sort_timestamp INTEGER);
		CREATE TABLE message (_id INTEGER PRIMARY KEY, chat_row_id INTEGER, from_me INTEGER, key_id TEXT, sender_jid_row_id INTEGER, timestamp INTEGER, message_type INTEGER, text_data TEXT, status INTEGER, starred INTEGER);
		CREATE TABLE message_media (message_row_id INTEGER PRIMARY KEY, mime_type TEXT, media_caption TEXT, file_size INTEGER, file_path TEXT, width INTEGER, height INTEGER, media_duration INTEGER);
		INSERT INTO jid VALUES (4, '12025550125', 's.whatsapp.net', '12025550125@s.whatsapp.net'), (6, '987654321012345', 'lid', '987654321012345@lid');
		INSERT INTO chat VALUES (30, 6, 0, NULL, 2000);`
	st := testutil.NewTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+12025550123"
	importBackup := func(rows string) int64 {
		path := filepath.Join(t.TempDir(), "msgstore.db")
		db, err := sql.Open("sqlite3", path)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), tables+rows)
		require.NoError(t, err)
		require.NoError(t, db.Close())
		summary, err := NewImporter(st, nil).Import(t.Context(), path, opts)
		require.NoError(t, err)
		require.Zero(t, summary.Errors)
		return summary.SourceID
	}
	source := importBackup(`INSERT INTO message VALUES (100, 30, 0, 'msg-old', 6, 1700000001000, 0, 'first private message', 0, 0);`)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), source, lidJID, conversationpolicy.Cold))

	importBackup(`
		CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
		INSERT INTO jid_map VALUES (6, 4);
		INSERT INTO chat VALUES (10, 4, 0, NULL, 1000);
		INSERT INTO message VALUES (101, 30, 0, 'msg-new', 6, 1700000002000, 0, 'second private message', 0, 0);`)

	conv, tier := whatsappMessageTier(t, st, source, "msg-new")
	assert.Equal(t, phoneJID, conv)
	assert.Equal(t, "cold", tier)
}

func TestImportAppleLidToPhoneKeepsColdPolicy(t *testing.T) {
	t.Run("all messages", func(t *testing.T) { testImportAppleLidToPhoneKeepsColdPolicy(t, false) })
	t.Run("new messages only", func(t *testing.T) { testImportAppleLidToPhoneKeepsColdPolicy(t, true) })
}

func testImportAppleLidToPhoneKeepsColdPolicy(t *testing.T, onlyNew bool) {
	t.Helper()
	chatPath := filepath.Join(t.TempDir(), "ChatStorage.sqlite")
	execAppleFixture(t, chatPath, appleFixtureSchema+`
		INSERT INTO ZWACHATSESSION VALUES
			(3, '999999999999999@lid', 'LID Test', 0, 700000020);
		INSERT INTO ZWAMESSAGE VALUES
			(5, 3, NULL, 'lid-in', 0, 700000004, 'lid prototype text', 0, '999999999999999@lid');
	`)
	st := testutil.NewTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"

	// First import has no LID.sqlite, so the LID chat is archived under its @lid ID.
	summary, err := NewImporter(st, nil).Import(t.Context(), chatPath, opts)
	require.NoError(t, err)
	require.Zero(t, summary.Errors)

	const lidJID = "999999999999999@lid"
	const phoneJID = "15555550102@s.whatsapp.net"
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), summary.SourceID, lidJID, conversationpolicy.Cold))
	convKey, tier := whatsappMessageTier(t, st, summary.SourceID, "lid-in")
	require.Equal(t, lidJID, convKey)
	require.Equal(t, "cold", tier)

	// Adding LID.sqlite resolves the chat to the phone JID and adds a new message.
	createAppleLIDFixture(t, filepath.Dir(chatPath))
	db, err := sql.Open("sqlite3", chatPath)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO ZWAMESSAGE VALUES
			(11, 3, NULL, 'lid-in-new', 0, 700000025, 'second lid text', 0, '999999999999999@lid');
		UPDATE ZWACHATSESSION SET ZLASTMESSAGEDATE = 700000025 WHERE Z_PK = 3;
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	if onlyNew {
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`UPDATE messages SET source_message_id = 'gone' WHERE source_message_id = ? RETURNING 1`), "lid-in").Scan(new(int)))
		opts.After = time.Unix(700000024+978307200, 0)
	}
	summary2, err := NewImporter(st, nil).Import(t.Context(), chatPath, opts)
	require.NoError(t, err)
	require.Zero(t, summary2.Errors)

	newConv, newTier := whatsappMessageTier(t, st, summary.SourceID, "lid-in-new")
	assert.Equal(t, phoneJID, newConv)
	assert.Equal(t, "cold", newTier)
	if onlyNew {
		return
	}
	oldConv, oldTier := whatsappMessageTier(t, st, summary.SourceID, "lid-in")
	assert.Equal(t, phoneJID, oldConv)
	assert.Equal(t, "cold", oldTier)
}

func TestImportPhoneFirstWithLimitKeepsMappedLidColdPolicy(t *testing.T) {
	const lidJID, phoneJID = "987654321012345@lid", "12025550125@s.whatsapp.net"
	const tables = `
		CREATE TABLE jid (_id INTEGER PRIMARY KEY, user TEXT, server TEXT, raw_string TEXT);
		CREATE TABLE chat (_id INTEGER PRIMARY KEY, jid_row_id INTEGER UNIQUE, hidden INTEGER, subject TEXT, sort_timestamp INTEGER);
		CREATE TABLE message (_id INTEGER PRIMARY KEY, chat_row_id INTEGER, from_me INTEGER, key_id TEXT, sender_jid_row_id INTEGER, timestamp INTEGER, message_type INTEGER, text_data TEXT, status INTEGER, starred INTEGER);
		CREATE TABLE message_media (message_row_id INTEGER PRIMARY KEY, mime_type TEXT, media_caption TEXT, file_size INTEGER, file_path TEXT, width INTEGER, height INTEGER, media_duration INTEGER);
		INSERT INTO jid VALUES (4, '12025550125', 's.whatsapp.net', '12025550125@s.whatsapp.net'), (6, '987654321012345', 'lid', '987654321012345@lid');
		INSERT INTO chat VALUES (30, 6, 0, NULL, 1000);`

	for _, tc := range []struct {
		name     string
		dstFull  bool
		wantTier string
	}{
		{"inherits cold when phone sorts first and hits limit", false, "cold"},
		{"preserves explicit full on phone chat", true, "full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			opts := DefaultOptions()
			opts.Phone = "+12025550123"
			importBackup := func(rows string, limit int) int64 {
				path := filepath.Join(t.TempDir(), "msgstore.db")
				db, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				_, err = db.ExecContext(t.Context(), tables+rows)
				require.NoError(t, err)
				require.NoError(t, db.Close())
				runOpts := opts
				runOpts.Limit = limit
				summary, err := NewImporter(st, nil).Import(t.Context(), path, runOpts)
				require.NoError(t, err)
				require.Zero(t, summary.Errors)
				return summary.SourceID
			}

			source := importBackup(`INSERT INTO message VALUES (100, 30, 0, 'msg-old', 6, 1700000001000, 0, 'first private message', 0, 0);`, 0)
			require.NoError(t, st.SetConversationPolicyOverride(t.Context(), source, lidJID, conversationpolicy.Cold))
			if tc.dstFull {
				_, err := st.EnsureConversationWithTypeContext(t.Context(), source, phoneJID, "direct_chat", "")
				require.NoError(t, err)
				require.NoError(t, st.SetConversationPolicyOverride(t.Context(), source, phoneJID, conversationpolicy.Full))
			}

			// Phone chat (10) sorts ahead of the mapped @lid chat (30) and Limit=1 stops before chat 30 is visited.
			importBackup(`
				CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
				INSERT INTO jid_map VALUES (6, 4);
				INSERT INTO chat VALUES (10, 4, 0, NULL, 5000);
				INSERT INTO message VALUES (101, 10, 0, 'msg-phone-new', 4, 1700000003000, 0, 'new phone message', 0, 0);
				INSERT INTO message VALUES (102, 30, 0, 'msg-lid-new', 6, 1700000002000, 0, 'unreached lid message', 0, 0);`, 1)

			conv, tier := whatsappMessageTier(t, st, source, "msg-phone-new")
			assert.Equal(t, phoneJID, conv)
			assert.Equal(t, tc.wantTier, tier)
		})
	}
}

func TestImportApplePhoneFirstWithLimitKeepsMappedLidColdPolicy(t *testing.T) {
	const lidJID, phoneJID = "999999999999999@lid", "15555550102@s.whatsapp.net"
	for _, tc := range []struct {
		name     string
		dstFull  bool
		wantTier string
	}{
		{"inherits cold when phone sorts first and hits limit", false, "cold"},
		{"preserves explicit full on phone chat", true, "full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chatPath := filepath.Join(t.TempDir(), "ChatStorage.sqlite")
			execAppleFixture(t, chatPath, appleFixtureSchema+`
				INSERT INTO ZWACHATSESSION VALUES
					(3, '999999999999999@lid', 'LID Test', 0, 700000020);
				INSERT INTO ZWAMESSAGE VALUES
					(5, 3, NULL, 'lid-in', 0, 700000004, 'lid prototype text', 0, '999999999999999@lid');
			`)
			st := testutil.NewTestStore(t)
			opts := DefaultOptions()
			opts.Phone = "+15555550100"

			summary, err := NewImporter(st, nil).Import(t.Context(), chatPath, opts)
			require.NoError(t, err)
			require.Zero(t, summary.Errors)
			require.NoError(t, st.SetConversationPolicyOverride(t.Context(), summary.SourceID, lidJID, conversationpolicy.Cold))
			if tc.dstFull {
				_, err := st.EnsureConversationWithTypeContext(t.Context(), summary.SourceID, phoneJID, "direct_chat", "")
				require.NoError(t, err)
				require.NoError(t, st.SetConversationPolicyOverride(t.Context(), summary.SourceID, phoneJID, conversationpolicy.Full))
			}

			// Add LID.sqlite and a phone chat session that sorts ahead of the @lid chat session.
			createAppleLIDFixture(t, filepath.Dir(chatPath))
			db, err := sql.Open("sqlite3", chatPath)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `
				INSERT INTO ZWACHATSESSION VALUES
					(1, '15555550102@s.whatsapp.net', 'Phone Test', 0, 700000050);
				INSERT INTO ZWAMESSAGE VALUES
					(12, 1, NULL, 'phone-in-new', 0, 700000050, 'new phone text', 0, '15555550102@s.whatsapp.net'),
					(13, 3, NULL, 'lid-in-new', 0, 700000025, 'unreached lid text', 0, '999999999999999@lid');
			`)
			require.NoError(t, err)
			require.NoError(t, db.Close())

			opts.Limit = 1
			summary2, err := NewImporter(st, nil).Import(t.Context(), chatPath, opts)
			require.NoError(t, err)
			require.Zero(t, summary2.Errors)

			conv, tier := whatsappMessageTier(t, st, summary.SourceID, "phone-in-new")
			assert.Equal(t, phoneJID, conv)
			assert.Equal(t, tc.wantTier, tier)
		})
	}
}

// Without jid_map nothing links the chat IDs except the archived messages, and
// the limit stops the import before it reaches one.
func TestImportUnmappedLidWithLimitKeepsColdPolicy(t *testing.T) {
	const lidJID, phoneJID = "987654321012345@lid", "12025550125@s.whatsapp.net"
	const oldRow = `(%d, %d, 1, 'msg-old', NULL, 1700000001000, 0, 'archived message', 0, 0)`
	for _, tc := range []struct {
		name, firstRows, rows, wantTier string
		dstFull, noLimit, configured    bool
	}{
		{name: "archived under an adjusted ID", wantTier: "cold", firstRows: `
			INSERT INTO jid VALUES (8, '12025550126', 's.whatsapp.net', '12025550126@s.whatsapp.net');
			INSERT INTO chat VALUES (20, 8, 0, NULL, 9000);
			INSERT INTO message VALUES (90, 20, 1, 'msg-old', NULL, 1600000000000, 0, 'same ID', 0, 0);`, rows: `
			INSERT INTO chat VALUES (30, 6, 0, NULL, 2000);
			INSERT INTO message VALUES (100, 30, 0, 'msg-new', 6, 1700000002000, 0, 'new message', 0, 0), ` + fmt.Sprintf(oldRow, 101, 30)},
		{name: "renamed chat", wantTier: "cold", rows: `
			INSERT INTO chat VALUES (30, 6, 0, NULL, 2000);
			INSERT INTO message VALUES (100, 30, 0, 'msg-new', 6, 1700000002000, 0, 'new message', 0, 0), ` + fmt.Sprintf(oldRow, 101, 30)},
		{name: "renamed chat set to full", dstFull: true, wantTier: "full", rows: `
			INSERT INTO chat VALUES (30, 6, 0, NULL, 2000);
			INSERT INTO message VALUES (100, 30, 0, 'msg-new', 6, 1700000002000, 0, 'new message', 0, 0), ` + fmt.Sprintf(oldRow, 101, 30)},
		{name: "message also in the cold chat", wantTier: "full", rows: `
			INSERT INTO chat VALUES (10, 4, 0, NULL, 1000), (30, 6, 0, NULL, 2000);
			INSERT INTO message VALUES (100, 30, 0, 'msg-new', 6, 1700000002000, 0, 'new message', 0, 0), ` +
			fmt.Sprintf(oldRow, 101, 30) + `, ` + fmt.Sprintf(oldRow, 102, 10)},
		{name: "message also in the cold chat, without a limit", noLimit: true, wantTier: "full", rows: `
			INSERT INTO chat VALUES (10, 4, 0, NULL, 1000), (30, 6, 0, NULL, 2000);
			INSERT INTO message VALUES (100, 30, 0, 'msg-new', 6, 1700000002000, 0, 'new message', 0, 0), ` +
			fmt.Sprintf(oldRow, 101, 30) + `, ` + fmt.Sprintf(oldRow, 102, 10)},
		{name: "adjusted ID also in the cold chat, without a limit", noLimit: true, wantTier: "full", firstRows: `
			INSERT INTO jid VALUES (8, '12025550126', 's.whatsapp.net', '12025550126@s.whatsapp.net');
			INSERT INTO chat VALUES (20, 8, 0, NULL, 9000);
			INSERT INTO message VALUES (90, 20, 1, 'msg-old', NULL, 1600000000000, 0, 'same ID', 0, 0);`, rows: `
			INSERT INTO chat VALUES (10, 4, 0, NULL, 1000), (30, 6, 0, NULL, 2000);
			INSERT INTO message VALUES (100, 30, 0, 'msg-new', 6, 1700000002000, 0, 'new message', 0, 0), ` +
			fmt.Sprintf(oldRow, 101, 30) + `, ` + fmt.Sprintf(oldRow, 102, 10)},
		{name: "message also in a chat that the configuration makes cold", configured: true, wantTier: "full", firstRows: `
			INSERT INTO chat VALUES (30, 6, 0, NULL, 500);
			INSERT INTO message VALUES (98, 30, 0, 'msg-new', 6, 1700000002000, 0, 'new message', 0, 0), ` + fmt.Sprintf(oldRow, 99, 30) + `;`},
		{name: "renamed chat and a system message elsewhere", wantTier: "cold", rows: `
			INSERT INTO jid VALUES (8, '12025550126', 's.whatsapp.net', '12025550126@s.whatsapp.net');
			INSERT INTO chat VALUES (20, 8, 0, NULL, 1000), (30, 6, 0, NULL, 2000);
			INSERT INTO message VALUES (100, 30, 0, 'msg-new', 6, 1700000002000, 0, 'new message', 0, 0),
				(102, 20, 1, 'msg-old', NULL, 1700000001000, 7, NULL, 0, 0), ` + fmt.Sprintf(oldRow, 101, 30)},
		{name: "system message with the ID", wantTier: "full", rows: `
			INSERT INTO chat VALUES (30, 6, 0, NULL, 2000);
			INSERT INTO message VALUES (100, 30, 0, 'msg-new', 6, 1700000002000, 0, 'new message', 0, 0),
				(101, 30, 1, 'msg-old', NULL, 1700000001000, 7, NULL, 0, 0)`},
		{name: "ID of another message", wantTier: "full", rows: `
			INSERT INTO chat VALUES (30, 6, 0, NULL, 2000);
			INSERT INTO message VALUES (100, 30, 0, 'msg-new', 6, 1700000002000, 0, 'new message', 0, 0),
				(101, 30, 1, 'msg-old', NULL, 1700000005000, 0, 'another message', 0, 0)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			importBackup := func(rows string, limit int) int64 {
				path := filepath.Join(t.TempDir(), "msgstore.db")
				db, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				_, err = db.ExecContext(t.Context(), `
					CREATE TABLE jid (_id INTEGER PRIMARY KEY, user TEXT, server TEXT, raw_string TEXT);
					CREATE TABLE chat (_id INTEGER PRIMARY KEY, jid_row_id INTEGER UNIQUE, hidden INTEGER, subject TEXT, sort_timestamp INTEGER);
					CREATE TABLE message (_id INTEGER PRIMARY KEY, chat_row_id INTEGER, from_me INTEGER, key_id TEXT, sender_jid_row_id INTEGER, timestamp INTEGER, message_type INTEGER, text_data TEXT, status INTEGER, starred INTEGER);
					CREATE TABLE message_media (message_row_id INTEGER PRIMARY KEY, mime_type TEXT, media_caption TEXT, file_size INTEGER, file_path TEXT, width INTEGER, height INTEGER, media_duration INTEGER);
					INSERT INTO jid VALUES (4, '12025550125', 's.whatsapp.net', '12025550125@s.whatsapp.net'), (6, '987654321012345', 'lid', '987654321012345@lid');`+rows)
				require.NoError(t, err)
				require.NoError(t, db.Close())
				opts := DefaultOptions()
				opts.Phone = "+12025550123"
				opts.Limit = limit
				summary, err := NewImporter(st, nil).Import(t.Context(), path, opts)
				require.NoError(t, err)
				require.Zero(t, summary.Errors)
				return summary.SourceID
			}
			if tc.configured {
				settings := conversationpolicy.DefaultSettings()
				settings.Overrides = []conversationpolicy.Override{{
					SourceType: "whatsapp", SourceIdentifier: "+12025550123", ConversationID: phoneJID, Tier: conversationpolicy.Cold,
				}}
				_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
				require.NoError(t, err)
			}
			source := importBackup(tc.firstRows+`INSERT INTO chat VALUES (10, 4, 0, NULL, 1000); INSERT INTO message VALUES `+fmt.Sprintf(oldRow, 100, 10), 0)
			require.NoError(t, st.SetConversationPolicyOverride(t.Context(), source, phoneJID, conversationpolicy.Cold))
			if tc.dstFull {
				_, err := st.EnsureConversationWithTypeContext(t.Context(), source, lidJID, "direct_chat", "")
				require.NoError(t, err)
				require.NoError(t, st.SetConversationPolicyOverride(t.Context(), source, lidJID, conversationpolicy.Full))
			}

			limit := 1
			if tc.noLimit {
				limit = 0
			}
			if tc.rows != "" {
				importBackup(tc.rows, limit)
			}
			conv, tier := whatsappMessageTier(t, st, source, "msg-new")
			assert.Equal(t, lidJID, conv)
			assert.Equal(t, tc.wantTier, tier)
		})
	}
}

// Without LID.sqlite the chat is archived under its @lid ID again, and the date
// filter hides the archived message.
func TestImportAppleWithoutLIDStoreKeepsColdPolicy(t *testing.T) {
	const lidJID, phoneJID = "999999999999999@lid", "15555550102@s.whatsapp.net"
	chatPath := filepath.Join(t.TempDir(), "ChatStorage.sqlite")
	execAppleFixture(t, chatPath, appleFixtureSchema+`
		INSERT INTO ZWACHATSESSION VALUES (3, '999999999999999@lid', 'LID Test', 0, 700000020);
		INSERT INTO ZWAMESSAGE VALUES (5, 3, NULL, 'lid-in', 0, 700000004, 'first text', 0, '999999999999999@lid');`)
	createAppleLIDFixture(t, filepath.Dir(chatPath))
	st := testutil.NewTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"
	summary, err := NewImporter(st, nil).Import(t.Context(), chatPath, opts)
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), summary.SourceID, phoneJID, conversationpolicy.Cold))

	require.NoError(t, os.Remove(filepath.Join(filepath.Dir(chatPath), "LID.sqlite")))
	execAppleFixture(t, chatPath, `
		INSERT INTO ZWAMESSAGE VALUES (11, 3, NULL, 'lid-in-new', 0, 700000025, 'second text', 0, '999999999999999@lid');
		UPDATE ZWACHATSESSION SET ZLASTMESSAGEDATE = 700000025 WHERE Z_PK = 3;`)
	opts.After = time.Unix(700000024+978307200, 0)
	_, err = NewImporter(st, nil).Import(t.Context(), chatPath, opts)
	require.NoError(t, err)

	conv, tier := whatsappMessageTier(t, st, summary.SourceID, "lid-in-new")
	assert.Equal(t, lidJID, conv)
	assert.Equal(t, "cold", tier)
}

// The import does not archive the image, so its ID says nothing about its chat.
func TestImportAppleImageDoesNotCarryPolicyOfOtherChat(t *testing.T) {
	chatPath := filepath.Join(t.TempDir(), "ChatStorage.sqlite")
	execAppleFixture(t, chatPath, appleFixtureSchema+`
		INSERT INTO ZWACHATSESSION VALUES
			(1, '15555550101@s.whatsapp.net', 'Cold', 0, 700000004), (2, '15555550102@s.whatsapp.net', 'Other', 0, 700000004);
		INSERT INTO ZWAMESSAGE VALUES
			(5, 1, NULL, 'shared', 0, 700000004, 'cold text', 0, '15555550101@s.whatsapp.net'),
			(6, 2, NULL, 'shared', 0, 700000004, 'caption', 1, '15555550102@s.whatsapp.net');`)
	st := testutil.NewTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"
	summary, err := NewImporter(st, nil).Import(t.Context(), chatPath, opts)
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), summary.SourceID, "15555550101@s.whatsapp.net", conversationpolicy.Cold))
	execAppleFixture(t, chatPath, `
		INSERT INTO ZWAMESSAGE VALUES (7, 2, NULL, 'other-new', 0, 700000025, 'other text', 0, '15555550102@s.whatsapp.net');
		UPDATE ZWACHATSESSION SET ZLASTMESSAGEDATE = 700000025 WHERE Z_PK = 2;`)
	_, err = NewImporter(st, nil).Import(t.Context(), chatPath, opts)
	require.NoError(t, err)
	_, tier := whatsappMessageTier(t, st, summary.SourceID, "other-new")
	assert.Equal(t, "full", tier)
}
