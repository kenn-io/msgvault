package syncattempt

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

// openFailureHistoryStore opens a SQLite archive with sources sources, each
// with runs sync runs that alternate between failed and completed, so every
// source has a long history before its newest success.
func openFailureHistoryStore(tb testing.TB, sources, runs int) *store.Store {
	tb.Helper()
	s, err := store.OpenForTest(tb.Context(), filepath.Join(tb.TempDir(), "failures.db"))
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, s.Close()) })
	require.NoError(tb, s.InitSchema())
	for i := range sources {
		src, err := s.GetOrCreateSourceContext(tb.Context(), "beeper", "acct-"+strconv.Itoa(i))
		require.NoError(tb, err)
		_, err = s.DB().ExecContext(tb.Context(), `
			WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
			INSERT INTO sync_runs (source_id, started_at, completed_at, status, error_message)
			SELECT ?, datetime(i * 60, 'unixepoch'), datetime(i * 60 + 5, 'unixepoch'),
			       CASE WHEN i % 2 = 0 THEN 'completed' ELSE 'failed' END,
			       CASE WHEN i % 2 = 0 THEN NULL ELSE 'unauthorized (401)' END
			FROM n`, runs, src.ID)
		require.NoError(tb, err)
	}
	_, err = s.DB().ExecContext(tb.Context(), `ANALYZE`)
	require.NoError(tb, err)
	return s
}

// The failing-source monitor reads this query at daemon startup and every
// few minutes. Each source's last success must be found once per source,
// inside the materialized CTE, and from the index in order, so the cost does
// not grow with failed runs times completed runs.
func TestSourceFailureRunsFindLastSuccessOncePerSource(t *testing.T) {
	s := openFailureHistoryStore(t, 3, 40)
	rows, err := s.LoggedReader().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+sourceFailureRunsQuery(), 3)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	type step struct {
		parent int
		detail string
	}
	plan := map[int]step{}
	var lines []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan[id] = step{parent: parent, detail: detail}
		lines = append(lines, detail)
	}
	require.NoError(t, rows.Err())
	joined := strings.Join(lines, "\n")
	underActive := func(id int) bool {
		for p := plan[id].parent; p != 0; p = plan[p].parent {
			if plan[p].detail == "MATERIALIZE active" {
				return true
			}
		}
		return false
	}

	require.Contains(t, joined, "MATERIALIZE active", "the per-source CTE must be computed once")
	for id, st := range plan {
		if strings.HasPrefix(st.detail, "CORRELATED SCALAR SUBQUERY") {
			assert.True(t, underActive(id), "a correlated lookup outside the per-source CTE runs once per sync run:\n%s", joined)
		}
		if strings.Contains(st.detail, "SEARCH ok ") {
			assert.Contains(t, st.detail, "idx_sync_runs_completed_order")
		}
		if strings.Contains(st.detail, "SEARCH r ") {
			assert.Contains(t, st.detail, "idx_sync_runs_failed_order", "failures must seek failed runs by (source_id, id):\n%s", joined)
		}
		if strings.Contains(st.detail, "TEMP B-TREE") {
			assert.False(t, underActive(id), "the last-success lookup must not sort:\n%s", joined)
		}
	}
	assert.Contains(t, joined, "idx_sync_runs_failed_order", "failures CTE must use the partial failed-runs index:\n%s", joined)
}

// BenchmarkListSourceFailureRuns reads failing sources from alternating
// history and from a mixed fleet with a never-succeeded source alongside
// healthy sources.
func BenchmarkListSourceFailureRuns(b *testing.B) {
	for _, runs := range []int{2000, 20000} {
		b.Run(strconv.Itoa(runs), func(b *testing.B) {
			s := openFailureHistoryStore(b, 1, runs)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				_, err := ListSourceFailureRuns(b.Context(), s.LoggedReader(), 3)
				require.NoError(b, err)
			}
		})
	}
	b.Run("mixed-20000", func(b *testing.B) {
		s := openFailureHistoryStore(b, 10, 2000)
		stale, err := s.GetOrCreateSourceContext(b.Context(), "beeper", "acct-never-ok")
		require.NoError(b, err)
		for range 5 {
			require.NoError(b, s.RecordNotStartedSync(b.Context(), stale.ID, "unauthorized (401)"))
		}
		_, err = s.DB().ExecContext(b.Context(), `ANALYZE`)
		require.NoError(b, err)
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			runs, err := ListSourceFailureRuns(b.Context(), s.LoggedReader(), 3)
			require.NoError(b, err)
			require.Len(b, runs, 1)
		}
	})
}
