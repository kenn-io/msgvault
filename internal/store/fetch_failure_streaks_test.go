package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestFetchFailureStreaks(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "user@example.com")
	require.NoError(t, err)
	run, err := st.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	item := store.SyncRunItem{SyncRunID: run, SourceMessageID: "message", Phase: "fetch", Status: "error", ErrorKind: "fetch_error", ErrorMessage: "refused"}
	require.NoError(t, st.RecordSyncRunItem(item))
	item.ErrorMessage = "changed"
	require.NoError(t, st.RecordSyncRunItem(item))
	require.NoError(t, st.RecordSyncRunItem(item))
	same := func(a, b string) bool { return a == b }
	counts, err := st.FetchFailureStreaks(t.Context(), source.ID, []store.SyncRunItem{item}, 5, same)
	require.NoError(t, err)
	assert.Equal(t, 2, counts["message"])
	resolved := item
	resolved.Status, resolved.ErrorKind = "resolved", "acquired"
	require.NoError(t, st.RecordSyncRunItem(resolved))
	require.NoError(t, st.RecordSyncRunItem(item))
	counts, err = st.FetchFailureStreaks(t.Context(), source.ID, []store.SyncRunItem{item}, 5, same)
	require.NoError(t, err)
	assert.Equal(t, 1, counts["message"])

	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`WITH RECURSIVE numbers(n) AS (
		SELECT 1 UNION ALL SELECT n + 1 FROM numbers WHERE n < 100000
	) INSERT INTO sync_run_items (sync_run_id, source_message_id, phase, status, error_kind, error_message)
	SELECT ?, 'message', 'fetch', 'resolved', 'acquired', 'acquired' FROM numbers`), run)
	require.NoError(t, err)
	for range 5 {
		require.NoError(t, st.RecordSyncRunItem(item))
	}
	counts, err = st.FetchFailureStreaks(t.Context(), source.ID, []store.SyncRunItem{item}, 5, same)
	require.NoError(t, err)
	assert.Equal(t, 5, counts["message"])
}
