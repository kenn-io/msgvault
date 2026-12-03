package fbmessenger

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportDYI_SenderlessNarrowerReaction(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	message := func(reaction string) string {
		return `{"timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"` + reaction + `","actor":"Alice"}]}`
	}
	idFor := func(reaction string) int64 {
		t.Helper()
		var id int64
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT message_id FROM reactions WHERE reaction_value = ?`), reaction).Scan(&id))
		return id
	}
	writeMessengerFile(t, dir, messengerJSON(message("x")+","+message("y")))
	importFixture(t, st, root)
	idX, idY := idFor("x"), idFor("y")
	require.NotEqual(t, idX, idY)
	writeMessengerFile(t, dir, messengerJSON(message("y")))
	importFixture(t, st, root)
	assert.Equal(t, 2, countMessages(t, st, ""))
	assert.Equal(t, idX, idFor("x"))
	assert.Equal(t, idY, idFor("y"))
	body, err := st.GetMessageBodyText(t.Context(), idX)
	require.NoError(t, err)
	assert.Contains(t, body, "reacted: x")
	bodyX := body
	body, err = st.GetMessageBodyText(t.Context(), idY)
	require.NoError(t, err)
	assert.Contains(t, body, "reacted: y")
	bodyY := body
	var actor string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT p.email_address FROM reactions r JOIN participants p ON p.id=r.participant_id WHERE r.message_id=? AND r.reaction_value='y'`), idY).Scan(&actor))
	assert.Equal(t, Address("Alice").Email, actor)

	writeMessengerFile(t, dir, messengerJSON(message("z")))
	summary := importFixture(t, st, root)
	assert.Equal(t, int64(1), summary.MessagesSkipped)
	assert.Equal(t, 2, countMessages(t, st, ""))
	assert.Equal(t, idX, idFor("x"))
	assert.Equal(t, idY, idFor("y"))
	for _, saved := range []struct {
		id   int64
		body string
	}{{idX, bodyX}, {idY, bodyY}} {
		body, err = st.GetMessageBodyText(t.Context(), saved.id)
		require.NoError(t, err)
		assert.Equal(t, saved.body, body)
	}
	var zCount int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions WHERE reaction_value='z'`).Scan(&zCount))
	assert.Zero(t, zCount)
}

func TestImportDYI_ReactionChangesKeepExactMatches(t *testing.T) {
	for _, tc := range []struct {
		name, savedSender, incomingSender string
		wantZ                             bool
	}{
		{"exact match reserved", "Alice", "Alice", true},
		{"ambiguous change", "Alice", "Alice", false},
		{"senderless ambiguous change", "", "", false},
		{"sender removed ambiguous change", "Alice", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root, dir := messengerThreadDir(t)
			message := func(sender, reaction string) string {
				return `{"sender_name":"` + sender + `","timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"` + reaction + `","actor":"Alice"}]}`
			}
			writeMessengerFile(t, dir, messengerJSON(message(tc.savedSender, "x")+","+message(tc.savedSender, "y")))
			importFixture(t, st, root)
			var idX, idY int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM reactions WHERE reaction_value='x'`).Scan(&idX))
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM reactions WHERE reaction_value='y'`).Scan(&idY))
			incoming := message(tc.incomingSender, "z")
			if tc.wantZ {
				incoming += "," + message(tc.incomingSender, "x")
			}
			writeMessengerFile(t, dir, messengerJSON(incoming))
			importFixture(t, st, root)
			if tc.wantZ {
				assert.Equal(t, 3, countMessages(t, st, ""))
			} else {
				assert.Equal(t, 2, countMessages(t, st, ""))
			}
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM reactions WHERE reaction_value='z' AND message_id=?`), idY).Scan(&count))
			assert.Zero(t, count)
			if tc.wantZ {
				var idZ int64
				require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM reactions WHERE reaction_value='z'`).Scan(&idZ))
				assert.NotEqual(t, idX, idZ)
				assert.NotEqual(t, idY, idZ)
			}
			body, err := st.GetMessageBodyText(t.Context(), idX)
			require.NoError(t, err)
			assert.Contains(t, body, "reacted: x")
		})
	}
}

func TestImportDYI_SenderlessAfterReactionChanges(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	message := func(sender, reaction string) string {
		return `{"sender_name":"` + sender + `","timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"` + reaction + `","actor":"Alice"}]}`
	}
	for _, input := range []string{message("Alice", "x"), message("Alice", "y"), message("", "z")} {
		writeMessengerFile(t, dir, messengerJSON(input))
		importFixture(t, st, root)
	}
	assert.Equal(t, 1, countMessages(t, st, ""))
}

func TestImportDYI_SenderRemovedKeepsExactReaction(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	message := func(sender, reaction string) string {
		return `{"sender_name":"` + sender + `","timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"` + reaction + `","actor":"Alice"}]}`
	}
	writeMessengerFile(t, dir, messengerJSON(message("Alice", "x")+","+message("Alice", "y")))
	importFixture(t, st, root)
	var idY int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM reactions WHERE reaction_value='y'`).Scan(&idY))
	writeMessengerFile(t, dir, messengerJSON(message("", "y")))
	summary := importFixture(t, st, root)
	assert.Equal(t, int64(1), summary.MessagesProcessed)
	assert.Zero(t, summary.MessagesSkipped)
	var body string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id=?`), idY).Scan(&body))
	assert.Contains(t, body, "reacted: y")
	assert.Equal(t, 2, countMessages(t, st, ""))
	var processed int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages m JOIN message_recipients r ON r.message_id=m.id WHERE m.id=? AND r.recipient_type='from' AND r.display_name='Alice'`), idY).Scan(&processed))
	assert.Equal(t, int64(1), processed)
}

func TestImportDYI_SelfReactionReplay(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"x","actor":"Test User"}]}`))
	for range 2 {
		_, err := ImportDYI(t.Context(), st, ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: formatAuto, AttachmentsDir: t.TempDir()})
		require.NoError(t, err)
	}
	assert.Equal(t, 1, countMessages(t, st, ""))
}
