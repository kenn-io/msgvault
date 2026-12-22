package whatsapp

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportReactionSenders(t *testing.T) {
	path := createGroupParticipantsImportFixture(t, func(db *sql.DB) {
		_, err := db.ExecContext(t.Context(), `
			UPDATE chat SET jid_row_id = 3 WHERE _id = 20;
			INSERT INTO jid VALUES (6, '123456789012345', 'lid', '123456789012345@lid'), (7, '123456789012346', 'lid', '123456789012346@lid');
			CREATE TABLE jid_map (lid_row_id INTEGER, jid_row_id INTEGER);
			INSERT INTO jid_map VALUES (6, 4);
			INSERT INTO chat VALUES (30, 6, 0, NULL, 3000), (40, 7, 0, NULL, 4000);
			INSERT INTO message VALUES
				(300, 30, 1, 'mapped', NULL, 1700000002000, 0, 'mapped', 0, 0),
				(400, 40, 1, 'unmapped', NULL, 1700000003000, 0, 'unmapped', 0, 0);
			CREATE TABLE message_add_on (_id INTEGER PRIMARY KEY, parent_message_row_id INTEGER, sender_jid_row_id INTEGER, from_me INTEGER);
			CREATE TABLE message_add_on_reaction (message_add_on_row_id INTEGER, reaction TEXT, sender_timestamp INTEGER);
			INSERT INTO message_add_on VALUES (1, 100, 99, 0), (2, 100, NULL, 1), (3, 100, 4, 0), (4, 200, 99, 0), (5, 300, NULL, 0), (6, 400, NULL, 0);
			INSERT INTO message_add_on_reaction VALUES (1, '👍', 1000), (2, '😂', 2000), (3, '🎉', 3000), (4, '❤️', 4000), (5, '🌟', 5000), (6, '😎', 6000);
		`)
		require.NoError(t, err)
	})
	st := testutil.NewTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+12025550123"
	progress := &importProgressRecorder{}
	summary, err := NewImporter(st, progress).Import(t.Context(), path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(4), summary.ReactionsAdded)
	assert.Len(t, progress.errors, 2)
	for emoji, phone := range map[string]string{"🌟": "+12025550125", "😂": opts.Phone, "🎉": "+12025550125", "❤️": "+12025550124"} {
		var got string
		err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT p.phone_number FROM reactions r JOIN participants p ON p.id = r.participant_id
			WHERE r.reaction_value = ?`), emoji).Scan(&got)
		require.NoError(t, err)
		assert.Equal(t, phone, got, emoji)
	}

	// Simulate an earlier import that credited both unknown senders to the owner.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO reactions (message_id, participant_id, reaction_type, reaction_value, created_at)
		SELECT m.id, p.id, 'emoji', CASE WHEN m.source_message_id = 'unmapped' THEN '😎' ELSE '👍' END, CURRENT_TIMESTAMP
		FROM messages m CROSS JOIN participants p
		WHERE m.source_id = ? AND m.source_message_id IN ('message-incoming', 'unmapped') AND p.phone_number = ?`), summary.SourceID, opts.Phone)
	require.NoError(t, err)
	countStale := func() int {
		var n int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM reactions r JOIN participants p ON p.id = r.participant_id WHERE p.phone_number = '+12025550123' AND reaction_value IN ('👍', '😎')").Scan(&n))
		return n
	}
	require.Equal(t, 2, countStale())
	_, err = NewImporter(st, nil).Import(t.Context(), path, opts)
	require.NoError(t, err)
	assert.Zero(t, countStale())
}
