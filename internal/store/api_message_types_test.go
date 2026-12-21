package store_test

import (
	"context"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"testing"
)

func TestMessageTypesContext(t *testing.T) {
	st := testutil.NewTestStore(t)
	mail, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(t, err)
	chat, err := st.GetOrCreateSource("slack", "chat@example.test")
	require.NoError(t, err)
	for _, entry := range []struct {
		typ, tier string
		source    int64
		deleted   string
	}{
		{"", "full", mail.ID, ""}, {"sms", "full", mail.ID, "deleted_from_source_at"}, {"hidden", "full", mail.ID, "deleted_at"}, {"coldtype", "cold", chat.ID, ""}, {"restricted", "stub", chat.ID, ""},
	} {
		room, err := st.EnsureConversation(t.Context(), entry.source, entry.typ, entry.typ)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversation_policy SET effective_tier=? WHERE conversation_id=?`), entry.tier, room)
		require.NoError(t, err)
		id, err := st.UpsertMessage(&store.Message{SourceID: entry.source, ConversationID: room, SourceMessageID: entry.typ, MessageType: entry.typ})
		require.NoError(t, err)
		if entry.deleted != "" {
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET `+entry.deleted+`=CURRENT_TIMESTAMP WHERE id=?`), id)
			require.NoError(t, err)
		}
	}
	for _, tc := range []struct {
		ctx  context.Context
		cold bool
		want []string
	}{
		{t.Context(), false, []string{"email", "sms"}},
		{t.Context(), true, []string{"coldtype", "email", "sms"}},
		{sourcescope.WithSourceIDs(t.Context(), []int64{chat.ID}), false, []string{}},
		{sourcescope.WithIncomingSenders(t.Context(), map[int64][]string{mail.ID: {"nobody@example.test"}}), false, []string{}},
	} {
		got, err := st.MessageTypesContext(tc.ctx, tc.cold)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got)
	}
}

func TestMessageTypesContextLegacyNull(t *testing.T) {
	st, source, room := newLegacyNullableMessageTypeStore(t)
	id, err := st.UpsertMessage(&store.Message{SourceID: source, ConversationID: room, SourceMessageID: "legacy", MessageType: "email"})
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET message_type=NULL WHERE id=?`), id)
	require.NoError(t, err)
	got, err := st.MessageTypesContext(t.Context(), false)
	require.NoError(t, err)
	assert.Equal(t, []string{"email"}, got)
}
