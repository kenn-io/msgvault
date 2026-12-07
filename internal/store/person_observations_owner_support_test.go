package store_test

import (
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personobs"
	"testing"
)

func TestObservationClearConfirmationRechecksWithdrawnSupport(t *testing.T) {
	for _, action := range []personobs.DecisionAction{personobs.DecisionActionClear, personobs.DecisionActionUnsure} {
		t.Run(string(action), func(t *testing.T) {
			f, in, generation := observationBatchFixture(t, "I run")
			id := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
			observationDecide(t, f.store, id, personobs.DecisionActionConfirm)
			_, err := f.store.ApplyPersonFactGenerationContext(t.Context(), observationStatusInput(t, f.store, in.PersonID, id, false, 1), nil)
			require.NoError(t, err)
			assert.Equal(t, personobs.SupportFlagLapsed, observationGet(t, f.store, id).SupportFlag)
			current := observationDecide(t, f.store, id, action)
			assert.Equal(t, personobs.StatusUnsupported, current.Status)
		})
	}
}
