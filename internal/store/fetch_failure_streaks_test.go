package store_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestRecentFetchRefusals(t *testing.T) {
	sameMessage := func(a, b string) bool { return strings.TrimPrefix(a, "set aside after 5 refusals: ") == b }
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "user@example.com")
	require.NoError(t, err)
	run, err := st.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	require.NoError(t, st.CompleteSync(run, ""))
	const refusal = "request failed (400): invalid message"
	refused := store.SyncRunItem{Phase: "fetch", Status: "error", ErrorKind: "fetch_error", ErrorMessage: refusal}
	setAside := store.SyncRunItem{Phase: "fetch", Status: "error", ErrorKind: "set_aside", ErrorMessage: "set aside after 5 refusals: " + refusal}
	changed := store.SyncRunItem{Phase: "fetch", Status: "error", ErrorKind: "fetch_error", ErrorMessage: "forbidden (403): forbidden"}
	transient := store.SyncRunItem{Phase: "fetch", Status: "error", ErrorKind: "fetch_error", ErrorMessage: "network failure"}
	for _, tc := range []struct {
		name  string
		items []store.SyncRunItem
		limit int
		want  int
	}{
		{"set aside", []store.SyncRunItem{refused, refused, setAside}, 4, 3},
		{"resolved", []store.SyncRunItem{refused, {Phase: "fetch", Status: "resolved", ErrorKind: "acquired", ErrorMessage: "acquired"}, refused, setAside}, 4, 2},
		{"ingest failure", []store.SyncRunItem{refused, {Phase: "ingest", Status: "error", ErrorKind: "ingest_error", ErrorMessage: "ingest failed"}, refused, setAside}, 4, 2},
		{"changing refusals", []store.SyncRunItem{refused, changed, refused, changed, refused, changed}, 4, 0},
		{"transient failure", []store.SyncRunItem{refused, refused, refused, refused, transient, refused, refused, refused, refused}, 9, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, item := range tc.items {
				item.SyncRunID, err = st.StartSync(source.ID, "incremental")
				require.NoError(t, err)
				item.SourceMessageID = tc.name
				require.NoError(t, st.RecordSyncRunItem(item))
				require.NoError(t, st.CompleteSync(item.SyncRunID, ""))
			}
			count, err := st.RecentFetchRefusals(t.Context(), run, 0, tc.name, refusal, tc.limit, sameMessage)
			require.NoError(t, err)
			assert.Equal(t, tc.want, count)
		})
	}
	t.Run("recovery predecessor resets streak", func(t *testing.T) {
		earlier, err := st.StartSync(source.ID, "incremental")
		require.NoError(t, err)
		refused.SyncRunID, refused.SourceMessageID = earlier, "recovery"
		require.NoError(t, st.RecordSyncRunItem(refused))
		require.NoError(t, st.CompleteSync(earlier, ""))
		prior, err := st.StartSync(source.ID, "full")
		require.NoError(t, err)
		refused.SyncRunID, refused.SourceMessageID = prior, "recovery"
		require.NoError(t, st.RecordSyncRunItem(refused))
		require.NoError(t, st.CompleteSync(prior, ""))
		current, err := st.StartSync(source.ID, "incremental")
		require.NoError(t, err)
		count, err := st.RecentFetchRefusals(t.Context(), current, prior, "recovery", refusal, 4, func(a, b string) bool { return a == b })
		require.NoError(t, err)
		assert.Equal(t, 1, count)
		require.NoError(t, st.CompleteSync(current, ""))
	})
	t.Run("other source and repeated items", func(t *testing.T) {
		other, err := st.GetOrCreateSource("gmail", "other@example.com")
		require.NoError(t, err)
		for range 4 {
			otherRun, err := st.StartSync(other.ID, "incremental")
			require.NoError(t, err)
			item := refused
			item.SyncRunID, item.SourceMessageID = otherRun, "shared"
			require.NoError(t, st.RecordSyncRunItem(item))
			require.NoError(t, st.CompleteSync(otherRun, ""))
		}
		prior, err := st.StartSync(source.ID, "incremental")
		require.NoError(t, err)
		item := refused
		item.SyncRunID, item.SourceMessageID = prior, "shared"
		for range 4 {
			require.NoError(t, st.RecordSyncRunItem(item))
		}
		require.NoError(t, st.CompleteSync(prior, ""))
		current, err := st.StartSync(source.ID, "incremental")
		require.NoError(t, err)
		item.SyncRunID = current
		require.NoError(t, st.RecordSyncRunItem(item))
		count, err := st.RecentFetchRefusals(t.Context(), current, 0, "shared", refusal, 4, func(a, b string) bool { return a == b })
		require.NoError(t, err)
		assert.Equal(t, 1, count)
	})
}

func TestListSetAsideSyncItemIDs(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "user@example.com")
	require.NoError(t, err)
	other, err := st.GetOrCreateSource("gmail", "other@example.com")
	require.NoError(t, err)
	run, err := st.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	for _, id := range []string{"pending", "resolved", "other-source"} {
		require.NoError(t, st.RecordSyncRunItem(store.SyncRunItem{SyncRunID: run, SourceMessageID: id, Phase: "fetch", Status: "error", ErrorKind: "set_aside"}))
	}
	require.NoError(t, st.RecordSyncRunItem(store.SyncRunItem{SyncRunID: run, SourceMessageID: "resolved", Phase: "fetch", Status: "resolved", ErrorKind: "acquired"}))
	otherRun, err := st.StartSync(other.ID, "incremental")
	require.NoError(t, err)
	require.NoError(t, st.RecordSyncRunItem(store.SyncRunItem{SyncRunID: otherRun, SourceMessageID: "other-source", Phase: "fetch", Status: "resolved", ErrorKind: "acquired"}))
	ids, err := st.ListSetAsideSyncItemIDs(t.Context(), source.ID)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"pending", "other-source"}, ids)
}
