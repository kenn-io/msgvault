package whatsapp

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type archivedMessage struct{ ID, Chat, Sender, Body string }

func archivedMessages(t *testing.T, st *store.Store) []archivedMessage {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `SELECT m.source_message_id, c.source_conversation_id,
			COALESCE(p.phone_number, ''), COALESCE(b.body_text, '')
		FROM messages m JOIN conversations c ON c.id = m.conversation_id
		LEFT JOIN participants p ON p.id = m.sender_id
		LEFT JOIN message_bodies b ON b.message_id = m.id
		ORDER BY m.sent_at, m.id`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var messages []archivedMessage
	for rows.Next() {
		var m archivedMessage
		require.NoError(t, rows.Scan(&m.ID, &m.Chat, &m.Sender, &m.Body))
		messages = append(messages, m)
	}
	require.NoError(t, rows.Err())
	return messages
}

func TestImportKeepsMessageWhoseIDIsUsedAgain(t *testing.T) {
	const one, two = "120255501234567-987654321@g.us", "120255501234567-123456789@g.us"
	original := archivedMessage{"message-incoming", one, "+12025550124", "incoming group message"}
	other := archivedMessage{"message-second-group", two, "+12025550124", "second group message"}
	for name, tc := range map[string]struct {
		insert string
		want   archivedMessage
	}{
		"another sender in the same chat": {
			`INSERT INTO message VALUES (300, 10, 0, 'message-incoming', 4, 1700000005000, 1, 'other text', 0, 0)`,
			archivedMessage{"message-incoming@" + one + "/12025550125@s.whatsapp.net", one, "+12025550125", "other text"},
		},
		"another chat": {
			`INSERT INTO message VALUES (300, 20, 0, 'message-incoming', 4, 1700000005000, 1, 'other text', 0, 0)`,
			archivedMessage{"message-incoming@" + two + "/12025550125@s.whatsapp.net", two, "+12025550125", "other text"},
		},
		"a message of the owner": {
			`INSERT INTO message VALUES (300, 10, 1, 'message-incoming', 0, 1700000005000, 1, 'other text', 0, 0)`,
			archivedMessage{"message-incoming@" + one + "/me", one, "+12025550123", "other text"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := createGroupParticipantsImportFixture(t, nil)
			st := testutil.NewTestStore(t)
			opts := DefaultOptions()
			opts.Phone = "+12025550123"
			_, err := NewImporter(st, nil).Import(t.Context(), path, opts)
			require.NoError(t, err)

			execAppleFixture(t, path, tc.insert)
			for range 2 {
				_, err = NewImporter(st, nil).Import(t.Context(), path, opts)
				require.NoError(t, err)
				assert.Equal(t, []archivedMessage{original, other, tc.want}, archivedMessages(t, st))
			}

			// The first message is gone from a newer copy of the database.
			execAppleFixture(t, path, `DELETE FROM message WHERE _id = 100`)
			_, err = NewImporter(st, nil).Import(t.Context(), path, opts)
			require.NoError(t, err)
			assert.Equal(t, []archivedMessage{original, other, tc.want}, archivedMessages(t, st))
		})
	}
}

func TestImportAppleKeepsMessageWhoseIDIsUsedAgain(t *testing.T) {
	path := createAppleChatFixture(t)
	execAppleFixture(t, path, appleReplySchema)
	st := testutil.NewTestStore(t)
	_, err := NewImporter(st, nil).Import(t.Context(), path, appleTestOptions())
	require.NoError(t, err)
	before := archivedMessages(t, st)
	require.Contains(t, before, archivedMessage{"direct-in", "15555550101@s.whatsapp.net", "+15555550101", "direct prototype text"})

	// Someone else uses the ID of a message that the phone no longer has, and
	// quotes "direct-out".
	execAppleFixture(t, path, `
		DELETE FROM ZWAMESSAGE WHERE ZSTANZAID = 'direct-in';
		INSERT INTO ZWAMEDIAITEM (Z_PK, ZMETADATA) VALUES (1, X'2A0A6469726563742D6F7574');
		INSERT INTO ZWAMESSAGE (Z_PK, ZCHATSESSION, ZGROUPMEMBER, ZSTANZAID, ZISFROMME, ZMESSAGEDATE, ZTEXT, ZMESSAGETYPE, ZFROMJID, ZMEDIAITEM)
			VALUES (50, 2, 10, 'direct-in', 0, 700000500, 'other text', 0, '120363000000000000@g.us', 1);`)
	const reused = "direct-in@120363000000000000@g.us/888888888888888@lid"
	for range 2 {
		_, err = NewImporter(st, nil).Import(t.Context(), path, appleTestOptions())
		require.NoError(t, err)
		after := archivedMessages(t, st)
		require.Len(t, after, len(before)+1)
		assert.Equal(t, before, after[:len(before)])
		assert.Equal(t, reused, after[len(before)].ID)
		assert.Equal(t, "other text", after[len(before)].Body)
	}

	replies := make(map[string]string)
	rows, err := st.DB().QueryContext(t.Context(), `SELECT m.source_message_id, q.source_message_id
		FROM messages m JOIN messages q ON q.id = m.reply_to_message_id`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	for rows.Next() {
		var id, quoted string
		require.NoError(t, rows.Scan(&id, &quoted))
		replies[id] = quoted
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[string]string{reused: "direct-out"}, replies)
}

func TestSameMessageAllowsDetailsLearnedLater(t *testing.T) {
	at := sql.NullTime{Time: appleRerunSentinel, Valid: true}
	stored := store.StoredMessage{ConversationID: 1, SentAt: at}
	assert.True(t, SameMessage(stored, &store.Message{
		ConversationID: 2, SenderID: sql.NullInt64{Int64: 3, Valid: true}, SentAt: at,
	}), "the chat has a new ID and the sender is now known")
	stored.SourceIsFromMe = sql.NullBool{Bool: true, Valid: true}
	assert.False(t, SameMessage(stored, &store.Message{ConversationID: 1, SentAt: at}))
}
