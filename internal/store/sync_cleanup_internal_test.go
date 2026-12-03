package store

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClearSupersededSyncCursorsDrainsBacklog(t *testing.T) {
	var st *Store
	if IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		st = newPGStoreInternal(t)
	} else {
		st = openTestStore(t)
	}
	ctx := t.Context()
	source, err := st.GetOrCreateSource("slack", "workspace")
	require.NoError(t, err)
	for range 7 {
		id, err := st.StartSyncContext(ctx, source.ID, "slack")
		require.NoError(t, err)
		require.NoError(t, st.FailSyncContext(ctx, id, "interrupted"))
	}
	selected, err := st.StartSyncContext(ctx, source.ID, "slack")
	require.NoError(t, err)
	require.NoError(t, st.CompleteSyncContext(ctx, selected, "selected"))
	latest, err := st.StartSyncContext(ctx, source.ID, "slack")
	require.NoError(t, err)
	require.NoError(t, st.FailSyncContext(ctx, latest, "interrupted"))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE sync_runs SET cursor_before = ?, cursor_after = ? WHERE source_id = ? AND id < ?`), "old", "old", source.ID, selected)
	require.NoError(t, err)

	for _, want := range []int{4, 1, 0} {
		st.clearSupersededSyncCursorsBatch(ctx, latest, false, 3)
		var remaining int
		err := st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM sync_runs WHERE source_id = ? AND id < ? AND (cursor_before IS NOT NULL OR cursor_after IS NOT NULL)`), source.ID, selected).Scan(&remaining)
		require.NoError(t, err)
		assert.Equal(t, want, remaining)
		run, err := st.GetLastSuccessfulSyncContext(ctx, source.ID)
		require.NoError(t, err)
		assert.Equal(t, selected, run.ID)
		assert.Equal(t, "selected", run.CursorAfter.String)
	}
}
