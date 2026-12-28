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
	const reused = "message-incoming@1700000005"
	original := archivedMessage{"message-incoming", one, "+12025550124", "incoming group message"}
	other := archivedMessage{"message-second-group", two, "+12025550124", "second group message"}
	for name, tc := range map[string]struct {
		insert string
		want   archivedMessage
	}{
		"another sender in the same chat": {
			`INSERT INTO message VALUES (300, 10, 0, 'message-incoming', 4, 1700000005000, 1, 'other text', 0, 0)`,
			archivedMessage{reused, one, "+12025550125", "other text"},
		},
		"another chat": {
			`INSERT INTO message VALUES (300, 20, 0, 'message-incoming', 4, 1700000005000, 1, 'other text', 0, 0)`,
			archivedMessage{reused, two, "+12025550125", "other text"},
		},
		"a message of the owner": {
			`INSERT INTO message VALUES (300, 10, 1, 'message-incoming', 0, 1700000005000, 1, 'other text', 0, 0)`,
			archivedMessage{reused, one, "+12025550123", "other text"},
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

func archivedReplies(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `SELECT m.source_message_id, q.source_message_id
		FROM messages m JOIN messages q ON q.id = m.reply_to_message_id`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	replies := make(map[string]string)
	for rows.Next() {
		var id, quoted string
		require.NoError(t, rows.Scan(&id, &quoted))
		replies[id] = quoted
	}
	require.NoError(t, rows.Err())
	return replies
}

func TestImportLinksReplyToTheMessageInItsChat(t *testing.T) {
	path := createGroupParticipantsImportFixture(t, nil)
	execAppleFixture(t, path, `
		CREATE TABLE message_quoted (message_row_id INTEGER PRIMARY KEY, key_id TEXT);
		INSERT INTO message VALUES
			(300, 20, 0, 'message-incoming', 4, 1700000005000, 1, 'same ID, other chat', 0, 0),
			(301, 20, 0, 'reply-two', 3, 1700000006000, 1, 'reply', 0, 0),
			(302, 10, 0, 'reply-one', 4, 1700000006000, 1, 'reply', 0, 0),
			(303, 10, 0, 'message-second-group', 4, 1700000007000, 1, 'first with this ID here', 0, 0),
			(304, 10, 0, 'message-second-group', 3, 1700000008000, 1, 'second with this ID here', 0, 0),
			(305, 10, 0, 'reply-unclear', 3, 1700000009000, 1, 'reply', 0, 0);
		INSERT INTO message_quoted VALUES (301, 'message-incoming'), (302, 'message-incoming'), (305, 'message-second-group')`)
	st := testutil.NewTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+12025550123"
	for range 2 {
		_, err := NewImporter(st, nil).Import(t.Context(), path, opts)
		require.NoError(t, err)
		byText := make(map[string]string)
		for _, m := range archivedMessages(t, st) {
			byText[m.ID] = m.Body
		}
		replies := archivedReplies(t, st)
		assert.Len(t, replies, 2)
		assert.Equal(t, "same ID, other chat", byText[replies["reply-two"]])
		assert.Equal(t, "incoming group message", byText[replies["reply-one"]])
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
	// quotes "direct-out". Two later replies quote the shared ID, each in its chat.
	execAppleFixture(t, path, `
		DELETE FROM ZWAMESSAGE WHERE ZSTANZAID = 'direct-in';
		INSERT INTO ZWAMEDIAITEM (Z_PK, ZMETADATA) VALUES
			(1, X'2A0A6469726563742D6F7574'), (2, X'2A096469726563742D696E'), (3, X'2A096469726563742D696E');
		INSERT INTO ZWAMESSAGE (Z_PK, ZCHATSESSION, ZGROUPMEMBER, ZSTANZAID, ZISFROMME, ZMESSAGEDATE, ZTEXT, ZMESSAGETYPE, ZFROMJID, ZMEDIAITEM)
			VALUES (50, 2, 10, 'direct-in', 0, 700000500, 'other text', 0, '120363000000000000@g.us', 1),
				(51, 2, 10, 'quotes-reused', 0, 700000501, 'reply', 0, '120363000000000000@g.us', 2),
				(52, 1, NULL, 'quotes-first', 0, 700000502, 'reply', 0, '15555550101@s.whatsapp.net', 3);`)
	const reused = "direct-in@1678307700"
	for range 2 {
		_, err = NewImporter(st, nil).Import(t.Context(), path, appleTestOptions())
		require.NoError(t, err)
		after := archivedMessages(t, st)
		require.Len(t, after, len(before)+3)
		assert.Equal(t, before, after[:len(before)])
		assert.Equal(t, reused, after[len(before)].ID)
		assert.Equal(t, "other text", after[len(before)].Body)
	}

	assert.Equal(t, map[string]string{reused: "direct-out", "quotes-reused": reused, "quotes-first": "direct-in"}, archivedReplies(t, st))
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
