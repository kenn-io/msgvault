//go:build cgo

package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func TestSavedContactEmailLookupUsesIndexes(t *testing.T) {
	dbtest.SkipIfPostgres(t, "SQLite query plan")
	st := openTestStore(t)
	statement, args := st.savedContactObservations(ContactAddressEmail, "dana@example.test", nil)
	plan := dbtest.ExplainQueryPlan(t, st.db.DB, statement, args...)
	assert.Contains(t, plan, "idx_participants_email_lower")
	assert.Contains(t, plan, "SEARCH i USING INDEX idx_participant_identifiers_value_lower")
	assert.Regexp(t, `SEARCH o USING .*\(address_kind=\? AND normalized_value=\?\)`, plan)
}
