package store_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func sourceWriteTxFixture(t *testing.T) (*store.Store, int64, int64) {
	t.Helper()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "batch@example.com")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "thread-1", "Thread")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conv, SourceMessageID: "m1", MessageType: store.MessageTypeEmail,
	})
	require.NoError(t, err)
	return st, source.ID, id
}

func TestSourceWriteTxRollsBackFailedJoinedCall(t *testing.T) {
	t.Parallel()
	st, sourceID, messageID := sourceWriteTxFixture(t)
	first, err := st.EnsureParticipant("first@example.com", "First", "example.com")
	require.NoError(t, err)
	second, err := st.EnsureParticipant("second@example.com", "Second", "example.com")
	require.NoError(t, err)
	require.NoError(t, st.ReplaceMessageRecipientsContext(t.Context(), messageID, "to", []int64{first}, nil))
	err = st.WithSourceIdentityWriteTxContext(t.Context(), sourceID, func(ctx context.Context) error {
		err := st.ReplaceMessageRecipientsContext(ctx, messageID, "to", []int64{second, 999999999}, nil)
		require.Error(t, err)
		return st.UpsertMessageBodyContext(ctx, messageID, sql.NullString{String: "kept", Valid: true}, sql.NullString{})
	})
	require.NoError(t, err)
	var got int64
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT participant_id FROM message_recipients WHERE message_id = ? AND recipient_type = ?`), messageID, "to").Scan(&got)
	require.NoError(t, err)
	assert.Equal(t, first, got)
	body, err := st.GetMessageBodyText(t.Context(), messageID)
	require.NoError(t, err)
	assert.Equal(t, "kept", body)
}
