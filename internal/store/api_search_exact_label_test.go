package store

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/search"
)

// A structured exact label selects one label, while a typed label: operator
// keeps matching label names by substring.
func TestSearchMessagesQueryExactLabels(t *testing.T) {
	require := require.New(t)
	st := openTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "thread-1", "Thread 1")
	require.NoError(err)
	insert := func(sourceMsgID, subject, label string) int64 {
		id, err := st.UpsertMessage(&Message{
			ConversationID:  conv,
			SourceID:        src.ID,
			SourceMessageID: sourceMsgID,
			MessageType:     "email",
			Subject:         sql.NullString{String: subject, Valid: true},
		})
		require.NoError(err)
		labelID, err := st.EnsureLabel(t.Context(), src.ID, label, label, "user")
		require.NoError(err)
		require.NoError(st.AddMessageLabels(t.Context(), id, []int64{labelID}))
		return id
	}
	work := insert("work", "Plan Work", "Work")
	workshop := insert("workshop", "Plan Workshop", "Workshop")

	ids := func(q *search.Query) []int64 {
		messages, _, err := st.SearchMessagesQueryContext(t.Context(), q, 0, 10)
		require.NoError(err)
		out := make([]int64, 0, len(messages))
		for _, message := range messages {
			out = append(out, message.ID)
		}
		return out
	}
	assert.ElementsMatch(t, []int64{work}, ids(&search.Query{SubjectTerms: []string{"Plan"}, ExactLabels: []string{"work"}}))
	assert.ElementsMatch(t, []int64{work, workshop}, ids(search.Parse("subject:Plan label:Work")))
}
