package store_test

import (
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestDeferredAttachmentRepairsSurviveSourceMerges(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	from, err := st.GetOrCreateSource("gmail", "history@example.test")
	require.NoError(t, err)
	middle, err := st.GetOrCreateSource("gmail", "middle@example.test")
	require.NoError(t, err)
	into, err := st.GetOrCreateSource("gmail", "destination@example.test")
	require.NoError(t, err)
	other, err := st.GetOrCreateSource("gmail", "other@example.test")
	require.NoError(t, err)
	run, err := st.StartSyncContext(ctx, from.ID, "full")
	require.NoError(t, err)
	var ids []int64
	for _, name := range []string{"first", "second"} {
		ids = append(ids, storetest.EmailMergeMessage(t, st, from.ID, name, nil, false))
		require.NoError(t, st.RecordSyncRunItemContext(ctx, store.SyncRunItem{
			SyncRunID: run, SourceMessageID: name, Phase: store.SyncRunItemPhaseAttachmentRepair,
			Status: store.SyncRunItemStatusSkipped, ErrorMessage: "MIME decoder v1",
		}))
	}
	require.NoError(t, st.CompleteSyncContext(ctx, run, ""))
	otherRun, err := st.StartSyncContext(ctx, other.ID, "full")
	require.NoError(t, err)
	require.NoError(t, st.RecordSyncRunItemContext(ctx, store.SyncRunItem{
		SyncRunID: otherRun, SourceMessageID: "first", Phase: store.SyncRunItemPhaseAttachmentRepair,
		Status: store.SyncRunItemStatusResolved,
	}))
	_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: from.ID, IntoSourceID: middle.ID})
	require.NoError(t, err)
	_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: middle.ID, IntoSourceID: into.ID})
	require.NoError(t, err)
	repairs, err := st.ListDeferredAttachmentRepairsContext(ctx, into.ID)
	require.NoError(t, err)
	require.Len(t, repairs, 2)
	assert.Equal(t, ids[0], repairs[0].MessageID)
	assert.Equal(t, ids[1], repairs[1].MessageID)
	for _, repair := range repairs {
		assert.Contains(t, repair.SourceMessageID, "msgvault-archive:")
		_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET attachment_count = 3, has_attachments = TRUE WHERE id = ?`), repair.MessageID)
		require.NoError(t, err)
		require.NoError(t, st.RecomputeRemoteImageAttachmentStatsContext(ctx, repair.MessageID))
		assertSelectionAttachmentCount(t, st, repair.MessageID, 3)
	}
	newRun, err := st.StartSyncContext(ctx, into.ID, "incremental")
	require.NoError(t, err)
	require.NoError(t, st.RecordSyncRunItemContext(ctx, store.SyncRunItem{
		SyncRunID: newRun, SourceMessageID: repairs[0].SourceMessageID,
		Phase: store.SyncRunItemPhaseAttachmentRepair, Status: store.SyncRunItemStatusResolved,
	}))
	repairs, err = st.ListDeferredAttachmentRepairsContext(ctx, into.ID)
	require.NoError(t, err)
	require.Len(t, repairs, 1)
	assert.Equal(t, ids[1], repairs[0].MessageID)
	var conversationID int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT conversation_id FROM messages WHERE id = ?`), ids[1]).Scan(&conversationID))
	guard := store.MessageIdentityGuard{ID: ids[1], SourceID: into.ID, SourceMessageID: repairs[0].SourceMessageID}
	_, err = st.PersistRepairMessageWithParticipantsContext(ctx, guard, nil, func(_ []int64) *store.MessagePersistData {
		return &store.MessagePersistData{Message: &store.Message{
			SourceID: into.ID, SourceMessageID: guard.SourceMessageID, ConversationID: conversationID, MessageType: "email",
		}}
	})
	require.NoError(t, err)
	repairs, err = st.ListDeferredAttachmentRepairsContext(ctx, into.ID)
	require.NoError(t, err)
	assert.Empty(t, repairs)
}
