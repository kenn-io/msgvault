package store

import (
	"context"
)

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
