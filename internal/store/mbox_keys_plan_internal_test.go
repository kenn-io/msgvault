package store

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveMboxKeysUsesBoundedIndexRanges(t *testing.T) {
	st := openTestStore(t)
	src, err := st.GetOrCreateSource("mbox", "a@example.com")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "thread", "thread")
	require.NoError(t, err)
	_, err = st.db.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<20000)
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type)
		SELECT ?, ?, printf('mbox-%064x-1', i), 'email' FROM n`, src.ID, conv)
	require.NoError(t, err)
	_, err = st.db.ExecContext(t.Context(), `ANALYZE messages`)
	require.NoError(t, err)
	keys := make([]string, 200)
	for i := range keys {
		keys[i] = fmt.Sprintf("mbox-%064x", i)
	}
	query, args := mboxKeysQuery(src.ID, keys)
	rows, err := st.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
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
	bounded := 0
	for _, step := range plan {
		if strings.Contains(step, "source_message_id>? AND source_message_id<?") {
			bounded++
		}
	}
	assert.Equal(t, len(keys), bounded, "each key needs an indexed range: %s", strings.Join(plan, "\n"))
}

func TestResolveMboxKeysPostgresUsesBoundedIndexRanges(t *testing.T) {
	skipUnlessPostgresInternal(t)
	st := newPGStoreInternal(t)
	src, err := st.GetOrCreateSource("mbox", "a@example.com")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "thread", "thread")
	require.NoError(t, err)
	_, err = st.db.ExecContext(t.Context(), st.Rebind(`INSERT INTO messages (source_id, conversation_id, source_message_id)
		SELECT ?, ?, 'mbox-' || lpad(to_hex(n), 64, '0') || '-1' FROM generate_series(1, 20000) AS n`), src.ID, conv)
	require.NoError(t, err)
	_, err = st.db.ExecContext(t.Context(), `ANALYZE messages`)
	require.NoError(t, err)
	keys := make([]string, 200)
	for i := range keys {
		keys[i] = fmt.Sprintf("mbox-%064x", i+1)
	}
	query, args := mboxKeysQuery(src.ID, keys)
	var raw string
	require.NoError(t, st.db.QueryRowContext(t.Context(), st.Rebind("EXPLAIN (FORMAT JSON) "+query), args...).Scan(&raw))
	var plans []map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &plans))
	require.Len(t, plans, 1)
	bounded := 0
	var visit func(map[string]any)
	visit = func(node map[string]any) {
		if relation, _ := node["Relation Name"].(string); relation == "messages" {
			assert.NotEqual(t, "Seq Scan", node["Node Type"])
		}
		if condition, _ := node["Index Cond"].(string); strings.Contains(condition, "source_message_id") {
			bounded++
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				childNode, ok := child.(map[string]any)
				require.True(t, ok)
				visit(childNode)
			}
		}
	}
	root, ok := plans[0]["Plan"].(map[string]any)
	require.True(t, ok)
	visit(root)
	assert.Equal(t, len(keys), bounded, "each key needs an indexed range")
}
