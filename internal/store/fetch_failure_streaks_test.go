package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestRecentFetchRefusals(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "user@example.com")
	require.NoError(t, err)
	run, err := st.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	item := store.SyncRunItem{SyncRunID: run, SourceMessageID: "message", Phase: "fetch", Status: "error", ErrorKind: "fetch_refused"}
	require.NoError(t, st.RecordSyncRunItem(item))
	for _, reset := range []store.SyncRunItem{{Phase: "fetch", Status: "resolved", ErrorKind: "acquired"}, {Phase: "ingest", Status: "error", ErrorKind: "ingest_error"}, {Phase: "fetch", Status: "error", ErrorKind: "fetch_error"}} {
		reset.SyncRunID, reset.SourceMessageID = run, "message"
		require.NoError(t, st.RecordSyncRunItem(reset))
		require.NoError(t, st.RecordSyncRunItem(item))
		item.ErrorKind = "set_aside"
		require.NoError(t, st.RecordSyncRunItem(item))
		count, err := st.RecentFetchRefusals(t.Context(), source.ID, "message", "", 5)
		require.NoError(t, err)
		assert.Equal(t, 2, count)
		item.ErrorKind = "fetch_refused"
	}
}
