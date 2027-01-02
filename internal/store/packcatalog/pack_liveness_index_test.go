//go:build cgo

package packcatalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func TestAttachmentPackLivenessQueriesUseExpressionIndexes(t *testing.T) {
	assert := assert.New(t)
	db := dbtest.NewTestDB(t, "../schema.sql").DB

	hash := strings.Repeat("a", 64)
	tests := map[string]struct {
		plan        string
		indexPrefix string
	}{
		"resolve": {
			plan:        dbtest.ExplainQueryPlan(t, db, resolveAttachmentBlobSQL, hash, hash, hash),
			indexPrefix: "SEARCH a USING COVERING INDEX ",
		},
		"prune": {
			plan:        dbtest.ExplainQueryPlan(t, db, pruneUnreferencedPackIndexSQL),
			indexPrefix: "SCAN attachments USING INDEX ",
		},
		"usage": {
			plan:        dbtest.ExplainQueryPlan(t, db, listPackUsageSQL),
			indexPrefix: "SCAN attachments USING INDEX ",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Logf("query plan:\n%s", tc.plan)
			assert.Contains(tc.plan, tc.indexPrefix+"idx_attachments_content_hash_lower",
				"content liveness must use its expression index:\n%s", tc.plan)
			assert.Contains(tc.plan, tc.indexPrefix+"idx_attachments_thumbnail_hash_lower",
				"thumbnail liveness must use its expression index:\n%s", tc.plan)
			assert.NotContains(tc.plan, "CORRELATED", "liveness must not rescan attachments per mapping:\n%s", tc.plan)
		})
	}
}
