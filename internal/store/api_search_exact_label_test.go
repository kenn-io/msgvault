package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// A structured exact label selects one label, while a typed label: operator
// keeps matching label names by substring.
func TestSearchMessagesQueryExactLabels(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	work := f.NewMessage().WithSubject("Plan Work").Create(t, f.Store)
	workshop := f.NewMessage().WithSubject("Plan Workshop").Create(t, f.Store)
	labels := f.EnsureLabels(map[string]string{"work": "Work", "workshop": "Workshop"}, "user")
	require.NoError(f.Store.AddMessageLabels(t.Context(), work, []int64{labels["work"]}))
	require.NoError(f.Store.AddMessageLabels(t.Context(), workshop, []int64{labels["workshop"]}))

	ids := func(q *search.Query) []int64 {
		messages, _, err := f.Store.SearchMessagesQueryContext(t.Context(), q, 0, 10)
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
