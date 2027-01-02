package store_test

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/activityfixture"
)

var activityNow = time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)

type activityFixture struct {
	s                         *store.Store
	source, room, self, other int64
}

func newActivityFixture(t *testing.T) activityFixture {
	t.Helper()
	return newActivityFixtureOn(t, testutil.NewTestStore(t))
}

// newActivityFixtureOn empties s, so table cases can share one store.
func newActivityFixtureOn(t *testing.T, s *store.Store) activityFixture {
	t.Helper()
	store.EmptyArchiveForTest(t, s)
	s.DB().SetMaxOpenConns(1)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	require.NoError(t, err)
	source, err := s.GetOrCreateSource("slack", "team:self")
	require.NoError(t, err)
	room, err := s.EnsureConversation(t.Context(), source.ID, "room", "Synthetic room")
	require.NoError(t, err)
	self, err := s.EnsureParticipant("self@example.test", "Self", "example.test")
	require.NoError(t, err)
	other, err := s.EnsureParticipant("other@example.test", "Selfish", "example.test")
	require.NoError(t, err)
	require.NoError(t, s.AddAccountIdentity(source.ID, "self@example.test", "manual"))
	return activityFixture{s, source.ID, room, self, other}
}
func (f activityFixture) message(t *testing.T, key string, at time.Time, own bool) int64 {
	t.Helper()
	id, err := f.s.UpsertMessage(&store.Message{SourceID: f.source, ConversationID: f.room, SourceMessageID: key, MessageType: "slack", SentAt: sql.NullTime{Time: at, Valid: true}, IsFromMe: own})
	require.NoError(t, err)
	return id
}
func (f activityFixture) activity(t *testing.T, at time.Time) time.Time {
	t.Helper()
	got, err := f.s.ConversationLastActivityContext(t.Context(), f.room, at)
	require.NoError(t, err)
	return got
}

// stored reads the room's persisted last activity, which refreshes write.
func (f activityFixture) stored(t *testing.T) time.Time {
	t.Helper()
	rows, err := f.s.ListConversationPolicies(t.Context())
	require.NoError(t, err)
	for _, row := range rows {
		if row.ConversationID == f.room {
			return row.LastActivity.UTC()
		}
	}
	require.FailNow(t, "room has no policy row")
	return time.Time{}
}
func (f activityFixture) refresh(t *testing.T) {
	t.Helper()
	_, err := f.s.RefreshConversationPolicy(t.Context(), []int64{f.room}, activityNow)
	require.NoError(t, err)
}

// refreshIfNeeded refreshes the room the way a sync does: it follows the
// room's activity hint, so a write that left the wrong hint shows up.
func (f activityFixture) refreshIfNeeded(t *testing.T) {
	t.Helper()
	_, err := f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, activityNow)
	require.NoError(t, err)
}
func (f activityFixture) tier(t *testing.T) conversationpolicy.Tier {
	t.Helper()
	rows, err := f.s.ListConversationPolicies(t.Context())
	require.NoError(t, err)
	for _, row := range rows {
		if row.ConversationID == f.room {
			return row.EffectiveTier
		}
	}
	require.FailNow(t, "missing conversation")
	return ""
}

// Removing a valid signal branch must lose only its matching room's activity.
func TestConversationPolicyActivitySignals(t *testing.T) {
	shared := testutil.NewTestStore(t)
	cutoff := activityNow.Add(-180 * 24 * time.Hour)
	for _, tc := range []struct {
		name   string
		signal string
		want   bool
	}{
		{"own", "own", true}, {"confirmed sender", "sender", true}, {"explicit mention", "mention", true}, {"from", "from", true},
		{"generic recipient", "to", false}, {"display substring", "name", false}, {"everyone", "everyone", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			f := newActivityFixtureOn(t, shared)
			id := f.message(t, "signal", cutoff, tc.signal == "own")
			switch tc.signal {
			case "sender":
				_, err := f.s.DB().ExecContext(t.Context(), f.s.Rebind(`UPDATE messages SET sender_id=? WHERE id=?`), f.self, id)
				requirements.NoError(err)
			case "mention", "from", "to":
				requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, tc.signal, []int64{f.self}, []string{"Self"}))
			case "name":
				requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{f.other}, []string{"Selfish"}))
				requirements.NoError(f.s.UpsertMessageBody(id, sql.NullString{String: "Selfishly mentioning another participant", Valid: true}, sql.NullString{}))
			case "everyone":
				requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{f.other}, []string{"everyone"}))
				requirements.NoError(f.s.UpsertMessageBody(id, sql.NullString{String: "This message contains @everyone but does not mention the owner", Valid: true}, sql.NullString{}))
			}
			_, err := f.s.RefreshConversationPolicy(t.Context(), []int64{f.room}, activityNow)
			requirements.NoError(err)
			if tc.want {
				assertions.Equal(cutoff, f.activity(t, activityNow))
				assertions.Equal(conversationpolicy.Full, f.tier(t))
				_, err = f.s.ExpireConversationPolicy(t.Context(), activityNow.Add(time.Nanosecond))
				requirements.NoError(err)
				assertions.Equal(conversationpolicy.Cold, f.tier(t))
			} else {
				assertions.True(f.activity(t, activityNow).IsZero())
				assertions.Equal(conversationpolicy.Cold, f.tier(t))
			}
		})
	}
}
func TestConversationPolicyActivityRecentReplyToOldOwnMessage(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	parent := f.message(t, "parent", activityNow.AddDate(-5, 0, 0), true)
	recent := activityNow.Add(-time.Hour)
	child := f.message(t, "reply", recent, false)
	requirements.NoError(f.s.SetMessageReplyContext(t.Context(), child, parent))
	f.refresh(t)
	assertions.Equal(recent, f.activity(t, activityNow))
	assertions.Equal(conversationpolicy.Full, f.tier(t))
	grandchild := f.message(t, "transitive", activityNow, false)
	requirements.NoError(f.s.SetMessageReplyContext(t.Context(), grandchild, child))
	assertions.Equal(recent, f.activity(t, activityNow))
	requirements.NoError(f.s.ClearMessageRepliesContext(t.Context(), f.source, []int64{child}))
	f.refresh(t)
	assertions.Equal(activityNow.AddDate(-5, 0, 0), f.activity(t, activityNow))
	assertions.Equal(conversationpolicy.Cold, f.tier(t))
}
func TestConversationPolicyActivityRejectsFutureAndCrossRoom(t *testing.T) {
	shared := testutil.NewTestStore(t)
	recent := activityNow.Add(-time.Hour)
	for _, crossSource := range []bool{false, true} {
		t.Run(strconv.FormatBool(crossSource), func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			g := newActivityFixtureOn(t, shared)
			source := g.source
			if crossSource {
				other, err := g.s.GetOrCreateSource("slack", "other:self")
				requirements.NoError(err)
				source = other.ID
			}
			room := g.room
			if !crossSource {
				var err error
				room, err = g.s.EnsureConversation(t.Context(), source, "other", "Other")
				requirements.NoError(err)
			}
			parent, err := g.s.UpsertMessage(&store.Message{SourceID: source, ConversationID: room, SourceMessageID: "parent", MessageType: "slack", IsFromMe: true, SentAt: sql.NullTime{Time: recent, Valid: true}})
			requirements.NoError(err)
			child := g.message(t, "child", activityNow, false)
			requirements.NoError(g.s.SetMessageReplyContext(t.Context(), child, parent))
			assertions.True(g.activity(t, activityNow).IsZero())
			assertions.Equal(conversationpolicy.Cold, g.tier(t))
		})
	}
}

func TestConversationPolicyRevisitsFutureActivityWhenEligible(t *testing.T) {
	shared := testutil.NewTestStore(t)
	for _, tc := range []struct {
		name string
		own  bool
	}{
		{name: "own post", own: true},
		{name: "explicit mention"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			f := newActivityFixtureOn(t, shared)
			future := activityNow.Add(time.Minute)
			id := f.message(t, "future-signal", future, tc.own)
			if !tc.own {
				requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{f.self}, []string{"Self"}))
			}

			_, err := f.s.RefreshConversationPolicy(t.Context(), []int64{f.room}, activityNow)
			requirements.NoError(err)
			assertions.Equal(conversationpolicy.Cold, f.tier(t))
			assertions.True(f.activity(t, activityNow).IsZero())

			// No archive write follows the initial scan. Expiry must revisit this
			// room after the provider timestamp becomes eligible.
			_, err = f.s.ExpireConversationPolicy(t.Context(), future.Add(time.Second))
			requirements.NoError(err)
			assertions.Equal(conversationpolicy.Full, f.tier(t))
			assertions.Equal(future, f.activity(t, future.Add(time.Second)))
		})
	}
}

func TestConversationPolicyConfigurationChangeKeepsFutureActivityCheckpoint(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	settings := conversationpolicy.RecommendedSettings()
	_, err := f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)

	future := activityNow.Add(time.Minute)
	f.message(t, "future-signal", future, true)
	_, err = f.s.RefreshConversationPolicy(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Cold, f.tier(t))
	assertions.True(f.activity(t, activityNow).IsZero())

	// A settings change must not advance the expiry checkpoint past a signal
	// that has just become eligible but was still in the future at its scan.
	settings.ActivityWindowDays++
	_, err = f.s.ConfigureConversationPolicy(t.Context(), settings, future.Add(time.Second))
	requirements.NoError(err)
	_, err = f.s.ExpireConversationPolicy(t.Context(), future.Add(2*time.Second))
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Full, f.tier(t))
	assertions.Equal(future, f.activity(t, future.Add(2*time.Second)))
}

func TestConversationPolicyActivityNewestFirstReplyRepair(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	recent := activityNow.Add(-time.Hour)
	f.message(t, "reply", recent, false)
	requirements.NoError(f.s.SetReplyToContext(t.Context(), f.source, "reply", "parent"))
	f.refresh(t)
	assertions.Equal(conversationpolicy.Cold, f.tier(t))
	f.message(t, "parent", activityNow.AddDate(-4, 0, 0), true)
	requirements.NoError(f.s.SetReplyToContext(t.Context(), f.source, "reply", "parent"))
	f.refresh(t)
	assertions.Equal(conversationpolicy.Full, f.tier(t))
	assertions.Equal(recent, f.activity(t, activityNow))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	requirements.ErrorIs(f.s.ClearMessageRepliesContext(ctx, f.source, []int64{1}), context.Canceled)
	assertions.Equal(conversationpolicy.Full, f.tier(t))
	requirements.NoError(f.s.SetReplyToContext(t.Context(), f.source, "reply", "missing"))
	f.refresh(t)
	assertions.Equal(conversationpolicy.Cold, f.tier(t))
}

func TestSetReplyToPreservesCrossConversationThreadReference(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	parentAt := activityNow.Add(-time.Hour)
	parent := f.message(t, "channel-parent", parentAt, true)
	thread, err := f.s.EnsureConversation(t.Context(), f.source, "thread", "Synthetic thread")
	requirements.NoError(err)
	child, err := f.s.UpsertMessage(&store.Message{
		SourceID: f.source, ConversationID: thread, SourceMessageID: "thread-reply",
		MessageType: "slack", SentAt: sql.NullTime{Time: activityNow, Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(f.s.SetReplyToContext(t.Context(), f.source, "thread-reply", "channel-parent"))

	var linkedParent sql.NullInt64
	requirements.NoError(f.s.DB().QueryRowContext(t.Context(), f.s.Rebind(`SELECT reply_to_message_id FROM messages WHERE id=?`), child).Scan(&linkedParent))
	assertions.True(linkedParent.Valid)
	assertions.Equal(parent, linkedParent.Int64)
	assertions.Equal(parentAt, f.activity(t, activityNow))
	activity, err := f.s.ConversationLastActivityContext(t.Context(), thread, activityNow)
	requirements.NoError(err)
	assertions.True(activity.IsZero())
}

func TestConversationPolicySelfRevisionReattributesHistory(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	_, err := f.s.RemoveAccountIdentity(f.source, "self@example.test")
	requirements.NoError(err)
	id := f.message(t, "mention", activityNow.Add(-time.Hour), false)
	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{f.self}, nil))
	settings := conversationpolicy.RecommendedSettings()
	_, err = f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Cold, f.tier(t))
	requirements.NoError(f.s.AddAccountIdentity(f.source, "self@example.test", "manual"))
	_, err = f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Full, f.tier(t))
	assertions.Equal(activityNow.Add(-time.Hour), f.activity(t, activityNow))
	_, err = f.s.RemoveAccountIdentity(f.source, "self@example.test")
	requirements.NoError(err)
	_, err = f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Cold, f.tier(t))
	assertions.True(f.activity(t, activityNow).IsZero())
}

func TestColdPolicyHidesProjectedActivityBeforeRetractionCompletes(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	f := newActivityFixture(t)
	requirements.NoError(f.s.SetConversationPolicyOverride(t.Context(), f.source, "room", conversationpolicy.Full))
	// The projector expands the tier change's room marker before projecting.
	_, err := activityrepo.New(f.s).ExpandActivityConversationQueueContext(t.Context(), func() error { return nil })
	requirements.NoError(err)
	person, _, err := f.s.CreatePersonFromParticipant(f.other)
	requirements.NoError(err)
	occurredAt := activityNow.Add(-time.Hour)
	messageID, err := f.s.UpsertMessage(&store.Message{
		SourceID: f.source, ConversationID: f.room, SourceMessageID: "policy-activity",
		MessageType: "slack", SentAt: sql.NullTime{Time: occurredAt, Valid: true},
		SenderID: sql.NullInt64{Int64: f.other, Valid: true},
	})
	requirements.NoError(err)
	candidates, err := activityrepo.New(f.s).LoadQueuedActivityCandidatesContext(t.Context(), 10)
	requirements.NoError(err)
	var candidate *activityrecord.Candidate
	for i := range candidates {
		if candidates[i].MessageID == messageID {
			candidate = &candidates[i]
			break
		}
	}
	requirements.NotNil(candidate)
	_, err = activityrepo.New(f.s).ProjectActivityBatchContext(t.Context(), []activityrepo.Projection{
		activityfixture.FromCandidate(t, *candidate, person.ID, occurredAt),
	})
	requirements.NoError(err)
	revisions, err := activityrepo.New(f.s).ContactRevisionsContext(t.Context())
	requirements.NoError(err)
	activityfixture.SeedReconciledEpoch(t, f.s, revisions)
	requirements.NoError(activityrepo.New(f.s).RecomputeContactStateContext(t.Context(), []int64{person.ID}, revisions))
	state, err := f.s.ContactStateContext(t.Context(), person.ID, activityNow)
	requirements.NoError(err)
	assertions.False(state.Stale)
	requirements.NotNil(state.LastContactAt)
	requirements.Equal(occurredAt, *state.LastContactAt)

	requirements.NoError(f.s.SetConversationPolicyOverride(t.Context(), f.source, "room", conversationpolicy.Cold))
	var storedEvents int
	requirements.NoError(f.s.DB().QueryRowContext(t.Context(), f.s.Rebind(`SELECT COUNT(*) FROM activity_events WHERE message_id=?`), messageID).Scan(&storedEvents))
	assertions.Equal(1, storedEvents, "the async projector may not have retracted the stored row yet")
	state, err = f.s.ContactStateContext(t.Context(), person.ID, activityNow)
	requirements.NoError(err)
	assertions.True(state.Stale)
	assertions.Nil(state.LastContactAt, "stale contact summaries must read only current Full activity")
	assertions.Zero(state.InteractionCount)
	days, err := f.s.PersonDaysContext(t.Context(), store.PersonDaysRequest{
		PersonID: person.ID, From: occurredAt.Format(time.DateOnly), To: occurredAt.Format(time.DateOnly),
	})
	requirements.NoError(err)
	assertions.Zero(days.TotalCount, "Cold projected events must disappear from activity pages immediately")
}

func TestConversationPolicyExpiryDoesNotRecomputeActivity(t *testing.T) {
	requirements := require.New(t)

	f := newActivityFixture(t)
	f.message(t, "own", activityNow, true)
	_, err := f.s.RefreshConversationPolicy(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)
	// Move the expiry checkpoint past the message so the later pass has no
	// timestamps entering its interval.
	_, err = f.s.ExpireConversationPolicy(t.Context(), activityNow.Add(time.Second))
	requirements.NoError(err)
	// Hide the activity signal and bodies: expiry may read participant bindings
	// for people retraction, but must not recompute activity from history.
	_, err = f.s.DB().ExecContext(t.Context(), `ALTER TABLE messages RENAME COLUMN source_is_from_me TO activity_hidden_own_signal`)
	requirements.NoError(err)
	// PostgreSQL's existing embed_gen update journal resolves message_bodies
	// even without a body change. Keep that unrelated trigger relation intact.
	if !f.s.IsPostgreSQL() {
		_, err = f.s.DB().ExecContext(t.Context(), `ALTER TABLE message_bodies RENAME TO activity_hidden_bodies`)
		requirements.NoError(err)
	}
	_, err = f.s.ConversationLastActivityContext(t.Context(), f.room, activityNow)
	requirements.Error(err, "the actual history reader must fail with its signal column hidden")
	_, err = f.s.ExpireConversationPolicy(t.Context(), activityNow.Add(180*24*time.Hour+time.Nanosecond))
	requirements.NoError(err)
	assert.Equal(t, conversationpolicy.Cold, f.tier(t))
}

// Future signals cannot hide the maximum past signal, in either insertion
// order, including a room already cold. The oracle is the generated past time.
func FuzzConversationPolicyActivityFutureDoesNotMaskRecent(f *testing.F) {
	f.Add(uint32(1), uint32(1), false, false, int16(0))
	f.Add(uint32(86400), uint32(86400), true, true, int16(0))
	f.Add(uint32(0), uint32(0), true, false, int16(0))
	f.Add(uint32(180*24*3600), uint32(1), false, true, int16(12*60))
	f.Fuzz(func(t *testing.T, pastSeconds, futureSeconds uint32, reverse, cold bool, offsetMinutes int16) {
		fixture := newActivityFixture(t)
		past := activityNow.Add(-time.Duration(uint64(pastSeconds)%(365*24*3600)) * time.Second)
		future := activityNow.Add(time.Duration(1+uint64(futureSeconds)%(365*24*3600)) * time.Second)
		offset := int(offsetMinutes) % (14*60 + 1) * 60
		storedPast := past.In(time.FixedZone("past", offset))
		storedFuture := future.In(time.FixedZone("future", -offset))
		if reverse {
			fixture.message(t, "future", storedFuture, true)
			fixture.message(t, "past", storedPast, true)
		} else {
			fixture.message(t, "past", storedPast, true)
			fixture.message(t, "future", storedFuture, true)
		}
		fixture.message(t, "older", past.Add(-time.Hour), true)
		tier := conversationpolicy.Full
		if cold {
			tier = conversationpolicy.Cold
		}
		require.NoError(t, fixture.s.SetConversationPolicyOverride(t.Context(), fixture.source, "room", tier))
		assert.Equal(t, past, fixture.activity(t, activityNow))
	})
}

func TestConversationPolicyActivityUnchangedConfigureDoesNotScanHistory(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	f.message(t, "own", activityNow, true)
	settings := conversationpolicy.RecommendedSettings()
	before, err := f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	_, err = f.s.DB().ExecContext(t.Context(), `ALTER TABLE messages RENAME TO activity_hidden_messages`)
	requirements.NoError(err)
	_, err = f.s.DB().ExecContext(t.Context(), `ALTER TABLE message_bodies RENAME TO activity_hidden_bodies`)
	requirements.NoError(err)
	after, err := f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assertions.Equal(before.Revision, after.Revision)
	assertions.Empty(after.ChangedConversationIDs)
}

func TestConversationPolicyActivityTimestampFallbackAndSourceSelf(t *testing.T) {
	shared := testutil.NewTestStore(t)
	for _, field := range []string{"received", "internal", "unconfirmed source", "all resolved participants", "from snapshot"} {
		t.Run(field, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			f := newActivityFixtureOn(t, shared)
			at := activityNow.Add(-time.Hour)
			msg := &store.Message{SourceID: f.source, ConversationID: f.room, SourceMessageID: "signal", MessageType: "slack", IsFromMe: true}
			switch field {
			case "received":
				msg.ReceivedAt = sql.NullTime{Time: at, Valid: true}
			case "internal":
				msg.InternalDate = sql.NullTime{Time: at, Valid: true}
			default:
				msg.SentAt = sql.NullTime{Time: at, Valid: true}
				msg.IsFromMe = false
			}
			if field == "unconfirmed source" {
				other, err := f.s.GetOrCreateSource("slack", "other:self")
				requirements.NoError(err)
				msg.SourceID = other.ID
				msg.SenderID = sql.NullInt64{Int64: f.self, Valid: true}
			}
			if field == "from snapshot" {
				msg.SenderID = sql.NullInt64{Int64: f.self, Valid: true}
			}
			id, err := f.s.UpsertMessage(msg)
			requirements.NoError(err)
			if field == "all resolved participants" {
				var second int64
				requirements.NoError(f.s.DB().QueryRowContext(t.Context(), `INSERT INTO participants(display_name) VALUES('Alias') RETURNING id`).Scan(&second))
				requirements.NoError(f.s.SetParticipantIdentifier(second, "email", "SELF@EXAMPLE.TEST"))
				requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{second}, nil))
			}
			if field == "from snapshot" {
				_, err = f.s.DB().ExecContext(t.Context(), f.s.Rebind(`INSERT INTO message_recipients(message_id,participant_id,recipient_type,email_address) VALUES(?,?,'from','peer@example.test')`), id, f.self)
				requirements.NoError(err)
			}
			if field == "unconfirmed source" || field == "from snapshot" {
				assertions.True(f.activity(t, activityNow).IsZero())
			} else {
				assertions.Equal(at, f.activity(t, activityNow))
			}
		})
	}
}

func TestConversationPolicySelfRevisionIgnoresUnrelatedIdentityDrift(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	a, err := f.s.EnsureParticipant("peer-a@example.test", "Peer A", "example.test")
	requirements.NoError(err)
	b, err := f.s.EnsureParticipant("peer-b@example.test", "Peer B", "example.test")
	requirements.NoError(err)
	f.message(t, "own", activityNow, true)
	settings := conversationpolicy.RecommendedSettings()
	before, err := f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	_, err = f.s.LinkParticipants(a, b)
	requirements.NoError(err)
	// Any reattribution would fail against the hidden history. Linking two
	// unrelated people must only advance the observed revision marker.
	_, err = f.s.DB().ExecContext(t.Context(), `ALTER TABLE messages RENAME TO activity_hidden_messages`)
	requirements.NoError(err)
	after, err := f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assertions.Equal(before.Revision, after.Revision)
	assertions.Empty(after.ChangedConversationIDs)
	again, err := f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assertions.Equal(before.Revision, again.Revision)
}

func TestConversationPolicySelfRevisionResolvesNewParticipantMapping(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	var alias int64
	requirements.NoError(f.s.DB().QueryRowContext(t.Context(), `INSERT INTO participants(display_name) VALUES('Alias') RETURNING id`).Scan(&alias))
	id := f.message(t, "mention", activityNow.Add(-time.Hour), false)
	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{alias}, nil))
	settings := conversationpolicy.RecommendedSettings()
	_, err := f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Cold, f.tier(t))
	requirements.NoError(f.s.SetParticipantIdentifier(alias, "email", "SELF@EXAMPLE.TEST"))
	_, err = f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Full, f.tier(t))
}

func TestConversationPolicySlackOwnerIdentifierReassignment(t *testing.T) {
	shared := testutil.NewTestStore(t)
	for _, mode := range []string{"one room", "multiple rooms", "configure"} {
		t.Run(mode, func(t *testing.T) {
			f := newActivityFixtureOn(t, shared)
			require.NoError(t, f.s.SetParticipantIdentifierContext(t.Context(), f.self, "slack", "team:self"))
			_, err := f.s.RemoveAccountIdentity(f.source, "self@example.test")
			require.NoError(t, err)
			id := f.message(t, "mention", activityNow.Add(-time.Hour), false)
			require.NoError(t, f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{f.self}, nil))
			settings := conversationpolicy.RecommendedSettings()
			_, err = f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
			require.NoError(t, err)
			_, err = f.s.ExpireConversationPolicy(t.Context(), activityNow)
			require.NoError(t, err)
			require.Equal(t, conversationpolicy.Full, f.tier(t))
			require.NoError(t, f.s.SetParticipantIdentifierContext(t.Context(), f.other, "slack", "team:self"))
			due, err := f.s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow)
			require.NoError(t, err)
			require.True(t, due)
			ids := []int64{f.room}
			if mode == "multiple rooms" {
				room, err := f.s.EnsureConversation(t.Context(), f.source, "other-room", "Other room")
				require.NoError(t, err)
				ids = append(ids, room)
			}
			if mode == "configure" {
				_, err = f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
			} else {
				_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), ids, activityNow)
			}
			require.NoError(t, err)
			assert.Equal(t, conversationpolicy.Cold, f.tier(t))
		})
	}
}

func TestConversationPolicyUnrelatedIdentifierDoesNotTriggerRefresh(t *testing.T) {
	f := newActivityFixture(t)
	settings := conversationpolicy.RecommendedSettings()
	_, err := f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	require.NoError(t, err)
	_, err = f.s.ExpireConversationPolicy(t.Context(), activityNow)
	require.NoError(t, err)
	var before string
	require.NoError(t, f.s.DB().QueryRowContext(t.Context(), `SELECT value FROM archive_metadata WHERE key='identity_revision'`).Scan(&before))
	require.NoError(t, f.s.SetParticipantIdentifierContext(t.Context(), f.other, "slack", "team:other"))
	var after string
	require.NoError(t, f.s.DB().QueryRowContext(t.Context(), `SELECT value FROM archive_metadata WHERE key='identity_revision'`).Scan(&after))
	assert.Equal(t, before, after)
	for range 3 {
		due, err := f.s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow)
		require.NoError(t, err)
		assert.False(t, due)
		f.refreshIfNeeded(t)
	}
}

func TestConversationPolicyRechecksSlackOwnerAfterUpgrade(t *testing.T) {
	f := newActivityFixture(t)
	settings := conversationpolicy.RecommendedSettings()
	require.NoError(t, f.s.SetParticipantIdentifierContext(t.Context(), f.self, "slack", "team:self"))
	_, err := f.s.RemoveAccountIdentity(f.source, "self@example.test")
	require.NoError(t, err)
	id := f.message(t, "mention", activityNow.Add(-time.Hour), false)
	require.NoError(t, f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{f.self}, nil))
	_, err = f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	require.NoError(t, err)
	_, err = f.s.ExpireConversationPolicy(t.Context(), activityNow)
	require.NoError(t, err)
	require.Equal(t, conversationpolicy.Full, f.tier(t))
	// Simulate reassignment by an older version, which did not bump identity_revision.
	_, err = f.s.DB().ExecContext(t.Context(), f.s.Rebind(`UPDATE participant_identifiers SET participant_id=? WHERE identifier_type='slack' AND identifier_value='team:self'`), f.other)
	require.NoError(t, err)
	_, err = f.s.DB().ExecContext(t.Context(), `DELETE FROM archive_metadata WHERE key='conversation_policy_slack_owner_backfilled'`)
	require.NoError(t, err)
	due, err := f.s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow)
	require.NoError(t, err)
	require.True(t, due)
	_, err = f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	require.NoError(t, err)
	_, err = f.s.ExpireConversationPolicy(t.Context(), activityNow)
	require.NoError(t, err)
	_, err = f.s.ReconfigureConversationPolicy(t.Context(), activityNow)
	require.NoError(t, err)
	assert.Equal(t, conversationpolicy.Cold, f.tier(t))
	due, err = f.s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow)
	require.NoError(t, err)
	assert.False(t, due)
}

func TestConversationPolicyActivityBootstrapUsesEachSourceSelf(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	other, err := f.s.GetOrCreateSource("teams", "other@example.test")
	requirements.NoError(err)
	room, err := f.s.EnsureConversation(t.Context(), other.ID, "room", "Quiet other source")
	requirements.NoError(err)
	self, err := f.s.EnsureParticipant("other@example.test", "Other self", "example.test")
	requirements.NoError(err)
	requirements.NoError(f.s.AddAccountIdentity(other.ID, "other@example.test", "manual"))
	id, err := f.s.UpsertMessage(&store.Message{SourceID: other.ID, ConversationID: room, SourceMessageID: "mention", MessageType: "teams", SentAt: sql.NullTime{Time: activityNow.Add(-time.Hour), Valid: true}})
	requirements.NoError(err)
	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{self}, nil))
	_, err = f.s.ConfigureConversationPolicy(sourcescope.WithSourceIDs(t.Context(), []int64{f.source}), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	policies, err := f.s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	requirements.Len(policies, 2)
	assertions.Equal(conversationpolicy.Cold, policies[0].EffectiveTier)
	assertions.Equal(conversationpolicy.Full, policies[1].EffectiveTier)
}

func TestConversationPolicyExpiryMissingStateDoesNotScanHistory(t *testing.T) {
	requirements := require.New(t)

	f := newActivityFixture(t)
	f.message(t, "own", activityNow, true)
	f.refresh(t)
	_, err := f.s.DB().ExecContext(t.Context(), f.s.Rebind(`DELETE FROM conversation_policy WHERE conversation_id=?`), f.room)
	requirements.NoError(err)
	_, err = f.s.DB().ExecContext(t.Context(), `ALTER TABLE messages RENAME COLUMN source_is_from_me TO activity_hidden_own_signal`)
	requirements.NoError(err)
	_, err = f.s.ConversationLastActivityContext(t.Context(), f.room, activityNow)
	requirements.Error(err, "the actual history reader must fail with its signal column hidden")
	_, err = f.s.ExpireConversationPolicy(t.Context(), activityNow)
	requirements.NoError(err)
	assert.Equal(t, conversationpolicy.Cold, f.tier(t))
}

// The daemon skips its minute refresh only when configuring and expiring could
// not change policy state. Each case must make a refresh due again, and the
// refresh it triggers must apply the change the skipped ticks deferred.
func TestConversationPolicyRefreshDue(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	settings := conversationpolicy.RecommendedSettings()
	due := func(at time.Time) bool {
		t.Helper()
		got, err := f.s.ConversationPolicyRefreshDue(t.Context(), settings, at)
		requirements.NoError(err)
		return got
	}
	refresh := func(at time.Time) {
		t.Helper()
		_, err := f.s.ConfigureConversationPolicy(t.Context(), settings, at)
		requirements.NoError(err)
		_, err = f.s.ExpireConversationPolicy(t.Context(), at)
		requirements.NoError(err)
	}
	window := time.Duration(settings.ActivityWindowDays) * 24 * time.Hour

	assertions.True(due(activityNow), "an archive that has never expired policy needs a refresh")
	// Own activity keeps this unknown-size room full until it leaves the window.
	f.message(t, "own", activityNow.Add(-window).Add(90*time.Second), true)
	refresh(activityNow)
	requirements.Equal(conversationpolicy.Full, f.tier(t))
	assertions.False(due(activityNow.Add(time.Second)), "an unchanged archive skips the exclusive refresh")

	shorter := settings
	shorter.ActivityWindowDays = 30
	changed, err := f.s.ConversationPolicyRefreshDue(t.Context(), shorter, activityNow)
	requirements.NoError(err)
	assertions.True(changed, "new settings need configuration")

	f.message(t, "peer", activityNow.Add(-time.Hour), false)
	assertions.True(due(activityNow.Add(time.Second)), "a message write marks the room dirty")
	refresh(activityNow.Add(time.Second))
	assertions.False(due(activityNow.Add(2 * time.Second)))

	requirements.NoError(f.s.AddAccountIdentity(f.source, "self-alias@example.test", "manual"))
	assertions.True(due(activityNow.Add(2*time.Second)), "an identity change can move self attribution")
	refresh(activityNow.Add(2 * time.Second))
	assertions.False(due(activityNow.Add(3 * time.Second)))

	// Two minutes later the own message is behind the cutoff. Skipped ticks must
	// not hide that: the check reports due and expiry turns the room cold.
	later := activityNow.Add(2 * time.Minute)
	assertions.True(due(later), "last activity crossing the window cutoff is due")
	refresh(later)
	assertions.Equal(conversationpolicy.Cold, f.tier(t))
	assertions.False(due(later.Add(time.Second)))

	// A roster change leaves a tier hint. The minute loop runs for it only
	// when the room's tier would change, so a failed importer refresh is
	// still retried, and a roster change that keeps the tier costs nothing.
	requirements.NoError(f.s.SetConversationRosterRepairPendingContext(t.Context(), f.room, true))
	assertions.False(due(later.Add(time.Second)), "a roster repair that keeps the room cold is not due")
	requirements.NoError(f.s.SetConversationRosterRepairPendingContext(t.Context(), f.room, false))
	requirements.NoError(f.s.SetConversationMemberCountContext(t.Context(), f.room, 2))
	assertions.True(due(later.Add(2*time.Second)), "a roster change that makes the room full is due")
	refresh(later.Add(2 * time.Second))
	assertions.Equal(conversationpolicy.Full, f.tier(t))
	assertions.False(due(later.Add(3 * time.Second)))

	_, err = f.s.DB().ExecContext(t.Context(), f.s.Rebind(`INSERT INTO conversations(source_id, source_conversation_id, conversation_type, title) VALUES (?, 'unclassified', 'group_chat', 'Unclassified')`), f.source)
	requirements.NoError(err)
	assertions.True(due(later.Add(time.Second)), "a room without a policy row needs classification")
}

// Overrides also cover sources without automatic classification. A room such a
// source creates without a policy row must still make the minute refresh due.
func TestConversationPolicyRefreshDueAppliesOverridesOutsideAutomaticSources(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	settings := conversationpolicy.RecommendedSettings()
	settings.Overrides = []conversationpolicy.Override{{SourceType: "gmail", SourceIdentifier: "archive@example.test", ConversationID: "thread-1", Tier: conversationpolicy.Cold}}
	refresh := func(at time.Time) {
		t.Helper()
		_, err := s.ConfigureConversationPolicy(t.Context(), settings, at)
		requirements.NoError(err)
		_, err = s.ExpireConversationPolicy(t.Context(), at)
		requirements.NoError(err)
	}
	due := func(at time.Time) bool {
		t.Helper()
		got, err := s.ConversationPolicyRefreshDue(t.Context(), settings, at)
		requirements.NoError(err)
		return got
	}
	refresh(activityNow)
	assertions.False(due(activityNow.Add(time.Second)))

	source, err := s.GetOrCreateSource("gmail", "archive@example.test")
	requirements.NoError(err)
	var room int64
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`INSERT INTO conversations(source_id, source_conversation_id, conversation_type, title)
		VALUES (?, 'thread-1', 'email_thread', 'Thread') RETURNING id`), source.ID).Scan(&room))
	assertions.True(due(activityNow.Add(time.Second)), "an overridden room without its tier needs a refresh")
	refresh(activityNow.Add(time.Second))
	var tier string
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT effective_tier FROM conversation_policy WHERE conversation_id = ?`), room).Scan(&tier))
	assertions.Equal(string(conversationpolicy.Cold), tier)
	assertions.False(due(activityNow.Add(2 * time.Second)))
}

func TestConversationPolicyRefreshDueWithoutAutomaticSources(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	source, err := s.GetOrCreateSource("gmail", "mail-only@example.test")
	requirements.NoError(err)
	_, err = s.EnsureConversation(t.Context(), source.ID, "thread-1", "Thread")
	requirements.NoError(err)
	settings := conversationpolicy.DefaultSettings()
	_, err = s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	_, err = s.ExpireConversationPolicy(t.Context(), activityNow)
	requirements.NoError(err)

	due, err := s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow.Add(time.Minute))
	requirements.NoError(err)
	assertions.False(due, "an unchanged mail-only archive with no policy rows needs no refresh")
	requirements.NoError(s.AddAccountIdentity(source.ID, "owner@example.test", "manual"))
	due, err = s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow.Add(time.Minute))
	requirements.NoError(err)
	assertions.True(due, "identity changes require configuration even without chat sources")
	_, err = s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)

	due, err = s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow.Add(-time.Minute))
	requirements.NoError(err)
	assertions.True(due, "a saved expiry checkpoint in the future requires a refresh")

	withOverride := settings
	withOverride.Overrides = []conversationpolicy.Override{{
		SourceType: "gmail", SourceIdentifier: "mail-only@example.test",
		ConversationID: "thread-1", Tier: conversationpolicy.Cold,
	}}
	due, err = s.ConversationPolicyRefreshDue(t.Context(), withOverride, activityNow.Add(time.Minute))
	requirements.NoError(err)
	assertions.True(due, "adding a config override on a mail-only archive requires a refresh")

	_, err = s.ConfigureConversationPolicy(t.Context(), withOverride, activityNow.Add(time.Minute))
	requirements.NoError(err)
	_, err = s.ExpireConversationPolicy(t.Context(), activityNow.Add(time.Minute))
	requirements.NoError(err)
	due, err = s.ConversationPolicyRefreshDue(t.Context(), withOverride, activityNow.Add(2*time.Minute))
	requirements.NoError(err)
	assertions.False(due, "an applied override with no automatic chat sources needs no refresh")

	_, err = s.DB().ExecContext(t.Context(), `UPDATE archive_metadata SET value='not-a-timestamp' WHERE key='conversation_policy_activity_expiry_checked_at'`)
	requirements.NoError(err)
	_, err = s.ConversationPolicyRefreshDue(t.Context(), withOverride, activityNow.Add(3*time.Minute))
	assertions.ErrorContains(err, "parse conversation activity expiry checkpoint")
}

// A roster repair marker and the room's refresh request commit together. If
// the request cannot be saved, the marker stays as it was, so the provider's
// retry repeats the change instead of finding it already done.
func TestConversationRosterRepairMarkerCommitsWithRefreshRequest(t *testing.T) {
	f := newActivityFixture(t)
	if f.s.IsPostgreSQL() {
		t.Skip("a SQLite trigger injects the request failure")
	}
	marker := func() string {
		t.Helper()
		metadata, err := f.s.GetConversationMetadataContext(t.Context(), f.room)
		require.NoError(t, err)
		return metadata.String
	}
	_, err := f.s.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_policy_refresh_request BEFORE INSERT ON archive_metadata
		WHEN NEW.key LIKE 'conversation_policy_activity_dirty:%' BEGIN SELECT RAISE(ABORT, 'refresh request blocked'); END`)
	require.NoError(t, err)
	require.Error(t, f.s.SetConversationRosterRepairPendingContext(t.Context(), f.room, true))
	assert.NotContains(t, marker(), "roster_repair_pending")

	_, err = f.s.DB().ExecContext(t.Context(), `DROP TRIGGER reject_policy_refresh_request`)
	require.NoError(t, err)
	require.NoError(t, f.s.SetConversationRosterRepairPendingContext(t.Context(), f.room, true))
	assert.Contains(t, marker(), "roster_repair_pending")
}

// Batched activity refresh on a source without confirmed identities or self
// participants must isolate rooms from each other (including cross-room
// replies) and clear last_activity_at when own activity is withdrawn.
func TestRefreshConversationPolicyBatchedActivityNoIdentities(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	src, err := s.GetOrCreateSource("discord", "guild-noid")
	requirements.NoError(err)
	roomOwn, err := s.EnsureConversationWithType(src.ID, "own", "channel", "Own")
	requirements.NoError(err)
	roomReply, err := s.EnsureConversationWithType(src.ID, "reply", "channel", "Reply")
	requirements.NoError(err)
	roomQuiet, err := s.EnsureConversationWithType(src.ID, "quiet", "channel", "Quiet")
	requirements.NoError(err)

	ownAt := activityNow.Add(-2 * time.Hour)
	replyAt := activityNow.Add(-time.Hour)
	ownMsg, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: roomOwn, SourceMessageID: "own-1", MessageType: "discord", SentAt: sql.NullTime{Time: ownAt, Valid: true}, IsFromMe: true})
	requirements.NoError(err)
	oldParent, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: roomReply, SourceMessageID: "old-parent", MessageType: "discord", SentAt: sql.NullTime{Time: activityNow.AddDate(-2, 0, 0), Valid: true}, IsFromMe: true})
	requirements.NoError(err)
	replyChild, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: roomReply, SourceMessageID: "reply-child", MessageType: "discord", SentAt: sql.NullTime{Time: replyAt, Valid: true}})
	requirements.NoError(err)
	requirements.NoError(s.SetMessageReplyContext(t.Context(), replyChild, oldParent))
	crossRoomChild, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: roomQuiet, SourceMessageID: "cross-child", MessageType: "discord", SentAt: sql.NullTime{Time: replyAt, Valid: true}})
	requirements.NoError(err)
	requirements.NoError(s.SetMessageReplyContext(t.Context(), crossRoomChild, ownMsg))

	_, err = s.RefreshConversationPolicy(t.Context(), []int64{roomOwn, roomReply, roomQuiet, roomOwn}, activityNow)
	requirements.NoError(err)

	byRoom := func() map[int64]store.ConversationPolicy {
		t.Helper()
		rows, err := s.ListConversationPolicies(t.Context())
		requirements.NoError(err)
		out := make(map[int64]store.ConversationPolicy, len(rows))
		for _, row := range rows {
			out[row.ConversationID] = row
		}
		return out
	}

	got := byRoom()
	assertions.Equal(conversationpolicy.Full, got[roomOwn].EffectiveTier)
	assertions.True(ownAt.Equal(got[roomOwn].LastActivity))
	assertions.Equal(conversationpolicy.Full, got[roomReply].EffectiveTier)
	assertions.True(replyAt.Equal(got[roomReply].LastActivity))
	assertions.Equal(conversationpolicy.Cold, got[roomQuiet].EffectiveTier)
	assertions.True(got[roomQuiet].LastActivity.IsZero())

	// Withdrawing the own signal must clear last_activity_at and demote the room.
	_, err = s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: roomOwn, SourceMessageID: "own-1", MessageType: "discord", SentAt: sql.NullTime{Time: ownAt, Valid: true}, IsFromMe: false})
	requirements.NoError(err)
	_, err = s.RefreshConversationPolicy(t.Context(), []int64{roomOwn, roomReply, roomQuiet}, activityNow)
	requirements.NoError(err)

	got = byRoom()
	assertions.Equal(conversationpolicy.Cold, got[roomOwn].EffectiveTier)
	assertions.True(got[roomOwn].LastActivity.IsZero())
	assertions.Equal(conversationpolicy.Full, got[roomReply].EffectiveTier)
	assertions.True(replyAt.Equal(got[roomReply].LastActivity))
}

// Batched activity refresh with a confirmed identity must evaluate both
// from-envelope matches and sender-owner fallbacks while letting a non-matching
// from envelope override sender_id.
func TestRefreshConversationPolicyBatchedActivityConfirmedIdentityAndEnvelope(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	src, err := s.GetOrCreateSource("discord", "guild-id")
	requirements.NoError(err)
	selfP, err := s.EnsureParticipant("self@example.test", "Self", "example.test")
	requirements.NoError(err)
	otherP, err := s.EnsureParticipant("other@example.test", "Other", "example.test")
	requirements.NoError(err)
	requirements.NoError(s.AddAccountIdentity(src.ID, "self@example.test", "manual"))

	roomEnv, err := s.EnsureConversationWithType(src.ID, "env", "channel", "Envelope")
	requirements.NoError(err)
	roomSender, err := s.EnsureConversationWithType(src.ID, "sender", "channel", "Sender")
	requirements.NoError(err)
	roomBlocked, err := s.EnsureConversationWithType(src.ID, "blocked", "channel", "Blocked")
	requirements.NoError(err)

	envAt := activityNow.Add(-3 * time.Hour)
	senderAt := activityNow.Add(-2 * time.Hour)
	blockedAt := activityNow.Add(-time.Hour)

	envMsg, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: roomEnv, SourceMessageID: "env-1", MessageType: "discord", SenderID: sql.NullInt64{Int64: otherP, Valid: true}, SentAt: sql.NullTime{Time: envAt, Valid: true}})
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO message_recipients(message_id, participant_id, recipient_type, email_address) VALUES (?, ?, 'from', 'SELF@example.test')`), envMsg, otherP)
	requirements.NoError(err)

	_, err = s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: roomSender, SourceMessageID: "sender-1", MessageType: "discord", SenderID: sql.NullInt64{Int64: selfP, Valid: true}, SentAt: sql.NullTime{Time: senderAt, Valid: true}})
	requirements.NoError(err)

	blockedMsg, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: roomBlocked, SourceMessageID: "blocked-1", MessageType: "discord", SenderID: sql.NullInt64{Int64: selfP, Valid: true}, SentAt: sql.NullTime{Time: blockedAt, Valid: true}})
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO message_recipients(message_id, participant_id, recipient_type, email_address) VALUES (?, ?, 'from', 'other@example.test')`), blockedMsg, otherP)
	requirements.NoError(err)

	_, err = s.RefreshConversationPolicy(t.Context(), []int64{roomEnv, roomSender, roomBlocked}, activityNow)
	requirements.NoError(err)

	rows, err := s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	got := make(map[int64]store.ConversationPolicy, len(rows))
	for _, row := range rows {
		got[row.ConversationID] = row
	}
	assertions.Equal(conversationpolicy.Full, got[roomEnv].EffectiveTier)
	assertions.True(envAt.Equal(got[roomEnv].LastActivity))
	assertions.Equal(conversationpolicy.Full, got[roomSender].EffectiveTier)
	assertions.True(senderAt.Equal(got[roomSender].LastActivity))
	assertions.Equal(conversationpolicy.Cold, got[roomBlocked].EffectiveTier)
	assertions.True(got[roomBlocked].LastActivity.IsZero())
}

// Per-room Beeper self proofs must keep rooms with distinct self participant
// sets in separate activity groups during a batched refresh.
func TestRefreshConversationPolicyBatchedBeeperDistinctSelfProofs(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	src, err := s.GetOrCreateSource("beeper", "acct-beeper")
	requirements.NoError(err)
	partA, err := s.EnsureParticipant("alpha@example.test", "Alpha", "example.test")
	requirements.NoError(err)
	partB, err := s.EnsureParticipant("beta@example.test", "Beta", "example.test")
	requirements.NoError(err)

	roomA, err := s.EnsureConversationWithType(src.ID, "room-a", "group_chat", "Room A")
	requirements.NoError(err)
	roomB, err := s.EnsureConversationWithType(src.ID, "room-b", "group_chat", "Room B")
	requirements.NoError(err)

	requirements.NoError(s.SetConversationMessagingRouteEvidence(t.Context(), roomA, store.MessagingRouteEvidence{
		ChatID: "room-a", AccountID: "acct-beeper", Network: "slack", ProviderType: "group",
		ObservedAt: activityNow.Add(-time.Hour), SelfParticipantIDs: []int64{partA},
	}))
	requirements.NoError(s.SetConversationMessagingRouteEvidence(t.Context(), roomB, store.MessagingRouteEvidence{
		ChatID: "room-b", AccountID: "acct-beeper", Network: "slack", ProviderType: "group",
		ObservedAt: activityNow.Add(-time.Hour), SelfParticipantIDs: []int64{partB},
	}))

	mentionAt := activityNow.Add(-time.Hour)
	msgA, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: roomA, SourceMessageID: "a-1", MessageType: "beeper", SentAt: sql.NullTime{Time: mentionAt, Valid: true}})
	requirements.NoError(err)
	requirements.NoError(s.ReplaceMessageRecipientsContext(t.Context(), msgA, "mention", []int64{partB}, nil))

	msgB, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: roomB, SourceMessageID: "b-1", MessageType: "beeper", SentAt: sql.NullTime{Time: mentionAt, Valid: true}})
	requirements.NoError(err)
	requirements.NoError(s.ReplaceMessageRecipientsContext(t.Context(), msgB, "mention", []int64{partB}, nil))

	_, err = s.RefreshConversationPolicy(t.Context(), []int64{roomA, roomB}, activityNow)
	requirements.NoError(err)

	rows, err := s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	got := make(map[int64]store.ConversationPolicy, len(rows))
	for _, row := range rows {
		got[row.ConversationID] = row
	}
	assertions.Equal(conversationpolicy.Cold, got[roomA].EffectiveTier)
	assertions.True(got[roomA].LastActivity.IsZero())
	assertions.Equal(conversationpolicy.Full, got[roomB].EffectiveTier)
	assertions.True(mentionAt.Equal(got[roomB].LastActivity))
}

// Combined confirmed identity and self-participant attribution must preserve
// source_is_from_me precedence, deduplicated fallback envelope blocking across
// sender_id and from-recipient rows, replies, and mentions on both SQLite and
// PostgreSQL.
func TestRefreshConversationPolicyActivityCombinedPathsAndPrecedence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)

	src, err := s.GetOrCreateSource("slack", "T99:UOWNER")
	requirements.NoError(err)
	ownerP, err := s.EnsureParticipant("owner@example.test", "Owner", "example.test")
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO participant_identifiers(participant_id, identifier_type, identifier_value, display_value) VALUES (?, 'slack', 'T99:UOWNER', 'Owner')`), ownerP)
	requirements.NoError(err)
	otherP, err := s.EnsureParticipant("other@example.test", "Other", "example.test")
	requirements.NoError(err)
	requirements.NoError(s.AddAccountIdentity(src.ID, "owner@example.test", "manual"))

	roomFromMe, err := s.EnsureConversationWithType(src.ID, "from-me", "channel", "FromMe")
	requirements.NoError(err)
	roomFromRecip, err := s.EnsureConversationWithType(src.ID, "from-recip", "channel", "FromRecip")
	requirements.NoError(err)
	roomBlockedRecip, err := s.EnsureConversationWithType(src.ID, "blocked-recip", "channel", "BlockedRecip")
	requirements.NoError(err)
	roomReplyToRecip, err := s.EnsureConversationWithType(src.ID, "reply-recip", "channel", "ReplyRecip")
	requirements.NoError(err)

	fromMeAt := activityNow.Add(-4 * time.Hour)
	fromRecipAt := activityNow.Add(-3 * time.Hour)
	replyAt := activityNow.Add(-2 * time.Hour)

	// source_is_from_me wins even when a non-matching usable from-envelope is present.
	fromMeMsg, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomFromMe, SourceMessageID: "fm-1",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: otherP, Valid: true},
		SentAt: sql.NullTime{Time: fromMeAt, Valid: true}, IsFromMe: true,
	})
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO message_recipients(message_id, participant_id, recipient_type, email_address) VALUES (?, ?, 'from', 'other@example.test')`), fromMeMsg, otherP)
	requirements.NoError(err)

	// message_recipients('from') matching self attributes ownership when sender_id differs and no usable from-envelope overrides it.
	fromRecipMsg, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomFromRecip, SourceMessageID: "fr-1",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: otherP, Valid: true},
		SentAt: sql.NullTime{Time: fromRecipAt, Valid: true},
	})
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO message_recipients(message_id, participant_id, recipient_type) VALUES (?, ?, 'from')`), fromRecipMsg, ownerP)
	requirements.NoError(err)

	// A non-matching usable from-envelope blocks from-recipient fallback attribution.
	blockedMsg, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomBlockedRecip, SourceMessageID: "br-1",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: otherP, Valid: true},
		SentAt: sql.NullTime{Time: fromRecipAt, Valid: true},
	})
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO message_recipients(message_id, participant_id, recipient_type, email_address) VALUES (?, ?, 'from', 'other@example.test')`), blockedMsg, ownerP)
	requirements.NoError(err)

	// A reply to an old own message attributed via from-recipient promotes the room using the reply timestamp.
	oldParent, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomReplyToRecip, SourceMessageID: "rr-parent",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: otherP, Valid: true},
		SentAt: sql.NullTime{Time: activityNow.AddDate(-1, 0, 0), Valid: true},
	})
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO message_recipients(message_id, participant_id, recipient_type) VALUES (?, ?, 'from')`), oldParent, ownerP)
	requirements.NoError(err)
	replyChild, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomReplyToRecip, SourceMessageID: "rr-child",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: otherP, Valid: true},
		SentAt: sql.NullTime{Time: replyAt, Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(s.SetMessageReplyContext(t.Context(), replyChild, oldParent))

	_, err = s.RefreshConversationPolicy(t.Context(), []int64{roomFromMe, roomFromRecip, roomBlockedRecip, roomReplyToRecip}, activityNow)
	requirements.NoError(err)

	rows, err := s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	got := make(map[int64]store.ConversationPolicy, len(rows))
	for _, row := range rows {
		got[row.ConversationID] = row
	}
	assertions.Equal(conversationpolicy.Full, got[roomFromMe].EffectiveTier)
	assertions.True(fromMeAt.Equal(got[roomFromMe].LastActivity))
	assertions.Equal(conversationpolicy.Full, got[roomFromRecip].EffectiveTier)
	assertions.True(fromRecipAt.Equal(got[roomFromRecip].LastActivity))
	assertions.Equal(conversationpolicy.Cold, got[roomBlockedRecip].EffectiveTier)
	assertions.True(got[roomBlockedRecip].LastActivity.IsZero())
	assertions.Equal(conversationpolicy.Full, got[roomReplyToRecip].EffectiveTier)
	assertions.True(replyAt.Equal(got[roomReplyToRecip].LastActivity))
}

// When a room has a recent source_is_from_me message, PostgreSQL's base_max
// pruning must still surface newer replies to older own messages (both
// source_is_from_me and fallback-attributed parents), newer mentions, and
// non-future replies to future-dated own parents.
func TestRefreshConversationPolicyActivityBaseMaxReplyAndMentionEdgeCases(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)

	src, err := s.GetOrCreateSource("slack", "T88:UOWNER")
	requirements.NoError(err)
	ownerP, err := s.EnsureParticipant("owner@example.test", "Owner", "example.test")
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(
		`INSERT INTO participant_identifiers(participant_id, identifier_type, identifier_value, display_value) VALUES (?, 'slack', 'T88:UOWNER', 'Owner')`,
	), ownerP)
	requirements.NoError(err)
	otherP, err := s.EnsureParticipant("other@example.test", "Other", "example.test")
	requirements.NoError(err)

	roomReplyOldFallback, err := s.EnsureConversationWithType(src.ID, "reply-old-fallback", "channel", "ReplyOldFallback")
	requirements.NoError(err)
	roomReplyOldFromMe, err := s.EnsureConversationWithType(src.ID, "reply-old-fromme", "channel", "ReplyOldFromMe")
	requirements.NoError(err)
	roomNewerMention, err := s.EnsureConversationWithType(src.ID, "newer-mention", "channel", "NewerMention")
	requirements.NoError(err)
	roomFutureParent, err := s.EnsureConversationWithType(src.ID, "future-parent", "channel", "FutureParent")
	requirements.NoError(err)

	baseAt := activityNow.Add(-5 * time.Hour)
	newerAt := activityNow.Add(-1 * time.Hour)
	oldParentAt := activityNow.AddDate(-2, 0, 0)
	futureParentAt := activityNow.Add(2 * time.Hour)

	// 1. Recent source_is_from_me + even newer reply to an old fallback-attributed own parent.
	_, err = s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomReplyOldFallback, SourceMessageID: "rof-base",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: ownerP, Valid: true},
		SentAt: sql.NullTime{Time: baseAt, Valid: true}, IsFromMe: true,
	})
	requirements.NoError(err)
	oldFallbackParent, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomReplyOldFallback, SourceMessageID: "rof-old-parent",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: otherP, Valid: true},
		SentAt: sql.NullTime{Time: oldParentAt, Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(s.ReplaceMessageRecipientsContext(t.Context(), oldFallbackParent, "from", []int64{ownerP}, nil))
	newerFallbackReply, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomReplyOldFallback, SourceMessageID: "rof-reply",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: otherP, Valid: true},
		SentAt: sql.NullTime{Time: newerAt, Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(s.SetMessageReplyContext(t.Context(), newerFallbackReply, oldFallbackParent))

	// 2. Recent source_is_from_me + even newer reply to an old source_is_from_me parent.
	_, err = s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomReplyOldFromMe, SourceMessageID: "rfm-base",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: ownerP, Valid: true},
		SentAt: sql.NullTime{Time: baseAt, Valid: true}, IsFromMe: true,
	})
	requirements.NoError(err)
	oldFromMeParent, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomReplyOldFromMe, SourceMessageID: "rfm-old-parent",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: ownerP, Valid: true},
		SentAt: sql.NullTime{Time: oldParentAt, Valid: true}, IsFromMe: true,
	})
	requirements.NoError(err)
	newerFromMeReply, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomReplyOldFromMe, SourceMessageID: "rfm-reply",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: otherP, Valid: true},
		SentAt: sql.NullTime{Time: newerAt, Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(s.SetMessageReplyContext(t.Context(), newerFromMeReply, oldFromMeParent))

	// 3. Recent source_is_from_me + even newer mention on another participant's message.
	_, err = s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomNewerMention, SourceMessageID: "nm-base",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: ownerP, Valid: true},
		SentAt: sql.NullTime{Time: baseAt, Valid: true}, IsFromMe: true,
	})
	requirements.NoError(err)
	mentionMsg, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomNewerMention, SourceMessageID: "nm-mention",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: otherP, Valid: true},
		SentAt: sql.NullTime{Time: newerAt, Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(s.ReplaceMessageRecipientsContext(t.Context(), mentionMsg, "mention", []int64{ownerP}, nil))

	// 4. Future-dated own parent (> now) with a non-future reply (<= now).
	futureParent, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomFutureParent, SourceMessageID: "fp-parent",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: ownerP, Valid: true},
		SentAt: sql.NullTime{Time: futureParentAt, Valid: true}, IsFromMe: true,
	})
	requirements.NoError(err)
	replyToFuture, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomFutureParent, SourceMessageID: "fp-reply",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: otherP, Valid: true},
		SentAt: sql.NullTime{Time: newerAt, Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(s.SetMessageReplyContext(t.Context(), replyToFuture, futureParent))

	_, err = s.RefreshConversationPolicy(t.Context(), []int64{
		roomReplyOldFallback, roomReplyOldFromMe, roomNewerMention, roomFutureParent,
	}, activityNow)
	requirements.NoError(err)

	rows, err := s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	got := make(map[int64]store.ConversationPolicy, len(rows))
	for _, row := range rows {
		got[row.ConversationID] = row
	}
	assertions.True(newerAt.Equal(got[roomReplyOldFallback].LastActivity))
	assertions.True(newerAt.Equal(got[roomReplyOldFromMe].LastActivity))
	assertions.True(newerAt.Equal(got[roomNewerMention].LastActivity))
	assertions.True(newerAt.Equal(got[roomFutureParent].LastActivity))
}

// RefreshConversationPolicyIfNeeded must skip the exclusive policy fence when
// requested rooms are already classified, not dirty, and evaluate to their
// stored tier, while still acquiring the exclusive fence and refreshing when a
// room becomes dirty or its saved activity expires.
func TestRefreshConversationPolicyIfNeededSkipsSteadyStateExclusiveLock(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)

	src, err := s.GetOrCreateSource("slack", "T77:UOWNER")
	requirements.NoError(err)
	room, err := s.EnsureConversationWithType(src.ID, "steady", "channel", "Steady")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationMemberCountContext(t.Context(), room, 25))
	_, err = s.RefreshConversationPolicy(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)

	holdSharedFence := func() func() {
		t.Helper()
		if s.IsPostgreSQL() {
			tx, txErr := s.DB().BeginTx(t.Context(), nil)
			requirements.NoError(txErr)
			requirements.NoError(s.LockPostgresConversationPolicyTx(t.Context(), tx, store.ConversationPolicyShared))
			return func() { _ = tx.Rollback() }
		}
		release, fenceErr := s.AcquireSQLiteConversationPolicyFence(t.Context(), store.ConversationPolicyShared)
		requirements.NoError(fenceErr)
		return release
	}

	release := holdSharedFence()
	boundedCtx, cancelBounded := context.WithTimeout(t.Context(), 5*time.Second)
	_, err = s.RefreshConversationPolicyIfNeeded(boundedCtx, []int64{room}, activityNow)
	cancelBounded()
	requirements.NoError(err, "steady-state room must not block on the exclusive policy fence")

	// Writing an own message marks the room dirty; now RefreshConversationPolicyIfNeeded
	// must attempt the exclusive fence and block while the shared fence stays held.
	_, err = s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: room, SourceMessageID: "own-1",
		MessageType: "slack", SentAt: sql.NullTime{Time: activityNow.Add(-time.Hour), Valid: true}, IsFromMe: true,
	})
	requirements.NoError(err)

	shortCtx, cancelShort := context.WithTimeout(t.Context(), 200*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result while the shared policy fence stays held
	_, err = s.RefreshConversationPolicyIfNeeded(shortCtx, []int64{room}, activityNow)
	cancelShort()
	requirements.Error(err, "dirty room must wait for the exclusive policy fence")

	release()

	_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)

	tier := func() conversationpolicy.Tier {
		t.Helper()
		rows, listErr := s.ListConversationPolicies(t.Context())
		requirements.NoError(listErr)
		for _, row := range rows {
			if row.ConversationID == room {
				return row.EffectiveTier
			}
		}
		requirements.FailNow("missing policy row")
		return ""
	}
	assertions.Equal(conversationpolicy.Full, tier())

	// Once saved activity ages past the 180-day window, RefreshConversationPolicyIfNeeded
	// must detect the tier transition even without a dirty hint and demote to Cold.
	_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, activityNow.Add(181*24*time.Hour))
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Cold, tier())
}

// Unrelated identity_revision bumps, idempotent message/recipient re-upserts,
// tier-preserving member-count updates, and Beeper ObservedAt-only evidence
// refreshes must not force RefreshConversationPolicyIfNeeded onto the exclusive
// policy lock.
func TestRefreshConversationPolicyIfNeededSurvivesUnrelatedIdentityAndNoiseWrites(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)

	slackSrc, err := s.GetOrCreateSource("slack", "T88:UOWNER")
	requirements.NoError(err)
	beeperSrc, err := s.GetOrCreateSource("beeper", "acct-beeper")
	requirements.NoError(err)
	otherPID, err := s.EnsureParticipant("other@example.test", "Other", "example.test")
	requirements.NoError(err)
	beeperSelf, err := s.EnsureParticipant("beeper-self@example.test", "Beeper Self", "example.test")
	requirements.NoError(err)

	slackRoom, err := s.EnsureConversationWithType(slackSrc.ID, "C-NOISE", "channel", "Noise")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationMemberCountContext(t.Context(), slackRoom, 25))
	msgAt := activityNow.Add(-2 * time.Minute)
	msgID, err := s.UpsertMessageContext(t.Context(), &store.Message{
		SourceID: slackSrc.ID, ConversationID: slackRoom, SourceMessageID: "overlap-1",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: otherPID, Valid: true},
		SentAt: sql.NullTime{Time: msgAt, Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(s.ReplaceMessageRecipientsContext(t.Context(), msgID, "from", []int64{otherPID}, []string{"Other"}))

	beeperRoom, err := s.EnsureConversationWithType(beeperSrc.ID, "!room:example.test", "group_chat", "Beeper Room")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationMemberCountContext(t.Context(), beeperRoom, 25))
	proofAt := activityNow.Add(-2 * time.Minute)
	proof := store.MessagingRouteEvidence{
		ChatID: "!room:example.test", AccountID: "acct-beeper", Network: "signal",
		ProviderType: "group", ObservedAt: proofAt, MembershipComplete: true,
		ParticipantIDs: []int64{beeperSelf, otherPID}, SelfParticipantIDs: []int64{beeperSelf},
	}
	requirements.NoError(s.SetConversationMessagingRouteEvidence(t.Context(), beeperRoom, proof))

	_, err = s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	_, err = s.RefreshConversationPolicy(t.Context(), []int64{slackRoom, beeperRoom}, activityNow)
	requirements.NoError(err)

	// 1. Unrelated identity_revision bump (non-self participant identifier / person).
	unrelatedA, err := s.EnsureParticipant("unrelated-a@example.test", "Unrelated A", "example.test")
	requirements.NoError(err)
	requirements.NoError(s.SetParticipantIdentifier(unrelatedA, "slack", "T88:UUNRELATED"))
	_, err = s.DB().ExecContext(t.Context(), `INSERT INTO archive_metadata(key, value) VALUES('identity_revision', '999') ON CONFLICT(key) DO UPDATE SET value='999'`)
	requirements.NoError(err)

	// 2. Identical message re-upsert and identical recipient / 'to' recipient rewrite.
	_, err = s.UpsertMessageContext(t.Context(), &store.Message{
		SourceID: slackSrc.ID, ConversationID: slackRoom, SourceMessageID: "overlap-1",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: otherPID, Valid: true},
		SentAt: sql.NullTime{Time: msgAt, Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(s.ReplaceMessageRecipientsContext(t.Context(), msgID, "from", []int64{otherPID}, []string{"Other"}))
	requirements.NoError(s.ReplaceMessageRecipientsContext(t.Context(), msgID, "to", []int64{unrelatedA}, []string{"Unrelated A"}))

	// 3. Tier-preserving member-count increase (25 -> 26, still Cold).
	requirements.NoError(s.SetConversationMemberCountContext(t.Context(), slackRoom, 26))

	// 4. Beeper ObservedAt-only route evidence refresh on unchanged self proof.
	proof.ObservedAt = proofAt.Add(time.Minute)
	requirements.NoError(s.SetConversationMessagingRouteEvidence(t.Context(), beeperRoom, proof))

	func() {
		rowsMeta, queryErr := s.DB().QueryContext(t.Context(), `SELECT key, value FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%' OR key LIKE 'conversation_policy_future_activity:%'`)
		requirements.NoError(queryErr)
		defer func() { _ = rowsMeta.Close() }()
		for rowsMeta.Next() {
			var k, v string
			requirements.NoError(rowsMeta.Scan(&k, &v))
			requirements.Equal("tier", withoutHintToken(t, v), "unexpected non-tier dirty key %s=%s", k, v)
		}
		requirements.NoError(rowsMeta.Err())
	}()

	// Hold the shared policy fence: RefreshConversationPolicyIfNeeded must skip
	// the exclusive lock for both rooms.
	var release func()
	if s.IsPostgreSQL() {
		tx, txErr := s.DB().BeginTx(t.Context(), nil)
		requirements.NoError(txErr)
		requirements.NoError(s.LockPostgresConversationPolicyTx(t.Context(), tx, store.ConversationPolicyShared))
		release = func() { _ = tx.Rollback() }
	} else {
		var fenceErr error
		release, fenceErr = s.AcquireSQLiteConversationPolicyFence(t.Context(), store.ConversationPolicyShared)
		requirements.NoError(fenceErr)
	}
	defer release()

	boundedCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	_, err = s.RefreshConversationPolicyIfNeeded(boundedCtx, []int64{slackRoom, beeperRoom}, activityNow)
	cancel()
	requirements.NoError(err, "noise writes and unrelated identity bumps must not acquire the exclusive policy fence")

	rows, err := s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	byRoom := make(map[int64]store.ConversationPolicy, len(rows))
	for _, row := range rows {
		byRoom[row.ConversationID] = row
	}
	assertions.Equal(conversationpolicy.Cold, byRoom[slackRoom].EffectiveTier)
	assertions.Equal(conversationpolicy.Cold, byRoom[beeperRoom].EffectiveTier)
}

// Brand-new messages record a 'since:<id>' incremental dirty hint so normal
// syncs evaluate only newly added messages (and their direct reply parents)
// while withdrawals and edits to older messages upgrade to a full recompute.
func TestRefreshConversationPolicyDeltaSinceIDIncrementalAndWithdrawal(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	oldOwnAt := activityNow.AddDate(-2, 0, 0)
	f.message(t, "old-own", oldOwnAt, true)
	f.message(t, "old-other", activityNow.Add(-24*time.Hour), false)
	_, err := f.s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	requirements.Equal(conversationpolicy.Cold, f.tier(t))

	dirtyKey := "conversation_policy_activity_dirty:" + strconv.FormatInt(f.room, 10)
	readDirty := func() string {
		t.Helper()
		var val string
		scanErr := f.s.DB().QueryRowContext(t.Context(), f.s.Rebind(`SELECT value FROM archive_metadata WHERE key=?`), dirtyKey).Scan(&val)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return ""
		}
		requirements.NoError(scanErr)
		return withoutHintToken(t, val)
	}

	// Brand-new reply to an old own parent uses 'since:<id>' and stays incremental
	// through SetReplyToContext.
	replyAt := activityNow.Add(-30 * time.Minute)
	replyID := f.message(t, "new-reply", replyAt, false)
	assertions.Equal("since:"+strconv.FormatInt(replyID, 10), readDirty())
	requirements.NoError(f.s.SetReplyToContext(t.Context(), f.source, "new-reply", "old-own"))
	assertions.Equal("since:"+strconv.FormatInt(replyID, 10), readDirty())

	_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Full, f.tier(t))
	assertions.Equal(replyAt, f.stored(t))
	assertions.Empty(readDirty())

	// A later non-own message keeps 'since:<id>' and preserves the monotonic
	// last_activity_at timestamp from the earlier reply.
	botID := f.message(t, "new-bot", activityNow.Add(-5*time.Minute), false)
	assertions.Equal("since:"+strconv.FormatInt(botID, 10), readDirty())
	_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Full, f.tier(t))
	assertions.Equal(replyAt, f.stored(t))

	// Clearing the reply upgrades to 'full' and demotes the room back to Cold.
	requirements.NoError(f.s.ClearMessageRepliesContext(t.Context(), f.source, []int64{replyID}))
	assertions.Equal("full", readDirty())
	_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Cold, f.tier(t))
	assertions.Equal(oldOwnAt, f.stored(t))
}

// RefreshConversationPolicyIfNeeded must revisit rooms whose previously
// future-dated messages have crossed into the present, without waiting for
// ExpireConversationPolicy.
func TestRefreshConversationPolicyIfNeededRevisitsFutureActivity(t *testing.T) {
	shared := testutil.NewTestStore(t)
	for _, tc := range []struct {
		name    string
		own     bool
		newRoom bool
	}{
		{name: "own post", own: true},
		{name: "explicit mention"},
		{name: "brand-new room with future own post", own: true, newRoom: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			f := newActivityFixtureOn(t, shared)
			_, err := f.s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
			requirements.NoError(err)

			if tc.newRoom {
				f.room, err = f.s.EnsureConversation(t.Context(), f.source, "brand-new-future-room", "Brand new room")
				requirements.NoError(err)
			}

			future := activityNow.Add(time.Minute)
			id := f.message(t, "future-ifneeded", future, tc.own)
			if !tc.own {
				requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{f.self}, []string{"Self"}))
			}

			_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, activityNow)
			requirements.NoError(err)
			assertions.Equal(conversationpolicy.Cold, f.tier(t))

			// Before the future timestamp arrives, the room stays steady-state.
			_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, future.Add(-time.Second))
			requirements.NoError(err)
			assertions.Equal(conversationpolicy.Cold, f.tier(t))

			// Once now passes the future timestamp, RefreshConversationPolicyIfNeeded
			// promotes the room directly.
			_, err = f.s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{f.room}, future.Add(time.Second))
			requirements.NoError(err)
			assertions.Equal(conversationpolicy.Full, f.tier(t))
			assertions.Equal(future, f.stored(t))
		})
	}
}

// Clean refreshes must skip both the archive-wide exclusive policy
// lock and full-history message scans, while still recomputing when a room is
// dirty or the clock moves behind its saved last_activity_at.
func TestRefreshConversationPolicyIfNeededSkipsCleanHistoryAndExclusiveFence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	src, err := s.GetOrCreateSource("slack", "T0CLEAN:UOWNER")
	requirements.NoError(err)
	roomClean, err := s.EnsureConversationWithType(src.ID, "clean", "channel", "Clean")
	requirements.NoError(err)
	roomDirty, err := s.EnsureConversationWithType(src.ID, "dirty", "channel", "Dirty")
	requirements.NoError(err)

	ownAt := activityNow.Add(-time.Hour)
	_, err = s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomClean, SourceMessageID: "clean-own",
		MessageType: "slack", SentAt: sql.NullTime{Time: ownAt, Valid: true}, IsFromMe: true,
	})
	requirements.NoError(err)
	initial, err := s.RefreshConversationPolicy(t.Context(), []int64{roomClean, roomDirty}, activityNow)
	requirements.NoError(err)

	// Hold the shared policy fence: a clean refresh must return on its read-only
	// fast path without blocking on the exclusive fence.
	var release func()
	if s.IsPostgreSQL() {
		tx, err := s.DB().BeginTx(t.Context(), nil)
		requirements.NoError(err)
		defer func() { _ = tx.Rollback() }()
		requirements.NoError(s.LockPostgresConversationPolicyTx(t.Context(), tx, store.ConversationPolicyShared))
		release = func() { _ = tx.Rollback() }
	} else {
		release, err = s.AcquireSQLiteConversationPolicyFence(t.Context(), store.ConversationPolicyShared)
		requirements.NoError(err)
	}
	boundedCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	cleanRes, err := s.RefreshConversationPolicyIfNeeded(boundedCtx, []int64{roomClean, roomDirty}, activityNow)
	cancel()
	release()
	requirements.NoError(err, "clean refresh must not wait on the exclusive policy fence")
	assertions.Equal(initial.Revision, cleanRes.Revision)
	assertions.Empty(cleanRes.ChangedConversationIDs)

	// Hide messages: a clean refresh must never scan message history.
	_, err = s.DB().ExecContext(t.Context(), `ALTER TABLE messages RENAME TO activity_hidden_messages`)
	requirements.NoError(err)
	cleanHiddenRes, err := s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{roomClean, roomDirty}, activityNow)
	requirements.NoError(err, "clean refresh must not scan messages")
	assertions.Equal(initial.Revision, cleanHiddenRes.Revision)
	assertions.Empty(cleanHiddenRes.ChangedConversationIDs)
	_, err = s.DB().ExecContext(t.Context(), `ALTER TABLE activity_hidden_messages RENAME TO messages`)
	requirements.NoError(err)

	// Dirtying only roomDirty must promote it while leaving roomClean intact.
	dirtyAt := activityNow.Add(-30 * time.Minute)
	_, err = s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomDirty, SourceMessageID: "dirty-own",
		MessageType: "slack", SentAt: sql.NullTime{Time: dirtyAt, Valid: true}, IsFromMe: true,
	})
	requirements.NoError(err)
	dirtyRes, err := s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{roomClean, roomDirty}, activityNow)
	requirements.NoError(err)
	assertions.Equal([]int64{roomDirty}, dirtyRes.ChangedConversationIDs)

	// Moving now behind a saved last_activity_at must still recompute activity
	// even without a dirty key so now-future activity cannot keep a room Full.
	backwardRes, err := s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{roomClean}, ownAt.Add(-time.Minute))
	requirements.NoError(err)
	assertions.Equal([]int64{roomClean}, backwardRes.ChangedConversationIDs)
	rows, err := s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	got := make(map[int64]store.ConversationPolicy, len(rows))
	for _, row := range rows {
		got[row.ConversationID] = row
	}
	assertions.Equal(conversationpolicy.Cold, got[roomClean].EffectiveTier)
	assertions.True(got[roomClean].LastActivity.IsZero())
	assertions.Equal(conversationpolicy.Full, got[roomDirty].EffectiveTier)
	assertions.True(dirtyAt.Equal(got[roomDirty].LastActivity))
}

// Retrying SetReplyTo for an orphaned reply whose parent is still absent must
// not dirty the room or force a full-history activity rescan on the next refresh.
func TestRefreshConversationPolicyIfNeededUnresolvedReplyDoesNotDirtyRoom(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	src, err := s.GetOrCreateSource("discord", "guild-orphan-reply")
	requirements.NoError(err)
	room, err := s.EnsureConversationWithType(src.ID, "chan", "channel", "Chan")
	requirements.NoError(err)
	_, err = s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: room, SourceMessageID: "orphan-child",
		MessageType: "discord", SentAt: sql.NullTime{Time: activityNow.Add(-time.Hour), Valid: true},
	})
	requirements.NoError(err)
	initial, err := s.RefreshConversationPolicy(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)

	requirements.NoError(s.SetReplyToContext(t.Context(), src.ID, "orphan-child", "missing-parent"))

	_, err = s.DB().ExecContext(t.Context(), `ALTER TABLE messages RENAME TO activity_hidden_messages`)
	requirements.NoError(err)
	after, err := s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err, "unchanged unresolved reply must not dirty activity history")
	assertions.Equal(initial.Revision, after.Revision)
	assertions.Empty(after.ChangedConversationIDs)
}

// Rooms that lack a conversation_policy row must have their initial activity
// computed accurately in batch without cross-room leakage.
func TestRefreshConversationPolicyBatchesMissingPolicyRows(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	src, err := s.GetOrCreateSource("discord", "guild-missing-rows")
	requirements.NoError(err)
	roomActive, err := s.EnsureConversationWithType(src.ID, "active", "channel", "Active")
	requirements.NoError(err)
	roomQuiet, err := s.EnsureConversationWithType(src.ID, "quiet", "channel", "Quiet")
	requirements.NoError(err)

	ownAt := activityNow.Add(-2 * time.Hour)
	ownMsg, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomActive, SourceMessageID: "own-1",
		MessageType: "discord", SentAt: sql.NullTime{Time: ownAt, Valid: true}, IsFromMe: true,
	})
	requirements.NoError(err)
	crossReply, err := s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: roomQuiet, SourceMessageID: "cross-1",
		MessageType: "discord", SentAt: sql.NullTime{Time: activityNow.Add(-time.Hour), Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(s.SetMessageReplyContext(t.Context(), crossReply, ownMsg))

	// Remove policy rows and dirty hints to exercise missing-row batching.
	_, err = s.DB().ExecContext(t.Context(), `DELETE FROM conversation_policy`)
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), `DELETE FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%'`)
	requirements.NoError(err)

	_, err = s.RefreshConversationPolicy(t.Context(), []int64{roomActive, roomQuiet}, activityNow)
	requirements.NoError(err)

	rows, err := s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	got := make(map[int64]store.ConversationPolicy, len(rows))
	for _, row := range rows {
		got[row.ConversationID] = row
	}
	assertions.Equal(conversationpolicy.Full, got[roomActive].EffectiveTier)
	assertions.True(ownAt.Equal(got[roomActive].LastActivity))
	assertions.Equal(conversationpolicy.Cold, got[roomQuiet].EffectiveTier)
	assertions.True(got[roomQuiet].LastActivity.IsZero())
}

// Renaming a chat source identifier changes its owner identity, so its rooms
// must be marked dirty and re-evaluated even when clean refreshes skip scans.
func TestUpdateSourceIdentifierRefreshesChatSelfActivity(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), now)
	requirements.NoError(err)

	src, err := s.GetOrCreateSource("slack", "T0RENAME:UALICE")
	requirements.NoError(err)
	room, err := s.EnsureConversationWithType(src.ID, "chan", "channel", "Chan")
	requirements.NoError(err)
	bob, err := s.EnsureParticipant("bob@example.test", "Bob", "example.test")
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO participant_identifiers(participant_id, identifier_type, identifier_value, display_value) VALUES (?, 'slack', 'T0RENAME:UBOB', 'Bob')`), bob)
	requirements.NoError(err)

	sentAt := now.Add(-time.Hour)
	_, err = s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: room, SourceMessageID: "bob-msg",
		MessageType: "slack", SenderID: sql.NullInt64{Int64: bob, Valid: true},
		SentAt: sql.NullTime{Time: sentAt, Valid: true},
	})
	requirements.NoError(err)
	_, err = s.RefreshConversationPolicy(t.Context(), []int64{room}, now)
	requirements.NoError(err)

	rows, err := s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	requirements.Len(rows, 1)
	requirements.Equal(conversationpolicy.Cold, rows[0].EffectiveTier)

	requirements.NoError(s.UpdateSourceIdentifier(t.Context(), src.ID, "T0RENAME:UBOB"))

	rows, err = s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	requirements.Len(rows, 1)
	assertions.Equal(conversationpolicy.Full, rows[0].EffectiveTier)
	assertions.True(sentAt.Equal(rows[0].LastActivity))
}

// Scoped backward-clock refresh and future-dated signals must record the next
// eligible timestamp so forward recovery promotes the room on explicit refresh
// as well as periodic due-checks without any new message write.
func TestRefreshConversationPolicyBackwardClockAndFutureRecovery(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	settings := conversationpolicy.RecommendedSettings()
	// Apply the fixture's identity first: a pending self-attribution change
	// would make every refresh below a full recompute and hide the
	// future-activity scheduling under test.
	_, err := f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	ownAt := activityNow.Add(-time.Hour)
	f.message(t, "own", ownAt, true)

	_, err = f.s.RefreshConversationPolicy(t.Context(), []int64{f.room}, activityNow)
	requirements.NoError(err)
	_, err = f.s.ExpireConversationPolicy(t.Context(), activityNow)
	requirements.NoError(err)
	requirements.Equal(conversationpolicy.Full, f.tier(t))

	// Move wall time behind the own message on a scoped refresh.
	_, err = f.s.RefreshConversationPolicy(t.Context(), []int64{f.room}, ownAt.Add(-time.Minute))
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Cold, f.tier(t))

	// When the clock recovers, both due-check and explicit RefreshConversationPolicy
	// must restore the room without requiring any message write or expiry call.
	recovered := activityNow.Add(time.Minute)
	due, err := f.s.ConversationPolicyRefreshDue(t.Context(), settings, recovered)
	requirements.NoError(err)
	assertions.True(due, "recovered clock must make previously future activity due")

	_, err = f.s.RefreshConversationPolicy(t.Context(), []int64{f.room}, recovered)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Full, f.tier(t))

	// Future-dated message becoming eligible must also promote on explicit refresh
	// without an intervening ExpireConversationPolicy call.
	f2 := newActivityFixture(t)
	_, err = f2.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	futureAt := activityNow.Add(time.Minute)
	f2.message(t, "future-own", futureAt, true)
	_, err = f2.s.RefreshConversationPolicy(t.Context(), []int64{f2.room}, activityNow)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Cold, f2.tier(t))

	_, err = f2.s.RefreshConversationPolicy(t.Context(), []int64{f2.room}, futureAt.Add(time.Second))
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Full, f2.tier(t))
}

// Adding or removing a confirmed account identity changes which messages are
// the owner's, so explicit refreshes and periodic due-checks must recompute
// activity without message or roster writes.
func TestRefreshConversationPolicyAccountIdentityInvalidation(t *testing.T) {
	t.Run("account identity add and remove on explicit refresh", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)

		f := newActivityFixture(t)
		_, err := f.s.RemoveAccountIdentity(f.source, "self@example.test")
		requirements.NoError(err)
		id := f.message(t, "mention", activityNow.Add(-time.Hour), false)
		requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{f.self}, nil))
		f.refresh(t)
		requirements.Equal(conversationpolicy.Cold, f.tier(t))

		requirements.NoError(f.s.AddAccountIdentity(f.source, "self@example.test", "manual"))
		f.refresh(t)
		assertions.Equal(conversationpolicy.Full, f.tier(t))

		_, err = f.s.RemoveAccountIdentity(f.source, "self@example.test")
		requirements.NoError(err)
		f.refresh(t)
		assertions.Equal(conversationpolicy.Cold, f.tier(t))
	})
}

// Setting an override decides the tier without reading history. A room that
// was never classified has no saved activity, so clearing the override must
// compute it rather than demote an active room.
func TestConversationPolicyOverrideOnUnclassifiedRoom(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	room, err := f.s.EnsureConversation(t.Context(), f.source, "override-room", "Override room")
	requirements.NoError(err)
	ownAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	_, err = f.s.UpsertMessage(&store.Message{
		SourceID: f.source, ConversationID: room, SourceMessageID: "own-override",
		MessageType: "slack", SentAt: sql.NullTime{Time: ownAt, Valid: true}, IsFromMe: true,
	})
	requirements.NoError(err)
	// Never classified, with no pending hint.
	_, err = f.s.DB().ExecContext(t.Context(), f.s.Rebind(`DELETE FROM conversation_policy WHERE conversation_id=?`), room)
	requirements.NoError(err)
	_, err = f.s.DB().ExecContext(t.Context(), f.s.Rebind(`DELETE FROM archive_metadata WHERE key=?`), "conversation_policy_activity_dirty:"+strconv.FormatInt(room, 10))
	requirements.NoError(err)

	_, err = f.s.DB().ExecContext(t.Context(), `ALTER TABLE messages RENAME COLUMN source_is_from_me TO activity_hidden_own_signal`)
	requirements.NoError(err)
	requirements.NoError(f.s.SetConversationPolicyOverride(t.Context(), f.source, "override-room", conversationpolicy.Full), "setting an override must not read history")
	_, err = f.s.DB().ExecContext(t.Context(), `ALTER TABLE messages RENAME COLUMN activity_hidden_own_signal TO source_is_from_me`)
	requirements.NoError(err)

	requirements.NoError(f.s.SetConversationPolicyOverride(t.Context(), f.source, "override-room", ""))
	rows, err := f.s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	var found bool
	for _, r := range rows {
		if r.ConversationID == room {
			found = true
			assertions.Equal(conversationpolicy.Full, r.EffectiveTier)
			assertions.True(ownAt.Equal(r.LastActivity), "last activity %s", r.LastActivity)
		}
	}
	assertions.True(found)
}

// Expiry must drop a deleted room's future-activity time; otherwise every
// later due-check reports work that no refresh can clear.
func TestConversationPolicyDeletedRoomDoesNotStayDue(t *testing.T) {
	settings := conversationpolicy.RecommendedSettings()
	setup := func(t *testing.T) (activityFixture, time.Time) {
		t.Helper()
		f := newActivityFixture(t)
		// Channel purge holds a connection while taking sync execution locks.
		f.s.DB().SetMaxOpenConns(0)
		future := activityNow.Add(time.Hour)
		f.message(t, "future-own", future, true)
		keeper, err := f.s.EnsureConversation(t.Context(), f.source, "keeper", "Keeper")
		require.NoError(t, err)
		_, err = f.s.RefreshConversationPolicy(t.Context(), []int64{f.room, keeper}, activityNow)
		require.NoError(t, err)
		_, err = f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
		require.NoError(t, err)
		_, err = f.s.ExpireConversationPolicy(t.Context(), activityNow)
		require.NoError(t, err)
		return f, future.Add(time.Minute)
	}

	t.Run("expiry drops keys a deletion left behind", func(t *testing.T) {
		f, later := setup(t)
		_, err := f.s.DB().ExecContext(t.Context(), f.s.Rebind(`DELETE FROM messages WHERE conversation_id=?`), f.room)
		require.NoError(t, err)
		_, err = f.s.DB().ExecContext(t.Context(), f.s.Rebind(`DELETE FROM conversations WHERE id=?`), f.room)
		require.NoError(t, err)
		_, err = f.s.ExpireConversationPolicy(t.Context(), later)
		require.NoError(t, err)
		due, err := f.s.ConversationPolicyRefreshDue(t.Context(), settings, later)
		require.NoError(t, err)
		assert.False(t, due)
	})
}

// A refresh whose read snapshot is older than a room's newest message must not
// publish that stale activity or compute the room under the exclusive lock. The
// room keeps its tier and pending hint until a later refresh reads it again.
func TestConversationPolicyContendedRoomKeepsTierUntilReadAgain(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	settings := conversationpolicy.RecommendedSettings()
	_, err := s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	src, err := s.GetOrCreateSource("slack", "T0R:UR")
	requirements.NoError(err)
	room, err := s.EnsureConversationWithType(src.ID, "busy", "channel", "Busy")
	requirements.NoError(err)
	own := func(key string, at time.Time) {
		_, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: key, MessageType: "slack", SentAt: sql.NullTime{Time: at, Valid: true}, IsFromMe: true})
		requirements.NoError(err)
	}
	policy := func() store.ConversationPolicy {
		rows, err := s.ListConversationPolicies(t.Context())
		requirements.NoError(err)
		for _, r := range rows {
			if r.ConversationID == room {
				return r
			}
		}
		requirements.FailNow("missing conversation policy")
		return store.ConversationPolicy{}
	}
	window := time.Duration(settings.ActivityWindowDays) * 24 * time.Hour
	oldAt := activityNow.Add(-window).Add(time.Hour)
	own("old", oldAt)
	_, err = s.RefreshConversationPolicy(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)
	requirements.Equal(conversationpolicy.Full, policy().EffectiveTier)

	// By later, the saved activity alone is outside the window.
	later := activityNow.Add(2 * time.Hour)
	own("recent-1", activityNow.Add(time.Hour))
	snapCtx, release, err := s.BeginReadSnapshotContext(t.Context())
	requirements.NoError(err)
	defer release()
	_, err = s.ConversationPolicySettingsContext(snapCtx)
	requirements.NoError(err)
	recentAt := activityNow.Add(90 * time.Minute)
	own("recent-2", recentAt)

	_, err = s.RefreshConversationPolicy(snapCtx, []int64{room}, later)
	requirements.NoError(err)
	due, err := s.ConversationPolicyRefreshDue(t.Context(), settings, later)
	requirements.NoError(err)
	assertions.True(due, "the room's hint must stay pending")
	_, err = s.ExpireConversationPolicy(snapCtx, later)
	requirements.NoError(err)
	got := policy()
	assertions.Equal(conversationpolicy.Full, got.EffectiveTier)
	assertions.True(oldAt.Equal(got.LastActivity), "saved activity %s", got.LastActivity)
	release()

	_, err = s.ExpireConversationPolicy(t.Context(), later)
	requirements.NoError(err)
	got = policy()
	assertions.Equal(conversationpolicy.Full, got.EffectiveTier)
	assertions.True(recentAt.Equal(got.LastActivity), "saved activity %s", got.LastActivity)
}

// Archives classified before future-activity times were recorded must still
// notice future-dated activity once it enters the present.
func TestConversationPolicyExpiryBackfillsFutureActivityRecord(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	settings := conversationpolicy.RecommendedSettings()
	futureAt := activityNow.Add(time.Hour)
	f.message(t, "future-own", futureAt, true)
	f.refresh(t)
	_, err := f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	_, err = f.s.ExpireConversationPolicy(t.Context(), activityNow)
	requirements.NoError(err)
	requirements.Equal(conversationpolicy.Cold, f.tier(t))

	// State written by an earlier version: no future-activity keys or marker.
	_, err = f.s.DB().ExecContext(t.Context(), `DELETE FROM archive_metadata WHERE key LIKE 'conversation_policy_future_activity%'`)
	requirements.NoError(err)
	due, err := f.s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assertions.True(due)
	_, err = f.s.ExpireConversationPolicy(t.Context(), activityNow)
	requirements.NoError(err)
	due, err = f.s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assertions.False(due)

	eligible := futureAt.Add(time.Second)
	due, err = f.s.ConversationPolicyRefreshDue(t.Context(), settings, eligible)
	requirements.NoError(err)
	assertions.True(due)
	_, err = f.s.ExpireConversationPolicy(t.Context(), eligible)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Full, f.tier(t))
}

// An archive can be upgraded after a future-dated message it last checked has
// already become current. The one-time backfill starts from the last expiry
// check, so it still finds that message and promotes the room.
func TestConversationPolicyExpiryBackfillFindsActivityThatBecameCurrentBeforeUpgrade(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	settings := conversationpolicy.RecommendedSettings()
	futureAt := activityNow.Add(time.Hour)
	f.message(t, "future-own", futureAt, true)
	f.refresh(t)
	_, err := f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	_, err = f.s.ExpireConversationPolicy(t.Context(), activityNow)
	requirements.NoError(err)
	requirements.Equal(conversationpolicy.Cold, f.tier(t))

	// State written by an earlier version: no future-activity keys or marker.
	_, err = f.s.DB().ExecContext(t.Context(), `DELETE FROM archive_metadata WHERE key LIKE 'conversation_policy_future_activity%'`)
	requirements.NoError(err)

	upgradedAt := futureAt.Add(time.Minute)
	due, err := f.s.ConversationPolicyRefreshDue(t.Context(), settings, upgradedAt)
	requirements.NoError(err)
	assertions.True(due)
	_, err = f.s.ExpireConversationPolicy(t.Context(), upgradedAt)
	requirements.NoError(err)
	got := f.policyOf(t)
	assertions.Equal(conversationpolicy.Full, got.EffectiveTier)
	assertions.True(futureAt.Equal(got.LastActivity), "saved activity %s", got.LastActivity)
}

// Metadata-only writes (member count shifts, no-op SetConversationMetadata,
// Beeper ObservedAt-only refreshes) and unchanged message re-upserts must not
// force message-history scans, and ConversationPolicyRefreshDue must never
// query messages.
func TestRefreshConversationPolicyIfNeededMetadataOnlyAndNoopWritesSkipHistoryScan(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	settings := conversationpolicy.RecommendedSettings()
	_, err := s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)

	beeperSrc, err := s.GetOrCreateSource("beeper", "acct-quiet")
	requirements.NoError(err)
	beeperRoom, err := s.EnsureConversationWithType(beeperSrc.ID, "room-b", "group_chat", "Beeper")
	requirements.NoError(err)
	selfP, err := s.EnsureParticipant("beeper-self@example.test", "Self", "example.test")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationMemberCountContext(t.Context(), beeperRoom, 50))
	requirements.NoError(s.SetConversationMessagingRouteEvidence(t.Context(), beeperRoom, store.MessagingRouteEvidence{
		ChatID: "room-b", AccountID: "acct-quiet", Network: "slack", ProviderType: "group",
		ObservedAt: activityNow.Add(-2 * time.Minute), SelfParticipantIDs: []int64{selfP},
	}))

	discordSrc, err := s.GetOrCreateSource("discord", "guild-quiet")
	requirements.NoError(err)
	discordRoom, err := s.EnsureConversationWithType(discordSrc.ID, "chan-d", "channel", "Discord")
	requirements.NoError(err)
	msg := &store.Message{
		SourceID: discordSrc.ID, ConversationID: discordRoom, SourceMessageID: "d-1",
		MessageType: "discord", SentAt: sql.NullTime{Time: activityNow.Add(-time.Hour), Valid: true},
	}
	_, err = s.UpsertMessage(msg)
	requirements.NoError(err)
	requirements.NoError(s.SetConversationMetadataContext(t.Context(), discordRoom, sql.NullString{String: `{"member_count":100}`, Valid: true}))

	_, err = s.RefreshConversationPolicy(t.Context(), []int64{beeperRoom, discordRoom}, activityNow)
	requirements.NoError(err)
	_, err = s.ExpireConversationPolicy(t.Context(), activityNow)
	requirements.NoError(err)

	// 1. Beeper ObservedAt-only update must leave zero dirty hints and skip the exclusive fence.
	requirements.NoError(s.SetConversationMessagingRouteEvidence(t.Context(), beeperRoom, store.MessagingRouteEvidence{
		ChatID: "room-b", AccountID: "acct-quiet", Network: "slack", ProviderType: "group",
		ObservedAt: activityNow.Add(-time.Minute), SelfParticipantIDs: []int64{selfP},
	}))
	// 2. Unchanged message re-upsert must leave zero dirty hints.
	_, err = s.UpsertMessage(msg)
	requirements.NoError(err)
	// 3. No-op SetConversationMetadataContext must leave zero dirty hints.
	requirements.NoError(s.SetConversationMetadataContext(t.Context(), discordRoom, sql.NullString{String: `{"member_count":100}`, Valid: true}))

	due, err := s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow.Add(time.Minute))
	requirements.NoError(err)
	assertions.False(due, "ObservedAt-only, no-op metadata, and unchanged re-upsert must not make refresh due")

	// 4. Member count shift (50 -> 51) and Discord guild floor shift (100 -> 101)
	//    mark tier-only dirty and must NOT scan messages.
	requirements.NoError(s.SetConversationMemberCountContext(t.Context(), beeperRoom, 51))
	requirements.NoError(s.SetConversationMetadataContext(t.Context(), discordRoom, sql.NullString{String: `{"member_count":101}`, Valid: true}))

	_, err = s.DB().ExecContext(t.Context(), `ALTER TABLE messages RENAME TO activity_hidden_messages`)
	requirements.NoError(err)
	_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{beeperRoom, discordRoom}, activityNow)
	requirements.NoError(err, "member count and guild floor shifts must not scan messages")
	due, err = s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow.Add(2*time.Minute))
	requirements.NoError(err)
	assertions.False(due, "ConversationPolicyRefreshDue must never scan messages")
	_, err = s.ExpireConversationPolicy(t.Context(), activityNow.Add(2*time.Minute))
	requirements.NoError(err, "ExpireConversationPolicy must not scan messages when no room is activity-dirty or next-due")
}

// Additive message appends, mentions, and reply links must advance activity,
// including replies to old own parents, which the incremental path resolves
// by looking up the parent directly.
func TestRefreshConversationPolicyIncrementalAppendAndReplyResolution(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newActivityFixture(t)
	// Apply the fixture's identity before the writes under test, so the
	// refreshes below rely on incremental hints rather than a pending
	// self-attribution change.
	_, err := f.s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	f.message(t, "old-own", activityNow.AddDate(-3, 0, 0), true)
	f.refresh(t)
	requirements.Equal(conversationpolicy.Cold, f.tier(t))

	// A new reply to the 3-year-old own parent.
	replyAt := activityNow.Add(-30 * time.Minute)
	child := f.message(t, "reply-child", replyAt, false)
	requirements.NoError(f.s.SetReplyToContext(t.Context(), f.source, "reply-child", "old-own"))
	requirements.Equal("since:"+strconv.FormatInt(child, 10), activityHint(t, f.s, f.room), "the reply needs only an incremental scan")

	f.refreshIfNeeded(t)
	assertions.Equal(conversationpolicy.Full, f.tier(t))
	rows, err := f.s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	requirements.Len(rows, 1)
	assertions.True(replyAt.Equal(rows[0].LastActivity))

	// A strictly additive mention on a new message also stays incremental and advances activity.
	mentionAt := activityNow.Add(-10 * time.Minute)
	mentionMsg := f.message(t, "mention-new", mentionAt, false)
	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), mentionMsg, "mention", []int64{f.self}, []string{"Self"}))
	requirements.Equal("since:"+strconv.FormatInt(mentionMsg, 10), activityHint(t, f.s, f.room), "the new mention needs only an incremental scan")

	f.refreshIfNeeded(t)
	rows, err = f.s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	assertions.True(mentionAt.Equal(rows[0].LastActivity))
}

// Merging the archive owner into a participant with another primary email
// drops the owner's mentions from the room's activity. When the survivor also
// owns another Slack source, that merge must still leave the room's cached
// tier to follow the activity change.
func TestConversationPolicyOwnerMergeWithSlackMappingRecomputesRooms(t *testing.T) {
	requirements := require.New(t)

	settings := conversationpolicy.RecommendedSettings()
	f := newActivityFixture(t)
	id := f.message(t, "mention", activityNow.Add(-time.Hour), false)
	requirements.NoError(f.s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{f.self}, nil))
	survivor, err := f.s.EnsureParticipant("survivor@example.test", "Survivor", "example.test")
	requirements.NoError(err)
	other, err := f.s.GetOrCreateSource("slack", "T9OWNER:U9OWNER")
	requirements.NoError(err)
	_, err = f.s.EnsureConversationWithType(other.ID, "chan9", "channel", "Chan9")
	requirements.NoError(err)
	requirements.NoError(f.s.SetParticipantIdentifierContext(t.Context(), survivor, "slack", "T9OWNER:U9OWNER"))
	_, err = f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	f.refresh(t)
	requirements.Equal(conversationpolicy.Full, f.tier(t))

	requirements.NoError(f.s.MergeParticipantsContext(t.Context(), f.self, survivor))
	requirements.True(f.activity(t, activityNow).IsZero(), "the merge leaves no own activity in the room")

	_, err = f.s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assert.Equal(t, conversationpolicy.Cold, f.tier(t))
}

// Beeper self proof observed after the policy time (the clock stepped back
// between the Beeper write and the refresh) is not trusted yet. The room must
// still be read again once the clock passes the observation, so a mention
// attributed only through that proof promotes it then.
func TestConversationPolicyFutureBeeperSelfProofIsReadAgainWhenCurrent(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	settings := conversationpolicy.RecommendedSettings()
	_, err := s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	src, err := s.GetOrCreateSource("beeper", "account")
	requirements.NoError(err)
	room, err := s.EnsureConversationWithType(src.ID, "room", "group_chat", "Room")
	requirements.NoError(err)
	self, err := s.EnsureParticipant("member@example.test", "Member", "example.test")
	requirements.NoError(err)
	mentionAt := activityNow.Add(-time.Hour)
	id, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "mention", MessageType: "beeper", SentAt: sql.NullTime{Time: mentionAt, Valid: true}})
	requirements.NoError(err)
	requirements.NoError(s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{self}, nil))
	observedAt := activityNow.Add(10 * time.Minute)
	requirements.NoError(s.SetConversationMessagingRouteEvidence(t.Context(), room, store.MessagingRouteEvidence{
		ChatID: "room", AccountID: "account", Network: "slack", ProviderType: "group",
		ObservedAt: observedAt, SelfParticipantIDs: []int64{self},
	}))

	_, err = s.ExpireConversationPolicy(t.Context(), activityNow)
	requirements.NoError(err)
	rows, err := s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	requirements.Len(rows, 1)
	requirements.Equal(conversationpolicy.Cold, rows[0].EffectiveTier)

	usable := observedAt.Add(-time.Minute)
	due, err := s.ConversationPolicyRefreshDue(t.Context(), settings, usable.Add(-time.Second))
	requirements.NoError(err)
	assertions.False(due, "the proof is not usable yet")
	due, err = s.ConversationPolicyRefreshDue(t.Context(), settings, usable)
	requirements.NoError(err)
	assertions.True(due, "the proof became usable")
	_, err = s.ExpireConversationPolicy(t.Context(), usable)
	requirements.NoError(err)
	rows, err = s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Full, rows[0].EffectiveTier)
	assertions.True(mentionAt.Equal(rows[0].LastActivity))
}

// A Beeper room's route evidence can name the archive owner's participant for
// that room. Merging two participants changes which mentions that evidence
// makes own activity, so the room's saved activity must follow the merge.
func TestConversationPolicyParticipantMergeRecomputesBeeperSelfProofRooms(t *testing.T) {
	mentionAt := activityNow.Add(-time.Hour)
	for _, tc := range []struct {
		name         string
		proofNames   string
		wantTier     conversationpolicy.Tier
		wantActivity time.Time
	}{
		// The absorbed duplicate's mention becomes the owner's once it merges
		// into the participant the evidence names.
		{name: "proof names survivor", proofNames: "survivor", wantTier: conversationpolicy.Full, wantActivity: mentionAt},
		// Merging the absorbed self alias rewrites the room's self proof to
		// the survivor alongside the mention, preserving the room's activity.
		{name: "proof names absorbed", proofNames: "absorbed", wantTier: conversationpolicy.Full, wantActivity: mentionAt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			s := testutil.NewTestStore(t)
			settings := conversationpolicy.RecommendedSettings()
			_, err := s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
			requirements.NoError(err)
			src, err := s.GetOrCreateSource("beeper", "acct")
			requirements.NoError(err)
			room, err := s.EnsureConversationWithType(src.ID, "room", "group_chat", "Room")
			requirements.NoError(err)
			absorbed, err := s.EnsureParticipant("dup-a@example.test", "A", "example.test")
			requirements.NoError(err)
			survivor, err := s.EnsureParticipant("dup-b@example.test", "B", "example.test")
			requirements.NoError(err)
			proof := survivor
			if tc.proofNames == "absorbed" {
				proof = absorbed
			}
			requirements.NoError(s.SetConversationMessagingRouteEvidence(t.Context(), room, store.MessagingRouteEvidence{
				ChatID: "room", AccountID: "acct", Network: "slack", ProviderType: "group",
				ObservedAt: activityNow.Add(-2 * time.Hour), SelfParticipantIDs: []int64{proof},
			}))
			id, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "m1", MessageType: "beeper", SentAt: sql.NullTime{Time: mentionAt, Valid: true}})
			requirements.NoError(err)
			requirements.NoError(s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{absorbed}, nil))
			_, err = s.RefreshConversationPolicy(t.Context(), []int64{room}, activityNow)
			requirements.NoError(err)

			requirements.NoError(s.MergeParticipantsContext(t.Context(), absorbed, survivor))
			_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, activityNow)
			requirements.NoError(err)

			var got store.ConversationPolicy
			rows, err := s.ListConversationPolicies(t.Context())
			requirements.NoError(err)
			for _, row := range rows {
				if row.ConversationID == room {
					got = row
				}
			}
			assertions.Equal(tc.wantTier, got.EffectiveTier)
			assertions.True(tc.wantActivity.Equal(got.LastActivity), "saved activity %s", got.LastActivity)
		})
	}
}

// A Beeper room's self proof binds to its conversation type, so switching a
// classified room between group and direct chat must recompute its activity.
func TestConversationPolicyTypeChangeRecomputesBeeperRoom(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	src, err := s.GetOrCreateSource("beeper", "acct")
	requirements.NoError(err)
	room, err := s.EnsureConversationWithType(src.ID, "room", "group_chat", "Room")
	requirements.NoError(err)
	self, err := s.EnsureParticipant("self@example.test", "Self", "example.test")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationMessagingRouteEvidence(t.Context(), room, store.MessagingRouteEvidence{
		ChatID: "room", AccountID: "acct", Network: "slack", ProviderType: "group",
		ObservedAt: activityNow.Add(-2 * time.Hour), SelfParticipantIDs: []int64{self},
	}))
	mentionAt := activityNow.Add(-time.Hour)
	id, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "m1", MessageType: "beeper", SentAt: sql.NullTime{Time: mentionAt, Valid: true}})
	requirements.NoError(err)
	requirements.NoError(s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{self}, nil))
	_, err = s.RefreshConversationPolicy(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)
	rows, err := s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	requirements.Len(rows, 1)
	requirements.True(mentionAt.Equal(rows[0].LastActivity), "group proof counts the mention")

	// The group proof no longer binds once the room is a direct chat.
	got, err := s.EnsureConversationWithType(src.ID, "room", "direct_chat", "Room")
	requirements.NoError(err)
	requirements.Equal(room, got)
	_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)
	rows, err = s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	requirements.Len(rows, 1)
	assertions.True(rows[0].LastActivity.IsZero(), "saved activity %s", rows[0].LastActivity)

	// A title-only update keeps the room's saved state and leaves it clean.
	_, err = s.ExpireConversationPolicy(t.Context(), activityNow)
	requirements.NoError(err)
	due, err := s.ConversationPolicyRefreshDue(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	requirements.False(due, "the room must be clean before the title change")
	_, err = s.EnsureConversationWithType(src.ID, "room", "direct_chat", "Renamed")
	requirements.NoError(err)
	due, err = s.ConversationPolicyRefreshDue(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	assertions.False(due, "a title change must not queue a recompute")
}

// Teams moves messages to new keys and deletes the legacy copy. When only the
// legacy copy held the room's latest own message, its saved activity must not
// outlive the copy.
func TestConversationPolicyMigratedLegacyCopyDropsItsActivity(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	src, err := s.GetOrCreateSource("teams", "self@example.test")
	requirements.NoError(err)
	room, err := s.EnsureConversationWithType(src.ID, "chat-1", "group_chat", "Chat")
	requirements.NoError(err)
	self, err := s.EnsureParticipant("self@example.test", "Self", "example.test")
	requirements.NoError(err)
	requirements.NoError(s.AddAccountIdentity(src.ID, "self@example.test", "manual"))
	// Configure after identity setup, so later refreshes trust saved activity
	// instead of recomputing for a pending attribution change.
	settings := conversationpolicy.RecommendedSettings()
	_, err = s.ConfigureConversationPolicy(t.Context(), settings, activityNow)
	requirements.NoError(err)
	// An edit moved the message to its new key without the mention; only the
	// legacy copy still mentions the account.
	mentionAt := activityNow.Add(-time.Hour)
	_, err = s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "chat:chat-1:m1", MessageType: "teams", SentAt: sql.NullTime{Time: mentionAt, Valid: true}})
	requirements.NoError(err)
	legacy, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "m1", MessageType: "teams", SentAt: sql.NullTime{Time: mentionAt, Valid: true}})
	requirements.NoError(err)
	requirements.NoError(s.ReplaceMessageRecipientsContext(t.Context(), legacy, "mention", []int64{self}, nil))
	_, err = s.RefreshConversationPolicy(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)
	rows, err := s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	requirements.Len(rows, 1)
	requirements.True(mentionAt.Equal(rows[0].LastActivity), "saved activity %s", rows[0].LastActivity)

	existed, err := s.MigrateSourceMessageID(t.Context(), src.ID, room, "m1", "chat:chat-1:m1")
	requirements.NoError(err)
	requirements.True(existed)
	due, err := s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assertions.True(due, "deleting the legacy copy must queue a recompute")
	_, err = s.RefreshConversationPolicy(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)
	rows, err = s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	requirements.Len(rows, 1)
	assertions.True(rows[0].LastActivity.IsZero(), "saved activity %s", rows[0].LastActivity)

	// A reread whose legacy copy is already gone deletes nothing and stays clean.
	_, err = s.MigrateSourceMessageID(t.Context(), src.ID, room, "m1", "chat:chat-1:m1")
	requirements.NoError(err)
	due, err = s.ConversationPolicyRefreshDue(t.Context(), settings, activityNow)
	requirements.NoError(err)
	assertions.False(due, "an unchanged reread must not queue a recompute")
}

func TestConversationPolicyClearedMetadataDropsBeeperSelfProofActivity(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), activityNow)
	requirements.NoError(err)
	src, err := s.GetOrCreateSource("beeper", "acct")
	requirements.NoError(err)
	room, err := s.EnsureConversationWithType(src.ID, "room", "group_chat", "Room")
	requirements.NoError(err)
	self, err := s.EnsureParticipant("self@example.test", "Self", "example.test")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationMessagingRouteEvidence(t.Context(), room, store.MessagingRouteEvidence{
		ChatID: "room", AccountID: "acct", Network: "slack", ProviderType: "group",
		ObservedAt: activityNow.Add(-2 * time.Hour), SelfParticipantIDs: []int64{self},
	}))
	mentionAt := activityNow.Add(-time.Hour)
	id, err := s.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "m1", MessageType: "beeper", SentAt: sql.NullTime{Time: mentionAt, Valid: true}})
	requirements.NoError(err)
	requirements.NoError(s.ReplaceMessageRecipientsContext(t.Context(), id, "mention", []int64{self}, nil))
	_, err = s.RefreshConversationPolicy(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)
	stored, err := s.GetConversationMetadataContext(t.Context(), room)
	requirements.NoError(err)
	requirements.True(stored.Valid)

	// An invalid NullString clears the column even when it still carries the
	// old text, so the cleared proof must no longer count the mention.
	requirements.NoError(s.SetConversationMetadataContext(t.Context(), room, sql.NullString{String: stored.String}))
	cleared, err := s.GetConversationMetadataContext(t.Context(), room)
	requirements.NoError(err)
	requirements.False(cleared.Valid)
	// Only the write's hint can make this refresh read the room again.
	_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, activityNow)
	requirements.NoError(err)
	rows, err := s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	requirements.Len(rows, 1)
	assertions.True(rows[0].LastActivity.IsZero(), "saved activity %s", rows[0].LastActivity)
}
