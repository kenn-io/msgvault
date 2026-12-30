package storetest

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func MergeFixtureMessage(t *testing.T, st *store.Store, sourceID int64, chat, providerID, body string, minute int) (int64, int64) {
	t.Helper()
	require := require.New(t)
	conversation, err := st.EnsureConversation(t.Context(), sourceID, "!"+chat+":example.test", "Example chat")
	require.NoError(err)
	sender, err := st.EnsureParticipant("owner@example.test", "Example Owner", "example.test")
	require.NoError(err)
	message, err := st.UpsertMessage(&store.Message{SourceID: sourceID, ConversationID: conversation,
		SourceMessageID: providerID, MessageType: "beeper", SenderID: sql.NullInt64{Int64: sender, Valid: true},
		SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 0, minute, 0, 0, time.UTC), Valid: true}})
	require.NoError(err)
	require.NoError(st.UpsertMessageBody(message, sql.NullString{String: body, Valid: true}, sql.NullString{}))
	require.NoError(st.UpsertMessageRaw(message, []byte("synthetic raw "+body)))
	return message, conversation
}
