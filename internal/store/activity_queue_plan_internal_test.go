package store

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each batch must read only unfinished messages. Walking messages in ID order
// reads the whole archive per batch, which makes the first build quadratic.
func TestQueuedActivityCandidatesReadThePendingIndexSQLite(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "activity-queue-plan.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	require.NoError(st.InitSchema())

	rows, err := st.DB().QueryContext(t.Context(),
		"EXPLAIN QUERY PLAN "+st.queuedActivityCandidatesQuery(), 500)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(rows.Err())
	plan := strings.Join(details, "\n")
	assert.Contains(plan, "idx_activity_projection_queue_pending", plan)
}
