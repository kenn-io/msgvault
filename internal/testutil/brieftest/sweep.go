package brieftest

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sweep"
	"go.kenn.io/msgvault/internal/testutil"
)

func NewJournal(t *testing.T, trackAlice, trackBob bool) Chat {
	t.Helper()
	st := testutil.NewTestStore(t)
	chat := NewChat(t, st)
	if trackAlice {
		_, err := st.SetPersonTrackingContext(t.Context(), chat.AlicePersonID, true)
		require.NoError(t, err)
	}
	if trackBob {
		_, err := st.SetPersonTrackingContext(t.Context(), chat.BobPersonID, true)
		require.NoError(t, err)
	}
	return chat
}

type SweepBudget struct {
	Work      *sweep.Store
	Store     *store.Store
	PersonID  int64
	RunID     string
	AttemptID string
}

func NewSweepBudget(t *testing.T, suffix string) SweepBudget {
	t.Helper()
	journal := NewJournal(t, true, false)
	work := sweep.New(journal.Store.Core())
	runID := "run-" + suffix
	attemptID := "attempt-" + suffix
	_, err := work.StartPersonSweepRun(t.Context(), peoplesweep.StartRun{
		ID: runID, Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
		ProgramFingerprint: "program-fingerprint", CatalogFingerprint: "catalog-fingerprint",
		ProviderFingerprint: "provider-fingerprint", StartedAt: SweepBudgetNow(),
	})
	require.NoError(t, err)
	require.NoError(t, work.StartPersonSweepAttempt(t.Context(), SweepStartAttempt(t,
		attemptID, runID, journal.AlicePersonID, 1)))
	lease := SweepAttemptLease(SweepBudget{PersonID: journal.AlicePersonID})
	result, err := journal.Store.DB().ExecContext(t.Context(), journal.Store.Rebind(`
		UPDATE person_sweep_work SET lease_owner = ?, lease_until = ?, lease_fence = ?
		WHERE person_id = ?`), lease.WorkerID, lease.ExpiresAt, lease.Fence, lease.PersonID)
	require.NoError(t, err)
	changed, err := result.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), changed, "tracked person must have a person_sweep_work row")
	return SweepBudget{Work: work, Store: journal.Store, PersonID: journal.AlicePersonID,
		RunID: runID, AttemptID: attemptID}
}

func SweepBudgetNow() time.Time {
	return time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
}

func SweepStartAttempt(t *testing.T, id, runID string, personID, fence int64) peoplesweep.StartAttempt {
	t.Helper()
	envelope := []peoplesweep.GenerationCursor{{
		Key: peoplesweep.CursorKey{PersonID: personID, SourceLane: peoplesweep.SourceConversationText,
			ProgramFingerprint: "program-fingerprint", CatalogFingerprint: "catalog-fingerprint"},
		Mode: peoplesweep.GenerationCursorOptimistic, CursorFrom: 10, CursorThrough: 20,
	}}
	encoded, err := json.Marshal(envelope)
	require.NoError(t, err)
	digest := sha256.Sum256(encoded)
	return peoplesweep.StartAttempt{ID: id, RunID: runID, PersonID: personID,
		LeaseFence: fence, Mode: peoplesweep.RunIncremental, CursorEnvelope: envelope,
		EnvelopeHash: hex.EncodeToString(digest[:]), StartedAt: SweepBudgetNow()}
}

func SweepAttemptLease(f SweepBudget) peoplesweep.Lease {
	return peoplesweep.Lease{PersonID: f.PersonID, WorkerID: "test-worker", Fence: 1,
		ExpiresAt: time.Now().UTC().Add(time.Hour)}
}

func ClaimSweep(t *testing.T, st *store.Store, worker string) *peoplesweep.Lease {
	t.Helper()
	lease, err := sweep.New(st.Core()).ClaimPersonSweep(t.Context(), peoplesweep.ClaimRequest{
		WorkerID: worker, LeaseDuration: time.Minute,
	})
	require.NoError(t, err)
	require.NotNil(t, lease)
	return lease
}

func ConversationCursorKey(personID int64) peoplesweep.CursorKey {
	return peoplesweep.CursorKey{
		PersonID: personID, SourceLane: peoplesweep.SourceConversationText,
		ProgramFingerprint: "program-v1",
		CatalogFingerprint: "catalog-v1",
	}
}

func LoadSweepCursor(
	t *testing.T, st *store.Store, key peoplesweep.CursorKey,
) peoplesweep.Cursor {
	t.Helper()
	var (
		cursor       peoplesweep.Cursor
		lastBackstop sql.NullTime
	)
	cursor.Key = key
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT optimistic_sequence,
		       reconcile_upper_key, reconcile_after_key,
		       reconciliation_complete, last_backstop_at
		FROM person_sweep_cursors
		WHERE person_id = ? AND source_lane = ? AND program_fingerprint = ?
		  AND catalog_fingerprint = ?`), key.PersonID, key.SourceLane,
		key.ProgramFingerprint, key.CatalogFingerprint).Scan(
		&cursor.OptimisticSequence, &cursor.ReconcileUpperKey,
		&cursor.ReconcileAfterKey, &cursor.ReconciliationComplete,
		&lastBackstop)
	require.NoError(t, err)
	if lastBackstop.Valid {
		value := lastBackstop.Time.UTC()
		cursor.LastBackstopAt = &value
	}
	return cursor
}

func LatestSweepSequence(t *testing.T, st *store.Store) int64 {
	t.Helper()
	sequence, err := st.LatestPersonSweepChangeSequence(t.Context())
	require.NoError(t, err)
	return sequence
}
