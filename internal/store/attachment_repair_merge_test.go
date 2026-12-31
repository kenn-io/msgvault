package store_test

import (
	"testing"

	"go.kenn.io/msgvault/internal/testutil/storetest"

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

func TestDeferredAttachmentRepairsKeepLatestOutcomePerMessage(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	newSource := func(address string) *store.Source {
		t.Helper()
		source, err := st.GetOrCreateSource("gmail", address)
		require.NoError(t, err)
		return source
	}
	completedRun := func(source *store.Source) int64 {
		t.Helper()
		run, err := st.StartSyncContext(ctx, source.ID, "full")
		require.NoError(t, err)
		require.NoError(t, st.CompleteSyncContext(ctx, run, ""))
		return run
	}
	record := func(run int64, sourceMessageID, phase, status, detail string) {
		t.Helper()
		require.NoError(t, st.RecordSyncRunItemContext(ctx, store.SyncRunItem{
			SyncRunID: run, SourceMessageID: sourceMessageID, Phase: phase, Status: status, ErrorMessage: detail,
		}))
	}
	const repair, skipped, resolved = store.SyncRunItemPhaseAttachmentRepair, store.SyncRunItemStatusSkipped, store.SyncRunItemStatusResolved

	retired, account, other := newSource("retired@example.test"), newSource("account@example.test"), newSource("other@example.test")
	retiredRun, accountRun, otherRun := completedRun(retired), completedRun(account), completedRun(other)
	repairs, err := st.ListDeferredAttachmentRepairsContext(ctx, account.ID)
	require.NoError(t, err)
	assert.Empty(t, repairs, "no recorded repairs")

	// The merge replaces provider IDs with archive IDs and keeps the originals.
	merged := map[string]int64{}
	for _, name := range []string{"shared", "current-later", "original-later"} {
		merged[name] = storetest.EmailMergeMessage(t, st, retired.ID, name, nil, false)
	}
	_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: retired.ID, IntoSourceID: account.ID})
	require.NoError(t, err)
	archiveID := func(name string) (id string) {
		t.Helper()
		require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT source_message_id FROM messages WHERE id = ?`), merged[name]).Scan(&id))
		return id
	}
	archived := map[string]int64{}
	for _, name := range []string{"twice", "settled", "reopened", "deleted", "fetch-only", "shared"} {
		archived[name] = storetest.EmailMergeMessage(t, st, account.ID, name, nil, false)
	}
	otherShared := storetest.EmailMergeMessage(t, st, other.ID, "shared", nil, false)

	record(accountRun, "twice", repair, skipped, "twice v1")
	record(accountRun, "settled", repair, skipped, "settled v1")
	record(accountRun, "settled", repair, resolved, "")
	record(accountRun, "reopened", repair, resolved, "")
	record(accountRun, "reopened", repair, skipped, "reopened v2")
	record(accountRun, "deleted", repair, skipped, "deleted v1")
	record(accountRun, "fetch-only", "fetch", skipped, "gone")
	record(accountRun, "not-archived", repair, skipped, "not archived")
	// Three messages share this provider ID. Each keeps its own outcome.
	record(accountRun, "shared", repair, resolved, "")
	record(retiredRun, "shared", repair, skipped, "retired v1")
	record(otherRun, "shared", repair, skipped, "other v1")
	record(retiredRun, "current-later", repair, resolved, "")
	record(accountRun, archiveID("current-later"), repair, skipped, "current v2")
	record(accountRun, archiveID("original-later"), repair, skipped, "current v1")
	record(retiredRun, "original-later", repair, resolved, "")
	record(accountRun, "twice", repair, skipped, "twice v2")
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET deleted_at = CURRENT_TIMESTAMP WHERE id = ?`), archived["deleted"])
	require.NoError(t, err)

	for _, tc := range []struct {
		source *store.Source
		want   []store.DeferredAttachmentRepair
	}{
		{account, []store.DeferredAttachmentRepair{
			{MessageID: archived["reopened"], SourceMessageID: "reopened", Detail: "reopened v2"},
			{MessageID: merged["shared"], SourceMessageID: archiveID("shared"), Detail: "retired v1"},
			{MessageID: merged["current-later"], SourceMessageID: archiveID("current-later"), Detail: "current v2"},
			{MessageID: archived["twice"], SourceMessageID: "twice", Detail: "twice v2"},
		}},
		{other, []store.DeferredAttachmentRepair{{MessageID: otherShared, SourceMessageID: "shared", Detail: "other v1"}}},
		{retired, nil},
	} {
		repairs, err := st.ListDeferredAttachmentRepairsContext(ctx, tc.source.ID)
		require.NoError(t, err)
		assert.Equal(t, tc.want, repairs, tc.source.Identifier)
	}
}
