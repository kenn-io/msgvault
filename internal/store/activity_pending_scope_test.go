package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestActivityPendingRespectsSourceAndSenderScope(t *testing.T) {
	f := storetest.New(t)
	st, source := f.Store, f.Source
	id := f.PersistEmail(storetest.EmailSpec{From: "allowed@example.test", Subject: "pending", SentAt: time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)})
	msg, err := st.GetMessage(id)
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
