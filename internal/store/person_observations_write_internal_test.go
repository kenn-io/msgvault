package store

import (
	"context"
	"go.kenn.io/msgvault/internal/personobs"
)

func (s *Store) DeletePersonObservationForTest(ctx context.Context, id int64) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error { return s.deletePersonObservationTx(ctx, tx, id) })
}
func (s *Store) DecideObservationSuppressionForTest(ctx context.Context, personID int64, key string, c SuppressionCandidate) (SuppressionVerdict, error) {
	var verdict SuppressionVerdict
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockPersonMutationTx(ctx, tx, personID); err != nil {
			return err
		}
		var err error
		verdict, err = s.DecideSuppressionTx(ctx, tx, personID, key, c)
		return err
	})
	return verdict, err
}

func (s *Store) RejectObservationForTest(ctx context.Context, id int64) error {
	row, err := s.GetPersonObservation(ctx, id)
	if err != nil {
		return err
	}
	_, err = s.DecidePersonObservation(ctx, personobs.Decision{ObservationID: id, Action: personobs.DecisionActionReject, Actor: "owner", ExpectedUpdatedAt: row.UpdatedAt})
	return err
}
