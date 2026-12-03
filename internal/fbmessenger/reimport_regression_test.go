package fbmessenger

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportDYI_ReimportKeepsReactionMessages(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	a := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"x","actor":"Alice"}]}`
	b := `{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","reactions":[{"reaction":"y","actor":"Alice"}]}`
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(a+","+b))
	importFixture(t, st, root)
	rows, err := st.DB().QueryContext(t.Context(), `SELECT message_id, body_text FROM message_bodies ORDER BY message_id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	before := map[int64]string{}
	for rows.Next() {
		var id int64
		var body string
		require.NoError(t, rows.Scan(&id, &body))
		before[id] = body
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Len(t, before, 2)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(b))
	importFixture(t, st, root)
	assert.Equal(t, 2, countMessages(t, st, ""))
	for id, want := range before {
		body, err := st.GetMessageBodyText(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, want, body)
	}
}
