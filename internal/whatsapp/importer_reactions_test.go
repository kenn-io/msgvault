package whatsapp

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func createReactionTables(t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `
		CREATE TABLE message_add_on (_id INTEGER PRIMARY KEY, parent_message_row_id INTEGER, sender_jid_row_id INTEGER, from_me INTEGER);
		CREATE TABLE message_add_on_reaction (message_add_on_row_id INTEGER, reaction TEXT, sender_timestamp INTEGER);
	`)
	require.NoError(t, err)
}

func TestImportReactionSenders(t *testing.T) {
	path := createGroupParticipantsImportFixture(t, func(db *sql.DB) {
		createReactionTables(t, db)
		_, err := db.ExecContext(t.Context(), `
			UPDATE chat SET jid_row_id = 3 WHERE _id = 20;
			INSERT INTO jid VALUES (6, '123456789012345', 'lid', '123456789012345@lid'), (7, '123456789012346', 'lid', '123456789012346@lid');
			INSERT INTO jid VALUES (8, '1700000000', 'broadcast', '1700000000@broadcast');
			CREATE TABLE jid_map (lid_row_id INTEGER, jid_row_id INTEGER);
			INSERT INTO jid_map VALUES (6, 4);
			INSERT INTO chat VALUES (30, 6, 0, NULL, 3000), (40, 7, 0, NULL, 4000), (50, 8, 0, NULL, 5000);
			INSERT INTO message VALUES
				(300, 30, 1, 'mapped', NULL, 1700000002000, 0, 'mapped', 0, 0),
				(400, 40, 1, 'unmapped', NULL, 1700000003000, 0, 'unmapped', 0, 0),
				(500, 50, 1, 'broadcast', NULL, 1700000004000, 0, 'broadcast', 0, 0);
			INSERT INTO message_add_on VALUES (1, 100, 99, 0), (2, 100, NULL, 1), (3, 100, 4, 0), (4, 200, 99, 0), (5, 300, NULL, 0), (6, 400, NULL, 0), (7, 200, NULL, NULL), (8, 500, NULL, 0);
			INSERT INTO message_add_on_reaction VALUES (1, '👍', 1000), (2, '😂', 2000), (3, '🎉', 3000), (4, '❤️', 4000), (5, '🌟', 5000), (6, '😎', 6000), (7, '🤔', 7000), (8, '🔥', 8000);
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
	assert.ElementsMatch(t, []string{
		"skipped reaction on message 100: unknown sender",
		"skipped reaction on message 200: unknown sender",
		"skipped reaction on message 400: unknown sender",
		"skipped reaction on message 500: unknown sender",
	}, progress.errors)
	for emoji, phone := range map[string]string{"🌟": "+12025550125", "😂": opts.Phone, "🎉": "+12025550125", "❤️": "+12025550124"} {
		var got string
		err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT p.phone_number FROM reactions r JOIN participants p ON p.id = r.participant_id
			WHERE r.reaction_value = ?`), emoji).Scan(&got)
		require.NoError(t, err)
		assert.Equal(t, phone, got, emoji)
	}
}

func TestImportGroupsUnknownReactions(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("loop.jpg", filepath.Join(dir, "loop.jpg")); err != nil {
		t.Skip(err)
	}
	path := createGroupParticipantsImportFixture(t, func(db *sql.DB) {
		createReactionTables(t, db)
		_, err := db.ExecContext(t.Context(), `
			INSERT INTO message_add_on VALUES (1, 100, 99, 0), (2, 100, 98, 0), (3, 200, 99, 0);
			INSERT INTO message_add_on_reaction VALUES (1, '👍', 1000), (2, '🔥', 2000), (3, '👍', 3000);
			WITH RECURSIVE ids(n) AS (VALUES(1) UNION ALL SELECT n + 1 FROM ids WHERE n < 10)
			INSERT INTO message SELECT n, 10, 1, 'photo-' || n, NULL, 1700000000000 + n, 1, NULL, 0, 0 FROM ids;
			INSERT INTO message_media (message_row_id, mime_type, file_path) SELECT _id, 'image/jpeg', 'loop.jpg' FROM message WHERE _id < 100;
		`)
		require.NoError(t, err)
	})
	st := testutil.NewTestStore(t)
	opts := DefaultOptions()
	opts.Phone, opts.MediaDir, opts.AttachmentsDir = "+12025550123", dir, t.TempDir()
	summary, err := NewImporter(st, nil).Import(t.Context(), path, opts)
	require.NoError(t, err)
	assert.EqualValues(t, 12, summary.MessagesAdded)
	assert.EqualValues(t, 13, summary.Errors)
	count, items := testutil.LatestImportErrors(t, st, summary.SourceID)
	assert.Equal(t, summary.Errors, count)
	require.Len(t, items, store.SyncRunItemErrorDisplayLimit)
	assert.Equal(t, "3 reactions in 2 chats from members whose number isn't in the backup", items[0])
	for _, item := range items[1:] {
		assert.Contains(t, item, "loop.jpg: ")
	}
}

func TestImportSingleUnknownReactionWording(t *testing.T) {
	path := createGroupParticipantsImportFixture(t, func(db *sql.DB) {
		createReactionTables(t, db)
		_, err := db.ExecContext(t.Context(), `
			INSERT INTO message_add_on VALUES (1, 100, 99, 0);
			INSERT INTO message_add_on_reaction VALUES (1, '👍', 1000);
		`)
		require.NoError(t, err)
	})
	st := testutil.NewTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+12025550123"
	summary, err := NewImporter(st, nil).Import(t.Context(), path, opts)
	require.NoError(t, err)
	_, items := testutil.LatestImportErrors(t, st, summary.SourceID)
	assert.Equal(t, []string{"1 reaction in 1 chat from members whose number isn't in the backup"}, items)
}
