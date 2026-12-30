package sweep_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store/sweep"
	"go.kenn.io/msgvault/internal/testutil/brieftest"
)

func TestPersonSweepPostgreSQLReclaimedFenceRejectsPriorWorker(t *testing.T) {
	f := brieftest.NewJournal(t, true, false)
	work := sweep.New(f.Store.Core())
	if !f.Store.IsPostgreSQL() {
		t.Skip("PostgreSQL-only reclaimed-fence concurrency regression")
	}
	f.InsertMessage(t, "postgres-reclaimed-fence", "email", f.AliceID,
		time.Date(2026, 8, 23, 11, 0, 0, 0, time.UTC))
	reconcilePersonSweepFixture(t, f, peoplesweep.SourceConversationText)
	first := brieftest.ClaimSweep(t, f.Store, "worker-a")
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE person_sweep_work SET lease_until = ? WHERE person_id = ?`),
		time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), first.PersonID)
	require.NoError(t, err)
	brieftest.ClaimSweep(t, f.Store, "worker-b")

	_, err = work.RenewPersonSweep(t.Context(), *first, time.Minute)
	require.ErrorIs(t, err, peoplesweep.ErrLeaseLost)
	err = work.FailPersonSweepWork(t.Context(), peoplesweep.WorkFailure{
		Lease: *first, AttemptID: "stale-attempt", Class: peoplesweep.FailureLeaseLost,
		RetryAt: time.Now().UTC(),
	})
	require.ErrorIs(t, err, peoplesweep.ErrLeaseLost)
}
