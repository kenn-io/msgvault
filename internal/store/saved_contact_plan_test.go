package store

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSavedContactCandidatePlan(t *testing.T) {
	s := openTestStore(t)
	rows, err := s.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+s.savedContactCandidates())
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	plan := strings.Join(details, "\n")
	for _, index := range []string{
		"idx_participants_email_lower", "idx_participants_phone",
		"idx_participant_identifiers_value_lower", "idx_person_match_scoring_contact_lookup",
	} {
		assert.Contains(t, plan, index)
	}
	for _, scanned := range []string{"SCAN p\n", "SCAN i\n", "SCAN p USING", "SCAN i USING"} {
		assert.NotContains(t, plan+"\n", scanned)
	}
}
