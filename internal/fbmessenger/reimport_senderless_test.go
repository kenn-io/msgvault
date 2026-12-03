package fbmessenger

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportDYI_SenderlessIdenticalReplay(t *testing.T) {
	for _, positional := range []bool{false, true} {
		t.Run(map[bool]string{false: "content key", true: "positional"}[positional], func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root, dir := messengerThreadDir(t)
			message := `{"timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}]}`
			writeMessengerFile(t, dir, "message_1.json", messengerJSON(message+","+message))
			importFixture(t, st, root)
			if positional {
				usePositionalKeys(t, st)
			}
			before := attachmentRows(t, st)
			require.Len(t, before, 2)
			importFixture(t, st, root)
			assert.Equal(t, 2, countMessages(t, st, ""))
			assert.Equal(t, before, attachmentRows(t, st))
		})
	}
}

func TestImportDYI_SenderlessInterruptedWrite(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}]}`))
	importFixture(t, st, root)
	_, err := st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM attachments`)
	require.NoError(t, err)
	importFixture(t, st, root)
	assert.Equal(t, 1, countMessages(t, st, ""))
	assert.Len(t, attachmentRows(t, st), 1)
	var body string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT body_text FROM message_bodies`).Scan(&body))
	assert.Equal(t, "ok", body)
}

func TestImportDYI_SenderlessNarrowerExportKeepsReaction(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	message := func(reaction string) string {
		return `{"timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}],"reactions":[{"reaction":"` + reaction + `","actor":"Alice"}]}`
	}
	idFor := func(reaction string) int64 {
		var id int64
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT message_id FROM reactions WHERE reaction_value = ?`), reaction).Scan(&id))
		return id
	}
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(message("x")+","+message("y")))
	importFixture(t, st, root)
	require.Equal(t, 2, countMessages(t, st, ""))
	idX, idY := idFor("x"), idFor("y")
	require.NotEqual(t, idX, idY)

	for _, keep := range []string{"y", "x"} {
		writeMessengerFile(t, dir, "message_1.json", messengerJSON(message(keep)))
		importFixture(t, st, root)
		assert.Equal(t, 2, countMessages(t, st, ""))
		assert.Equal(t, map[string]int64{"x": idX, "y": idY}[keep], idFor(keep))
		assert.Equal(t, idX, idFor("x"))
		assert.Equal(t, idY, idFor("y"))
	}
}
