package enrichment

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
)

// ReservePersonEnrichmentBudgetForTest exercises the exact transaction-local
// reservation helper used by BeginAttempt without bypassing its counter logic.
func ReservePersonEnrichmentBudgetForTest(
	ctx context.Context, owner Database, start personenrichment.AttemptStart,
) error {
	s := New(owner)
	return owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		policy, err := loadPersonEnrichmentBudgetPolicyTx(ctx, tx, start.ProfileFingerprint)
		if err != nil {
			return err
		}
		return s.reservePersonEnrichmentBudgetTx(ctx, tx, policy, start, s.runtime.Now())
	})
}

func EnsurePersonEnrichmentBudgetCountersForTest(
	ctx context.Context, owner Database, start personenrichment.AttemptStart,
) error {
	s := New(owner)
	return owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		return ensurePersonEnrichmentBudgetCountersTx(
			ctx, tx, start, s.runtime.Now().Format("2006-01-02"),
		)
	})
}

func CompletePersonEnrichmentAttemptForTest(
	ctx context.Context,
	owner Database,
	token personenrichment.LeaseToken,
	completion ledger.AttemptCompletion,
) error {
	var costViolation bool
	err := owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		var err error
		costViolation, err = ledger.CompleteAttempt(ctx, tx, owner.EnrichmentRuntime().Now, token, completion)
		return err
	})
	if err != nil {
		return err
	}
	if costViolation {
		return ledger.ErrProviderCostBoundExceeded
	}
	return nil
}

func RollbackPersonEnrichmentAttemptCompletionForTest(
	ctx context.Context,
	owner Database,
	token personenrichment.LeaseToken,
	completion ledger.AttemptCompletion,
) error {
	errRollback := errors.New("rollback successful person enrichment completion")
	s := New(owner)
	err := owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if _, completeErr := ledger.CompleteAttempt(ctx, tx, s.runtime.Now, token, completion); completeErr != nil {
			return completeErr
		}
		return errRollback
	})
	if errors.Is(err, errRollback) {
		return nil
	}
	return err
}

// SetPersonEnrichmentBudgetBarrierForTest coordinates real concurrent budget
// reservations after counter creation and before their fixed-order locks.
func SetPersonEnrichmentBudgetBarrierForTest(owner Database, barrier func()) {
	owner.EnrichmentRuntime().Hooks.Budget = barrier
}

// SetPersonEnrichmentRunBarrierForTest coordinates run-lock interleavings.
func SetPersonEnrichmentRunBarrierForTest(owner Database, barrier func(phase string)) {
	owner.EnrichmentRuntime().Hooks.Run = barrier
}

// SetPersonEnrichmentTxBarrierForTest coordinates person/work/attempt lock order.
func SetPersonEnrichmentTxBarrierForTest(owner Database, barrier func(phase string)) {
	owner.EnrichmentRuntime().Hooks.Tx = barrier
}
