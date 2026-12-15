package store_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestActivityPendingRespectsSourceAndSenderScope(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "owner@example.test", "pending", "pending", "")
	require.NoError(t, err)
	msg, err := st.GetMessage(id)
	require.NoError(t, err)
	participant, err := st.EnsureParticipant("allowed@example.test", "", "example.test")
	require.NoError(t, err)
	_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{Message: &store.Message{SourceID: source.ID, ConversationID: msg.ConversationID, SourceMessageID: msg.SourceMessageID, MessageType: "email", Subject: sql.NullString{String: msg.Subject, Valid: true}}, Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{participant}, EmailAddresses: []string{"allowed@example.test"}}}})
	require.NoError(t, err)
	for _, kind := range []string{"unscanned", "message", "conversation"} {
		t.Run(kind, func(t *testing.T) {
			_, err := st.DB().ExecContext(t.Context(), `DELETE FROM activity_projection_queue`)
			require.NoError(t, err)
			if kind != "unscanned" {
				require.NoError(t, st.SetActivityWatermarkContext(t.Context(), id))
			}
			_, err = st.DB().ExecContext(t.Context(), `DELETE FROM activity_projection_conversation_queue`)
			require.NoError(t, err)
			switch kind {
			case "message":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO activity_projection_queue (message_id, revision, processed_revision, queued_at) VALUES (?, 1, 0, CURRENT_TIMESTAMP)`), id)
			case "conversation":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO activity_projection_conversation_queue (conversation_id) VALUES (?)`), msg.ConversationID)
			case "unscanned":
				err = st.SetActivityWatermarkContext(t.Context(), 0)
			}
			require.NoError(t, err)
			for _, tc := range []struct {
				name      string
				sourceIDs []int64
				sender    string
				want      bool
			}{
				{"allowed", []int64{source.ID}, "allowed@example.test", true},
				{"other source", []int64{source.ID + 100}, "allowed@example.test", false},
				{"other sender", []int64{source.ID}, "denied@example.test", false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx := sourcescope.WithSourceIDs(t.Context(), tc.sourceIDs)
					ctx = sourcescope.WithIncomingSenders(ctx, map[int64][]string{source.ID: {tc.sender}})
					pending, err := st.ActivityProjectionPendingContext(ctx)
					require.NoError(t, err)
					assert.Equal(t, tc.want, pending)
				})
			}
		})
	}
	projector, err := activity.NewProjector(st, activity.Options{Timezone: "UTC"})
	require.NoError(t, err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(t, err)
	ctx := sourcescope.WithSourceIDs(t.Context(), []int64{source.ID})
	ctx = sourcescope.WithIncomingSenders(ctx, map[int64][]string{source.ID: {"allowed@example.test"}})
	pending, err := st.ActivityProjectionPendingContext(ctx)
	require.NoError(t, err)
	assert.False(t, pending)
}
