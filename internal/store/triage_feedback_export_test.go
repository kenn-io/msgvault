package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func (s *Store) RecordTriageFeedbackAt(ctx context.Context, in TriageFeedbackInput, at time.Time) (*TriageFeedback, error) {
	return s.recordTriageFeedback(ctx, in, func() time.Time { return at })
}

func TestTriageContactLookupPlan(t *testing.T) {
	st := openTestStore(t)
	cleanup := dbtest.ExplainQueryPlan(t, st.DB(), "SELECT "+personHasTriageExclusions+" FROM persons WHERE id=?", 1)
	assert.Contains(t, cleanup, "SEARCH f USING INDEX idx_triage_person_history", cleanup)
	for _, kind := range []ContactAddressKind{ContactAddressEmail, ContactAddressPhone} {
		query, args := st.triageContactOwnerQuery(kind, string(kind), "value")
		plan := dbtest.ExplainQueryPlan(t, st.DB(), st.Rebind(query), args...)
		assert.Contains(t, plan, "idx_person_contact_points_service_formatted", plan)
		assert.Contains(t, plan, "idx_observations_service_formatted", plan)
		assert.Contains(t, plan, "idx_person_match_scoring_contact_lookup", plan)
		assert.Contains(t, plan, "idx_person_contact_points_"+string(kind), plan)
	}
}
