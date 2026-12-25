package store

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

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
