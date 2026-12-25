package whatsapp

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
