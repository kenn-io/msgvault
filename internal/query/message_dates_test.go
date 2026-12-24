package query_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestNewestMessagesPutUnknownDatesLast(t *testing.T) {
	f := storetest.New(t)
	st := f.Store
	ctx := t.Context()
	dated := f.NewMessage().WithSourceMessageID("dated").WithSentAt(time.Now()).WithSnippet("dated").Create(t, st)
	unknown := f.NewMessage().WithSourceMessageID("unknown").WithSnippet("unknown").Create(t, st)
	_, err := st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET sent_at = NULL, received_at = NULL, internal_date = NULL WHERE id = ?"), unknown)
	require.NoError(t, err)

	list, _, err := st.ListMessages(0, 1)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, dated, list[0].ID)
	results, _, err := st.SearchMessagesQuery(&search.Query{}, 0, 1)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, dated, results[0].ID)
	require.NoError(t, st.RecomputeConversationStats(f.Source.ID))
	var preview string
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind("SELECT last_message_preview FROM conversations WHERE id = ?"), f.ConvID).Scan(&preview))
	assert.Equal(t, "dated", preview)

	engine := originalEngine(f)
	for offset, want := range []int64{dated, unknown} {
		filter := query.MessageFilter{Pagination: query.Pagination{Limit: 1, Offset: offset}}
		rows, err := engine.ListMessages(ctx, filter)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, want, rows[0].ID)
		rows, err = engine.SearchFast(ctx, &search.Query{}, filter, 1, offset)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, want, rows[0].ID)
	}
}
