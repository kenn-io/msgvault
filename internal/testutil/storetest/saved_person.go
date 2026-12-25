package storetest

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

// UnnamedHandle is the number SeedSavedPersonChat messages from.
const UnnamedHandle = "+15550100001"

// SavedPersonChat identifies what SeedSavedPersonChat added.
type SavedPersonChat struct {
	Source, Participant, Conversation, Message int64
}

// SeedSavedPersonChat adds one iMessage direct chat, titled with its number,
// from a participant without a name who belongs to the saved person Ann Lee.
func SeedSavedPersonChat(t *testing.T, st *store.Store) SavedPersonChat {
	t.Helper()
	require := require.New(t)
	source, err := st.GetOrCreateSource("apple_messages", "local")
	require.NoError(err)
	member, err := st.EnsureParticipantByPhone(t.Context(), UnnamedHandle, "", "imessage")
	require.NoError(err)
	chat, err := st.EnsureConversationWithType(source.ID, "chat", "direct_chat", UnnamedHandle)
	require.NoError(err)
	require.NoError(st.EnsureConversationParticipant(chat, member, "member"))
	message, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, SourceMessageID: "g1", ConversationID: chat, MessageType: "imessage",
		SenderID: sql.NullInt64{Int64: member, Valid: true},
		SentAt:   sql.NullTime{Time: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)
	_, _, err = st.CreatePersonFromParticipantWithDisplayNameContext(t.Context(), member, new("Ann Lee"))
	require.NoError(err)
	return SavedPersonChat{Source: source.ID, Participant: member, Conversation: chat, Message: message}
}
