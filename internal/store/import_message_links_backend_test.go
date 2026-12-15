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
	refs := []store.MessageImportReference{{SourceIdentifier: "backend-links", ExternalID: "hidden"}}
	ownerMessage := &store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "owner", MessageType: "order"}
	_, err = st.PersistMessageContext(ctx, &store.MessagePersistData{Message: ownerMessage, References: &refs})
	require.NoError(t, err)
	_, err = st.MergeDuplicates(ctx, live, []int64{hidden}, "backend-batch")
	require.NoError(t, err)
	checkLink := func(id, want int64) {
		t.Helper()
		msg, err := st.GetMessageContext(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, []int64{want}, msg.LinkedMessageIDs)
	}
	checkLink(owner, live)
	checkLink(live, owner)
	_, err = st.DeleteDedupedBatchesContext(ctx, []string{"backend-batch"})
	require.NoError(t, err)
	checkLink(owner, live)
	checkLink(live, owner)
	refs = []store.MessageImportReference{}
	_, err = st.PersistMessageContext(ctx, &store.MessagePersistData{Message: ownerMessage, References: &refs})
	require.NoError(t, err)
	msg, err := st.GetMessageContext(ctx, owner)
	require.NoError(t, err)
	assert.Empty(t, msg.LinkedMessageIDs)
	msg, err = st.GetMessageContext(ctx, live)
	require.NoError(t, err)
	assert.Empty(t, msg.LinkedMessageIDs)

	a, b, c, chainOwner := put("a"), put("b"), put("c"), put("chain-owner")
	_, err = st.MergeDuplicates(ctx, b, []int64{a}, "keep")
	require.NoError(t, err)
	_, err = st.MergeDuplicates(ctx, c, []int64{b}, "purge")
	require.NoError(t, err)
	_, err = st.DeleteDedupedBatchesContext(ctx, []string{"purge"})
	require.NoError(t, err)
	refs = []store.MessageImportReference{{SourceIdentifier: "backend-links", ExternalID: "a"}}
	_, err = st.PersistMessageContext(ctx, &store.MessagePersistData{Message: &store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "chain-owner", MessageType: "order"}, References: &refs})
	require.NoError(t, err)
	checkLink(chainOwner, c)
}
