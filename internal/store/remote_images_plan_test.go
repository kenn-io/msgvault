package store

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemoteImageAttachmentRepairLookupPlan(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	source, err := s.GetOrCreateSourceContext(ctx, "gmail", "plan@example.test")
	require.NoError(t, err)
	run, err := s.StartSyncContext(ctx, source.ID, "full")
	require.NoError(t, err)
	for i := range 30 {
		require.NoError(t, s.RecordSyncRunItemContext(ctx, SyncRunItem{
			SyncRunID: run, SourceMessageID: fmt.Sprintf("message-%d", i),
			Phase: SyncRunItemPhaseAttachmentRepair, Status: SyncRunItemStatusSkipped,
		}))
	}
	rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+latestAttachmentRepairItemQuery,
		source.ID, "message-1", SyncRunItemPhaseAttachmentRepair)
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
	assert.Contains(t, strings.Join(plan, "\n"), "idx_sync_run_items_phase_message")
	assert.NotContains(t, strings.Join(plan, "\n"), "TEMP B-TREE")
}
