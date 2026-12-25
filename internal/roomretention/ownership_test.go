package roomretention_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/roomretention"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestOwnership(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("teams", "self@example.test")
	require.NoError(t, err)
	room, err := st.EnsureConversation(ctx, src.ID, "room", "room")
	require.NoError(t, err)
	other, err := st.EnsureConversation(ctx, src.ID, "other", "other")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "room", conversationpolicy.Stub))
	tier, err := roomretention.Tier(ctx, st, room)
	require.NoError(t, err)
	assert.Equal(t, conversationpolicy.Stub, tier)
	pid, err := st.EnsureParticipantByIdentifier("teams", "self", "Self")
	require.NoError(t, err)
	for _, m := range []store.Message{
		{ConversationID: room, SourceMessageID: "native", IsFromMe: true},
		{ConversationID: room, SourceMessageID: "root", SenderID: sql.NullInt64{Valid: true, Int64: pid}},
		{ConversationID: room, SourceMessageID: "peer"},
		{ConversationID: other, SourceMessageID: "elsewhere"},
	} {
		m.SourceID = src.ID
		_, err = st.UpsertMessage(&m)
		require.NoError(t, err)
	}
	got, err := roomretention.StoredOwnership(ctx, st, src.ID, room, []string{"native", "root", "peer", "elsewhere", "missing"}, "teams", func(id string) bool { return id == "self" })
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"native": true, "root": true, "peer": false}, got)
}
