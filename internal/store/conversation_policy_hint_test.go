package store_test

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// activityHint returns the room's activity hint without the token every hint
// carries: "tier", "since:<id>", or "full".
func activityHint(t *testing.T, s *store.Store, room int64) string {
	t.Helper()
	return withoutHintToken(t, rawActivityHint(t, s, room))
}

func rawActivityHint(t *testing.T, s *store.Store, room int64) string {
	t.Helper()
	var value string
	err := s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT value FROM archive_metadata WHERE key=?`),
		"conversation_policy_activity_dirty:"+strconv.FormatInt(room, 10)).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	require.NoError(t, err)
	return value
}

// withoutHintToken drops the token from "tier:<token>", "full:<token>", and
// "since:<token>:<id>", and checks that the token is a UUID.
func withoutHintToken(t *testing.T, value string) string {
	t.Helper()
	kind, rest, found := strings.Cut(value, ":")
	if !found || (kind != "tier" && kind != "full" && kind != "since") {
		return value
	}
	token, id, _ := strings.Cut(rest, ":")
	_, err := uuid.Parse(token)
	require.NoError(t, err, "hint %q carries no token", value)
	if kind == "since" {
		return kind + ":" + id
	}
	return kind
}

func setActivityHint(t *testing.T, s *store.Store, room int64, value string) {
	t.Helper()
	_, err := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO archive_metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`),
		"conversation_policy_activity_dirty:"+strconv.FormatInt(room, 10), value)
	require.NoError(t, err)
}

// holdSharedConversationPolicyFence makes any exclusive policy refresh block
// until the returned release runs.
func holdSharedConversationPolicyFence(t *testing.T, s *store.Store) func() {
	t.Helper()
	if s.IsPostgreSQL() {
		tx, err := s.DB().BeginTx(t.Context(), nil)
		require.NoError(t, err)
		require.NoError(t, s.LockPostgresConversationPolicyTx(t.Context(), tx, store.ConversationPolicyShared))
		return func() { _ = tx.Rollback() }
	}
	release, err := s.AcquireSQLiteConversationPolicyFence(t.Context(), store.ConversationPolicyShared)
	require.NoError(t, err)
	return release
}

// Merging a participant into the account owner makes its messages the
// owner's, so the room's stored activity must catch up.
func TestConversationPolicyMergeIntoSelfRescansRoom(t *testing.T) {
	requirements := require.New(t)
	f := newActivityFixture(t)
	at := activityNow.Add(-time.Hour)
	_, err := f.s.UpsertMessage(&store.Message{SourceID: f.source, ConversationID: f.room, SourceMessageID: "alt-handle",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: f.other, Valid: true}, SentAt: sql.NullTime{Time: at, Valid: true}})
	requirements.NoError(err)
	_, err = f.s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	requirements.True(f.stored(t).IsZero())
	requirements.Equal(conversationpolicy.Cold, f.tier(t))

	requirements.NoError(f.s.MergeParticipants(f.other, f.self))
	_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)

	assert.Equal(t, at, f.stored(t))
	assert.Equal(t, conversationpolicy.Full, f.tier(t))
}

// Deleting an own Matrix placeholder must withdraw the activity it gave.
func TestConversationPolicyMatrixPlaceholderDeleteRescansRoom(t *testing.T) {
	requirements := require.New(t)
	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	src, err := s.GetOrCreateSource("beeper", "acct-placeholder")
	requirements.NoError(err)
	room, err := s.EnsureConversationWithType(src.ID, "!r:example.test", "group_chat", "Room")
	requirements.NoError(err)
	at := activityNow.Add(-time.Hour)
	id, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "$placeholder",
		MessageType: "matrix", SentAt: sql.NullTime{Time: at, Valid: true}, IsFromMe: true})
	requirements.NoError(err)
	_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)
	f := activityFixture{s: s, source: src.ID, room: room}
	requirements.Equal(at, f.stored(t))

	requirements.NoError(s.DeleteMatrixPlaceholder(t.Context(), src.ID, id))
	_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)

	assert.True(t, f.stored(t).IsZero())
}

// A Beeper self proof whose provider type stops mismatching the room becomes
// valid, so the self participant's message starts to count.
func TestConversationPolicyBeeperProofChangeRescansRoom(t *testing.T) {
	requirements := require.New(t)
	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	src, err := s.GetOrCreateSource("beeper", "acct-proof")
	requirements.NoError(err)
	self, err := s.EnsureParticipant("self@example.test", "Self", "example.test")
	requirements.NoError(err)
	other, err := s.EnsureParticipant("other@example.test", "Other", "example.test")
	requirements.NoError(err)
	room, err := s.EnsureConversationWithType(src.ID, "!r:example.test", "group_chat", "Room")
	requirements.NoError(err)
	proof := store.MessagingRouteEvidence{
		ChatID: "!r:example.test", AccountID: "acct-proof", Network: "signal",
		ProviderType: "single", ObservedAt: activityNow.Add(-2 * time.Minute), MembershipComplete: true,
		ParticipantIDs: []int64{self, other}, SelfParticipantIDs: []int64{self},
	}
	requirements.NoError(s.SetConversationMessagingRouteEvidence(t.Context(), room, proof))
	at := activityNow.Add(-time.Hour)
	_, err = s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "$m1",
		MessageType: "matrix", SenderID: sql.NullInt64{Int64: self, Valid: true}, SentAt: sql.NullTime{Time: at, Valid: true}})
	requirements.NoError(err)
	_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)
	f := activityFixture{s: s, source: src.ID, room: room}
	requirements.True(f.stored(t).IsZero(), "a direct-chat proof does not bind a group room")

	proof.ProviderType = "group"
	requirements.NoError(s.SetConversationMessagingRouteEvidence(t.Context(), room, proof))
	assert.Equal(t, "full", activityHint(t, s, room))
	_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)

	assert.Equal(t, at, f.stored(t))
}

// Removing a mention from an existing message can lower the room's activity.
// An incremental hint only raises activity, so the room must be rescanned in
// full even when that hint already covers the message, as it does when a
// concurrent insert with a lower ID commits late.
func TestConversationPolicyRecipientWithdrawalRescansRoom(t *testing.T) {
	requirements := require.New(t)
	f := newActivityFixture(t)
	_, err := f.s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	at := activityNow.Add(-time.Hour)
	id := f.message(t, "mention", at, false)
	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{f.self}, []string{"Self"}))
	_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)
	requirements.Equal(at, f.stored(t))

	setActivityHint(t, f.s, f.room, "since:"+strconv.FormatInt(id, 10))
	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", nil, nil))
	assert.Equal(t, "full", activityHint(t, f.s, f.room))
	_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)

	assert.True(t, f.stored(t).IsZero())
	assert.Equal(t, conversationpolicy.Cold, f.tier(t))
}

// After the account owner's identities change, one refresh reconfigures the
// archive and records the new fingerprint. Later idle refreshes skip the
// exclusive lock again.
func TestRefreshConversationPolicyIfNeededSettlesSelfDrift(t *testing.T) {
	requirements := require.New(t)
	f := newActivityFixture(t)
	at := activityNow.Add(-time.Hour)
	f.message(t, "own", at, true)
	_, err := f.s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	alias := f.message(t, "alias", activityNow.Add(-30*time.Minute), false)
	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), alias, "from", []int64{f.other}, []string{"Other"}))
	_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)
	requirements.Equal(at, f.stored(t))

	requirements.NoError(f.s.AddAccountIdentity(f.source, "other@example.test", "manual"))
	_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)
	assert.Equal(t, activityNow.Add(-30*time.Minute), f.stored(t), "the new identity's message counts")

	// On PostgreSQL the fence holds a connection; the refresh needs another.
	f.s.DB().SetMaxOpenConns(2)
	release := holdSharedConversationPolicyFence(t, f.s)
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = f.s.RefreshConversationPolicyIfNeeded(ctx, []int64{f.room}, activityNow)
	assert.NoError(t, err, "a settled fingerprint skips the exclusive lock")
}

// Stored activity later than now means the clock moved backward. The refresh
// must rescan so an earlier message can keep the room active.
func TestRefreshConversationPolicyIfNeededRescansAfterClockRollback(t *testing.T) {
	requirements := require.New(t)
	f := newActivityFixture(t)
	f.message(t, "earlier", activityNow.Add(-time.Hour), true)
	f.message(t, "latest", activityNow, true)
	_, err := f.s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	requirements.Equal(activityNow, f.stored(t))

	rolledBack := activityNow.Add(-30 * time.Minute)
	_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, rolledBack)
	requirements.NoError(err)

	assert.Equal(t, activityNow.Add(-time.Hour), f.stored(t))
	assert.Equal(t, conversationpolicy.Full, f.tier(t))
}

// The background check finds a room whose stored activity a write changed
// without a hint, marks it, and the next refresh repairs it.
func TestReconcileConversationPolicyActivityMarksStaleRooms(t *testing.T) {
	requirements := require.New(t)
	f := newActivityFixture(t)
	first := f.room
	second, err := f.s.EnsureConversation(t.Context(), f.source, "second", "Second room")
	requirements.NoError(err)
	at := activityNow.Add(-time.Hour)
	f.message(t, "first-own", at, true)
	f.room = second
	f.message(t, "second-own", at, true)
	_, err = f.s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	requirements.Equal(at, f.stored(t))

	// Simulate a write that lowered the second room's activity without a hint.
	_, err = f.s.DB().ExecContext(t.Context(), f.s.Rebind(`DELETE FROM messages WHERE conversation_id=?`), second)
	requirements.NoError(err)

	drifted, err := f.s.ReconcileConversationPolicyActivity(t.Context(), activityNow, 1)
	requirements.NoError(err)
	assert.Empty(t, drifted, "the first pass checks only the first room")
	assert.Empty(t, activityHint(t, f.s, first))

	drifted, err = f.s.ReconcileConversationPolicyActivity(t.Context(), activityNow, 1)
	requirements.NoError(err)
	assert.Equal(t, []int64{second}, drifted)
	assert.Equal(t, "full", activityHint(t, f.s, second))

	_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{second}, activityNow)
	requirements.NoError(err)
	assert.True(t, f.stored(t).IsZero())

	// Lower the first room's activity too; only a wrapped pass can find it.
	_, err = f.s.DB().ExecContext(t.Context(), f.s.Rebind(`DELETE FROM messages WHERE conversation_id=?`), first)
	requirements.NoError(err)
	drifted, err = f.s.ReconcileConversationPolicyActivity(t.Context(), activityNow, 1)
	requirements.NoError(err)
	assert.Empty(t, drifted, "the pass after the last room finds nothing and wraps")
	assert.Empty(t, activityHint(t, f.s, first))
	drifted, err = f.s.ReconcileConversationPolicyActivity(t.Context(), activityNow, 1)
	requirements.NoError(err)
	assert.Equal(t, []int64{first}, drifted, "the wrapped pass rechecks the first room")
	assert.Equal(t, "full", activityHint(t, f.s, first))
}

// Hints only grow stronger until a refresh claims them, on both databases.
func TestConversationPolicyActivityHintTransitions(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	f := newActivityFixture(t)
	old := f.message(t, "old", activityNow.Add(-3*time.Hour), false)
	f.refresh(t)
	requirements.Empty(activityHint(t, f.s, f.room))

	requirements.NoError(f.s.SetConversationMemberCountContext(t.Context(), f.room, 7))
	assertions.Equal("tier", activityHint(t, f.s, f.room), "a roster change needs only a tier check")
	first := f.message(t, "n1", activityNow.Add(-2*time.Hour), false)
	assertions.Equal("since:"+strconv.FormatInt(first, 10), activityHint(t, f.s, f.room), "a new message upgrades a tier hint")
	f.message(t, "n2", activityNow.Add(-90*time.Minute), false)
	assertions.Equal("since:"+strconv.FormatInt(first, 10), activityHint(t, f.s, f.room), "the incremental hint keeps the lowest ID")
	requirements.NoError(f.s.SetConversationMemberCountContext(t.Context(), f.room, 8))
	assertions.Equal("since:"+strconv.FormatInt(first, 10), activityHint(t, f.s, f.room), "a roster change keeps an incremental hint")
	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), old, "mention", []int64{f.self}, []string{"Self"}))
	assertions.Equal("full", activityHint(t, f.s, f.room), "a change to an existing message needs a full rescan")
	f.message(t, "n3", activityNow.Add(-time.Hour), false)
	assertions.Equal("full", activityHint(t, f.s, f.room), "a new message keeps a full hint")

	// Older archives hold "1" for a full hint.
	setActivityHint(t, f.s, f.room, "1")
	f.message(t, "after-legacy", activityNow.Add(-time.Minute), false)
	assertions.Equal("full", activityHint(t, f.s, f.room), "a new message keeps a legacy full hint")
}

// A refresh that computed a room outside the exclusive lock claims its hint
// only if the hint is unchanged, so every activity write must store a value
// no earlier write stored, even when the hint's kind and starting ID stay.
func TestConversationPolicyActivityHintWritesReplaceToken(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	f := newActivityFixture(t)
	f.refresh(t)

	// A hint written before tokens existed gains one on the next roster write.
	setActivityHint(t, f.s, f.room, "tier")
	requirements.NoError(f.s.SetConversationMemberCountContext(t.Context(), f.room, 7))
	requirements.Equal("tier", activityHint(t, f.s, f.room))
	tier := rawActivityHint(t, f.s, f.room)
	requirements.NoError(f.s.SetConversationMemberCountContext(t.Context(), f.room, 8))
	requirements.Equal("tier", activityHint(t, f.s, f.room))
	assertions.NotEqual(tier, rawActivityHint(t, f.s, f.room), "a later roster change keeps a tier hint with a new token")

	first := f.message(t, "n1", activityNow.Add(-2*time.Hour), false)
	since := rawActivityHint(t, f.s, f.room)
	f.message(t, "n2", activityNow.Add(-90*time.Minute), false)
	requirements.Equal("since:"+strconv.FormatInt(first, 10), activityHint(t, f.s, f.room))
	assertions.NotEqual(since, rawActivityHint(t, f.s, f.room), "a later message keeps the starting ID with a new token")
	since = rawActivityHint(t, f.s, f.room)
	requirements.NoError(f.s.SetConversationMemberCountContext(t.Context(), f.room, 9))
	requirements.Equal("since:"+strconv.FormatInt(first, 10), activityHint(t, f.s, f.room), "a roster change keeps an incremental hint")
	assertions.NotEqual(since, rawActivityHint(t, f.s, f.room), "a roster change gives an incremental hint a new token")

	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), first, "mention", []int64{f.self}, []string{"Self"}))
	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), first, "mention", nil, nil))
	full := rawActivityHint(t, f.s, f.room)
	requirements.Equal("full", activityHint(t, f.s, f.room))
	f.message(t, "n3", activityNow.Add(-time.Hour), false)
	assertions.NotEqual(full, rawActivityHint(t, f.s, f.room), "a new message keeps a full hint with a new token")
	full = rawActivityHint(t, f.s, f.room)
	requirements.NoError(f.s.SetConversationMemberCountContext(t.Context(), f.room, 10))
	requirements.Equal("full", activityHint(t, f.s, f.room), "a roster change keeps a full hint")
	assertions.NotEqual(full, rawActivityHint(t, f.s, f.room), "a roster change gives a full hint a new token")

	// Hints written before tokens existed gain one on a roster change.
	setActivityHint(t, f.s, f.room, "1")
	requirements.NoError(f.s.SetConversationMemberCountContext(t.Context(), f.room, 11))
	assertions.Equal("full", activityHint(t, f.s, f.room))
	setActivityHint(t, f.s, f.room, "since:"+strconv.FormatInt(first, 10))
	requirements.NoError(f.s.SetConversationMemberCountContext(t.Context(), f.room, 12))
	assertions.Equal("since:"+strconv.FormatInt(first, 10), activityHint(t, f.s, f.room))
	assertions.NotEqual("since:"+strconv.FormatInt(first, 10), rawActivityHint(t, f.s, f.room))

	// A hint written before tokens existed keeps its starting ID.
	setActivityHint(t, f.s, f.room, "since:"+strconv.FormatInt(first, 10))
	f.message(t, "n4", activityNow.Add(-time.Minute), false)
	assertions.Equal("since:"+strconv.FormatInt(first, 10), activityHint(t, f.s, f.room))
}

// Replaying a message whose timestamp has digits below the microsecond
// PostgreSQL keeps must not look like a change.
func TestConversationPolicyReplayWithSubMicrosecondTimestampLeavesNoHint(t *testing.T) {
	requirements := require.New(t)
	f := newActivityFixture(t)
	at := activityNow.Add(-time.Hour).Add(123456789 * time.Nanosecond)
	f.message(t, "fractional", at, false)
	f.refresh(t)
	requirements.Empty(activityHint(t, f.s, f.room))

	f.message(t, "fractional", at, false)

	assert.Empty(t, activityHint(t, f.s, f.room))
}

// newBeeperProofFixture builds a Beeper group room with a valid self proof
// and one own message an hour before now, refreshed at now. It returns the
// proof so a test can change it, and the message time.
func newBeeperProofFixture(t *testing.T, now time.Time) (activityFixture, store.MessagingRouteEvidence, time.Time) {
	t.Helper()
	requirements := require.New(t)
	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), now)
	requirements.NoError(err)
	src, err := s.GetOrCreateSource("beeper", "acct-proof")
	requirements.NoError(err)
	self, err := s.EnsureParticipant("self@example.test", "Self", "example.test")
	requirements.NoError(err)
	room, err := s.EnsureConversationWithType(src.ID, "!r:example.test", "group_chat", "Room")
	requirements.NoError(err)
	proof := store.MessagingRouteEvidence{
		ChatID: "!r:example.test", AccountID: "acct-proof", Network: "signal",
		ProviderType: "group", ObservedAt: now.Add(-2 * time.Minute), MembershipComplete: true,
		ParticipantIDs: []int64{self}, SelfParticipantIDs: []int64{self},
	}
	requirements.NoError(s.SetConversationMessagingRouteEvidence(t.Context(), room, proof))
	at := now.Add(-time.Hour)
	_, err = s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "$m1",
		MessageType: "matrix", SenderID: sql.NullInt64{Int64: self, Valid: true}, SentAt: sql.NullTime{Time: at, Valid: true}})
	requirements.NoError(err)
	_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, now)
	requirements.NoError(err)
	f := activityFixture{s: s, source: src.ID, room: room, self: self}
	requirements.Equal(at, f.stored(t))
	return f, proof, at
}

// A Beeper self proof binds only the room type it was observed in, so a type
// change must rescan the room. A title change must not.
func TestConversationPolicyTypeChangeRescansRoom(t *testing.T) {
	requirements := require.New(t)
	f, _, _ := newBeeperProofFixture(t, activityNow)

	_, err := f.s.EnsureConversationWithType(f.source, "!r:example.test", "group_chat", "Renamed")
	requirements.NoError(err)
	assert.Empty(t, activityHint(t, f.s, f.room), "a title change leaves activity as it was")

	_, err = f.s.EnsureConversationWithType(f.source, "!r:example.test", "channel", "Renamed")
	requirements.NoError(err)
	assert.Equal(t, "full", activityHint(t, f.s, f.room))
	_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)
	assert.True(t, f.stored(t).IsZero(), "a group proof no longer binds a channel")
}

// A self proof observed ahead of the clock counts once the clock reaches it.
// Its revisit time must survive the full rescan its arrival triggers, and the
// daemon's refresh must act on it.
func TestConversationPolicyFutureSelfProofRevisitsRoom(t *testing.T) {
	requirements := require.New(t)
	// The metadata write judges "ahead of the clock" by the wall clock.
	now := time.Now().UTC().Truncate(time.Second)
	settings := conversationpolicy.RecommendedSettings()
	f, proof, at := newBeeperProofFixture(t, now)

	proof.ObservedAt = now.Add(time.Hour)
	requirements.NoError(f.s.SetConversationMessagingRouteEvidence(t.Context(), f.room, proof))
	_, err := f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, now)
	requirements.NoError(err)
	requirements.True(f.stored(t).IsZero(), "the proof does not count before its time")

	eligible := now.Add(time.Hour)
	due, err := f.s.ConversationPolicyRefreshDue(t.Context(), settings, eligible)
	requirements.NoError(err)
	assert.True(t, due, "the daemon refresh is due once the proof counts")
	_, err = f.s.ExpireConversationPolicy(t.Context(), eligible)
	requirements.NoError(err)
	assert.Equal(t, at, f.stored(t))
	due, err = f.s.ConversationPolicyRefreshDue(t.Context(), settings, eligible)
	requirements.NoError(err)
	assert.False(t, due, "the revisit is consumed")
}

// A roster-only hint does not refresh activity, so the background check must
// still look at that room.
func TestReconcileConversationPolicyActivityChecksRosterHintedRooms(t *testing.T) {
	for name, hint := range map[string]string{
		"legacy": "tier",
		"token":  "tier:" + uuid.NewString(),
	} {
		t.Run(name, func(t *testing.T) {
			requirements := require.New(t)
			f := newActivityFixture(t)
			f.message(t, "own", activityNow.Add(-time.Hour), true)
			_, err := f.s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
			requirements.NoError(err)
			_, err = f.s.DB().ExecContext(t.Context(), f.s.Rebind(`DELETE FROM messages WHERE conversation_id=?`), f.room)
			requirements.NoError(err)
			setActivityHint(t, f.s, f.room, hint)

			drifted, err := f.s.ReconcileConversationPolicyActivity(t.Context(), activityNow, 16)
			requirements.NoError(err)

			assert.Equal(t, []int64{f.room}, drifted)
			assert.Equal(t, "full", activityHint(t, f.s, f.room))
		})
	}
}

// The daemon's refresh consumes a due revisit even when its room is gone, so
// the refresh does not stay due every minute.
func TestExpireConversationPolicyConsumesRevisitForMissingRoom(t *testing.T) {
	requirements := require.New(t)
	s := testutil.NewTestStore(t)
	settings := conversationpolicy.RecommendedSettings()
	_, err := s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO archive_metadata(key,value) VALUES(?,?)`),
		"conversation_policy_future_activity:999999", activityNow.Add(-time.Minute).Format(time.RFC3339Nano))
	requirements.NoError(err)
	due, err := s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow)
	requirements.NoError(err)
	requirements.True(due)

	_, err = s.ExpireConversationPolicy(t.Context(), activityNow)
	requirements.NoError(err)

	due, err = s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assert.False(t, due)
}

// Importers store a new message's sender and mentions after the message. An
// added sender or mention can only raise activity, so the new-message scan
// still covers it and the room needs no full rescan.
func TestConversationPolicyNewMessageRecipientsKeepIncrementalHint(t *testing.T) {
	requirements := require.New(t)
	f := newActivityFixture(t)
	old := f.message(t, "old", activityNow.Add(-30*time.Minute), false)
	// Configure after the owner's identity exists, so the last refresh sees no
	// owner change and scans only the new message.
	_, err := f.s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	requirements.Empty(activityHint(t, f.s, f.room))
	at := activityNow.Add(-time.Hour)
	id := f.message(t, "new", at, false)
	since := "since:" + strconv.FormatInt(id, 10)
	requirements.Equal(since, activityHint(t, f.s, f.room))

	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, "from", []int64{f.other}, []string{"Other"}))
	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{f.self}, []string{"Self"}))
	assert.Equal(t, since, activityHint(t, f.s, f.room))
	// Make the older message the owner's without a hint. Only a whole-room
	// scan would see it, so the stored activity shows which scan ran.
	_, err = f.s.DB().ExecContext(t.Context(), f.s.Rebind(`UPDATE messages SET sender_id=?, is_from_me=TRUE WHERE id=?`), f.self, old)
	requirements.NoError(err)

	_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)
	assert.Equal(t, at, f.stored(t), "the new-message scan counts the added mention")
}

// A Teams sync that finds a message under its new ID deletes the legacy copy.
// That can withdraw the room's activity, so the room must be rescanned.
func TestConversationPolicyMigratedLegacyCopyRescansRoom(t *testing.T) {
	requirements := require.New(t)
	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	src, err := s.GetOrCreateSource("teams", "tenant-migrate")
	requirements.NoError(err)
	room, err := s.EnsureConversation(t.Context(), src.ID, "chat-1", "Chat")
	requirements.NoError(err)
	at := activityNow.Add(-time.Hour)
	for _, m := range []store.Message{
		{SourceID: src.ID, ConversationID: room, SourceMessageID: "m1", MessageType: "teams", SentAt: sql.NullTime{Time: at, Valid: true}, IsFromMe: true},
		{SourceID: src.ID, ConversationID: room, SourceMessageID: "chat:chat-1:m1", MessageType: "teams", SentAt: sql.NullTime{Time: at, Valid: true}},
	} {
		_, err = s.UpsertMessage(&m)
		requirements.NoError(err)
	}
	_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)
	f := activityFixture{s: s, source: src.ID, room: room}
	requirements.Equal(at, f.stored(t))

	_, err = s.MigrateSourceMessageID(t.Context(), src.ID, room, "m1", "chat:chat-1:m1", false)
	requirements.NoError(err)
	assert.Equal(t, "full", activityHint(t, s, room))
	_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)

	assert.True(t, f.stored(t).IsZero(), "the owner's only message was the deleted legacy copy")
}
