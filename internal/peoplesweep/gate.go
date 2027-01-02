package peoplesweep

import (
	"context"
	"errors"
	"time"
)

// ErrOperationGateBusy reports that the daemon operation gate could not be
// acquired before its wait limit or because the daemon is shutting down.
var ErrOperationGateBusy = errors.New("daemon operation gate is busy or draining")

// ErrPersonSweepSourceChanged reports that an archive source sent to a model
// provider changed before msgvault sent a repair request or saved the result.
var ErrPersonSweepSourceChanged = errors.New("person sweep source changed during provider call")

// SourceVerifier checks that archive evidence items sent to a model provider
// still match the live archive verbatim (content, version, authorship, and
// scope).
type SourceVerifier interface {
	VerifyPersonSweepSources(ctx context.Context, personID int64, items []EvidenceItem) (bool, error)
}

func (w *Worker) withOperationGate(ctx context.Context, write func() error) error {
	if w == nil || w.OperationGate == nil {
		return write()
	}
	release, ok := w.OperationGate(ctx)
	if !ok {
		if err := ctx.Err(); err != nil {
			return err
		}
		return ErrOperationGateBusy
	}
	defer release()
	return write()
}

func withOperationGateValue[T any](w *Worker, ctx context.Context, write func() (T, error)) (T, error) {
	var zero T
	if w == nil || w.OperationGate == nil {
		return write()
	}
	release, ok := w.OperationGate(ctx)
	if !ok {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		return zero, ErrOperationGateBusy
	}
	defer release()
	return write()
}

func (w *Worker) workStore() WorkStore {
	if w == nil || w.Store == nil || w.OperationGate == nil {
		return w.Store
	}
	return gatedWorkStore{worker: w, inner: w.Store}
}

func (w *Worker) sourceVerifier() SourceVerifier {
	if w == nil {
		return nil
	}
	if w.SourceVerifier != nil {
		return w.SourceVerifier
	}
	if v, ok := w.Sink.(SourceVerifier); ok {
		return v
	}
	if v, ok := w.Archive.(SourceVerifier); ok {
		return v
	}
	return nil
}

func (w *Worker) verifyPacketSources(ctx context.Context, personID int64, packet EvidencePacket) error {
	verifier := w.sourceVerifier()
	if verifier == nil {
		return nil
	}
	total := len(packet.Seeds) + len(packet.Context)
	if total == 0 {
		return nil
	}
	items := make([]EvidenceItem, 0, total)
	items = append(items, packet.Seeds...)
	items = append(items, packet.Context...)
	unchanged, err := verifier.VerifyPersonSweepSources(ctx, personID, items)
	if err != nil {
		return err
	}
	if !unchanged {
		return ErrPersonSweepSourceChanged
	}
	return nil
}

type gatedWorkStore struct {
	worker *Worker
	inner  WorkStore
}

func (g gatedWorkStore) EnsurePersonSweepWork(ctx context.Context, personID int64, forceAvailable bool) (bool, error) {
	return withOperationGateValue(g.worker, ctx, func() (bool, error) {
		return g.inner.EnsurePersonSweepWork(ctx, personID, forceAvailable)
	})
}

func (g gatedWorkStore) StartPersonSweepRun(ctx context.Context, input StartRun) (Run, error) {
	return withOperationGateValue(g.worker, ctx, func() (Run, error) {
		return g.inner.StartPersonSweepRun(ctx, input)
	})
}

func (g gatedWorkStore) FinishPersonSweepRun(ctx context.Context, runID string, status RunStatus, completedAt time.Time) error {
	return g.worker.withOperationGate(ctx, func() error {
		return g.inner.FinishPersonSweepRun(ctx, runID, status, completedAt)
	})
}

func (g gatedWorkStore) StartPersonSweepAttempt(ctx context.Context, input StartAttempt) error {
	return g.worker.withOperationGate(ctx, func() error {
		return g.inner.StartPersonSweepAttempt(ctx, input)
	})
}

func (g gatedWorkStore) RebindPersonSweepAttempt(ctx context.Context, lease Lease, attemptID string, cursors []GenerationCursor) error {
	return g.worker.withOperationGate(ctx, func() error {
		return g.inner.RebindPersonSweepAttempt(ctx, lease, attemptID, cursors)
	})
}

func (g gatedWorkStore) ReconcilePersonSweepWorkContext(ctx context.Context, request GapRequest) (GapResult, error) {
	return withOperationGateValue(g.worker, ctx, func() (GapResult, error) {
		return g.inner.ReconcilePersonSweepWorkContext(ctx, request)
	})
}

func (g gatedWorkStore) ClaimPersonSweep(ctx context.Context, request ClaimRequest) (*Lease, error) {
	return withOperationGateValue(g.worker, ctx, func() (*Lease, error) {
		return g.inner.ClaimPersonSweep(ctx, request)
	})
}

func (g gatedWorkStore) RenewPersonSweep(ctx context.Context, lease Lease, duration time.Duration) (*Lease, error) {
	return withOperationGateValue(g.worker, ctx, func() (*Lease, error) {
		return g.inner.RenewPersonSweep(ctx, lease, duration)
	})
}

func (g gatedWorkStore) EnsurePersonSweepCursors(ctx context.Context, keys []CursorKey) ([]Cursor, error) {
	return withOperationGateValue(g.worker, ctx, func() ([]Cursor, error) {
		return g.inner.EnsurePersonSweepCursors(ctx, keys)
	})
}

func (g gatedWorkStore) ReservePersonSweepBudget(ctx context.Context, input BudgetReservationRequest) (BudgetReservation, error) {
	return withOperationGateValue(g.worker, ctx, func() (BudgetReservation, error) {
		return g.inner.ReservePersonSweepBudget(ctx, input)
	})
}

func (g gatedWorkStore) ReleasePersonSweepBudget(ctx context.Context, reservation BudgetReservation) error {
	return g.worker.withOperationGate(ctx, func() error {
		return g.inner.ReleasePersonSweepBudget(ctx, reservation)
	})
}

func (g gatedWorkStore) MarkPersonSweepBudgetStarted(ctx context.Context, reservation BudgetReservation, lease Lease) error {
	return g.worker.withOperationGate(ctx, func() error {
		return g.inner.MarkPersonSweepBudgetStarted(ctx, reservation, lease)
	})
}

func (g gatedWorkStore) CompleteIdlePersonSweep(ctx context.Context, lease Lease, programFingerprint, catalogFingerprint string) error {
	return g.worker.withOperationGate(ctx, func() error {
		return g.inner.CompleteIdlePersonSweep(ctx, lease, programFingerprint, catalogFingerprint)
	})
}

func (g gatedWorkStore) FailPersonSweepWork(ctx context.Context, failure WorkFailure) error {
	return g.worker.withOperationGate(ctx, func() error {
		return g.inner.FailPersonSweepWork(ctx, failure)
	})
}

func (g gatedWorkStore) FinalizePersonSweepFailure(ctx context.Context, input FailureFinalization) error {
	return g.worker.withOperationGate(ctx, func() error {
		return g.inner.FinalizePersonSweepFailure(ctx, input)
	})
}

func (g gatedWorkStore) DeferPersonSweepAttempt(ctx context.Context, lease Lease, attemptID string, completedAt time.Time) error {
	return g.worker.withOperationGate(ctx, func() error {
		return g.inner.DeferPersonSweepAttempt(ctx, lease, attemptID, completedAt)
	})
}
