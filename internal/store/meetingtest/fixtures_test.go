package meetingtest

import (
	"database/sql"
	"fmt"
	"testing"
	_ "time/tzdata" // Calendar fixtures use named time zones on hosts without a system database.

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/store"
)

func occurrenceIdentity(t *testing.T, key string) calrecur.Identity {
	t.Helper()
	_, identity, ok := calrecur.ParseInstanceID("event_" + key)
	require.True(t, ok)
	return identity
}

func calendarFixture(t *testing.T, st *store.Store, key, raw string, calendars ...string) (*store.MessagePersistData, int64) {
	t.Helper()
	calendar := "calendar@example.com"
	if len(calendars) > 0 {
		calendar = calendars[0]
	}
	source, err := st.GetOrCreateSource("gcal", calendar)
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceSyncConfig(t.Context(), source.ID, fmt.Sprintf(`{"calendar_id":%q,"time_zone":"UTC"}`, calendar)))
	data := &store.MessagePersistData{
		Message:      &store.Message{SourceID: source.ID, SourceMessageID: key, MessageType: "calendar_event", Subject: sql.NullString{String: "Example event", Valid: true}},
		Conversation: &store.ConversationPersistData{SourceConversationID: key, ConversationType: "calendar", Title: "Example event"},
		RawMIME:      []byte(raw), RawFormat: "gcal_json",
		Metadata: &sql.NullString{String: fmt.Sprintf(`{"calendar_id":%q}`, calendar), Valid: true},
	}
	return persistMeetingMessage(t, st, data)
}

func projectionFixture(t *testing.T, st *store.Store, key, format, raw string) (*store.MessagePersistData, int64) {
	t.Helper()
	source, err := st.GetOrCreateSource("meeting_import", "projection@example.com")
	require.NoError(t, err)
	data := &store.MessagePersistData{
		Message:      &store.Message{SourceID: source.ID, SourceMessageID: key, MessageType: "meeting_transcript", Subject: sql.NullString{String: "Synthetic meeting", Valid: true}},
		Conversation: &store.ConversationPersistData{SourceConversationID: key, ConversationType: "meeting", Title: "Synthetic meeting"},
		BodyText:     sql.NullString{String: "Rendered body", Valid: true}, RawMIME: []byte(raw), RawFormat: format,
	}
	return persistMeetingMessage(t, st, data)
}

func persistMeetingMessage(t *testing.T, st *store.Store, data *store.MessagePersistData) (*store.MessagePersistData, int64) {
	t.Helper()
	id, err := st.PersistMessage(data)
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT conversation_id FROM messages WHERE id = ?`), id).Scan(&data.Message.ConversationID))
	return data, id
}
