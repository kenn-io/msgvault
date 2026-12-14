package store

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPurgeByIDsUsesJSONEachAboveThreshold(t *testing.T) {
	prev := purgeIDJSONThreshold
	purgeIDJSONThreshold = 2
	t.Cleanup(func() { purgeIDJSONThreshold = prev })

	st, err := Open(filepath.Join(t.TempDir(), "purge.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.InitSchema())

	src, err := st.GetOrCreateSource("mbox", "bulk@example.com")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, "conv-1", "Bulk")
	require.NoError(t, err)

	var purgeIDs []int64
	for i, key := range []string{"m1", "m2", "m3"} {
		id, err := st.UpsertMessage(&Message{
			SourceID:        src.ID,
			SourceMessageID: key,
			ConversationID:  convID,
			MessageType:     "email",
			SizeEstimate:    int64(100 * (i + 1)),
		})
		require.NoError(t, err)
		purgeIDs = append(purgeIDs, id)
	}
	keptID, err := st.UpsertMessage(&Message{
		SourceID:        src.ID,
		SourceMessageID: "keep",
		ConversationID:  convID,
		MessageType:     "email",
	})
	require.NoError(t, err)

	filter := PurgeFilter{MessageIDs: purgeIDs}
	plan, err := st.PlanPurgeContext(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, int64(3), plan.Total)
	assert.Equal(t, int64(600), plan.EstimatedBytes)

	deleted, err := st.ExecutePurgeContext(t.Context(), filter, plan.Total, plan.Digest)
	require.NoError(t, err)
	assert.Equal(t, int64(3), deleted)

	var remaining int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE id = ?`, keptID).Scan(&remaining))
	assert.Equal(t, int64(1), remaining)
}
