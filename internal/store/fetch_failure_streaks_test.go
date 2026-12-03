package store_test

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestRecentFetchRefusals(t *testing.T) {
	sameMessage := func(a, b string) bool { return a == b }
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "user@example.com")
	require.NoError(t, err)
	run, err := st.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	require.NoError(t, st.CompleteSync(run, ""))
	const refusal = "request failed (400): invalid message"
	refused := store.SyncRunItem{Phase: "fetch", Status: "error", ErrorKind: "fetch_error", ErrorMessage: refusal}
	transient := store.SyncRunItem{Phase: "fetch", Status: "error", ErrorKind: "fetch_error", ErrorMessage: "network failure"}
	age := func(runID int64, hours int) {
		t.Helper()
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sync_run_items SET created_at = ? WHERE sync_run_id = ?`), time.Now().Add(-time.Duration(hours)*time.Hour), runID)
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		name  string
		items []store.SyncRunItem
		limit int
		want  int
	}{
		{"refusals", []store.SyncRunItem{refused, refused, refused}, 4, 3},
		{"rapid refusals", []store.SyncRunItem{refused, refused, refused, refused, refused, refused}, 6, 1},
		{"resolved", []store.SyncRunItem{refused, {Phase: "fetch", Status: "resolved", ErrorKind: "acquired", ErrorMessage: "acquired"}, refused, refused}, 4, 2},
		{"ingest failure", []store.SyncRunItem{refused, {Phase: "ingest", Status: "error", ErrorKind: "ingest_error", ErrorMessage: "ingest failed"}, refused, refused}, 4, 2},
		{"transient failure", []store.SyncRunItem{refused, refused, refused, refused, transient, refused, refused, refused, refused}, 9, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i, item := range tc.items {
				item.SyncRunID, err = st.StartSync(source.ID, "incremental")
				require.NoError(t, err)
				item.SourceMessageID = tc.name
				require.NoError(t, st.RecordSyncRunItem(item))
				if tc.name == "rapid refusals" {
					age(item.SyncRunID, 2)
				} else {
					age(item.SyncRunID, len(tc.items)-i)
				}
				require.NoError(t, st.CompleteSync(item.SyncRunID, ""))
			}
			count, err := st.RecentFetchRefusals(t.Context(), run, 0, tc.name, refusal, tc.limit, sameMessage, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.want, count)
		})
	}
	t.Run("recovery runs count once", func(t *testing.T) {
		for attempt := range 2 {
			id, err := st.StartSync(source.ID, "full")
			require.NoError(t, err)
			require.NoError(t, st.UpdateSyncCheckpoint(id, &store.Checkpoint{PageToken: `gmail-recovery:v1:{"phase":"catchup","recovery_id":123}`}))
			item := refused
			item.SyncRunID, item.SourceMessageID = id, "interrupted-recovery"
			require.NoError(t, st.RecordSyncRunItem(item))
			age(id, 4-2*attempt)
			require.NoError(t, st.CompleteSync(id, ""))
		}
		current, err := st.StartSync(source.ID, "incremental")
		require.NoError(t, err)
		decodeID := func(checkpoint string) int64 {
			var cp struct {
				RecoveryID int64 `json:"recovery_id"`
			}
			require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(checkpoint, "gmail-recovery:v1:")), &cp))
			return cp.RecoveryID
		}
		count, err := st.RecentFetchRefusals(t.Context(), current, 0, "interrupted-recovery", refusal, 4, sameMessage, decodeID)
		require.NoError(t, err)
		assert.Equal(t, 1, count)
		count, err = st.RecentFetchRefusals(t.Context(), current, 123, "interrupted-recovery", refusal, 4, sameMessage, decodeID)
		require.NoError(t, err)
		assert.Zero(t, count)
		require.NoError(t, st.CompleteSync(current, ""))
	})
	t.Run("unrelated runs do not break the streak", func(t *testing.T) {
		for attempt := range 4 {
			if attempt > 0 {
				for range 100 {
					id, err := st.StartSync(source.ID, "incremental")
					require.NoError(t, err)
					require.NoError(t, st.CompleteSync(id, ""))
				}
			}
			id, err := st.StartSync(source.ID, "incremental")
			require.NoError(t, err)
			item := refused
			item.SyncRunID, item.SourceMessageID = id, "spaced-refusal"
			require.NoError(t, st.RecordSyncRunItem(item))
			age(id, 4-attempt)
			require.NoError(t, st.CompleteSync(id, ""))
		}
		current, err := st.StartSync(source.ID, "incremental")
		require.NoError(t, err)
		count, err := st.RecentFetchRefusals(t.Context(), current, 0, "spaced-refusal", refusal, 4, sameMessage, nil)
		require.NoError(t, err)
		assert.Equal(t, 4, count)
		require.NoError(t, st.CompleteSync(current, ""))
	})
	t.Run("other source and repeated items", func(t *testing.T) {
		other, err := st.GetOrCreateSource("gmail", "other@example.com")
		require.NoError(t, err)
		for attempt := range 4 {
			otherRun, err := st.StartSync(other.ID, "incremental")
			require.NoError(t, err)
			item := refused
			item.SyncRunID, item.SourceMessageID = otherRun, "shared"
			require.NoError(t, st.RecordSyncRunItem(item))
			age(otherRun, 14-2*attempt)
			require.NoError(t, st.CompleteSync(otherRun, ""))
		}
		prior, err := st.StartSync(source.ID, "incremental")
		require.NoError(t, err)
		item := refused
		item.SyncRunID, item.SourceMessageID = prior, "shared"
		for attempt := range 4 {
			require.NoError(t, st.RecordSyncRunItem(item))
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sync_run_items SET created_at = ? WHERE id = (SELECT MAX(id) FROM sync_run_items WHERE sync_run_id = ?)`), time.Now().Add(-time.Duration(8-2*attempt)*time.Hour), prior)
			require.NoError(t, err)
		}
		require.NoError(t, st.CompleteSync(prior, ""))
		current, err := st.StartSync(source.ID, "incremental")
		require.NoError(t, err)
		item.SyncRunID = current
		require.NoError(t, st.RecordSyncRunItem(item))
		age(current, 1)
		count, err := st.RecentFetchRefusals(t.Context(), current, 0, "shared", refusal, 4, func(a, b string) bool { return a == b }, nil)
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
