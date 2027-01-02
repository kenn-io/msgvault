package store

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVerifyPersonSweepSourcesDetectsEditsScopeChangesAndDeletions(t *testing.T) {
	checks, required := assert.New(t), require.New(t)
	st, personID := newPersonFactLedgerStore(t)
	participant, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	required.NoError(err)
	source, err := st.GetOrCreateSource("slack", "verify-sources-fixture")
	required.NoError(err)
	conversation, err := st.EnsureConversationWithType(source.ID, "verify-chat", "direct_chat", "Synthetic chat")
	required.NoError(err)
	messageID, err := st.UpsertMessage(&Message{
		SourceID: source.ID, SourceMessageID: "verify-msg-1",
		ConversationID: conversation, MessageType: "chat",
		SenderID: sql.NullInt64{Int64: participant, Valid: true},
		SentAt:   sql.NullTime{Time: personFactLedgerNow, Valid: true},
	})
	required.NoError(err)
	_, err = st.db.ExecContext(t.Context(), st.Rebind(
		`INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)`),
		messageID, "Original message text.")
	required.NoError(err)

	items, err := st.HydratePersonSweepMessages(t.Context(), personID, []int64{messageID}, 0)
	required.NoError(err)
	required.Len(items, 1)

	unchanged, err := st.VerifyPersonSweepSources(t.Context(), personID, items)
	required.NoError(err)
	checks.True(unchanged, "unmodified archive item must verify unchanged")

	// Edit message body text.
	_, err = st.db.ExecContext(t.Context(), st.Rebind(
		`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`),
		"Edited message text.", messageID)
	required.NoError(err)
	unchanged, err = st.VerifyPersonSweepSources(t.Context(), personID, items)
	required.NoError(err)
	checks.False(unchanged, "edited body text must fail verification")

	// Restore body text and verify it passes again.
	_, err = st.db.ExecContext(t.Context(), st.Rebind(
		`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`),
		"Original message text.", messageID)
	required.NoError(err)
	unchanged, err = st.VerifyPersonSweepSources(t.Context(), personID, items)
	required.NoError(err)
	checks.True(unchanged)

	// Mark message deleted from source.
	_, err = st.db.ExecContext(t.Context(), st.Rebind(
		`UPDATE messages SET deleted_from_source_at = ? WHERE id = ?`),
		personFactLedgerNow, messageID)
	required.NoError(err)
	unchanged, err = st.VerifyPersonSweepSources(t.Context(), personID, items)
	required.NoError(err)
	checks.False(unchanged, "deleted message must fail verification")
}
