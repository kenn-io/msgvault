package store_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestGCDeletesOnlySourceDeletedMessagesAndVacuumsSQLite(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newSQLiteGCFixture(t)
	active := f.NewMessage().WithSourceMessageID("gc-active").Create(t, f.Store)
	dedupOnly := f.NewMessage().WithSourceMessageID("gc-dedup-only").Create(t, f.Store)
	sourceDeleted := f.NewMessage().WithSourceMessageID("gc-source-deleted").Create(t, f.Store)
	bothMarkers := f.NewMessage().WithSourceMessageID("gc-both-markers").Create(t, f.Store)

	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE messages
		SET deleted_at = CURRENT_TIMESTAMP, delete_batch_id = 'gc-dedup-batch'
		WHERE id IN (?, ?)
	`), dedupOnly, bothMarkers)
	require.NoError(err, "mark dedup-hidden rows")
	require.NoError(f.Store.MarkMessageDeleted(
		f.Source.ID, "gc-source-deleted",
	), "mark source-deleted row")
	require.NoError(f.Store.MarkMessageDeleted(
		f.Source.ID, "gc-both-markers",
	), "mark both-markers row source-deleted")

	largeBody := strings.Repeat("source-deleted payload ", 100_000)
	require.NoError(f.Store.UpsertMessageBody(sourceDeleted,
		sql.NullString{String: largeBody, Valid: true}, sql.NullString{}),
		"store large body for compaction")
	_, err = f.Store.DB().ExecContext(t.Context(), `
		INSERT INTO messages_fts (
			rowid, message_id, subject, body, from_addr, to_addr, cc_addr
		) VALUES (?, ?, 'gc orphan sentinel', '', '', '', '')
	`, sourceDeleted, sourceDeleted)
	require.NoError(err, "index source-deleted message")

	plan, err := f.Store.PlanGCContext(t.Context(), store.GCFilter{})
	require.NoError(err, "PlanGCContext")
	revisionBefore, err := f.Store.DerivedDataRevision()
	require.NoError(err, "DerivedDataRevision before GC")
	assert.Equal(store.GCPlan{
		SourceDeleted:       2,
		DedupHiddenRetained: 1,
		SourceDeletedIDs:    []int64{sourceDeleted, bothMarkers},
	}, plan)

	deleted, err := f.Store.ExecuteGCContext(t.Context(), plan)
	require.NoError(err, "ExecuteGCContext")
	assert.Equal(int64(2), deleted)
	revisionAfter, err := f.Store.DerivedDataRevision()
	require.NoError(err, "DerivedDataRevision after GC")
	assert.Equal(revisionBefore+1, revisionAfter,
		"GC must invalidate caches containing purged messages")
	assert.ElementsMatch([]int64{active, dedupOnly}, remainingGCMessageIDs(t, f.Store))
	var staleFTSRows int64
	require.NoError(f.Store.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM messages_fts WHERE rowid = ?`, sourceDeleted,
	).Scan(&staleFTSRows), "count stale FTS rows")
	assert.Zero(staleFTSRows, "GC must remove FTS rows for purged messages")

	var freeBefore int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `PRAGMA freelist_count`).Scan(&freeBefore),
		"read freelist before vacuum")
	require.Positive(freeBefore, "deleted payload should leave free SQLite pages")
	require.NoError(f.Store.VacuumContext(t.Context()), "VacuumContext")
	var freeAfter int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `PRAGMA freelist_count`).Scan(&freeAfter),
		"read freelist after vacuum")
	assert.Zero(freeAfter, "VACUUM should reclaim free pages")
}

func TestExecuteGCRejectsPlanMismatchWithoutDeleting(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newSQLiteGCFixture(t)
	first := f.NewMessage().WithSourceMessageID("gc-planned").Create(t, f.Store)
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, "gc-planned"),
		"mark planned message deleted")
	plan, err := f.Store.PlanGCContext(t.Context(), store.GCFilter{})
	require.NoError(err, "PlanGCContext")

	second := f.NewMessage().WithSourceMessageID("gc-added-after-plan").Create(t, f.Store)
	require.NoError(f.Store.MarkMessageDeleted(
		f.Source.ID, "gc-added-after-plan",
	), "mark later message deleted")

	deleted, err := f.Store.ExecuteGCContext(t.Context(), plan)
	require.ErrorContains(err, "GC plan changed")
	assert.Zero(deleted)
	assert.ElementsMatch([]int64{first, second}, remainingGCMessageIDs(t, f.Store),
		"optimistic mismatch must roll back every deletion")
}

func TestExecuteGCRejectsSameCountDifferentPopulation(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newSQLiteGCFixture(t)
	planned := f.NewMessage().WithSourceMessageID("gc-planned-swap").Create(t, f.Store)
	replacement := f.NewMessage().WithSourceMessageID("gc-replacement-swap").Create(t, f.Store)
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, "gc-planned-swap"),
		"mark planned message deleted")
	plan, err := f.Store.PlanGCContext(t.Context(), store.GCFilter{})
	require.NoError(err, "PlanGCContext")

	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE messages SET deleted_from_source_at = NULL WHERE id = ?
	`), planned)
	require.NoError(err, "restore originally planned message")
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, "gc-replacement-swap"),
		"mark replacement message deleted")

	deleted, err := f.Store.ExecuteGCContext(t.Context(), plan)
	require.ErrorContains(err, "GC plan changed")
	assert.Zero(deleted)
	assert.ElementsMatch([]int64{planned, replacement}, remainingGCMessageIDs(t, f.Store),
		"same-size population swap must not authorize a different deletion")
}

func TestExecuteGCRecomputesAffectedConversationStats(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newSQLiteGCFixture(t)
	firstAt := time.Date(2026, time.January, 2, 3, 4, 0, 0, time.UTC)
	retained := f.NewMessage().
		WithSourceMessageID("gc-conversation-retained").
		WithSnippet("retained preview").
		WithSentAt(firstAt).
		Create(t, f.Store)
	purged := f.NewMessage().
		WithSourceMessageID("gc-conversation-purged").
		WithSnippet("purged preview").
		WithSentAt(firstAt.Add(time.Hour)).
		Create(t, f.Store)
	require.NoError(f.Store.RecomputeConversationStats(f.Source.ID),
		"seed conversation stats")
	require.NoError(f.Store.MarkMessageDeleted(
		f.Source.ID, "gc-conversation-purged",
	), "mark latest conversation message deleted")

	plan, err := f.Store.PlanGCContext(t.Context(), store.GCFilter{})
	require.NoError(err, "PlanGCContext")
	deleted, err := f.Store.ExecuteGCContext(t.Context(), plan)
	require.NoError(err, "ExecuteGCContext")
	assert.Equal(int64(1), deleted)
	assert.ElementsMatch([]int64{retained}, remainingGCMessageIDs(t, f.Store))

	var messageCount int
	var lastMessageAt sql.NullTime
	var preview sql.NullString
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT message_count, last_message_at, last_message_preview
		FROM conversations WHERE id = ?
	`), f.ConvID).Scan(&messageCount, &lastMessageAt, &preview),
		"read recomputed conversation stats")
	assert.Equal(1, messageCount)
	assert.Equal(firstAt, lastMessageAt.Time)
	assert.Equal("retained preview", preview.String)
	assert.NotEqual(purged, retained)
}

func TestExecuteGCClearsSurvivingRepliesToSourceDeletedMessages(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newSQLiteGCFixture(t)
	parent := f.NewMessage().WithSourceMessageID("gc-deleted-parent").Create(t, f.Store)
	reply := f.NewMessage().WithSourceMessageID("gc-surviving-reply").Create(t, f.Store)
	require.NoError(f.Store.SetReplyTo(
		f.Source.ID, "gc-surviving-reply", "gc-deleted-parent",
	), "link surviving reply to deleted parent")
	require.NoError(f.Store.MarkMessageDeleted(
		f.Source.ID, "gc-deleted-parent",
	), "mark reply parent source-deleted")

	plan, err := f.Store.PlanGCContext(t.Context(), store.GCFilter{})
	require.NoError(err, "PlanGCContext")
	deleted, err := f.Store.ExecuteGCContext(t.Context(), plan)
	require.NoError(err, "ExecuteGCContext")
	assert.Equal(int64(1), deleted)
	assert.ElementsMatch([]int64{reply}, remainingGCMessageIDs(t, f.Store))

	var replyTo sql.NullInt64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT reply_to_message_id FROM messages WHERE id = ?`), reply).Scan(&replyTo),
		"read surviving reply pointer")
	assert.False(replyTo.Valid, "GC must clear the pointer to the purged parent")
	assert.NotEqual(parent, replyTo.Int64)
}

func TestQuestionDecisionDoesNotHideReusedMessageID(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newSQLiteGCFixture(t)
	now := time.Date(2026, time.October, 19, 12, 0, 0, 0, time.UTC)
	questionAt := now.Add(-4 * 24 * time.Hour)
	question := f.PersistEmail(storetest.EmailSpec{
		Thread: "loop-gc", From: "alex@example.test", To: []string{storetest.OwnerAddress},
		Body: "Can you send the invoice?", SentAt: questionAt,
	})
	_, err := loops.Done(t.Context(), f.Store, question, nil, now)
	require.NoError(err)
	sourceMessageID, err := f.Store.GetMessageSourceID(t.Context(), question)
	require.NoError(err)
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, sourceMessageID))
	plan, err := f.Store.PlanGCContext(t.Context(), store.GCFilter{})
	require.NoError(err)
	assert.Equal(int64(1), plan.SourceDeleted)
	deleted, err := f.Store.ExecuteGCContext(t.Context(), plan)
	require.NoError(err)
	assert.Equal(int64(1), deleted)

	replacement := f.PersistEmail(storetest.EmailSpec{
		Thread: "loop-gc", From: "alex@example.test", To: []string{storetest.OwnerAddress},
		Body: "Can you send a new invoice?", SentAt: questionAt,
	})
	require.Equal(question, replacement, "SQLite reused the purged question ID")
	result, err := loops.List(t.Context(), f.Store, loops.Options{}, now)
	require.NoError(err)
	require.Len(result.Loops, 1, "a distinct question remains visible after the marked question was purged")
	assert.Equal(replacement, result.Loops[0].Anchor.ID)
	assert.Len(result.Loops[0].Questions, 1, "the replacement has no inherited decision")
}

func TestGCWithLabelFilterPurgesOnlyMatchingSourceDeletedMessages(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newSQLiteGCFixture(t)

	spamLabelID, err := f.Store.EnsureLabel(t.Context(), f.Source.ID, "SPAM", "SPAM", "system")
	require.NoError(err, "ensure SPAM label")
	unicodeLabelID, err := f.Store.EnsureLabel(t.Context(), f.Source.ID, "INDESIRABLES", "Indésirables", "user")
	require.NoError(err, "ensure Unicode label")
	trashLabelID, err := f.Store.EnsureLabel(t.Context(), f.Source.ID, "TRASH", "TRASH", "system")
	require.NoError(err, "ensure TRASH label")
	notSpamLabelID, err := f.Store.EnsureLabel(t.Context(), f.Source.ID, "NOT_SPAM", "Not SPAM", "user")
	require.NoError(err, "ensure Not SPAM label")

	attachLabel := func(msgID, labelID int64) {
		t.Helper()
		_, execErr := f.Store.DB().ExecContext(
			t.Context(),
			`INSERT INTO message_labels (message_id, label_id) VALUES (?, ?)`,
			msgID, labelID,
		)
		require.NoError(execErr, "attach label %d to message %d", labelID, msgID)
	}

	spamDeleted := f.NewMessage().WithSourceMessageID("gc-spam-deleted").Create(t, f.Store)
	unicodeDeleted := f.NewMessage().WithSourceMessageID("gc-unicode-deleted").Create(t, f.Store)
	spamActive := f.NewMessage().WithSourceMessageID("gc-spam-active").Create(t, f.Store)
	spamDedupOnly := f.NewMessage().WithSourceMessageID("gc-spam-dedup").Create(t, f.Store)
	trashDeleted := f.NewMessage().WithSourceMessageID("gc-trash-deleted").Create(t, f.Store)
	notSpamDeleted := f.NewMessage().WithSourceMessageID("gc-not-spam-deleted").Create(t, f.Store)
	unlabeledDeleted := f.NewMessage().WithSourceMessageID("gc-unlabeled-deleted").Create(t, f.Store)

	attachLabel(spamDeleted, spamLabelID)
	attachLabel(unicodeDeleted, unicodeLabelID)
	attachLabel(spamActive, spamLabelID)
	attachLabel(spamDedupOnly, spamLabelID)
	attachLabel(trashDeleted, trashLabelID)
	attachLabel(notSpamDeleted, notSpamLabelID)

	for _, sourceMsgID := range []string{
		"gc-spam-deleted",
		"gc-unicode-deleted",
		"gc-trash-deleted",
		"gc-not-spam-deleted",
		"gc-unlabeled-deleted",
	} {
		require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, sourceMsgID), "mark %s deleted", sourceMsgID)
	}
	_, err = f.Store.DB().ExecContext(t.Context(), `
		UPDATE messages
		SET deleted_at = CURRENT_TIMESTAMP, delete_batch_id = 'gc-dedup-batch'
		WHERE id = ?
	`, spamDedupOnly)
	require.NoError(err, "mark dedup-only row")

	plan, err := f.Store.PlanGCContext(t.Context(), store.GCFilter{
		Labels: []string{"spam", "INDÉSIRABLES", "SPAM"},
	})
	require.NoError(err, "PlanGCContext")
	assert.Equal(store.GCPlan{
		Labels:                []string{"INDÉSIRABLES", "spam"},
		SourceDeleted:         2,
		SourceDeletedRetained: 3,
		DedupHiddenRetained:   1,
		SourceDeletedIDs:      []int64{spamDeleted, unicodeDeleted},
	}, plan)

	deleted, err := f.Store.ExecuteGCContext(t.Context(), plan)
	require.NoError(err, "ExecuteGCContext")
	assert.Equal(int64(2), deleted)
	assert.ElementsMatch(
		[]int64{spamActive, spamDedupOnly, trashDeleted, notSpamDeleted, unlabeledDeleted},
		remainingGCMessageIDs(t, f.Store),
		"only matching source-deleted messages should be purged",
	)
}

func TestGCWithLabelFilterScopesSideEffectsToPurgedMessages(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newSQLiteGCFixture(t)

	spamLabelID, err := f.Store.EnsureLabel(t.Context(), f.Source.ID, "SPAM", "SPAM", "system")
	require.NoError(err)
	trashLabelID, err := f.Store.EnsureLabel(t.Context(), f.Source.ID, "TRASH", "TRASH", "system")
	require.NoError(err)

	spamConvID, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "spam-thread", "Spam Thread")
	require.NoError(err)
	trashConvID, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "trash-thread", "Trash Thread")
	require.NoError(err)

	baseTime := time.Date(2026, time.January, 5, 10, 0, 0, 0, time.UTC)
	insertInConv := func(convID int64, sourceMsgID, snippet string, sentAt time.Time) int64 {
		t.Helper()
		id, insertErr := f.Store.UpsertMessage(&store.Message{
			ConversationID:  convID,
			SourceID:        f.Source.ID,
			SourceMessageID: sourceMsgID,
			MessageType:     store.MessageTypeEmail,
			Snippet:         sql.NullString{String: snippet, Valid: true},
			SentAt:          sql.NullTime{Time: sentAt, Valid: true},
		})
		require.NoError(insertErr, "insert %s", sourceMsgID)
		return id
	}
	spamParent := insertInConv(spamConvID, "gc-spam-parent", "spam parent", baseTime)
	spamReply := insertInConv(spamConvID, "gc-spam-reply", "spam reply", baseTime.Add(time.Minute))
	trashParent := insertInConv(trashConvID, "gc-trash-parent", "trash parent", baseTime)
	trashReply := insertInConv(trashConvID, "gc-trash-reply", "trash reply", baseTime.Add(time.Minute))

	_, err = f.Store.DB().ExecContext(t.Context(), `
		INSERT INTO message_labels (message_id, label_id) VALUES (?, ?), (?, ?)
	`, spamParent, spamLabelID, trashParent, trashLabelID)
	require.NoError(err)
	require.NoError(f.Store.SetReplyTo(f.Source.ID, "gc-spam-reply", "gc-spam-parent"))
	require.NoError(f.Store.SetReplyTo(f.Source.ID, "gc-trash-reply", "gc-trash-parent"))
	require.NoError(f.Store.RecomputeConversationStats(f.Source.ID))
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, "gc-spam-parent"))
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, "gc-trash-parent"))

	for _, id := range []int64{spamParent, trashParent} {
		_, err = f.Store.DB().ExecContext(t.Context(), `
			INSERT INTO messages_fts (
				rowid, message_id, subject, body, from_addr, to_addr, cc_addr
			) VALUES (?, ?, 'gc sentinel', '', '', '', '')
		`, id, id)
		require.NoError(err)
	}

	syncID, err := f.Store.StartSync(f.Source.ID, "incremental")
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), `
		INSERT INTO sync_run_items (sync_run_id, source_message_id, phase, status, error_kind, error_message)
		VALUES
			(?, 'gc-spam-parent', 'ingest', 'error', 'attachment_error', 'incomplete'),
			(?, 'gc-trash-parent', 'ingest', 'error', 'attachment_error', 'incomplete')
	`, syncID, syncID)
	require.NoError(err)

	plan, err := f.Store.PlanGCContext(t.Context(), store.GCFilter{Labels: []string{"SPAM"}})
	require.NoError(err)
	assert.Equal(int64(1), plan.SourceDeleted)
	assert.Equal(int64(1), plan.SourceDeletedRetained)

	deleted, err := f.Store.ExecuteGCContext(t.Context(), plan)
	require.NoError(err)
	assert.Equal(int64(1), deleted)

	var spamFTS, trashFTS int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages_fts WHERE rowid = ?`, spamParent).Scan(&spamFTS))
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages_fts WHERE rowid = ?`, trashParent).Scan(&trashFTS))
	assert.Zero(spamFTS, "purged SPAM message FTS row must be removed")
	assert.Equal(int64(1), trashFTS, "retained TRASH message FTS row must remain")

	var spamReplyTo, trashReplyTo sql.NullInt64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT reply_to_message_id FROM messages WHERE id = ?`, spamReply).Scan(&spamReplyTo))
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT reply_to_message_id FROM messages WHERE id = ?`, trashReply).Scan(&trashReplyTo))
	assert.False(spamReplyTo.Valid, "reply pointer to purged SPAM parent must be cleared")
	assert.True(trashReplyTo.Valid && trashReplyTo.Int64 == trashParent, "reply pointer to retained TRASH parent must remain")

	var spamItemStatus, trashItemStatus string
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT status FROM sync_run_items WHERE source_message_id = 'gc-spam-parent'`).Scan(&spamItemStatus))
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT status FROM sync_run_items WHERE source_message_id = 'gc-trash-parent'`).Scan(&trashItemStatus))
	assert.Equal("skipped", spamItemStatus, "attachment_error for purged SPAM message must be retired")
	assert.Equal("error", trashItemStatus, "attachment_error for retained TRASH message must remain")

	var spamConvCount, trashConvCount int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT message_count FROM conversations WHERE id = ?`, spamConvID).Scan(&spamConvCount))
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT message_count FROM conversations WHERE id = ?`, trashConvID).Scan(&trashConvCount))
	assert.Equal(1, spamConvCount)
	assert.Equal(2, trashConvCount)
}

func TestExecuteGCWithLabelFilterRejectsLabelChangeAfterPlan(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newSQLiteGCFixture(t)

	spamLabelID, err := f.Store.EnsureLabel(t.Context(), f.Source.ID, "SPAM", "SPAM", "system")
	require.NoError(err)
	first := f.NewMessage().WithSourceMessageID("gc-spam-first").Create(t, f.Store)
	second := f.NewMessage().WithSourceMessageID("gc-spam-second").Create(t, f.Store)
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, "gc-spam-first"))
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, "gc-spam-second"))
	_, err = f.Store.DB().ExecContext(t.Context(), `INSERT INTO message_labels (message_id, label_id) VALUES (?, ?)`, first, spamLabelID)
	require.NoError(err)

	plan, err := f.Store.PlanGCContext(t.Context(), store.GCFilter{Labels: []string{"SPAM"}})
	require.NoError(err)

	// Swap which source-deleted message carries SPAM after planning.
	_, err = f.Store.DB().ExecContext(t.Context(), `DELETE FROM message_labels WHERE message_id = ?`, first)
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), `INSERT INTO message_labels (message_id, label_id) VALUES (?, ?)`, second, spamLabelID)
	require.NoError(err)

	deleted, err := f.Store.ExecuteGCContext(t.Context(), plan)
	require.ErrorContains(err, "GC plan changed")
	assert.Zero(deleted)
	assert.ElementsMatch([]int64{first, second}, remainingGCMessageIDs(t, f.Store))
}

func TestGCLabelFilterKeepsSurroundingSpaces(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newSQLiteGCFixture(t)

	plainLabelID, err := f.Store.EnsureLabel(t.Context(), f.Source.ID, "Label_1", "Spam", "user")
	require.NoError(err)
	spacedLabelID, err := f.Store.EnsureLabel(t.Context(), f.Source.ID, "Label_2", " Spam", "user")
	require.NoError(err)
	plainDeleted := f.NewMessage().WithSourceMessageID("gc-plain-spam").Create(t, f.Store)
	spacedDeleted := f.NewMessage().WithSourceMessageID("gc-spaced-spam").Create(t, f.Store)
	_, err = f.Store.DB().ExecContext(t.Context(), `
		INSERT INTO message_labels (message_id, label_id) VALUES (?, ?), (?, ?)
	`, plainDeleted, plainLabelID, spacedDeleted, spacedLabelID)
	require.NoError(err)
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, "gc-plain-spam"))
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, "gc-spaced-spam"))

	plan, err := f.Store.PlanGCContext(t.Context(), store.GCFilter{Labels: []string{" Spam"}})
	require.NoError(err)
	assert.Equal([]string{" Spam"}, plan.Labels)
	assert.Equal([]int64{spacedDeleted}, plan.SourceDeletedIDs)

	deleted, err := f.Store.ExecuteGCContext(t.Context(), plan)
	require.NoError(err)
	assert.Equal(int64(1), deleted)
	assert.Equal([]int64{plainDeleted}, remainingGCMessageIDs(t, f.Store),
		"a filter with surrounding spaces must not purge the label without them")
}

func TestGCRejectsEmptyLabelFilter(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newSQLiteGCFixture(t)
	deletedID := f.NewMessage().WithSourceMessageID("gc-must-survive").Create(t, f.Store)
	require.NoError(f.Store.MarkMessageDeleted(f.Source.ID, "gc-must-survive"))

	_, err := f.Store.PlanGCContext(t.Context(), store.GCFilter{Labels: []string{"   "}})
	require.ErrorContains(err, "must not be empty")

	deleted, err := f.Store.ExecuteGCContext(t.Context(), store.GCPlan{
		Labels:           []string{""},
		SourceDeleted:    1,
		SourceDeletedIDs: []int64{deletedID},
	})
	require.ErrorContains(err, "must not be empty")
	assert.Zero(deleted)
	assert.Equal([]int64{deletedID}, remainingGCMessageIDs(t, f.Store),
		"blank label filter must fail closed without deleting rows")
}

func newSQLiteGCFixture(t *testing.T) *storetest.Fixture {
	t.Helper()
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "test@example.com")
	require.NoError(t, err, "setup source")
	convID, err := st.EnsureConversation(t.Context(), source.ID, "default-thread", "Default Thread")
	require.NoError(t, err, "setup conversation")
	return &storetest.Fixture{T: t, Store: st, Source: source, ConvID: convID}
}

func remainingGCMessageIDs(t *testing.T, st *store.Store) []int64 {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `SELECT id FROM messages ORDER BY id`)
	require.NoError(t, err, "list remaining messages")
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id), "scan remaining message")
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err(), "iterate remaining messages")
	return ids
}
func TestGCRetiresOnlyPurgedMboxErrors(t *testing.T) {
	f := newSQLiteGCFixture(t)
	purged := "mbox-" + strings.Repeat("a", 64)
	retained := "mbox-" + strings.Repeat("b", 64)
	shared := "mbox-" + strings.Repeat("c", 64)
	f.NewMessage().WithSourceMessageID(purged+"-1").Create(t, f.Store)
	f.NewMessage().WithSourceMessageID(retained+"-2").Create(t, f.Store)
	f.NewMessage().WithSourceMessageID(shared+"-3").Create(t, f.Store)
	f.NewMessage().WithSourceMessageID(shared+"-4").Create(t, f.Store)
	require.NoError(t, f.Store.MarkMessageDeleted(f.Source.ID, shared+"-3"))
	require.NoError(t, f.Store.MarkMessageDeleted(f.Source.ID, purged+"-1"))
	run, err := f.Store.StartSync(f.Source.ID, "import-mbox")
	require.NoError(t, err)
	for i, id := range []string{purged, retained, shared} {
		failureID := fmt.Sprintf("mbox-read-file-%s-%s-%d-%s", strings.Repeat("d", 64), strings.Repeat("e", 64), i+1, strings.TrimPrefix(id, "mbox-"))
		require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: failureID, Phase: "ingest", Status: "error", ErrorKind: "mbox_ingest:disk_full"}))
	}
	require.NoError(t, f.Store.CompleteSync(run, ""))
	plan, err := f.Store.PlanGCContext(t.Context(), store.GCFilter{})
	require.NoError(t, err)
	_, err = f.Store.ExecuteGCContext(t.Context(), plan)
	require.NoError(t, err)
	items, err := f.Store.ListUnresolvedSyncItemErrors(t.Context(), f.Source.ID)
	require.NoError(t, err)
	require.Len(t, items, 2)
	assert.Contains(t, items[0].SourceMessageID+items[1].SourceMessageID, strings.TrimPrefix(retained, "mbox-"))
	assert.Contains(t, items[0].SourceMessageID+items[1].SourceMessageID, strings.TrimPrefix(shared, "mbox-"))
	groups, err := f.Store.SummarizeUnresolvedItems(t.Context(), f.Source.ID, false)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	assert.Equal(t, int64(2), groups[0].Count)
}
