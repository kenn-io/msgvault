package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSavedContactCandidatePlan(t *testing.T) {
	s := openTestStore(t)
	plan := explainPlan(t, s, s.savedContactCandidates())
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
