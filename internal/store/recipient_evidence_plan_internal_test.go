package store

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecipientSupportQueryLooksUpMessagesByID(t *testing.T) {
	s := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "recipients.db"))
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	checkPlan := func(t *testing.T) {
		for _, column := range []string{"r.display_name", "LOWER(r.email_address)"} {
			plan := explainPlan(t, s, recipientSupportQuery(column), 1, "shared")
			assert.Contains(t, plan, "SEARCH r USING INDEX idx_message_recipients_participant (participant_id=?)", column)
			assert.Contains(t, plan, "SEARCH m USING INTEGER PRIMARY KEY (rowid=?)", column)
		}
	}
	t.Run("as opened", checkPlan)
	require.NoError(t, s.optimizeSQLiteWithin(t.Context(), dailyOptimizeTimeout, true))
	t.Run("optimized while empty", checkPlan)
}
