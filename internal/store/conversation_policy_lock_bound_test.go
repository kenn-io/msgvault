package store_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

// policyOf returns the room's saved policy row.
func (f activityFixture) policyOf(t *testing.T) store.ConversationPolicy {
	t.Helper()
	rows, err := f.s.ListConversationPolicies(t.Context())
	require.NoError(t, err)
	for _, row := range rows {
		if row.ConversationID == f.room {
			return row
		}
	}
	require.FailNow(t, "missing conversation policy")
	return store.ConversationPolicy{}
}

// withMessagesHidden runs fn while the messages table is renamed away, so any
// statement that reads room history fails.
func (f activityFixture) withMessagesHidden(t *testing.T, fn func() error) error {
	t.Helper()
	_, err := f.s.DB().ExecContext(t.Context(), `ALTER TABLE messages RENAME TO policy_hidden_messages`)
	require.NoError(t, err)
	fnErr := fn()
	_, err = f.s.DB().ExecContext(t.Context(), `ALTER TABLE policy_hidden_messages RENAME TO messages`)
	require.NoError(t, err)
	return fnErr
}

// A tier change commits under the exclusive policy lock. It must not copy the
// room's history into the projection queue there; the projector expands the
// room afterwards and still requeues every message.
func TestConversationPolicyTierChangeQueuesProjectionWithoutReadingHistory(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	messageID := f.message(t, "history", activityNow.Add(-time.Hour), false)
	f.refresh(t)
	// The projector has already processed everything.
	_, err := f.s.DB().ExecContext(t.Context(), `UPDATE activity_projection_queue SET processed_revision = revision`)
	requirements.NoError(err)
	_, err = f.s.DB().ExecContext(t.Context(), `DELETE FROM activity_projection_conversation_queue`)
	requirements.NoError(err)
	target := conversationpolicy.Cold
	if f.tier(t) == conversationpolicy.Cold {
		target = conversationpolicy.Full
	}

	err = f.withMessagesHidden(t, func() error {
		return f.s.SetConversationPolicyOverride(t.Context(), f.source, "room", target)
	})
	requirements.NoError(err, "the tier change read room history")
	assertions.Equal(target, f.tier(t))

	queued, err := f.s.ListActivityProjectionQueueContext(t.Context(), 10)
	requirements.NoError(err)
	assertions.Empty(queued, "message rows wait for the projector's expansion")
	expanded, err := f.s.ExpandActivityConversationQueueContext(t.Context(), func() error { return nil })
	requirements.NoError(err)
	requirements.True(expanded, "the tier change must mark the room for the projector")
	queued, err = f.s.ListActivityProjectionQueueContext(t.Context(), 10)
	requirements.NoError(err)
	ids := make([]int64, 0, len(queued))
	for _, item := range queued {
		ids = append(ids, item.MessageID)
	}
	assertions.Equal([]int64{messageID}, ids)
}

// Classifying an existing chat room that lost its policy row happens under the
// exclusive lock. It must not read the room's history there; the room is
// marked for a full recompute that the next refresh runs outside the lock.
func TestEnsureConversationClassifiesExistingRoomWithoutReadingHistory(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	// Apply the fixture's identity first, so the refresh below recomputes the
	// room only because classification marked it.
	_, err := f.s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	ownAt := activityNow.Add(-time.Hour)
	f.message(t, "own", ownAt, true)
	f.refresh(t)
	requirements.Equal(conversationpolicy.Full, f.tier(t))
	_, err = f.s.DB().ExecContext(t.Context(), f.s.Rebind(`DELETE FROM conversation_policy WHERE conversation_id=?`), f.room)
	requirements.NoError(err)
	_, err = f.s.DB().ExecContext(t.Context(), `DELETE FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%'`)
	requirements.NoError(err)

	err = f.withMessagesHidden(t, func() error {
		_, err := f.s.EnsureConversation(t.Context(), f.source, "room", "Synthetic room")
		return err
	})
	requirements.NoError(err, "classification read room history under the exclusive lock")

	_, err = f.s.RefreshConversationPolicy(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)
	got := f.policyOf(t)
	assertions.Equal(conversationpolicy.Full, got.EffectiveTier)
	assertions.True(ownAt.Equal(got.LastActivity), "saved activity %s", got.LastActivity)
}

// The first expiry after upgrade plans a full recompute of a room whose
// future-dated own message became current. A sync writer that archives a
// message in that room before the expiry commits must not reduce the room to
// an incremental read of the new message, and the expiry checkpoint the
// backfill is bounded by must not move past the room's activity.
func TestConversationPolicyBackfillKeepsFullRecomputeForContendedRoom(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	f.s.DB().SetMaxOpenConns(4)
	settings := conversationpolicy.RecommendedSettings()
	futureAt := activityNow.Add(time.Hour)
	f.message(t, "future-own", futureAt, true)
	f.refresh(t)
	_, err := f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	_, err = f.s.ExpireConversationPolicy(t.Context(), activityNow)
	requirements.NoError(err)
	requirements.Equal(conversationpolicy.Cold, f.tier(t))
	// An earlier version left no future-activity keys and no backfill marker.
	_, err = f.s.DB().ExecContext(t.Context(), `DELETE FROM archive_metadata WHERE key LIKE 'conversation_policy_future_activity%'`)
	requirements.NoError(err)

	upgradedAt := futureAt.Add(time.Minute)
	snapCtx, release, err := f.s.BeginReadSnapshotContext(t.Context())
	requirements.NoError(err)
	defer release()
	_, err = f.s.ConversationPolicySettingsContext(snapCtx)
	requirements.NoError(err)
	_, err = f.s.UpsertMessage(&store.Message{
		SourceID: f.source, ConversationID: f.room, SourceMessageID: "other-old",
		MessageType: "slack", SentAt: sql.NullTime{Time: activityNow.Add(-10 * time.Minute), Valid: true},
	})
	requirements.NoError(err)
	_, err = f.s.ExpireConversationPolicy(snapCtx, upgradedAt)
	requirements.NoError(err)
	release()

	_, err = f.s.RefreshConversationPolicy(t.Context(), []int64{f.room}, upgradedAt)
	requirements.NoError(err)
	// The refresh alone must restore the room; a later expiry could repair a
	// lost full recompute and hide it.
	got := f.policyOf(t)
	assertions.Equal(conversationpolicy.Full, got.EffectiveTier)
	assertions.True(futureAt.Equal(got.LastActivity), "saved activity after refresh %s", got.LastActivity)
	next := upgradedAt.Add(time.Minute)
	_, err = f.s.ExpireConversationPolicy(t.Context(), next)
	requirements.NoError(err)

	got = f.policyOf(t)
	assertions.Equal(conversationpolicy.Full, got.EffectiveTier)
	assertions.True(futureAt.Equal(got.LastActivity), "saved activity %s", got.LastActivity)
}

// A self-attribution change makes configure recompute every room. A room whose
// snapshot a concurrent message write invalidated is skipped, and the next
// refresh must still recompute it in full rather than read only the new
// message on top of activity counted under the old attribution.
func TestConversationPolicyConfigureKeepsFullRecomputeForContendedRoom(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	f.s.DB().SetMaxOpenConns(4)
	settings := conversationpolicy.RecommendedSettings()
	mention := f.message(t, "mention", activityNow.Add(-time.Hour), false)
	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), mention, "mention", []int64{f.self}, nil))
	_, err := f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	f.refresh(t)
	requirements.Equal(conversationpolicy.Full, f.tier(t))

	_, err = f.s.RemoveAccountIdentity(f.source, "self@example.test")
	requirements.NoError(err)
	// A revision-bumping writer that marks no rooms: only configure's
	// self-attribution check can notice the change.
	_, err = f.s.DB().ExecContext(t.Context(), `DELETE FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%'`)
	requirements.NoError(err)

	snapCtx, release, err := f.s.BeginReadSnapshotContext(t.Context())
	requirements.NoError(err)
	defer release()
	_, err = f.s.ConversationPolicySettingsContext(snapCtx)
	requirements.NoError(err)
	f.message(t, "late", activityNow.Add(-2*time.Hour), false)
	_, err = f.s.ConfigureConversationPolicy(snapCtx, settings, activityNow)
	requirements.NoError(err)
	release()

	_, err = f.s.RefreshConversationPolicy(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)
	got := f.policyOf(t)
	assertions.Equal(conversationpolicy.Cold, got.EffectiveTier)
	assertions.True(got.LastActivity.IsZero(), "saved activity %s", got.LastActivity)
}

// Confirming the archive owner's address through the batch path makes earlier
// mentions own activity. An explicit refresh, with no configure in between,
// must recompute the room.
func TestRefreshConversationPolicyAfterBatchIdentityConfirmation(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	settings := conversationpolicy.RecommendedSettings()
	_, err := f.s.RemoveAccountIdentity(f.source, "self@example.test")
	requirements.NoError(err)
	mentionAt := activityNow.Add(-time.Hour)
	mention := f.message(t, "mention", mentionAt, false)
	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), mention, "mention", []int64{f.self}, nil))
	_, err = f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	f.refresh(t)
	requirements.Equal(conversationpolicy.Cold, f.tier(t))

	_, err = f.s.AddAccountIdentitiesBatchContext(t.Context(), f.source, []store.IdentityConfirmation{
		{Identifier: "self@example.test", Signals: []string{"manual"}},
	})
	requirements.NoError(err)
	f.refresh(t)
	got := f.policyOf(t)
	assertions.Equal(conversationpolicy.Full, got.EffectiveTier)
	assertions.True(mentionAt.Equal(got.LastActivity), "saved activity %s", got.LastActivity)
}

// Configure recomputes every room after a self-attribution change. If a sync
// promotes a room and claims its dirty hint between configure's snapshot and
// its commit, the snapshot's older activity must not replace the newer saved
// activity: the room keeps its tier and is recomputed again.
func TestConversationPolicyConfigureKeepsNewerSavedActivity(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	f.s.DB().SetMaxOpenConns(4)
	settings := conversationpolicy.RecommendedSettings()
	f.message(t, "old-own", activityNow.AddDate(-3, 0, 0), true)
	_, err := f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	f.refresh(t)
	requirements.Equal(conversationpolicy.Cold, f.tier(t))

	_, err = f.s.RemoveAccountIdentity(f.source, "self@example.test")
	requirements.NoError(err)
	// A revision-bumping writer that marks no rooms: configure plans a full
	// recompute of a room that carries no dirty hint.
	_, err = f.s.DB().ExecContext(t.Context(), `DELETE FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%'`)
	requirements.NoError(err)

	snapCtx, release, err := f.s.BeginReadSnapshotContext(t.Context())
	requirements.NoError(err)
	defer release()
	_, err = f.s.ConversationPolicySettingsContext(snapCtx)
	requirements.NoError(err)
	recentAt := activityNow.Add(-10 * time.Minute)
	f.message(t, "recent-own", recentAt, true)
	f.refresh(t)
	requirements.Equal(conversationpolicy.Full, f.tier(t))
	_, err = f.s.ConfigureConversationPolicy(snapCtx, settings, activityNow)
	requirements.NoError(err)
	release()

	got := f.policyOf(t)
	assertions.Equal(conversationpolicy.Full, got.EffectiveTier)
	assertions.True(recentAt.Equal(got.LastActivity), "saved activity %s", got.LastActivity)
	due, err := f.s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assertions.True(due, "the skipped room must stay due for a recompute")
}
