package store_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestDraftThreadEmail(t *testing.T) {
	f := storetest.New(t)
	require.NoError(t, f.Store.AddAccountIdentity(f.Source.ID, "alias@example.test", "manual"))
	target := f.PersistEmail(storetest.EmailSpec{From: loopAlex, To: []string{"ALIAS@example.test"}, SentAt: loopNow})
	conv := conversationOf(t, f, target)
	cc := f.EnsureParticipant(loopOwner, "", "example.com")
	require.NoError(t, f.Store.ReplaceMessageRecipientsContext(t.Context(), target, "cc", []int64{cc}, []string{""}))
	f.PersistEmail(storetest.EmailSpec{From: "Alias@example.test", To: []string{loopAlex}, SentAt: loopNow})
	facts, err := f.Store.DraftThreadFactsContext(t.Context(), f.Source.ID, conv, target, nil)
	require.NoError(t, err)
	assert.Equal(t, store.DraftThreadFacts{LatestMine: true, OnCc: true, OnTo: true}, facts)

	// An original header overrides participant evidence for that role alone.
	envelope := &store.DraftReplyEnvelope{Cc: []string{"peer@example.test"}}
	facts, err = f.Store.DraftThreadFactsContext(t.Context(), f.Source.ID, conv, target, envelope)
	require.NoError(t, err)
	assert.Equal(t, store.DraftThreadFacts{LatestMine: true, OnTo: true}, facts)

	ctx := sourcescope.WithIncomingSenders(t.Context(), map[int64][]string{f.Source.ID: {loopAlex}})
	facts, err = f.Store.DraftThreadFactsContext(ctx, f.Source.ID, conv, target, nil)
	require.NoError(t, err)
	assert.Equal(t, store.DraftThreadFacts{OnCc: true, OnTo: true}, facts)
	facts, err = f.Store.DraftThreadFactsContext(ctx, f.Source.ID, conv, target+100, nil)
	require.NoError(t, err)
	assert.Equal(t, store.DraftThreadFacts{MissingThread: true}, facts)
}

func TestDraftThreadChat(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("slack", "T1:U1")
	require.NoError(t, err)
	me, err := st.EnsureParticipantByIdentifier("slack", src.Identifier, "Owner")
	require.NoError(t, err)
	other, err := st.EnsureParticipantByIdentifier("slack", "T1:U2", "Peer")
	require.NoError(t, err)

	for _, kind := range []string{"direct_chat", "group_chat", "channel"} {
		t.Run(kind, func(t *testing.T) {
			conv, err := st.EnsureConversationWithType(src.ID, kind, kind, "Chat")
			require.NoError(t, err)
			add := func(key string, sender, parent int64, mention bool) int64 {
				t.Helper()
				data := &store.MessagePersistData{
					Message: &store.Message{
						SourceID: src.ID, ConversationID: conv, SourceMessageID: kind + key, MessageType: "slack",
						SenderID: sql.NullInt64{Int64: sender, Valid: true}, SentAt: sql.NullTime{Time: loopNow, Valid: true},
					},
					Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{sender}, DisplayNames: []string{"Member"}}},
				}
				if mention {
					data.Recipients = append(data.Recipients, store.RecipientSet{Type: "mention", ParticipantIDs: []int64{me}})
				}
				id, err := st.PersistMessageContext(t.Context(), data)
				require.NoError(t, err)
				if parent != 0 {
					require.NoError(t, st.SetMessageReplyContext(t.Context(), id, parent))
				}
				return id
			}
			group := kind != "direct_chat"
			question := add("question", other, 0, false)
			root := add("root", me, 0, false)
			facts, err := st.DraftThreadFactsContext(t.Context(), src.ID, conv, question, nil)
			require.NoError(t, err)
			assert.Equal(t, kind != "channel", facts.LatestMine)
			target := add("reply", other, root, false)
			mention := add("mention", other, target, true)
			add("separate", me, 0, false)
			facts, err = st.DraftThreadFactsContext(t.Context(), src.ID, conv, target, nil)
			require.NoError(t, err)
			assert.Equal(t, store.DraftThreadFacts{Group: group, ReplyToMine: group}, facts)
			facts, err = st.DraftThreadFactsContext(t.Context(), src.ID, conv, mention, nil)
			require.NoError(t, err)
			assert.True(t, facts.Mentioned)
			assert.False(t, facts.ReplyToMine)
			add("unrelated", other, 0, false)
			add("nested", me, mention, false)
			facts, err = st.DraftThreadFactsContext(t.Context(), src.ID, conv, question, nil)
			require.NoError(t, err)
			assert.False(t, facts.LatestMine)
			facts, err = st.DraftThreadFactsContext(t.Context(), src.ID, conv, root, nil)
			require.NoError(t, err)
			assert.True(t, facts.LatestMine)
			ctx := sourcescope.WithIncomingSenders(t.Context(), map[int64][]string{src.ID: {"peer@example.test"}})
			facts, err = st.DraftThreadFactsContext(ctx, src.ID, conv, target, nil)
			require.NoError(t, err)
			assert.Equal(t, store.DraftThreadFacts{MissingThread: true}, facts)
		})
	}
}

func TestDraftThreadDiscord(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("discord", "guild")
	require.NoError(t, err)
	conv, err := st.EnsureConversationWithType(src.ID, "C1", "channel", "Post")
	require.NoError(t, err)
	target, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "question", MessageType: "discord", SentAt: sql.NullTime{Time: loopNow, Valid: true}})
	require.NoError(t, err)
	owner, err := st.EnsureParticipantByIdentifier("discord_user_id", "123", "Owner")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(src.ID, "123", "manual"))
	answer, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "answer", MessageType: "discord",
		SenderID: sql.NullInt64{Int64: owner, Valid: true}, SentAt: sql.NullTime{Time: loopNow, Valid: true}})
	require.NoError(t, err)
	for _, tc := range []struct {
		metadata string
		mine     bool
	}{
		{`{"discord_channel_type":0,"parent_channel_id":"category"}`, false},
		{`{"discord_channel_type":11,"parent_channel_id":"forum","thread":{}}`, true},
		{`{"discord_channel_type":12}`, true},
	} {
		require.NoError(t, st.SetConversationMetadataContext(t.Context(), conv, sql.NullString{String: tc.metadata, Valid: true}))
		facts, err := st.DraftThreadFactsContext(t.Context(), src.ID, conv, target, nil)
		require.NoError(t, err)
		assert.Equal(t, tc.mine, facts.LatestMine, tc.metadata)
	}
	require.NoError(t, st.SetMessageReplyContext(t.Context(), answer, target))
	for _, tc := range []struct {
		name            string
		channel         string
		replyTo         int64
		question, reply string
		partial         bool
	}{
		{"target gap", `{"discord_channel_type":0}`, target, "missing", "question", true},
		{"ancestor gap", `{"discord_channel_type":0}`, answer, "missing", "question", true},
		{"stale descendant link", `{"discord_channel_type":0}`, target, "", "missing", true},
		{"resolved", `{"discord_channel_type":0}`, target, "", "question", false},
		{"native target gap", `{"discord_channel_type":11}`, answer, "", "missing", true},
		{"native thread", `{"discord_channel_type":11}`, answer, "missing", "question", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, st.SetConversationMetadataContext(t.Context(), conv, sql.NullString{String: tc.channel, Valid: true}))
			for id, ref := range map[int64]string{target: tc.question, answer: tc.reply} {
				require.NoError(t, st.SetMessageMetadata(id, sql.NullString{String: `{"referenced_message_id":"` + ref + `"}`, Valid: true}))
			}
			facts, err := st.DraftThreadFactsContext(t.Context(), src.ID, conv, tc.replyTo, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.partial, facts.MissingThread)
			assert.True(t, facts.LatestMine, "still check visible replies")
		})
	}
}

func TestDraftThreadChatFromEnvelope(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("slack", "T1:U1")
	require.NoError(t, err)
	conv, err := st.EnsureConversationWithType(src.ID, "G1", "group_chat", "General")
	require.NoError(t, err)
	me, err := st.EnsureParticipant("self@example.test", "Self", "example.test")
	require.NoError(t, err)
	peer, err := st.EnsureParticipant("peer@example.test", "Peer", "example.test")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(src.ID, "self@example.test", "manual"))
	add := func(key string, sender int64, from string, native bool) int64 {
		t.Helper()
		id, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: key, MessageType: "slack",
				SenderID: sql.NullInt64{Int64: sender, Valid: true}, SentAt: sql.NullTime{Time: loopNow, Valid: true}, IsFromMe: native},
			Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{sender}, EmailAddresses: []string{from}}},
		})
		require.NoError(t, err)
		return id
	}
	parent := add("parent", me, "peer@example.test", false)
	target := add("target", peer, "SELF@example.test", false)
	require.NoError(t, st.SetMessageReplyContext(t.Context(), target, parent))
	facts, err := st.DraftThreadFactsContext(t.Context(), src.ID, conv, target, nil)
	require.NoError(t, err)
	assert.True(t, facts.LatestMine)
	assert.False(t, facts.ReplyToMine)
	native := add("native", peer, "peer@example.test", true)
	facts, err = st.DraftThreadFactsContext(t.Context(), src.ID, conv, native, nil)
	require.NoError(t, err)
	assert.True(t, facts.LatestMine)
}

func TestDraftThreadEnvelopeBeforeParticipant(t *testing.T) {
	f := storetest.New(t)
	require.NoError(t, f.Store.AddAccountIdentity(f.Source.ID, loopOwner, "manual"))
	me := f.EnsureParticipant(loopOwner, "", "example.com")
	target, err := f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{SourceID: f.Source.ID, ConversationID: f.ConvID, SourceMessageID: "merged", MessageType: "email",
			SenderID: sql.NullInt64{Int64: me, Valid: true}, SentAt: sql.NullTime{Time: loopNow, Valid: true}},
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{me}, EmailAddresses: []string{loopAlex}},
			{Type: "cc", ParticipantIDs: []int64{me}, EmailAddresses: []string{"peer@example.test"}},
		},
	})
	require.NoError(t, err)
	facts, err := f.Store.DraftThreadFactsContext(t.Context(), f.Source.ID, f.ConvID, target, nil)
	require.NoError(t, err)
	assert.Equal(t, store.DraftThreadFacts{}, facts)
}

func TestDraftThreadExcludesInactiveReplies(t *testing.T) {
	f := storetest.New(t)
	target := f.PersistEmail(storetest.EmailSpec{From: loopAlex, To: []string{loopOwner}, SentAt: loopNow})
	conv := conversationOf(t, f, target)
	for _, marker := range []string{"deleted_at = sent_at", "draft_authored = TRUE", "is_sent = FALSE"} {
		id := f.PersistEmail(storetest.EmailSpec{From: loopOwner, To: []string{loopAlex}, SentAt: loopNow})
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE messages SET "+marker+", sent_at = NULL WHERE id = ?"), id)
		require.NoError(t, err)
	}
	facts, err := f.Store.DraftThreadFactsContext(t.Context(), f.Source.ID, conv, target, nil)
	require.NoError(t, err)
	assert.Equal(t, store.DraftThreadFacts{OnTo: true}, facts)
}

func TestDraftThreadMixedDates(t *testing.T) {
	f := storetest.New(t)
	target := f.PersistEmail(storetest.EmailSpec{From: loopAlex, To: []string{loopOwner}, SentAt: loopAgo(loopDay)})
	reply := f.PersistEmail(storetest.EmailSpec{From: loopOwner, To: []string{loopAlex}, SentAt: loopNow})
	for _, tc := range []struct {
		received, internal any
		want               store.DraftThreadFacts
	}{
		{nil, nil, store.DraftThreadFacts{OnTo: true, MissingLatest: true}},
		{loopNow, nil, store.DraftThreadFacts{OnTo: true, LatestMine: true}},
		{nil, loopNow, store.DraftThreadFacts{OnTo: true, LatestMine: true}},
	} {
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
			"UPDATE messages SET sent_at = NULL, received_at = ?, internal_date = ? WHERE id = ?"), tc.received, tc.internal, reply)
		require.NoError(t, err)
		facts, err := f.Store.DraftThreadFactsContext(t.Context(), f.Source.ID, f.ConvID, target, nil)
		require.NoError(t, err)
		assert.Equal(t, tc.want, facts, "received=%v internal=%v", tc.received, tc.internal)
	}
}

func TestDraftThreadSent(t *testing.T) {
	st := testutil.NewTestStore(t)
	for _, provider := range []string{"gmail", "imap"} {
		src, err := st.GetOrCreateSource(provider, loopOwner)
		require.NoError(t, err)
		f := &storetest.Fixture{T: t, Store: st, Source: src}
		target := f.PersistEmail(storetest.EmailSpec{From: loopAlex, To: []string{loopOwner}, SentAt: loopAgo(loopDay)})
		reply := f.PersistEmail(storetest.EmailSpec{From: "old@example.test", To: []string{loopAlex}, SentAt: loopNow})
		if provider == "gmail" {
			sent := f.EnsureLabels(map[string]string{"SENT": "Sent"}, "system")
			require.NoError(t, st.LinkMessageLabel(t.Context(), reply, sent["SENT"]))
		} else {
			require.NoError(t, st.SetMessageMetadata(reply, sql.NullString{String: `{"imap_content_origin":"sent"}`, Valid: true}))
		}
		facts, err := st.DraftThreadFactsContext(t.Context(), src.ID, conversationOf(t, f, target), target, nil)
		require.NoError(t, err)
		assert.True(t, facts.LatestMine, provider)
	}
}

func TestDraftThreadTeamsDeletedAtSource(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("teams", "account@example.test")
	require.NoError(t, err)
	conv, err := st.EnsureConversationWithType(src.ID, "channel:T:C", "channel", "General")
	require.NoError(t, err)
	me, err := st.EnsureParticipantByIdentifier("teams", "owner-id", "Owner")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(src.ID, "owner-id", "manual"))
	peer, err := st.EnsureParticipantByIdentifier("teams", "peer-id", "Peer")
	require.NoError(t, err)
	target, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "channel:T:C:1", MessageType: "teams",
		SenderID: sql.NullInt64{Int64: peer, Valid: true}, SentAt: sql.NullTime{Time: loopNow, Valid: true}})
	require.NoError(t, err)
	reply, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "channel:T:C:2", MessageType: "teams",
		SenderID: sql.NullInt64{Int64: me, Valid: true}, SentAt: sql.NullTime{Time: loopNow, Valid: true}})
	require.NoError(t, err)
	require.NoError(t, st.SetMessageReplyContext(t.Context(), reply, target))
	require.NoError(t, st.MarkMessageDeletedContext(t.Context(), src.ID, "channel:T:C:2"))
	notice, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "channel:T:C:3", MessageType: "teams", SentAt: sql.NullTime{Time: loopNow, Valid: true}})
	require.NoError(t, err)
	require.NoError(t, st.SetMessageReplyContext(t.Context(), notice, target))
	facts, err := st.DraftThreadFactsContext(t.Context(), src.ID, conv, target, nil)
	require.NoError(t, err)
	assert.True(t, facts.LatestMine)
}

func TestDraftThreadChatWriteCheck(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("teams", "account@example.test")
	require.NoError(t, err)
	conv, err := st.EnsureConversationWithType(src.ID, "group", "group_chat", "Group")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "chat:group:1", MessageType: "teams"})
	require.NoError(t, err)
	refused := errors.New("refused")
	calls := 0
	authorize := func(string, string) ([]string, error) {
		calls++
		return nil, nil
	}
	check := func(ctx context.Context, sourceID int64) error {
		assert.Equal(t, 1, calls)
		assert.Equal(t, src.ID, sourceID)
		assert.NotSame(t, st.DB(), store.ReadDBContext(ctx, st.DB()))
		return refused
	}
	_, err = st.CreateChatDraftWithCheckContext(t.Context(), conv, id, "Thanks", authorize, check)
	require.ErrorIs(t, err, refused)
	assert.Equal(t, 1, calls)
	drafts, err := st.ListChatDraftsContext(t.Context(), conv, allowChatDraft)
	require.NoError(t, err)
	assert.Empty(t, drafts)
}
