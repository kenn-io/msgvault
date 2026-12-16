package store

import (
	"context"
	"time"
)

func (s *Store) RecordTriageFeedbackAt(ctx context.Context, in TriageFeedbackInput, at time.Time) (*TriageFeedback, error) {
	return s.recordTriageFeedback(ctx, in, func() time.Time { return at })
}
