package store

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMicrosoftMailFoldersStopAtFailedNameLookup(t *testing.T) {
	if IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		t.Skip("SQLite statement cancellation fixture")
	}
	assert := assert.New(t)
	require := require.New(t)
	st := sqliteTestStore(t)
	source, err := st.GetOrCreateSource("msmail", "owner@example.test")
	require.NoError(err)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	trigger := cancelAtStatement{stop: "SELECT id,source_label_id FROM labels", cancel: cancel}
	trigger.install(st.db)

	_, _, err = st.EnsureMicrosoftMailFoldersContext(ctx, source.ID, map[string]LabelInfo{
		"inbox": {Name: "Inbox", Type: "system"},
	}, nil)

	require.True(trigger.fired)
	require.ErrorIs(err, context.Canceled)
	assert.ErrorContains(err, "check Microsoft folder name")
}

func TestUpsertMessageUpdatesRFCMessageIDOnlyForUnsentDraft(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := sqliteTestStore(t)
	src, err := st.GetOrCreateSource("msmail", "owner@example.test")
	require.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "conv-1", "Thread")
	require.NoError(err)

	draftID, err := st.UpsertMessage(&Message{
		ConversationID:  conv,
		SourceID:        src.ID,
		SourceMessageID: "graph-draft-1",
		RFC822MessageID: sql.NullString{String: "note@example.org", Valid: true},
		MessageType:     "email",
		IsSent:          sql.NullBool{Bool: false, Valid: true},
	})
	require.NoError(err)

	// Delivering the draft replaces its draft RFC Message-ID.
	sentID, err := st.UpsertMessage(&Message{
		ConversationID:  conv,
		SourceID:        src.ID,
		SourceMessageID: "graph-draft-1",
		RFC822MessageID: sql.NullString{String: "delivery@example.org", Valid: true},
		MessageType:     "email",
		IsSent:          sql.NullBool{Bool: true, Valid: true},
	})
	require.NoError(err)
	assert.Equal(draftID, sentID)

	var got string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT rfc822_message_id FROM messages WHERE id = ?`, draftID).Scan(&got))
	assert.Equal("delivery@example.org", got)

	// Once sent, a later upsert preserves the delivered RFC Message-ID.
	_, err = st.UpsertMessage(&Message{
		ConversationID:  conv,
		SourceID:        src.ID,
		SourceMessageID: "graph-draft-1",
		RFC822MessageID: sql.NullString{String: "other@example.org", Valid: true},
		MessageType:     "email",
		IsSent:          sql.NullBool{Bool: true, Valid: true},
	})
	require.NoError(err)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT rfc822_message_id FROM messages WHERE id = ?`, draftID).Scan(&got))
	assert.Equal("delivery@example.org", got)
}
