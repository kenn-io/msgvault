package export

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

// A source-filtered export must seek conversations by source instead of
// scanning every conversation in the archive.
func TestMessageExportConversationsQuerySeeksBySourceSQLite(t *testing.T) {
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)

	query, args := messageConversationsQuery(messageFilter{
		start: start, end: start.Add(time.Hour),
		sourceIDs: []int64{1}, messageTypes: []string{"wanted"},
	}, st.IsPostgreSQL())
	plan := dbtest.ExplainQueryPlan(t, st.DB(), query, args...)
	assert.Contains(plan, "SEARCH c USING")
	assert.NotContains(plan, "SCAN c")
}
