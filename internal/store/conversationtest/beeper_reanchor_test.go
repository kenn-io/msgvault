package conversationtest

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestApplyBeeperReanchorRetiresRekeysAndClearsMarkerAtomically(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	ctx := t.Context()
	st := testutil.NewTestStore(t)

	src, err := st.GetOrCreateSourceContext(ctx, "beeper", "signal")
	require.NoError(err)
	conv, err := st.EnsureConversationWithTypeContext(ctx, src.ID, "!chat:beeper.local", "direct_chat", "Chat")
	require.NoError(err)

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	m1, err := st.UpsertMessageContext(ctx, &store.Message{
		SourceID: src.ID, ConversationID: conv, SourceMessageID: "1",
		MessageType: "beeper", SentAt: sql.NullTime{Time: base, Valid: true},
	})
	require.NoError(err)
	m2, err := st.UpsertMessageContext(ctx, &store.Message{
		SourceID: src.ID, ConversationID: conv, SourceMessageID: "2",
		MessageType: "beeper", SentAt: sql.NullTime{Time: base.Add(time.Minute), Valid: true},
	})
	require.NoError(err)
	m3, err := st.UpsertMessageContext(ctx, &store.Message{
		SourceID: src.ID, ConversationID: conv, SourceMessageID: "3",
		MessageType: "beeper", SentAt: sql.NullTime{Time: base.Add(2 * time.Minute), Valid: true},
	})
	require.NoError(err)

	require.NoError(st.SetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(src.ID), "reanchor needed"))

	// Swap IDs across rows ("2" -> "3", "3" -> "2") while retiring "1" to prove
	// no UNIQUE(source_id, source_message_id) collision occurs and no row is deleted.
	res, err := st.ApplyBeeperReanchor(ctx, src.ID, store.BeeperReanchorApply{
		Rekeys: []store.BeeperMessageRekey{
			{MessageID: m2, NewSourceMessageID: "3"},
			{MessageID: m3, NewSourceMessageID: "2"},
		},
		SyncStateJSON: `{"chats":{"!chat:beeper.local":{"newest":"2","done":true}}}`,
	})
	require.NoError(err)
	assert.Equal(int64(3), res.RetiredCount)
	assert.Equal(int64(2), res.RekeyedCount)
	assert.Positive(res.SyncRunID)
	syncs, err := st.LastSourceSyncsContext(ctx)
	require.NoError(err)
	assert.NotContains(syncs, src.ID, "a cursor repair fetches no messages")

	// Marker is cleared.
	_, marked, err := st.GetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(src.ID))
	require.NoError(err)
	assert.False(marked)

	// All 3 messages are preserved with updated IDs.
	var total int
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), src.ID).Scan(&total))
	assert.Equal(3, total)

	idOf := func(dbID int64) string {
		var sid string
		require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT source_message_id FROM messages WHERE id = ?`), dbID).Scan(&sid))
		return sid
	}
	assert.Equal(fmt.Sprintf("msgvault-invalidated:%d", m1), idOf(m1))
	assert.Equal("3", idOf(m2))
	assert.Equal("2", idOf(m3))

	// ListRecentMessagesForSource excludes retired pre-reanchor rows.
	recent, err := st.ListRecentMessagesForSource(ctx, src.ID, 10)
	require.NoError(err)
	require.Len(recent, 2)
	assert.Equal("2", recent[0].SourceMessageID)
	assert.Equal("3", recent[1].SourceMessageID)

	// Last successful sync carries the new state.
	lastOK, err := st.GetLastSuccessfulSyncContext(ctx, src.ID)
	require.NoError(err)
	assert.Equal(res.SyncRunID, lastOK.ID)
	assert.JSONEq(`{"chats":{"!chat:beeper.local":{"newest":"2","done":true}}}`, lastOK.CursorAfter.String)
}

func TestApplyBeeperReanchorRejectsRunningSyncAndNonBeeperSource(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	ctx := t.Context()
	st := testutil.NewTestStore(t)

	gmailSrc, err := st.GetOrCreateSourceContext(ctx, "gmail", "alice@example.com")
	require.NoError(err)
	_, err = st.ApplyBeeperReanchor(ctx, gmailSrc.ID, store.BeeperReanchorApply{SyncStateJSON: `{}`})
	require.ErrorIs(err, store.ErrSourceSettingsInvalid)

	beeperSrc, err := st.GetOrCreateSourceContext(ctx, "beeper", "signal")
	require.NoError(err)
	runID, err := st.StartSyncContext(ctx, beeperSrc.ID, "beeper")
	require.NoError(err)
	t.Cleanup(func() { _ = st.FailSyncContext(context.WithoutCancel(t.Context()), runID, "cleanup") })

	_, err = st.ApplyBeeperReanchor(ctx, beeperSrc.ID, store.BeeperReanchorApply{SyncStateJSON: `{}`})
	require.ErrorIs(err, store.ErrSyncAlreadyRunning)
	assert.Contains(err.Error(), "sync already running")
}

func TestApplyBeeperReanchorRecoversAbandonedRunningSync(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	ctx := t.Context()
	st := testutil.NewTestStore(t)

	beeperSrc, err := st.GetOrCreateSourceContext(ctx, "beeper", "signal")
	require.NoError(err)
	require.NoError(st.SetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(beeperSrc.ID), "reanchor needed"))

	// Simulate a worker that exited after marking re-anchor required without
	// failing its sync_runs row (no process holds the sync execution lock).
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		INSERT INTO sync_runs (source_id, sync_type, started_at, status)
		VALUES (?, 'beeper', CURRENT_TIMESTAMP, 'running')
	`), beeperSrc.ID)
	require.NoError(err)

	res, err := st.ApplyBeeperReanchor(ctx, beeperSrc.ID, store.BeeperReanchorApply{
		SyncStateJSON: `{"chats":{}}`,
	})
	require.NoError(err, "abandoned running sync without an active lock must be recovered before re-anchoring")
	assert.Positive(res.SyncRunID)

	var stillRunning int
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM sync_runs WHERE source_id = ? AND status = 'running'`), beeperSrc.ID).Scan(&stillRunning))
	assert.Equal(0, stillRunning)
}
