package messagetest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportLinksBackendHiddenAndPurged(t *testing.T) {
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
	owner, target, survivor := put("owner"), put("target"), put("survivor")
	refs := []store.MessageImportReference{{SourceIdentifier: "backend-links", ExternalID: "target"}}
	ownerMessage := &store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "owner", MessageType: "order"}
	_, err = st.PersistMessageContext(ctx, &store.MessagePersistData{Message: ownerMessage, References: &refs})
	require.NoError(t, err)
	check := func(id int64, want ...int64) {
		t.Helper()
		msg, err := st.GetMessageContext(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, want, msg.LinkedMessageIDs)
	}
	check(owner, target)
	check(target, owner)
	_, err = st.MergeDuplicates(ctx, survivor, []int64{target}, "backend-batch")
	require.NoError(t, err)
	check(owner)
	check(survivor)
	_, err = st.DeleteDedupedBatchesContext(ctx, []string{"backend-batch"})
	require.NoError(t, err)
	check(owner)
	check(survivor)
}
