package store_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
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
		if entry.typ == "" {
			_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET message_type='' WHERE id=?"), id)
			require.NoError(t, err)
		}
		if entry.deleted != "" {
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET `+entry.deleted+`=CURRENT_TIMESTAMP WHERE id=?`), id)
			require.NoError(t, err)
		}
	}
	for _, tc := range []struct {
		ctx  context.Context
		want []string
	}{
		{t.Context(), []string{"coldtype", "email", "sms"}},
		{sourcescope.WithSourceIDs(t.Context(), []int64{chat.ID}), []string{"coldtype"}},
		{sourcescope.WithIncomingSenders(t.Context(), map[int64][]string{mail.ID: {"nobody@example.test"}}), []string{}},
	} {
		got, err := st.MessageTypesContext(tc.ctx)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got)
		for _, typ := range []string{"email", "sms", "hidden", "coldtype", "restricted", "absent"} {
			found, err := st.HasMessageTypeContext(tc.ctx, typ)
			require.NoError(t, err)
			assert.Equal(t, slices.Contains(tc.want, typ), found, typ)
		}
	}
}

func TestMessageTypesContextLegacyNull(t *testing.T) {
	st, source, room := newLegacyNullableMessageTypeStore(t)
	id, err := st.UpsertMessage(&store.Message{SourceID: source, ConversationID: room, SourceMessageID: "legacy", MessageType: "email"})
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET message_type=NULL WHERE id=?`), id)
	require.NoError(t, err)
	got, err := st.MessageTypesContext(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"email"}, got)
	found, err := st.HasMessageTypeContext(t.Context(), "email")
	require.NoError(t, err)
	assert.True(t, found)
}

// TestMessageTypeLookupUsesIndex guards the equality lookup used by HasMessageTypeContext.
func TestMessageTypeLookupUsesIndex(t *testing.T) {
	st := testutil.NewTestStore(t)
	if st.IsPostgreSQL() {
		t.Skip("SQLite query plan")
	}
	rows, err := st.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN SELECT 1 FROM messages m WHERE m.message_type = ? AND "+store.LiveMessagesWhere("m", false)+" AND "+store.LexicalMessageWhere("m", true)+" LIMIT 1", "imessage")
	require.NoError(t, err)
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, strings.Join(details, " "), "idx_messages_type")
	assert.NotContains(t, strings.Join(details, " "), "SCAN m")
}
