package fbmessenger

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportDYI_ReimportBodylessPositionalMessage(t *testing.T) {
	for _, sender := range []string{`"sender_name":"Alice",`, ""} {
		t.Run(sender, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root, dir := messengerThreadDir(t)
			writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{`+sender+`"timestamp_ms":1600000000000,"content":"ok"}`))
			importFixture(t, st, root)
			usePositionalKeys(t, st)
			_, err := st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
			require.NoError(t, err)
			importFixture(t, st, root)
			assert.Equal(t, 1, countMessages(t, st, ""))
		})
	}
}
