package store

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoopEvidenceLookupWithStaleStatistics(t *testing.T) {
	st := openTestStore(t)
	st.db.SetMaxOpenConns(1)
	_, err := st.db.ExecContext(t.Context(), `ANALYZE;
		DELETE FROM sqlite_stat1 WHERE tbl = 'loop_message_evidence';
		INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES('loop_message_evidence', NULL, '1');
		ANALYZE sqlite_schema`)
	require.NoError(t, err)

	for name, q := range map[string]LoopQuery{
		"all":       {EvidenceVersion: 1},
		"person":    {PersonID: 1, EvidenceVersion: 1},
		"unchecked": {UncheckedEmailOnly: true, EvidenceVersion: 1},
	} {
		t.Run(name, func(t *testing.T) {
			query, args := st.loopConversationQuery(q)
			plan := explainPlan(t, st, query, args...)
			assert.Equal(t, 1, strings.Count(plan, "SEARCH e USING INTEGER PRIMARY KEY"), plan)
			assert.NotContains(t, plan, "SCAN e")
		})
	}
}

func TestLoopLookupPlans(t *testing.T) {
	st := openTestStore(t)
	query, args := st.loopConversationQuery(LoopQuery{PersonID: 1, EvidenceVersion: 1})
	plan := explainPlan(t, st, query, args...)
	assert.NotContains(t, plan, "idx_messages_sender")
	assert.Regexp(t, `SEARCH pm [^\n]*\(conversation_id=\?`, plan)

	plan = explainPlan(t, st, fmt.Sprintf(loopMessageDetailsSQL, "?"), 1)
	assert.Regexp(t, `SEARCH mr [^\n]*\(message_id=\?`, plan)
	assert.NotContains(t, plan, "idx_message_recipients_participant")
}
