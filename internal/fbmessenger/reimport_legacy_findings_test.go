package fbmessenger

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportDYI_LegacyPhotoOwnership(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	a := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}]}`
	b := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"b.jpg"}]}`
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(a+","+b))
	importFixture(t, st, root)
	usePositionalKeys(t, st)
	before := attachmentRows(t, st)
	require.Len(t, before, 2)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(b))
	importFixture(t, st, root)
	assert.Equal(t, 2, countMessages(t, st, ""))
	assert.Equal(t, before, attachmentRows(t, st))
}

func TestImportDYI_LegacyMissingSender(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`))
	importFixture(t, st, root)
	usePositionalKeys(t, st)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET sender_id = NULL`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_recipients WHERE recipient_type = 'from'`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
	require.NoError(t, err)
	importFixture(t, st, root)
	assert.Equal(t, 1, countMessages(t, st, ""))
}

func TestImportDYI_LegacyChangedReaction(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	message := func(reaction string) string {
		return `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"` + reaction + `","actor":"Alice"}]}`
	}
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(message("x")))
	importFixture(t, st, root)
	usePositionalKeys(t, st)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(message("y")))
	importFixture(t, st, root)
	assert.Equal(t, 1, countMessages(t, st, ""))
}

func TestImportDYI_LegacyLiteralReactionSuffix(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok\n\n[reacted: x (Alice)]"}`))
	importFixture(t, st, root)
	usePositionalKeys(t, st)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok"}`))
	importFixture(t, st, root)
	assert.Equal(t, 2, countMessages(t, st, ""))
}
