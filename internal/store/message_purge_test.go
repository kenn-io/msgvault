package store_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func TestNormalizePurgeFilterRejectsInvalidCombinations(t *testing.T) {
	cases := []struct {
		name    string
		filter  store.PurgeFilter
		wantErr string
	}{
		{
			name:    "empty filter",
			filter:  store.PurgeFilter{},
			wantErr: "at least one label or message ID",
		},
		{
			name:    "bare source id without label",
			filter:  store.PurgeFilter{SourceID: 1},
			wantErr: "source ID requires at least one label",
		},
		{
			name:    "negative source id",
			filter:  store.PurgeFilter{SourceID: -1, Labels: []string{"IPCamera"}},
			wantErr: "source ID must be positive",
		},
		{
			name:    "ids combined with label",
			filter:  store.PurgeFilter{Labels: []string{"IPCamera"}, MessageIDs: []int64{1}},
			wantErr: "message IDs cannot be combined",
		},
		{
			name:    "ids combined with source id",
			filter:  store.PurgeFilter{SourceID: 1, MessageIDs: []int64{1}},
			wantErr: "message IDs cannot be combined",
		},
		{
			name:    "blank label",
			filter:  store.PurgeFilter{Labels: []string{"   "}},
			wantErr: "must not be empty",
		},
		{
			name:    "non-positive message id",
			filter:  store.PurgeFilter{MessageIDs: []int64{1, 0}},
			wantErr: "must be positive",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := store.NormalizePurgeFilter(tc.filter)
			require.Error(t, err)
			require.ErrorIs(t, err, store.ErrPurgeFilterInvalid)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestPurgeByLabelAndSourceDeletesAllRowStatesAndCleansDerivedState(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newSQLiteGCFixture(t)

	mboxSrc, err := f.Store.GetOrCreateSource("mbox", "old@example.com")
	require.NoError(err)
	mboxConv, err := f.Store.EnsureConversation(t.Context(), mboxSrc.ID, "mbox-conv-1", "Camera Alerts")
	require.NoError(err)

	sentAt := time.Date(2026, time.January, 10, 12, 0, 0, 0, time.UTC)
	mboxActive, err := f.Store.UpsertMessage(&store.Message{
		SourceID:        mboxSrc.ID,
		ConversationID:  mboxConv,
		SourceMessageID: "mbox-active",
		MessageType:     "email",
		SizeEstimate:    1024,
		SentAt:          sql.NullTime{Time: sentAt.Add(2 * time.Hour), Valid: true},
	})
	require.NoError(err)
	mboxSourceDeleted, err := f.Store.UpsertMessage(&store.Message{
		SourceID:        mboxSrc.ID,
		ConversationID:  mboxConv,
		SourceMessageID: "mbox-deleted",
		MessageType:     "email",
		SizeEstimate:    2048,
		SentAt:          sql.NullTime{Time: sentAt.Add(time.Hour), Valid: true},
	})
	require.NoError(err)
	mboxDedupHidden, err := f.Store.UpsertMessage(&store.Message{
		SourceID:        mboxSrc.ID,
		ConversationID:  mboxConv,
		SourceMessageID: "mbox-dedup",
		MessageType:     "email",
		SizeEstimate:    512,
		SentAt:          sql.NullTime{Time: sentAt.Add(30 * time.Minute), Valid: true},
	})
	require.NoError(err)
	mboxRetained, err := f.Store.UpsertMessage(&store.Message{
		SourceID:        mboxSrc.ID,
		ConversationID:  mboxConv,
		SourceMessageID: "mbox-keep",
		MessageType:     "email",
		Snippet:         sql.NullString{String: "keep me", Valid: true},
		SizeEstimate:    256,
		SentAt:          sql.NullTime{Time: sentAt, Valid: true},
	})
	require.NoError(err)
	gmailSameLabel, err := f.Store.UpsertMessage(&store.Message{
		SourceID:        f.Source.ID,
		ConversationID:  f.ConvID,
		SourceMessageID: "gmail-camera",
		MessageType:     "email",
		SizeEstimate:    4096,
		SentAt:          sql.NullTime{Time: sentAt, Valid: true},
	})
	require.NoError(err)

	require.NoError(f.Store.SetReplyTo(mboxSrc.ID, "mbox-keep", "mbox-active"))
	require.NoError(f.Store.RecomputeConversationStats(mboxSrc.ID))

	require.NoError(f.Store.MarkMessageDeleted(mboxSrc.ID, "mbox-deleted"))
	_, err = f.Store.DB().ExecContext(t.Context(), `
		UPDATE messages SET deleted_at = CURRENT_TIMESTAMP, delete_batch_id = 'dedup-1' WHERE id = ?
	`, mboxDedupHidden)
	require.NoError(err)

	mboxLabelID, err := f.Store.EnsureLabel(t.Context(), mboxSrc.ID, "IPCamera", "IPCamera", "user")
	require.NoError(err)
	for _, id := range []int64{mboxActive, mboxSourceDeleted, mboxDedupHidden} {
		require.NoError(f.Store.ReplaceMessageLabels(id, []int64{mboxLabelID}))
	}
	gmailLabelID, err := f.Store.EnsureLabel(t.Context(), f.Source.ID, "IPCamera", "IPCamera", "user")
	require.NoError(err)
	require.NoError(f.Store.ReplaceMessageLabels(gmailSameLabel, []int64{gmailLabelID}))

	_, err = f.Store.DB().ExecContext(t.Context(), `
		INSERT INTO messages_fts (rowid, message_id, subject, body, from_addr, to_addr, cc_addr)
		VALUES (?, ?, 'camera motion', 'motion detected', '', '', '')
	`, mboxActive, mboxActive)
	require.NoError(err)

	unscopedPlan, err := f.Store.PlanPurgeContext(t.Context(), store.PurgeFilter{
		Labels: []string{"ipcamera"},
	})
	require.NoError(err)
	assert.Equal(int64(4), unscopedPlan.Total)
	assert.Equal(int64(1024+2048+512+4096), unscopedPlan.EstimatedBytes)
	require.Len(unscopedPlan.Sources, 2)

	scopedFilter := store.PurgeFilter{
		SourceID: mboxSrc.ID,
		Labels:   []string{"ipcamera"},
	}
	plan, err := f.Store.PlanPurgeContext(t.Context(), scopedFilter)
	require.NoError(err)
	assert.Equal([]string{"ipcamera"}, plan.Labels)
	assert.Equal(int64(3), plan.Total)
	assert.Equal(int64(1024+2048+512), plan.EstimatedBytes)
	require.Len(plan.Sources, 1)
	assert.Equal(store.PurgeSourceSummary{
		SourceID:           mboxSrc.ID,
		SourceType:         "mbox",
		Identifier:         "old@example.com",
		ActiveCount:        1,
		SourceDeletedCount: 1,
		DedupHiddenCount:   1,
		EstimatedBytes:     1024 + 2048 + 512,
	}, plan.Sources[0])

	revBefore, err := f.Store.DerivedDataRevision()
	require.NoError(err)

	deleted, err := f.Store.ExecutePurgeContext(t.Context(), scopedFilter, plan.Total, plan.Digest)
	require.NoError(err)
	assert.Equal(int64(3), deleted)

	revAfter, err := f.Store.DerivedDataRevision()
	require.NoError(err)
	assert.Equal(revBefore+1, revAfter)

	assert.ElementsMatch([]int64{mboxRetained, gmailSameLabel}, remainingGCMessageIDs(t, f.Store))

	var ftsCount int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM messages_fts WHERE rowid = ?`, mboxActive).Scan(&ftsCount))
	assert.Zero(ftsCount)

	var replyTo sql.NullInt64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(),
		`SELECT reply_to_message_id FROM messages WHERE id = ?`, mboxRetained).Scan(&replyTo))
	assert.False(replyTo.Valid)

	var msgCount int
	var preview sql.NullString
	require.NoError(f.Store.DB().QueryRowContext(t.Context(),
		`SELECT message_count, last_message_preview FROM conversations WHERE id = ?`, mboxConv).Scan(&msgCount, &preview))
	assert.Equal(1, msgCount)
	assert.Equal("keep me", preview.String)
}

func TestPurgeByIDsRetainsManagedDraftAndReportsUnmatchedIDs(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newSQLiteGCFixture(t)

	purgedID := f.NewMessage().WithSourceMessageID("id-purge").Create(t, f.Store)
	require.NoError(f.Store.UpsertMessageRaw(purgedID, []byte("original")))
	require.NoError(f.Store.UpsertMessageRaw(purgedID, []byte("replacement")))
	draftID := f.NewMessage().WithSourceMessageID("id-draft").Create(t, f.Store)
	keptID := f.NewMessage().WithSourceMessageID("id-keep").Create(t, f.Store)

	_, err := f.Store.DB().ExecContext(t.Context(), `
		INSERT INTO gmail_drafts (
			draft_id, source_id, gmail_draft_id, current_message_id,
			current_gmail_message_id, thread_id, revision, created_at, updated_at
		) VALUES ('draft-1', ?, 'g-draft-1', ?, 'id-draft', 'thread-1', 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
	`, f.Source.ID, draftID)
	require.NoError(err)

	filter := store.PurgeFilter{MessageIDs: []int64{purgedID, draftID, 999999}}
	plan, err := f.Store.PlanPurgeContext(t.Context(), filter)
	require.NoError(err)
	assert.Equal(int64(1), plan.Total)
	assert.Equal(int64(2), plan.MissingIDs, "missing ID and retained managed draft are both excluded from the purge count")

	deleted, err := f.Store.ExecutePurgeContext(t.Context(), filter, plan.Total, plan.Digest)
	require.NoError(err)
	assert.Equal(int64(1), deleted)
	assert.ElementsMatch([]int64{draftID, keptID}, remainingGCMessageIDs(t, f.Store))
	var count int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM message_raw_history").Scan(&count))
	assert.Zero(count)
}

func TestExecutePurgeRejectsSubstitutionsWithoutDeleting(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Run("same-count label reassignment", func(t *testing.T) {
		f := newSQLiteGCFixture(t)
		first := f.NewMessage().WithSourceMessageID("drift-1").Create(t, f.Store)
		second := f.NewMessage().WithSourceMessageID("drift-2").Create(t, f.Store)
		labelID, err := f.Store.EnsureLabel(t.Context(), f.Source.ID, "Noise", "Noise", "user")
		require.NoError(err)
		require.NoError(f.Store.ReplaceMessageLabels(first, []int64{labelID}))

		filter := store.PurgeFilter{Labels: []string{"Noise"}}
		plan, err := f.Store.PlanPurgeContext(t.Context(), filter)
		require.NoError(err)
		require.Equal(int64(1), plan.Total)
		require.NotEmpty(plan.Digest)

		// Reassign the label from first to second so the count stays 1.
		require.NoError(f.Store.ReplaceMessageLabels(first, nil))
		require.NoError(f.Store.ReplaceMessageLabels(second, []int64{labelID}))

		deleted, err := f.Store.ExecutePurgeContext(t.Context(), filter, plan.Total, plan.Digest)
		require.ErrorIs(err, store.ErrPurgePlanChanged)
		assert.Zero(deleted)
		assert.ElementsMatch([]int64{first, second}, remainingGCMessageIDs(t, f.Store))
	})

	t.Run("reused highest database ID with different provider identity", func(t *testing.T) {
		f := newSQLiteGCFixture(t)
		kept := f.NewMessage().WithSourceMessageID("keep-1").Create(t, f.Store)
		highest := f.NewMessage().WithSourceMessageID("orig-highest").Create(t, f.Store)

		filter := store.PurgeFilter{MessageIDs: []int64{highest}}
		plan, err := f.Store.PlanPurgeContext(t.Context(), filter)
		require.NoError(err)
		require.Equal(int64(1), plan.Total)

		// Remove the highest row and insert a new message that reuses its ID.
		_, err = f.Store.DB().ExecContext(t.Context(), `DELETE FROM messages WHERE id = ?`, highest)
		require.NoError(err)
		reused := f.NewMessage().WithSourceMessageID("replacement-highest").Create(t, f.Store)
		require.Equal(highest, reused, "SQLite should reuse the freed highest rowid")

		deleted, err := f.Store.ExecutePurgeContext(t.Context(), filter, plan.Total, plan.Digest)
		require.ErrorIs(err, store.ErrPurgePlanChanged)
		assert.Zero(deleted)
		assert.ElementsMatch([]int64{kept, reused}, remainingGCMessageIDs(t, f.Store))
	})
}
