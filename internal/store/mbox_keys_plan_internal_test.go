package store

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMboxKeyByHashUsesBoundedIndexRange(t *testing.T) {
	st := openTestStore(t)
	lower := "mbox-" + strings.Repeat("a", 64)
	upper := lower[:len(lower)-1] + "b"
	rows, err := st.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+mboxKeyByHashQuery, 1, lower, upper, lower)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, strings.Join(plan, "\n"), "source_message_id>? AND source_message_id<?")
}
