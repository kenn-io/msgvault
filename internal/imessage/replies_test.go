package imessage

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImportInlineReplies(t *testing.T) {
	f := newChatFixture(t)
	f.addChatMessage(t, 1)
	f.importChat(t, f.client(t))
	f.addChatMessage(t, 2)

	_, err := f.chat.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN thread_originator_guid TEXT;
 UPDATE message SET thread_originator_guid='g-2' WHERE guid='g-1'`)
	require.NoError(t, err)
	c := f.client(t)
	c.pageSize = 1
	full := f.importChat(t, c)
	_, err = f.chat.ExecContext(t.Context(), `INSERT INTO message (guid,date,text,thread_originator_guid)
 VALUES ('g-3',700000003,'yes','g-2'), ('g-4',700000004,'maybe','missing')`)
	require.NoError(t, err)
	c.ResumeAfter(t.Context(), full.LastROWID, full.LastGUID)
	f.importChat(t, c)

	stored, err := f.st.StoredMessagesContext(t.Context(), f.srcID, rawFormatIMessage, []string{"1", "2", "3", "4"})
	require.NoError(t, err)
	require.Len(t, stored, 4)
	for _, key := range []string{"1", "3"} {
		assert.Equal(t, stored["2"].ID, stored[key].ReplyToMessageID.Int64)
		assert.Contains(t, string(stored[key].Raw), `"thread_originator_guid":"g-2"`)
	}
	assert.False(t, stored["4"].ReplyToMessageID.Valid)
}
