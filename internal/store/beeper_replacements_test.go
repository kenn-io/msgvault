package store_test

import (
	"database/sql"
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
	room := func(src int64, key string) (int64, int64) {
		t.Helper()
		id, err := st.EnsureConversationWithTypeContext(ctx, src, key, "direct_chat", key)
		require.NoError(t, err)
		msg, err := st.UpsertMessageContext(ctx, &store.Message{SourceID: src, ConversationID: id, SourceMessageID: key, MessageType: "beeper", SentAt: sql.NullTime{Valid: true, Time: time.Now().UTC()}})
		require.NoError(t, err)
		return id, msg
	}
	src := source("beeper", "live")
	other := source("beeper", "other")
	retired := source("beeper", "history")
	a, ma := room(retired, "original")
	b, mb := room(src, "second")
	c, mc := room(src, "!third:example.test")
	foreign, _ := room(other, "foreign")
	_, err := st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: retired, IntoSourceID: src})
	require.NoError(t, err)
	// A returning provider key no longer names the archived room.
	live, ml := room(src, "original")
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
		assert.Len(t, w.Messages, want)
	}
	window(c, ma, 3)
	window(a, mc, 3)
	window(c, ml, 0)
	window(live, ml, 1)
	bad := store.BeeperReplacementRequest{SourceID: src, Apply: true, Pairs: []pair{{OldID: live, NewID: c}, {OldID: c, NewID: a}, {OldID: a, NewID: c}, {OldID: c, NewID: c}, {OldID: foreign, NewID: c}}}
	report, err := st.BeeperReplacementsContext(ctx, bad)
	require.Error(t, err)
	assert.Len(t, report.Conflicts, 4)
	assert.Len(t, list(), 2)
	window(live, ml, 1)
	for _, id := range []int64{retired, source("gmail", "owner@example.test")} {
		_, err := st.BeeperReplacementsContext(ctx, store.BeeperReplacementRequest{SourceID: id})
		require.Error(t, err)
	}
	// A disjoint source can be merged into a linked destination. Collapsing
	// a shared Matrix room onto an endpoint still requires an explicit undo.
	_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: other, IntoSourceID: src, DryRun: true})
	require.NoError(t, err)
	disjoint := source("beeper", "disjoint")
	room(disjoint, "!unrelated:example.test")
	_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: disjoint, IntoSourceID: src})
	require.NoError(t, err)
	window(c, ma, 3)
	assert.Len(t, list(), 2)
	room(other, "!third:example.test")
	for _, merge := range []store.MergeSourcesRequest{{FromSourceID: src, IntoSourceID: other, DryRun: true}, {FromSourceID: other, IntoSourceID: src}} {
		_, err := st.MergeSourcesContext(ctx, merge)
		require.ErrorIs(t, err, store.ErrSourceMergeInvalid)
		require.ErrorContains(t, err, "--undo")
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

func TestBeeperReplacementEmptySurvivor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSourceContext(ctx, "beeper", "fixture")
	require.NoError(t, err)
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
	}
	// The Cold terminal's type cannot turn the visible group into a direct chat.
	var heads []int64
	for conv, err := range st.LoopConversationsContext(ctx, store.LoopQuery{ConversationID: next}) {
		require.NoError(t, err)
		heads = append(heads, conv.ConversationID)
	}
	assert.Empty(t, heads)
}
