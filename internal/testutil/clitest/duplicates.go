package clitest

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func CreatePendingRFC822Message(
	t *testing.T,
	st *store.Store,
	sourceID, conversationID int64,
	sourceMessageID, rfc822MessageID string,
) int64 {
	t.Helper()
	id, err := st.UpsertMessage(&store.Message{
		ConversationID:  conversationID,
		SourceID:        sourceID,
		SourceMessageID: sourceMessageID,
		MessageType:     "email",
		SizeEstimate:    1000,
	})
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageRaw(id, []byte(
		"Message-ID: <"+rfc822MessageID+">\r\nFrom: sender@example.test\r\n\r\nBody")))
	return id
}

func StoredRFC822ID(t *testing.T, st *store.Store, messageID int64) string {
	t.Helper()
	var value sql.NullString
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT rfc822_message_id FROM messages WHERE id = ?`), messageID).Scan(&value))
	return value.String
}
