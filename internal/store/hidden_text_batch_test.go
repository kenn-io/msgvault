package store

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHiddenTextBackfillBatchesBodyReads(t *testing.T) {
	st := metadataTrigramStore(t)
	_, err := st.DB().ExecContext(t.Context(), `WITH RECURSIVE ids(n) AS (SELECT 2 UNION ALL SELECT n+1 FROM ids WHERE n<101)
 INSERT INTO messages(id,conversation_id,source_id,message_type,source_message_id) SELECT n,1,1,'email','synthetic-' || n FROM ids;
 INSERT INTO message_bodies(message_id,body_html) SELECT id,CASE WHEN id=101 THEN '<div hidden>hidden</div>' ELSE '<p>visible</p>' END FROM messages WHERE id>=2`)
	require.NoError(t, err)
	// Count body reads through the store's statement hook, as cancelAtStatement does.
	bodyReads := 0
	next := st.db.rebind
	st.db.rebind = func(query string) string {
		if strings.Contains(query, "message_bodies") {
			bodyReads++
		}
		return next(query)
	}
	t.Cleanup(func() { st.db.rebind = next })
	require.NoError(t, st.backfillMessagesHiddenText(t.Context()))
	var flagged int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE hidden_text_present`).Scan(&flagged))
	assert.Equal(t, 1, flagged)
	assert.LessOrEqual(t, bodyReads, 8, "body reads should stay bounded for a batch")
}
