package store

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store/sqliteplanner"
)

func TestRecipientSupportQueryLooksUpMessagesByID(t *testing.T) {
	s := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "recipients.db"))
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	// The same lookups must survive SQLite collecting statistics on an empty archive.
	checkPlan := func(stage string) {
		t.Helper()
		for _, column := range []string{"r.display_name", "LOWER(r.email_address)"} {
			plan := explainPlan(t, s, recipientSupportQuery(column), 1, "shared")
			assert.Contains(t, plan, "SEARCH r USING INDEX idx_message_recipients_participant (participant_id=?)", "%s: %s", stage, column)
			assert.Contains(t, plan, "SEARCH m USING INTEGER PRIMARY KEY (rowid=?)", "%s: %s", stage, column)
		}
	}
	checkPlan("before optimization")
	require.NoError(t, s.optimizeSQLiteWithin(t.Context(), sqliteplanner.FullTimeout, true))
	checkPlan("after optimization")
}
