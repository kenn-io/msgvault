package store

import (
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/search"
)

// TestSearchMessagesQueryRecipientExactAddress verifies that a complete
// recipient mailbox matches only that mailbox, while a fragment still
// matches every address containing it.
func TestSearchMessagesQueryRecipientExactAddress(t *testing.T) {
	st := openTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "schedules", "Schedules")
	require.NoError(t, err)

	insert := func(sourceID, recipient string) int64 {
		id, err := st.UpsertMessage(&Message{
			ConversationID:  conv,
			SourceID:        src.ID,
			SourceMessageID: sourceID,
			MessageType:     "email",
			Subject:         sql.NullString{String: "Schedule", Valid: true},
			SentAt:          sql.NullTime{Time: time.Date(2024, 1, 10, 12, 0, 0, 0, time.UTC), Valid: true},
		})
		require.NoError(t, err)
		if recipient != "" {
			participant, err := st.EnsureParticipant(recipient, "", "example.org")
			require.NoError(t, err)
			require.NoError(t, st.ReplaceMessageRecipients(id, "to", []int64{participant}, nil))
		}
		return id
	}
	ann := insert("ann", "ann@example.org")
	joann := insert("joann", "joann@example.org")
	sam := insert("sam", "sam@example.org")
	// Unaddressed messages make the operator lookup selective enough that
	// adaptive search runs the recipient subquery as well as the EXISTS form.
	var unaddressed []int64
	for i := range 13 {
		unaddressed = append(unaddressed, insert("filler-"+strconv.Itoa(i), ""))
	}

	cases := []struct {
		name  string
		query string
		want  []int64
	}{
		{"include exact address", "to:ann@example.org", []int64{ann}},
		{"include exact address ignores case", "to:Ann@Example.org", []int64{ann}},
		{"include fragment", "to:ann", []int64{ann, joann}},
		{"exclude exact address", "-to:ann@example.org", append([]int64{joann, sam}, unaddressed...)},
		{"exclude fragment", "-to:ann", append([]int64{sam}, unaddressed...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := search.ParseOR(tc.query)
			require.NoError(t, q.Err())

			msgs, total, err := st.searchMessagesQueryImpl(t.Context(), q, 0, 50, true)
			require.NoError(t, err)
			got := make([]int64, len(msgs))
			for i, m := range msgs {
				got[i] = m.ID
			}
			assert.ElementsMatch(t, tc.want, got)
			assert.Equal(t, int64(len(tc.want)), total)

			ids, idTotal, err := st.searchMessageIDsQuery(t.Context(), q, 50, true, false)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, ids)
			assert.Equal(t, int64(len(tc.want)), idTotal)
		})
	}
}
