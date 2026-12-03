package store

import (
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Paged archive walks call these queries once per row or page. Each call must
// walk messages in m.id order and touch message_raw only by key; a sort or a
// Bloom filter makes every call read the rest of the archive's raw payloads.
func TestArchivedRawScanPlansStopAtLimit(t *testing.T) {
	require := require.New(t)
	st, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "scan.db"))
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(st.InitSchema())
	source, err := st.GetOrCreateSource("gmail", "walk@example.test")
	require.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Thread")
	require.NoError(err)
	tx, err := st.db.BeginTx(t.Context(), nil)
	require.NoError(err)
	for i := range 500 {
		var id int64
		require.NoError(tx.QueryRowContext(t.Context(), `INSERT INTO messages(source_id, conversation_id, source_message_id, message_type) VALUES(?, ?, ?, 'email') RETURNING id`, source.ID, conv, strconv.Itoa(i)).Scan(&id))
		_, err = tx.ExecContext(t.Context(), `INSERT INTO message_raw(message_id, raw_data, raw_format) VALUES(?, x'00', 'mime')`, id)
		require.NoError(err)
	}
	require.NoError(tx.Commit())

	// One connection keeps the statistics each state loads visible to EXPLAIN.
	conn, err := st.db.Conn(t.Context())
	require.NoError(err)
	t.Cleanup(func() { _ = conn.Close() })
	queries := map[string]struct {
		sql  string
		args []any
	}{
		"email": {st.archivedEmailScanSQL(), []any{source.ID, 10, int64(math.MaxInt64), "mime"}},
		"raw":   {archivedRawScanSQL, []any{source.ID, 10, "mime", 100}},
		"conversation": {
			archivedRawConversationScanSQL, []any{source.ID, source.ID, "thread", 10, "mime", 100},
		},
	}
	states := []struct {
		name  string
		setup string
	}{
		{"without statistics", ""},
		{"analyzed", "ANALYZE; ANALYZE sqlite_schema"},
		// Statistics that undercount message_raw against a large single-source
		// messages table made the joined query drive from message_raw and sort.
		{"stale raw statistics", `UPDATE sqlite_stat1 SET stat = '724000' WHERE tbl = 'messages' AND idx IS NULL;
			UPDATE sqlite_stat1 SET stat = '724000 724000' WHERE idx = 'idx_messages_source';
			DELETE FROM sqlite_stat1 WHERE tbl = 'message_raw';
			INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES('message_raw', NULL, '10');
			ANALYZE sqlite_schema`},
	}
	for _, state := range states {
		if state.setup != "" {
			_, err := conn.ExecContext(t.Context(), state.setup)
			require.NoError(err, state.name)
		}
		for name, query := range queries {
			t.Run(state.name+"/"+name, func(t *testing.T) {
				assert := assert.New(t)
				rows, err := conn.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query.sql, query.args...)
				require.NoError(err)
				defer func() { _ = rows.Close() }()
				var plan []string
				for rows.Next() {
					var id, parent, unused int
					var detail string
					require.NoError(rows.Scan(&id, &parent, &unused, &detail))
					plan = append(plan, detail)
				}
				require.NoError(rows.Err())
				text := strings.Join(plan, "\n")
				assert.NotContains(text, "TEMP B-TREE", text)
				assert.NotContains(text, "BLOOM FILTER", text)
				for _, step := range plan {
					if strings.HasPrefix(step, "SEARCH r ") || strings.HasPrefix(step, "SCAN r") {
						assert.Equal("SEARCH r USING INTEGER PRIMARY KEY (rowid=?)", step, text)
					}
				}
			})
		}
	}
}
