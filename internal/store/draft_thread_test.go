package store_test

import (
	"database/sql"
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
	facts, err := f.Store.DraftThreadFactsContext(t.Context(), f.Source.ID, conv, target)
	require.NoError(t, err)
	assert.Equal(t, store.DraftThreadFacts{LatestMine: true, OnCc: true, OnTo: true}, facts)

	ctx := sourcescope.WithIncomingSenders(t.Context(), map[int64][]string{f.Source.ID: {loopAlex}})
	facts, err = f.Store.DraftThreadFactsContext(ctx, f.Source.ID, conv, target)
	require.NoError(t, err)
	assert.Equal(t, store.DraftThreadFacts{OnCc: true, OnTo: true}, facts)
	facts, err = f.Store.DraftThreadFactsContext(ctx, f.Source.ID, conv, target+100)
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
				from := "peer@example.test"
				if sender == me {
					from = "owner@example.test"
				}
				data := &store.MessagePersistData{
					Message: &store.Message{
						SourceID: src.ID, ConversationID: conv, SourceMessageID: kind + key, MessageType: "slack",
						SenderID: sql.NullInt64{Int64: sender, Valid: true}, SentAt: sql.NullTime{Time: loopNow, Valid: true},
					},
					Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{sender}, EmailAddresses: []string{from}}},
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
			root := add("root", me, 0, false)
			target := add("reply", other, root, false)
			mention := add("mention", other, target, true)
			add("separate", me, 0, false)
			facts, err := st.DraftThreadFactsContext(t.Context(), src.ID, conv, target)
			require.NoError(t, err)
			assert.Equal(t, store.DraftThreadFacts{Group: group, ReplyToMine: group, LatestMine: kind != "channel"}, facts)
			facts, err = st.DraftThreadFactsContext(t.Context(), src.ID, conv, mention)
			require.NoError(t, err)
			assert.True(t, facts.Mentioned)
			assert.False(t, facts.ReplyToMine)
			add("nested", me, mention, false)
			facts, err = st.DraftThreadFactsContext(t.Context(), src.ID, conv, root)
			require.NoError(t, err)
			assert.True(t, facts.LatestMine)
			ctx := sourcescope.WithIncomingSenders(t.Context(), map[int64][]string{src.ID: {"peer@example.test"}})
			facts, err = st.DraftThreadFactsContext(ctx, src.ID, conv, target)
			require.NoError(t, err)
			assert.Equal(t, store.DraftThreadFacts{Group: group}, facts)
		})
	}
}
