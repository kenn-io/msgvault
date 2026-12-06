package store_test

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestVisualColdPolicyCleanupRepairsProgressAndUnpreparedClaims(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := storetest.New(t)
	ctx := t.Context()
	f.Store.DB().SetMaxOpenConns(1)
	visual := createVisualGeneration(t, f)
	owner, _, fence := createVisualOwner(t, f, "unprepared-owner")
	_ = claimVisualOwner(t, f, visual.ID, owner, "pending", fence)
	consumer, _, err := f.Store.RegisterAttachmentChangeConsumer(ctx, "visual/"+visual.Fingerprint)
	requirements.NoError(err)
	requirements.NoError(f.Store.CompleteAttachmentChangeReconciliation(ctx, consumer.ConsumerKey, consumer.BaselineSequence))
	requirements.NoError(f.Store.AdvanceVisualGenerationSourceFence(ctx, visual.ID, fence))
	// A later attachment change moves the journal past the consumer baseline.
	later := f.CreateMessage("later-attachment")
	requirements.NoError(f.Store.UpsertAttachmentRecord(ctx, later, store.AttachmentWrite{ContentHash: fmt.Sprintf("%064x", 77), Filename: "later.png", StoragePath: "later", State: "stored"}))
	var journalEnd int64
	requirements.NoError(f.Store.DB().QueryRowContext(ctx, `SELECT COALESCE(MAX(sequence),0) FROM attachment_change_log`).Scan(&journalEnd))
	requirements.Greater(journalEnd, consumer.BaselineSequence)
	requirements.NoError(f.Store.SetConversationPolicyOverride(ctx, f.Source.ID, "default-thread", conversationpolicy.Cold))
	requirements.NoError(f.Store.ReconcileConversationPolicyMediaProgress(ctx))
	current, err := f.Store.GetVisualGeneration(ctx, visual.ID)
	requirements.NoError(err)
	assertions.Zero(current.SourceFence)
	consumer, _, err = f.Store.RegisterAttachmentChangeConsumer(ctx, consumer.ConsumerKey)
	requirements.NoError(err)
	assertions.False(consumer.ReconciliationComplete)
	assertions.GreaterOrEqual(consumer.BaselineSequence, journalEnd, "the reopened scan starts at the current journal boundary")
	assertions.Equal(consumer.BaselineSequence, consumer.LastSequence)
	var claims int
	requirements.NoError(f.Store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM visual_work_claims`).Scan(&claims))
	assertions.Zero(claims, "claim-only work must not survive exclusion")
	requirements.NoError(f.Store.SetConversationPolicyOverride(ctx, f.Source.ID, "default-thread", conversationpolicy.Full))
	_ = claimVisualOwner(t, f, visual.ID, owner, "fresh", fence)
}

func TestVisualColdPolicyCleanupPreservesCurrentClaimAcrossBatches(t *testing.T) {
	requirements := require.New(t)

	f := storetest.New(t)
	ctx := t.Context()
	f.Store.DB().SetMaxOpenConns(1)
	generation := createVisualGeneration(t, f)
	owner, _, fence := createVisualOwner(t, f, "many-old-claims")
	current := claimVisualOwner(t, f, generation.ID, owner, "current", fence)
	// Persisted retry revisions share one owner; only their source stamps are stale.
	tx, err := f.Store.DB().BeginTx(ctx, nil)
	requirements.NoError(err)
	for i := range 501 {
		_, err = tx.ExecContext(ctx, f.Store.Rebind(`INSERT INTO visual_work_claims(generation_id,message_id,blob_hash,media_input_key,proposed_revision,lease_owner,lease_expires_at,fencing_token,source_fence,claimed_content_stamp) SELECT generation_id,message_id,blob_hash,media_input_key,?,lease_owner,lease_expires_at,fencing_token,source_fence,'obsolete-stamp' FROM visual_work_claims WHERE proposed_revision='current'`), fmt.Sprintf("stale-%03d", i))
		requirements.NoError(err)
	}
	requirements.NoError(tx.Commit())
	requirements.NoError(f.Store.ReconcileConversationPolicyMediaProgress(ctx))
	var count int
	requirements.NoError(f.Store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM visual_work_claims`).Scan(&count))
	assert.Equal(t, 1, count, "all 501 stale rows disappear, current same-owner revision survives")
	requirements.NoError(f.Store.RenewVisualWork(ctx, current, time.Now().UTC(), time.Minute))
}

// An archive that classified rooms before derived cleanup existed has cold
// rooms but no cleanup target. Opening it must leave cleanup pending.
func TestConversationPolicyCleanupSeededForArchiveWithColdRooms(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	ctx := t.Context()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "synthetic:upgrade")
	requirements.NoError(err)
	_, err = st.EnsureConversation(t.Context(), source.ID, "room", "Room")
	requirements.NoError(err)
	requirements.NoError(st.SetConversationPolicyOverride(ctx, source.ID, "room", conversationpolicy.Cold))
	_, err = st.DB().ExecContext(ctx, `DELETE FROM archive_metadata WHERE key IN ('conversation_policy_revision','conversation_policy_cleanup_revision','conversation_policy_cleaned_revision')`)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`DELETE FROM applied_migrations WHERE name = ?`), "conversation_policy_cleanup_seed_v1")
	requirements.NoError(err)
	_, pending, err := st.ConversationPolicyCleanupPending(ctx)
	requirements.NoError(err)
	requirements.False(pending, "the simulated upgrade starts without a cleanup target")

	requirements.NoError(st.InitSchema())
	target, pending, err := st.ConversationPolicyCleanupPending(ctx)
	requirements.NoError(err)
	assertions.True(pending)
	acknowledged, err := st.AcknowledgeConversationPolicyCleanup(ctx, target)
	requirements.NoError(err)
	requirements.True(acknowledged)

	requirements.NoError(st.SetConversationPolicyOverride(ctx, source.ID, "room", conversationpolicy.Full))
	_, pending, err = st.ConversationPolicyCleanupPending(ctx)
	requirements.NoError(err)
	assertions.True(pending, "a later transition moves the target past the acknowledged seed")
}

// A message that leaves a full room for a cold one changes no room tier, yet
// its text lives in the vectors of its old window. Cleanup must start anyway.
func TestConversationPolicyCleanupScheduledWhenMessageLeavesFullRoom(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	ctx := t.Context()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "synthetic:move")
	requirements.NoError(err)
	rooms := map[string]int64{}
	for name, tier := range map[string]conversationpolicy.Tier{"full": conversationpolicy.Full, "other-full": conversationpolicy.Full, "cold": conversationpolicy.Cold} {
		rooms[name], err = st.EnsureConversation(t.Context(), source.ID, name, name)
		requirements.NoError(err)
		requirements.NoError(st.SetConversationPolicyOverride(ctx, source.ID, name, tier))
	}
	move := func(room string) bool {
		t.Helper()
		_, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: rooms[room], SourceMessageID: "moved", MessageType: "slack"})
		requirements.NoError(err)
		target, pending, err := st.ConversationPolicyCleanupPending(ctx)
		requirements.NoError(err)
		if pending {
			acknowledged, err := st.AcknowledgeConversationPolicyCleanup(ctx, target)
			requirements.NoError(err)
			requirements.True(acknowledged)
		}
		return pending
	}
	move("full")
	assertions.False(move("other-full"), "a move between full rooms changes no eligibility")
	assertions.True(move("cold"), "leaving a full room for a cold one needs cleanup")
	assertions.False(move("cold"), "an unchanged room is not a move")
}

// Search accepts a vector while its message revision matches. A moved
// message's former window siblings must stop matching before cleanup runs,
// while unrelated groups in the same room stay valid.
func TestConversationPolicyMoveRevokesOldWindowContext(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	ctx := t.Context()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("beeper", "synthetic:move-context")
	requirements.NoError(err)
	rooms := map[string]int64{}
	for name, tier := range map[string]conversationpolicy.Tier{"full": conversationpolicy.Full, "cold": conversationpolicy.Cold} {
		rooms[name], err = st.EnsureConversation(t.Context(), source.ID, name, name)
		requirements.NoError(err)
		requirements.NoError(st.SetConversationPolicyOverride(ctx, source.ID, name, tier))
	}
	day := time.Date(2026, 8, 8, 9, 0, 0, 0, time.UTC)
	sibling, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: rooms["full"], SourceMessageID: "sibling",
		MessageType: "beeper", SentAt: sql.NullTime{Time: day, Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(st.UpsertMessageBody(sibling, sql.NullString{String: "sibling text", Valid: true}, sql.NullString{}))
	moved, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: rooms["full"], SourceMessageID: "moved",
		MessageType: "beeper", SentAt: sql.NullTime{Time: day.Add(time.Minute), Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(st.UpsertMessageBody(moved, sql.NullString{String: "moved text", Valid: true}, sql.NullString{}))
	requirements.NoError(st.SetEmbedGen(ctx, []int64{sibling}, 73))
	var before int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT embedding_revision FROM messages WHERE id=?`), sibling).Scan(&before))
	inFlight, err := st.CaptureConversationPolicyWork(ctx)
	requirements.NoError(err)

	_, err = st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: rooms["cold"], SourceMessageID: "moved",
		MessageType: "beeper", SentAt: sql.NullTime{Time: day.Add(time.Minute), Valid: true},
	})
	requirements.NoError(err)
	// Work started before the move cannot publish progress over cleanup's
	// discovery reset.
	requirements.ErrorIs(store.CheckConversationPolicyAdmission(inFlight), store.ErrConversationPolicyStale)
	var gen sql.NullInt64
	var revision int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT embed_gen,embedding_revision FROM messages WHERE id=?`), sibling).Scan(&gen, &revision))
	assertions.False(gen.Valid, "the sibling's context included the moved message")
	assertions.Greater(revision, before, "its existing vectors must stop matching")

	t.Run("full to full revokes only moved group and survives cold destination", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)

		ctx := t.Context()
		st := testutil.NewTestStore(t)
		source, err := st.GetOrCreateSource("beeper", "synthetic:move-full-then-cold")
		requirements.NoError(err)
		originRoom, err := st.EnsureConversation(ctx, source.ID, "origin", "origin")
		requirements.NoError(err)
		destRoom, err := st.EnsureConversation(ctx, source.ID, "destination", "destination")
		requirements.NoError(err)
		requirements.NoError(st.SetConversationPolicyOverride(ctx, source.ID, "origin", conversationpolicy.Full))
		requirements.NoError(st.SetConversationPolicyOverride(ctx, source.ID, "destination", conversationpolicy.Full))

		target, pending, err := st.ConversationPolicyCleanupPending(ctx)
		requirements.NoError(err)
		if pending {
			acknowledged, err := st.AcknowledgeConversationPolicyCleanup(ctx, target)
			requirements.NoError(err)
			requirements.True(acknowledged)
		}

		day1 := time.Date(2026, 8, 7, 9, 0, 0, 0, time.UTC)
		day2 := time.Date(2026, 8, 8, 9, 0, 0, 0, time.UTC)
		seed := func(key string, at time.Time, body string) int64 {
			t.Helper()
			id, err := st.UpsertMessage(&store.Message{
				SourceID: source.ID, ConversationID: originRoom, SourceMessageID: key,
				MessageType: "beeper", SentAt: sql.NullTime{Time: at, Valid: true},
			})
			requirements.NoError(err)
			requirements.NoError(st.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
			return id
		}
		earlierBlock := seed("earlier-block", day2, "earlier block text")
		for i := range store.ChatContextBlockMessages {
			seed(fmt.Sprintf("pad-%02d", i), day1.Add(time.Duration(i)*time.Minute), "padding")
		}
		otherDay := seed("other-day", day1.Add(time.Hour), "other day same block text")
		sibling := seed("sibling", day2, "sibling text")
		moved := seed("moved", day2.Add(time.Minute), "moved text")
		requirements.Greater(sibling, earlierBlock+store.ChatContextBlockMessages-1,
			"sibling and moved must sit in a later block than earlierBlock")
		requirements.Equal((otherDay-1)/store.ChatContextBlockMessages, (moved-1)/store.ChatContextBlockMessages,
			"otherDay and moved must share a block on different UTC days")
		requirements.Equal((sibling-1)/store.ChatContextBlockMessages, (moved-1)/store.ChatContextBlockMessages,
			"sibling and moved must share a block on the same UTC day")

		stampedIDs := []int64{earlierBlock, otherDay, sibling, moved}
		requirements.NoError(st.SetEmbedGen(ctx, stampedIDs, 73))
		readStamp := func(id int64) (sql.NullInt64, int64) {
			t.Helper()
			var g sql.NullInt64
			var rev int64
			requirements.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT embed_gen,embedding_revision FROM messages WHERE id=?`), id).Scan(&g, &rev))
			return g, rev
		}
		_, beforeEarlier := readStamp(earlierBlock)
		_, beforeOtherDay := readStamp(otherDay)
		_, beforeSibling := readStamp(sibling)

		// Moving between two search-enabled rooms revokes former same-group
		// neighbors and schedules discovery-progress reset so scan-and-fill
		// workers rediscover them below the watermark, while unrelated groups
		// stay stamped.
		_, err = st.UpsertMessage(&store.Message{
			SourceID: source.ID, ConversationID: destRoom, SourceMessageID: "moved",
			MessageType: "beeper", SentAt: sql.NullTime{Time: day2.Add(time.Minute), Valid: true},
		})
		requirements.NoError(err)
		_, pending, err = st.ConversationPolicyCleanupPending(ctx)
		requirements.NoError(err)
		assertions.True(pending, "revoking former Beeper group siblings schedules discovery-progress reset")

		earlierGen, afterEarlier := readStamp(earlierBlock)
		assertions.Equal(int64(73), earlierGen.Int64, "unrelated earlier block stays stamped")
		assertions.Equal(beforeEarlier, afterEarlier)
		otherDayGen, afterOtherDay := readStamp(otherDay)
		assertions.Equal(int64(73), otherDayGen.Int64, "different-day message in same block stays stamped")
		assertions.Equal(beforeOtherDay, afterOtherDay)

		// Excluding the destination before any rebuild or cleanup must not let
		// the former neighbor's pre-move vector stay current.
		requirements.NoError(st.SetConversationPolicyOverride(ctx, source.ID, "destination", conversationpolicy.Cold))
		var movedEligible bool
		requirements.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT EXISTS(SELECT 1 FROM messages m WHERE m.id=? AND `+store.FullMessageWhere("m")+`)`), moved).Scan(&movedEligible))
		assertions.False(movedEligible, "the excluded destination message is ineligible")

		siblingGen, afterSibling := readStamp(sibling)
		assertions.False(siblingGen.Valid, "former neighbor must wait for a fresh context rebuild")
		assertions.Greater(afterSibling, beforeSibling, "former neighbor's pre-move vector revision must be rejected")
	})

	t.Run("timestamp correction across UTC days then move before cleanup", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)

		ctx := t.Context()
		st := testutil.NewTestStore(t)
		source, err := st.GetOrCreateSource("beeper", "synthetic:day-shift-then-move")
		requirements.NoError(err)
		originRoom, err := st.EnsureConversation(ctx, source.ID, "origin", "origin")
		requirements.NoError(err)
		coldRoom, err := st.EnsureConversation(ctx, source.ID, "cold", "cold")
		requirements.NoError(err)
		requirements.NoError(st.SetConversationPolicyOverride(ctx, source.ID, "origin", conversationpolicy.Full))
		requirements.NoError(st.SetConversationPolicyOverride(ctx, source.ID, "cold", conversationpolicy.Cold))

		target, pending, err := st.ConversationPolicyCleanupPending(ctx)
		requirements.NoError(err)
		if pending {
			acknowledged, err := st.AcknowledgeConversationPolicyCleanup(ctx, target)
			requirements.NoError(err)
			requirements.True(acknowledged)
		}

		day1 := time.Date(2026, 8, 7, 23, 50, 0, 0, time.UTC)
		day2 := time.Date(2026, 8, 8, 0, 10, 0, 0, time.UTC)
		seed := func(key string, at time.Time, body string) int64 {
			t.Helper()
			id, err := st.UpsertMessage(&store.Message{
				SourceID: source.ID, ConversationID: originRoom, SourceMessageID: key,
				MessageType: "beeper", SentAt: sql.NullTime{Time: at, Valid: true},
			})
			requirements.NoError(err)
			requirements.NoError(st.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
			return id
		}
		earlierBlock := seed("earlier-block", day1, "earlier block text")
		for i := range store.ChatContextBlockMessages {
			seed(fmt.Sprintf("pad-%02d", i), day1.Add(-time.Hour-time.Duration(i)*time.Minute), "padding")
		}
		sibling := seed("sibling", day1, "day1 sibling text")
		moved := seed("moved", day1.Add(time.Minute), "moved secret text")
		day2Neighbor := seed("day2-neighbor", day2.Add(time.Minute), "day2 neighbor text")
		requirements.NotEqual((earlierBlock-1)/store.ChatContextBlockMessages, (moved-1)/store.ChatContextBlockMessages)
		requirements.Equal((sibling-1)/store.ChatContextBlockMessages, (moved-1)/store.ChatContextBlockMessages)
		requirements.Equal((day2Neighbor-1)/store.ChatContextBlockMessages, (moved-1)/store.ChatContextBlockMessages)

		requirements.NoError(st.SetEmbedGen(ctx, []int64{earlierBlock, sibling, moved, day2Neighbor}, 73))
		readStamp := func(id int64) (sql.NullInt64, int64) {
			t.Helper()
			var g sql.NullInt64
			var rev int64
			requirements.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT embed_gen,embedding_revision FROM messages WHERE id=?`), id).Scan(&g, &rev))
			return g, rev
		}
		_, beforeEarlier := readStamp(earlierBlock)
		_, beforeSibling := readStamp(sibling)
		_, beforeMoved := readStamp(moved)
		_, beforeDay2 := readStamp(day2Neighbor)

		// Step 1: timestamp correction crosses UTC day within the same Full room.
		_, err = st.UpsertMessage(&store.Message{
			SourceID: source.ID, ConversationID: originRoom, SourceMessageID: "moved",
			MessageType: "beeper", SentAt: sql.NullTime{Time: day2, Valid: true},
		})
		requirements.NoError(err)
		target, pending, err = st.ConversationPolicyCleanupPending(ctx)
		requirements.NoError(err)
		assertions.True(pending, "revoking day1 context rows schedules discovery-progress reset")
		acknowledged, err := st.AcknowledgeConversationPolicyCleanup(ctx, target)
		requirements.NoError(err)
		requirements.True(acknowledged)

		siblingGen, afterSibling := readStamp(sibling)
		assertions.False(siblingGen.Valid, "day1 sibling must drop its stale vector when moved leaves day1")
		assertions.Greater(afterSibling, beforeSibling)
		movedGen, afterMoved := readStamp(moved)
		assertions.False(movedGen.Valid, "moved row must drop its pre-correction vector carrying day1 siblings")
		assertions.Greater(afterMoved, beforeMoved)

		earlierGen, afterEarlier := readStamp(earlierBlock)
		assertions.Equal(int64(73), earlierGen.Int64, "unrelated earlier block stays stamped")
		assertions.Equal(beforeEarlier, afterEarlier)
		day2Gen, afterDay2 := readStamp(day2Neighbor)
		assertions.Equal(int64(73), day2Gen.Int64, "day2 neighbor did not share day1 context and stays stamped")
		assertions.Equal(beforeDay2, afterDay2)

		// Step 2: move to a Cold room before rebuilding or cleanup.
		_, err = st.UpsertMessage(&store.Message{
			SourceID: source.ID, ConversationID: coldRoom, SourceMessageID: "moved",
			MessageType: "beeper", SentAt: sql.NullTime{Time: day2, Valid: true},
		})
		requirements.NoError(err)
		_, pending, err = st.ConversationPolicyCleanupPending(ctx)
		requirements.NoError(err)
		assertions.True(pending, "leaving a Full room for Cold schedules cleanup")

		// Day1 sibling remains revoked and unrelated earlier block stays intact.
		siblingGen, afterMoveSibling := readStamp(sibling)
		assertions.False(siblingGen.Valid)
		assertions.Greater(afterMoveSibling, beforeSibling)
		earlierGen, afterMoveEarlier := readStamp(earlierBlock)
		assertions.Equal(int64(73), earlierGen.Int64)
		assertions.Equal(beforeEarlier, afterMoveEarlier)
	})
}
