package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportLinksBackendSurvivorAndPurge(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("message_import", "backend-links")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(ctx, src.ID, "orders", "Orders")
	require.NoError(t, err)
	put := func(id string) int64 {
		n, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: id, MessageType: "order"})
		require.NoError(t, err)
		return n
	}
	owner, hidden, live := put("owner"), put("hidden"), put("live")
	_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO import_message_links(message_id,target_source,target_id) VALUES (?, ?, ?)`), owner, "backend-links", "hidden")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET deleted_at=CURRENT_TIMESTAMP, delete_batch_id='backend-batch' WHERE id=?`), hidden)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO meeting_copy_survivors(message_id,survivor_message_id) VALUES (?, ?)`), hidden, live)
	require.NoError(t, err)
	msg, err := st.GetMessageContext(ctx, owner)
	require.NoError(t, err)
	assert.Equal(t, []int64{live}, msg.LinkedMessageIDs)
	_, err = st.DeleteDedupedBatchesContext(ctx, []string{"backend-batch"})
	require.NoError(t, err)
	msg, err = st.GetMessageContext(ctx, live)
	require.NoError(t, err)
	assert.Equal(t, []int64{owner}, msg.LinkedMessageIDs)
}
