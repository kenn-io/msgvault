package store_test

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func seedReplacementRoom(t *testing.T, st *store.Store, src int64, key string) (int64, int64) {
	t.Helper()
	return seedDiscoveryChat(t, st, src, key, "direct_chat", time.Unix(100, 0))
}

func TestBeeperReplacementChain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	source := func(kind, key string) int64 {
		t.Helper()
		src, err := st.GetOrCreateSourceContext(ctx, kind, key)
		require.NoError(t, err)
		return src.ID
	}
	src := source("beeper", "live")
	other := source("beeper", "other")
	retired := source("beeper", "history")
	a, ma := seedReplacementRoom(t, st, retired, "original")
	b, mb := seedReplacementRoom(t, st, src, "second")
	c, mc := seedReplacementRoom(t, st, src, "!third:example.test")
	foreign, _ := seedReplacementRoom(t, st, other, "foreign")
	_, err := st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: retired, IntoSourceID: src})
	require.NoError(t, err)
	// A returning provider key no longer names the archived room.
	live, ml := seedReplacementRoom(t, st, src, "original")
	require.NotEqual(t, a, live)
	type pair = store.BeeperReplacementPair
	req := store.BeeperReplacementRequest{SourceID: src, Pairs: []pair{{OldID: b, NewID: c}, {OldID: a, NewID: b}, {OldID: a, NewID: b}}}
	revision := func() int64 {
		t.Helper()
		rev, err := st.DerivedDataRevisionContext(ctx)
		require.NoError(t, err)
		return rev
	}
	before := revision()
	preview, err := st.BeeperReplacementsContext(ctx, req)
	require.NoError(t, err)
	require.Len(t, preview.Pairs, 2)
	assert.Equal(t, c, preview.Pairs[1].TerminalID)
	assert.Equal(t, "original", preview.Pairs[1].Old.OriginalConversationID)
	assert.EqualValues(t, 3, preview.Pairs[1].GroupMessages)
	assert.Equal(t, before, revision())
	list := func() []store.BeeperReplacementRow {
		t.Helper()
		report, err := st.BeeperReplacementsContext(ctx, store.BeeperReplacementRequest{SourceID: src})
		require.NoError(t, err)
		return report.Pairs
	}
	assert.Empty(t, list())
	req.Apply = true
	_, err = st.BeeperReplacementsContext(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, before, revision(), "links do not change exported message facts")
	again, err := st.BeeperReplacementsContext(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, "unchanged", again.State)
	assert.Equal(t, before, revision())
	window := func(id, anchor int64, want int) {
		t.Helper()
		w, err := st.GetConversationWindowContext(ctx, id, anchor, 10, 10, nil, nil)
		require.NoError(t, err)
		assert.EqualValues(t, want, w.Total)
		if assert.Len(t, w.Messages, want) && want == 1 {
			assert.Equal(t, anchor, w.Messages[0].ID)
		}
	}
	window(c, ma, 3)
	window(a, mc, 3)
	window(c, ml, 0)
	window(live, ml, 1)
	bad := store.BeeperReplacementRequest{SourceID: src, Apply: true, Pairs: []pair{{OldID: live, NewID: c}, {OldID: c, NewID: a}, {OldID: a, NewID: c}, {OldID: c, NewID: c}, {OldID: foreign, NewID: c}}}
	report, err := st.BeeperReplacementsContext(ctx, bad)
	require.Error(t, err)
	conflicts := strings.Join(report.Conflicts, "\n")
	assert.Contains(t, conflicts, "already points to")
	assert.Contains(t, conflicts, "cannot replace a room with itself")
	assert.Contains(t, conflicts, "both rooms must belong to this source")
	assert.Contains(t, conflicts, "cycle at conversation")
	assert.Len(t, list(), 2)
	window(live, ml, 1)
	for _, id := range []int64{retired, source("gmail", "owner@example.test")} {
		_, err := st.BeeperReplacementsContext(ctx, store.BeeperReplacementRequest{SourceID: id})
		require.Error(t, err)
	}
	require.NoError(t, st.SetConversationPolicyOverride(ctx, src, "second", conversationpolicy.Cold))
	window(b, mb, 1)
	window(c, mb, 0)
	window(c, mc, 2)
	req.Undo = true
	req.Pairs = []pair{{OldID: a, NewID: c}}
	_, err = st.BeeperReplacementsContext(ctx, req)
	require.Error(t, err)
	req.Pairs = []pair{{OldID: b, NewID: c}}
	_, err = st.BeeperReplacementsContext(ctx, req)
	require.NoError(t, err)
	links := list()
	require.Len(t, links, 1)
	assert.Equal(t, b, links[0].TerminalID)
	window(b, mb, 1)
	window(b, ma, 1)
	window(a, mb, 0)
	window(c, ma, 0)
	window(c, mc, 1)
	run, err := st.StartSyncContext(ctx, src, "beeper")
	require.NoError(t, err)
	req.Undo = false
	_, err = st.BeeperReplacementsContext(ctx, req)
	require.ErrorIs(t, err, store.ErrSyncAlreadyRunning)
	req.Apply = false
	_, err = st.BeeperReplacementsContext(ctx, req)
	require.ErrorIs(t, err, store.ErrSyncAlreadyRunning)
	require.NoError(t, st.FailSyncContext(ctx, run, "test"))
}

func TestBeeperReplacementDiscoveryAndLoops(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSourceContext(ctx, "beeper", "fixture")
	require.NoError(t, err)
	a, ma := seedDiscoveryChat(t, st, src.ID, "First", "direct_chat", time.Unix(300, 0))
	b, mb := seedDiscoveryChat(t, st, src.ID, "Second", "direct_chat", time.Unix(200, 0))
	cold, _ := seedDiscoveryChat(t, st, src.ID, "Frozen", "direct_chat", time.Unix(400, 0))
	require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "Frozen", conversationpolicy.Cold))
	_, err = st.BeeperReplacementsContext(ctx, store.BeeperReplacementRequest{SourceID: src.ID, Apply: true, Pairs: []store.BeeperReplacementPair{{OldID: a, NewID: b}, {OldID: cold, NewID: b}}})
	require.NoError(t, err)
	require.NoError(t, st.RefreshChatMembersContext(ctx))
	for _, live := range []bool{true, false} {
		page, err := st.SearchChatsMetadataContext(ctx, store.ChatDiscoveryQuery{Query: "First Second Frozen", Limit: 1, LiveMembership: live})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		assert.False(t, page.HasMore)
		assert.Equal(t, b, page.Results[0].ConversationID)
		assert.Equal(t, ma, page.Results[0].MessageID)
		assert.ElementsMatch(t, []string{"first", "second"}, page.Results[0].MatchedTokens)
	}
	for _, id := range []int64{0, a, b} {
		var heads, messages []int64
		for conv, err := range st.LoopConversationsContext(ctx, store.LoopQuery{ConversationID: id}) {
			require.NoError(t, err)
			heads = append(heads, conv.ConversationID)
			for msg, err := range conv.Walk() {
				require.NoError(t, err)
				messages = append(messages, msg.ID)
			}
		}
		assert.Equal(t, []int64{b}, heads)
		assert.Equal(t, []int64{ma, mb}, messages)
	}

	t.Run("empty survivor", func(t *testing.T) {
		old, msg := seedDiscoveryChat(t, st, src.ID, "Earlier", "group_chat", time.Unix(100, 0))
		next, err := st.EnsureConversationWithTypeContext(ctx, src.ID, "next", "direct_chat", "Successor")
		require.NoError(t, err)
		member, err := st.EnsureParticipant("member@example.test", "Taylor", "example.test")
		require.NoError(t, err)
		require.NoError(t, st.EnsureConversationParticipantContext(ctx, next, member, "member"))
		_, err = st.BeeperReplacementsContext(ctx, store.BeeperReplacementRequest{SourceID: src.ID, Apply: true, Pairs: []store.BeeperReplacementPair{{OldID: old, NewID: next}}})
		require.NoError(t, err)
		require.NoError(t, st.RefreshChatMembersContext(ctx))
		for _, tier := range []conversationpolicy.Tier{conversationpolicy.Full, conversationpolicy.Cold} {
			require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "next", tier))
			for _, live := range []bool{true, false} {
				page, err := st.SearchChatsMetadataContext(ctx, store.ChatDiscoveryQuery{Query: "Earlier Successor Taylor", LiveMembership: live})
				require.NoError(t, err)
				require.Len(t, page.Results, 1)
				row := page.Results[0]
				assert.Equal(t, next, row.ConversationID)
				assert.Equal(t, msg, row.MessageID)
				if tier == conversationpolicy.Full {
					assert.Equal(t, "direct_chat", row.ConversationType)
					assert.ElementsMatch(t, []string{"earlier", "successor", "taylor"}, row.MatchedTokens)
				} else {
					assert.Equal(t, "group_chat", row.ConversationType)
					assert.Empty(t, row.SourceConversationID)
					assert.Equal(t, []string{"earlier"}, row.MatchedTokens)
				}
			}
			// Neither a Full nor a Cold direct successor makes a group question personal.
			var heads []int64
			for conv, err := range st.LoopConversationsContext(ctx, store.LoopQuery{ConversationID: next}) {
				require.NoError(t, err)
				heads = append(heads, conv.ConversationID)
			}
			assert.Empty(t, heads)
		}
	})
}

func TestBeeperReplacementDirectLoopRosters(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSourceContext(ctx, "beeper", "fixture")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentityContext(ctx, src.ID, loopOwner, "manual"))
	owner, err := st.EnsureParticipantContext(ctx, loopOwner, "", "example.com")
	require.NoError(t, err)
	direct := func(key, address string) (int64, int64) {
		t.Helper()
		room, err := st.EnsureConversationWithTypeContext(ctx, src.ID, key, "direct_chat", "Alex")
		require.NoError(t, err)
		contact, err := st.EnsureParticipantContext(ctx, address, "Alex", "example.test")
		require.NoError(t, err)
		require.NoError(t, st.EnsureConversationParticipantContext(ctx, room, owner, "member"))
		require.NoError(t, st.EnsureConversationParticipantContext(ctx, room, contact, "member"))
		return room, contact
	}
	old, first := direct("old", loopAlex)
	next, second := direct("next", "alex-new@example.test")
	question := persistLoopBeeperMessage(t, st, src.ID, old, first, "question", "Can you help?", loopAgo(4*loopDay))
	_, err = st.BeeperReplacementsContext(ctx, store.BeeperReplacementRequest{
		SourceID: src.ID, Apply: true, Pairs: []store.BeeperReplacementPair{{OldID: old, NewID: next}},
	})
	require.NoError(t, err)

	check := func(wantGroup bool) {
		t.Helper()
		var heads []store.LoopConversation
		for conv, err := range st.LoopConversationsContext(ctx, store.LoopQuery{}) {
			require.NoError(t, err)
			heads = append(heads, conv)
		}
		require.Len(t, heads, 1)
		assert.Equal(t, next, heads[0].ConversationID)
		assert.Equal(t, wantGroup, heads[0].GroupChat)
		require.Len(t, heads[0].Messages, 1)
		assert.Equal(t, question, heads[0].Messages[0].ID)
	}
	check(false)
	// Two counterparties in the same physical room make the linked chat a group.
	require.NoError(t, st.EnsureConversationParticipantContext(ctx, old, second, "member"))
	check(true)
}

func TestBeeperReplacementDirectLoopPages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSourceContext(ctx, "beeper", "fixture")
	require.NoError(t, err)
	old, _ := seedDiscoveryChat(t, st, src.ID, "Group", "group_chat", time.Unix(100, 0))
	next, first := seedDiscoveryChat(t, st, src.ID, "Direct", "direct_chat", time.Unix(200, 0))
	_, err = st.BeeperReplacementsContext(ctx, store.BeeperReplacementRequest{
		SourceID: src.ID, Apply: true, Pairs: []store.BeeperReplacementPair{{OldID: old, NewID: next}},
	})
	require.NoError(t, err)
	// Group messages bracket the initial four-message window and the older page.
	want := []int64{first}
	for i, room := range []int64{next, next, next, next, old} {
		at := time.Unix(int64(300+i), 0).UTC()
		id, err := st.UpsertMessageContext(ctx, &store.Message{
			SourceID: src.ID, ConversationID: room, SourceMessageID: at.String(), MessageType: "beeper",
			SentAt: sql.NullTime{Time: at, Valid: true}, Snippet: sql.NullString{String: "Can you help?", Valid: true},
		})
		require.NoError(t, err)
		if room == next {
			want = append([]int64{id}, want...)
		}
	}
	var got []int64
	for conv, err := range st.LoopConversationsContext(ctx, store.LoopQuery{}) {
		require.NoError(t, err)
		assert.Equal(t, next, conv.ConversationID)
		for msg, err := range conv.Walk() {
			require.NoError(t, err)
			got = append(got, msg.ID)
		}
	}
	assert.Equal(t, want, got)
	member, err := st.EnsureParticipantContext(ctx, "member@example.test", "Taylor", "example.test")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipantContext(ctx, old, member, "member"))
	person, _, err := st.CreatePersonFromParticipantContext(ctx, member)
	require.NoError(t, err)
	var heads []int64
	for conv, err := range st.LoopConversationsContext(ctx, store.LoopQuery{PersonID: person.ID}) {
		require.NoError(t, err)
		heads = append(heads, conv.ConversationID)
	}
	assert.Empty(t, heads, "group membership cannot select a direct loop")
}

func TestBeeperReplacementTimelineRoster(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSourceContext(ctx, "beeper", "fixture")
	require.NoError(t, err)
	old, anchor := seedDiscoveryChat(t, st, src.ID, "Earlier", "group_chat", time.Unix(300, 0))
	next, _ := seedDiscoveryChat(t, st, src.ID, "Next", "group_chat", time.Unix(200, 0))
	member, err := st.EnsureParticipant("member@example.test", "Taylor", "example.test")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipantContext(ctx, next, member, "member"))
	person, _, err := st.CreatePersonFromParticipantContext(ctx, member)
	require.NoError(t, err)
	projector, err := activity.NewProjector(st, activity.Options{Timezone: "UTC"})
	require.NoError(t, err)
	_, err = projector.RunOnce(ctx)
	require.NoError(t, err)
	original, err := st.GetTimelineMessageContext(ctx, anchor)
	require.NoError(t, err)
	check := func(want int) {
		t.Helper()
		for _, q := range []store.TimelineBurstQuery{{ParticipantID: member}, {PersonID: person.ID}} {
			q.Limit = 1
			page, err := st.ListTimelineBurstsContext(ctx, q)
			require.NoError(t, err)
			assert.False(t, page.Truncated)
			if want == 0 {
				assert.Empty(t, page.Bursts)
			} else if assert.Len(t, page.Bursts, 1) {
				assert.Equal(t, next, page.Bursts[0].ConversationID)
				assert.Equal(t, want, page.Bursts[0].MessageCount)
			}
			hidden, err := st.ListTimelineBurstsContext(sourcescope.WithSourceIDs(ctx, []int64{src.ID + 1}), q)
			require.NoError(t, err)
			assert.Empty(t, hidden.Bursts)
		}
	}
	check(1)
	req := store.BeeperReplacementRequest{SourceID: src.ID, Apply: true, Pairs: []store.BeeperReplacementPair{{OldID: old, NewID: next}}}
	_, err = st.BeeperReplacementsContext(ctx, req)
	require.NoError(t, err)
	check(2)
	grouped, err := st.GetTimelineMessageContext(ctx, anchor)
	require.NoError(t, err)
	assert.Equal(t, original.Direction, grouped.Direction)
	assert.Equal(t, original.Counterparts, grouped.Counterparts)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "Next", conversationpolicy.Cold))
	check(0)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "Next", conversationpolicy.Full))
	req.Undo = true
	_, err = st.BeeperReplacementsContext(ctx, req)
	require.NoError(t, err)
	check(1)
}
