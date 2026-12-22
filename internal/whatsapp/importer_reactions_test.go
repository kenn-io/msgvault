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
			CREATE TABLE message_add_on (_id INTEGER PRIMARY KEY, parent_message_row_id INTEGER, sender_jid_row_id INTEGER, from_me INTEGER);
			CREATE TABLE message_add_on_reaction (message_add_on_row_id INTEGER, reaction TEXT, sender_timestamp INTEGER);
			INSERT INTO message_add_on VALUES (1, 100, 99, 0), (2, 100, NULL, 1), (3, 100, 4, 0), (4, 200, 99, 0);
			INSERT INTO message_add_on_reaction VALUES (1, '👍', 1000), (2, '😂', 2000), (3, '🎉', 3000), (4, '❤️', 4000);
		`)
		require.NoError(t, err)
	})
	st := testutil.NewTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+12025550123"
	progress := &importProgressRecorder{}
	summary, err := NewImporter(st, progress).Import(t.Context(), path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(3), summary.ReactionsAdded)
	assert.Len(t, progress.errors, 1)
	for emoji, phone := range map[string]string{"😂": opts.Phone, "🎉": "+12025550125", "❤️": "+12025550124"} {
		var got string
		err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT p.phone_number FROM reactions r JOIN participants p ON p.id = r.participant_id
			WHERE r.reaction_value = ?`), emoji).Scan(&got)
		require.NoError(t, err)
		assert.Equal(t, phone, got, emoji)
	}
}
