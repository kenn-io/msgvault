package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestActivityCounterpartPlanAvoidsFullRecipientScan(t *testing.T) {
	skipUnlessPostgresInternal(t)
	st := newPersonProvenanceFixture(t).store
	ids := make([]any, activityCounterpartIDChunk)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	query, args := st.activityCounterpartQuery(ids)
	rows, err := st.db.QueryContext(t.Context(), "EXPLAIN "+query, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		assert.NotContains(t, line, "Seq Scan on message_recipients")
	}
	require.NoError(t, rows.Err())
}
