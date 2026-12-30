package sweep_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store/sweep"
	"go.kenn.io/msgvault/internal/testutil/brieftest"
)

const (
	testSweepProgramFingerprint = "program-v1"
	testSweepCatalogFingerprint = "catalog-v1"
)

func reconcilePersonSweepFixture(
	t *testing.T, f brieftest.Chat, lanes ...peoplesweep.SourceClass,
) peoplesweep.GapResult {
	t.Helper()
	result, err := sweep.New(f.Store.Core()).ReconcilePersonSweepWorkContext(t.Context(), peoplesweep.GapRequest{
		ProgramFingerprint: testSweepProgramFingerprint,
		CatalogFingerprint: testSweepCatalogFingerprint,
		SourceLanes:        lanes,
		Limit:              100,
		Now:                time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC),
		BackstopInterval:   24 * time.Hour,
	})
	require.NoError(t, err)
	return result
}

func TestPersonSweepExpiredLeaseReclaimsWithNewFence(t *testing.T) {
	f := brieftest.NewJournal(t, true, false)
	f.InsertMessage(t, "expired-lease", "email", f.AliceID,
		time.Date(2026, 8, 23, 11, 0, 0, 0, time.UTC))
	reconcilePersonSweepFixture(t, f, peoplesweep.SourceConversationText)

	first := brieftest.ClaimSweep(t, f.Store, "worker-a")
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE person_sweep_work SET lease_until = ? WHERE person_id = ?`),
		time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), first.PersonID)
	require.NoError(t, err)

	second := brieftest.ClaimSweep(t, f.Store, "worker-b")
	assert.Equal(t, first.PersonID, second.PersonID)
	assert.Equal(t, first.Fence+1, second.Fence)
}

func TestEnsurePersonSweepCursorsCompletesAndRepairsEmptyLane(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	f := brieftest.NewJournal(t, true, false)
	work := sweep.New(f.Store.Core())
	key := peoplesweep.CursorKey{PersonID: f.AlicePersonID,
		SourceLane:         peoplesweep.SourceAttachmentOCR,
		ProgramFingerprint: testSweepProgramFingerprint,
		CatalogFingerprint: testSweepCatalogFingerprint,
	}
	cursors, err := work.EnsurePersonSweepCursors(t.Context(), []peoplesweep.CursorKey{key})
	must.NoError(err)
	must.Len(cursors, 1)
	checks.True(cursors[0].ReconciliationComplete)

	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE person_sweep_cursors SET reconciliation_complete = FALSE
		WHERE person_id = ? AND source_lane = ? AND program_fingerprint = ?
		  AND catalog_fingerprint = ?`), key.PersonID, key.SourceLane,
		key.ProgramFingerprint, key.CatalogFingerprint)
	must.NoError(err)
	cursors, err = work.EnsurePersonSweepCursors(t.Context(), []peoplesweep.CursorKey{key})
	must.NoError(err)
	must.Len(cursors, 1)
	checks.True(cursors[0].ReconciliationComplete)
}

func TestPersonSweepExpiredLeaseReclaimFinalizesAbandonedAccounting(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	f := brieftest.NewJournal(t, true, false)
	work := sweep.New(f.Store.Core())
	f.InsertMessage(t, "expired-accounting", "email", f.AliceID,
		time.Date(2026, 8, 23, 11, 0, 0, 0, time.UTC))
	reconcilePersonSweepFixture(t, f, peoplesweep.SourceConversationText)
	first := brieftest.ClaimSweep(t, f.Store, "worker-a")
	fixture := brieftest.SweepBudget{Store: f.Store, Work: work, PersonID: first.PersonID,
		RunID: "run-abandoned", AttemptID: "attempt-abandoned"}
	_, err := work.StartPersonSweepRun(t.Context(), peoplesweep.StartRun{
		ID: fixture.RunID, Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
		ProgramFingerprint: "program-fingerprint", CatalogFingerprint: "catalog-fingerprint",
		ProviderFingerprint: "provider-fingerprint", StartedAt: brieftest.SweepBudgetNow(),
	})
	must.NoError(err)
	must.NoError(work.StartPersonSweepAttempt(t.Context(),
		brieftest.SweepStartAttempt(t, fixture.AttemptID, fixture.RunID, fixture.PersonID, first.Fence)))
	primaryRequest := sweepReservation(fixture, 0, 100, "provider-fingerprint", generousSweepBudget())
	reservation, err := work.ReservePersonSweepBudget(t.Context(), primaryRequest)
	must.NoError(err)
	must.NoError(work.MarkPersonSweepBudgetStarted(t.Context(), reservation, *first))
	repairRequest := primaryRequest
	repairRequest.CallOrdinal = 1
	repairRequest.Purpose = peoplesweep.ProviderCallPurposeRepair
	repairRequest.InputHash = strings.Repeat("a", 64)
	repairReservation, err := work.ReservePersonSweepBudget(t.Context(), repairRequest)
	must.NoError(err)
	must.NoError(work.MarkPersonSweepBudgetStarted(t.Context(), repairReservation, *first))
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE person_sweep_work SET lease_until = ? WHERE person_id = ?`),
		time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), first.PersonID)
	must.NoError(err)

	second := brieftest.ClaimSweep(t, f.Store, "worker-b")
	checks.Equal(first.Fence+1, second.Fence)
	var attemptStatus, failureClass, runStatus string
	must.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT status, failure_class FROM person_sweep_attempts WHERE id = ?`),
		fixture.AttemptID).Scan(&attemptStatus, &failureClass))
	var failedCalls int
	must.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT COUNT(*) FROM person_sweep_batches WHERE attempt_id = ? AND status = 'failed'`),
		fixture.AttemptID).Scan(&failedCalls))
	must.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT status FROM person_sweep_runs WHERE id = ?`), fixture.RunID).Scan(&runStatus))
	checks.Equal("failed", attemptStatus)
	checks.Equal(string(peoplesweep.FailureLeaseLost), failureClass)
	checks.Equal(2, failedCalls)
	checks.Equal("failed", runStatus)
	var reservedRequests, actualRequests int64
	must.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT reserved_requests, actual_requests FROM person_sweep_daily_usage WHERE utc_day = ?`),
		testSweepUTCDate).Scan(&reservedRequests, &actualRequests))
	checks.Zero(reservedRequests)
	checks.Equal(int64(2), actualRequests,
		"every call marked started remains conservatively charged after worker loss")
}

func TestPersonSweepReclaimedFailureReplayValidatesExactDurableShape(t *testing.T) {
	require := require.New(t)
	f := brieftest.NewJournal(t, true, false)
	work := sweep.New(f.Store.Core())
	f.InsertMessage(t, "reclaimed-replay-shape", "email", f.AliceID,
		time.Date(2026, 8, 23, 11, 0, 0, 0, time.UTC))
	reconcilePersonSweepFixture(t, f, peoplesweep.SourceConversationText)
	first := brieftest.ClaimSweep(t, f.Store, "worker-replay-old")
	budgetFixture := brieftest.SweepBudget{Store: f.Store, Work: work, PersonID: first.PersonID,
		RunID: "run-reclaimed-replay", AttemptID: "attempt-reclaimed-replay"}
	_, err := work.StartPersonSweepRun(t.Context(), peoplesweep.StartRun{
		ID: budgetFixture.RunID, Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
		ProgramFingerprint: "program-fingerprint", CatalogFingerprint: "catalog-fingerprint",
		ProviderFingerprint: "provider-fingerprint", StartedAt: brieftest.SweepBudgetNow(),
	})
	require.NoError(err)
	require.NoError(work.StartPersonSweepAttempt(t.Context(), brieftest.SweepStartAttempt(t,
		budgetFixture.AttemptID, budgetFixture.RunID, budgetFixture.PersonID, first.Fence)))
	primaryRequest := sweepReservation(budgetFixture, 0, 100,
		"provider-fingerprint", generousSweepBudget())
	primary, err := work.ReservePersonSweepBudget(t.Context(), primaryRequest)
	require.NoError(err)
	require.NoError(work.MarkPersonSweepBudgetStarted(t.Context(), primary, *first))
	repairRequest := primaryRequest
	repairRequest.CallOrdinal = 1
	repairRequest.Purpose = peoplesweep.ProviderCallPurposeRepair
	repairRequest.InputHash = strings.Repeat("e", 64)
	repair, err := work.ReservePersonSweepBudget(t.Context(), repairRequest)
	require.NoError(err)
	require.NoError(work.MarkPersonSweepBudgetStarted(t.Context(), repair, *first))
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE person_sweep_work SET lease_until = ? WHERE person_id = ?`),
		time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), first.PersonID)
	require.NoError(err)
	_ = brieftest.ClaimSweep(t, f.Store, "worker-replay-new")

	base := peoplesweep.FailureFinalization{Lease: *first, AttemptID: budgetFixture.AttemptID,
		Class: peoplesweep.FailureLeaseLost, RetryAt: brieftest.SweepBudgetNow().Add(time.Hour),
		Reservations: []peoplesweep.BudgetReservation{primary, repair},
		FinalizedAt:  brieftest.SweepBudgetNow().Add(time.Minute)}
	require.NoError(work.FinalizePersonSweepFailure(t.Context(), base),
		"an exact stale lease-lost replay is a safe no-op")

	tests := []struct {
		name   string
		mutate func(*peoplesweep.FailureFinalization)
	}{
		{name: "empty reservations", mutate: func(input *peoplesweep.FailureFinalization) {
			input.Reservations = nil
		}},
		{name: "different terminal class", mutate: func(input *peoplesweep.FailureFinalization) {
			input.Class = peoplesweep.FailureProviderHTTP
		}},
		{name: "missing durable repair", mutate: func(input *peoplesweep.FailureFinalization) {
			input.Reservations = input.Reservations[:1]
		}},
		{name: "completed metadata for reclaimed failure", mutate: func(input *peoplesweep.FailureFinalization) {
			input.Completed = []peoplesweep.CompletedUsage{{BatchOrdinal: 0, CallOrdinal: 0,
				Purpose: peoplesweep.ProviderCallPurposePrimary, ProviderRequestID: "request-stale",
				UsageKnown: true, Usage: peoplesweep.TokenUsage{InputTokens: 1, OutputTokens: 1}}}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := base
			input.Reservations = append([]peoplesweep.BudgetReservation(nil), base.Reservations...)
			test.mutate(&input)
			require.Error(work.FinalizePersonSweepFailure(t.Context(), input))
		})
	}
}

func TestPersonSweepReclaimRejectsMalformedDurableCallCoordinates(t *testing.T) {
	tests := []struct {
		name       string
		addInvalid func(*testing.T, brieftest.SweepBudget, peoplesweep.BudgetReservationRequest,
			peoplesweep.Lease)
	}{
		{name: "repair without primary", addInvalid: func(
			t *testing.T, fixture brieftest.SweepBudget, primary peoplesweep.BudgetReservationRequest,
			lease peoplesweep.Lease,
		) {
			t.Helper()
			repair := primary
			repair.CallOrdinal = 1
			repair.Purpose = peoplesweep.ProviderCallPurposeRepair
			repair.InputHash = strings.Repeat("f", 64)
			reservation, err := fixture.Work.ReservePersonSweepBudget(t.Context(), repair)
			require.NoError(t, err)
			require.NoError(t, fixture.Work.MarkPersonSweepBudgetStarted(t.Context(), reservation, lease))
		}},
		{name: "primary ordinal gap", addInvalid: func(
			t *testing.T, fixture brieftest.SweepBudget, _ peoplesweep.BudgetReservationRequest,
			lease peoplesweep.Lease,
		) {
			t.Helper()
			request := sweepReservation(fixture, 1, 100,
				"provider-fingerprint", generousSweepBudget())
			reservation, err := fixture.Work.ReservePersonSweepBudget(t.Context(), request)
			require.NoError(t, err)
			require.NoError(t, fixture.Work.MarkPersonSweepBudgetStarted(t.Context(), reservation, lease))
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := brieftest.NewJournal(t, true, false)
			work := sweep.New(f.Store.Core())
			f.InsertMessage(t, "malformed-reclaim", "email", f.AliceID,
				time.Date(2026, 8, 23, 11, 0, 0, 0, time.UTC))
			reconcilePersonSweepFixture(t, f, peoplesweep.SourceConversationText)
			first := brieftest.ClaimSweep(t, f.Store, "worker-malformed-old")
			fixture := brieftest.SweepBudget{Store: f.Store, Work: work, PersonID: first.PersonID,
				RunID: "run-malformed", AttemptID: "attempt-malformed"}
			_, err := work.StartPersonSweepRun(t.Context(), peoplesweep.StartRun{
				ID: fixture.RunID, Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
				ProgramFingerprint: "program-fingerprint", CatalogFingerprint: "catalog-fingerprint",
				ProviderFingerprint: "provider-fingerprint", StartedAt: brieftest.SweepBudgetNow(),
			})
			require.NoError(err)
			require.NoError(work.StartPersonSweepAttempt(t.Context(), brieftest.SweepStartAttempt(t,
				fixture.AttemptID, fixture.RunID, fixture.PersonID, first.Fence)))
			primaryRequest := sweepReservation(fixture, 0, 100,
				"provider-fingerprint", generousSweepBudget())
			primary, err := work.ReservePersonSweepBudget(t.Context(), primaryRequest)
			require.NoError(err)
			require.NoError(work.MarkPersonSweepBudgetStarted(t.Context(), primary, *first))
			test.addInvalid(t, fixture, primaryRequest, *first)
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
				DELETE FROM person_sweep_batches
				WHERE attempt_id = ? AND batch_ordinal = 0 AND call_ordinal = 0`), fixture.AttemptID)
			require.NoError(err)
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
				`UPDATE person_sweep_work SET lease_until = ? WHERE person_id = ?`),
				time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), first.PersonID)
			require.NoError(err)

			lease, err := work.ClaimPersonSweep(t.Context(), peoplesweep.ClaimRequest{
				WorkerID: "worker-malformed-new", LeaseDuration: time.Minute,
			})
			require.ErrorContains(err, "gap or missing primary")
			assert.Nil(lease)
			var attemptStatus, batchStatus, leaseOwner string
			require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
				`SELECT status FROM person_sweep_attempts WHERE id = ?`),
				fixture.AttemptID).Scan(&attemptStatus))
			require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
				`SELECT status FROM person_sweep_batches WHERE attempt_id = ?`),
				fixture.AttemptID).Scan(&batchStatus))
			require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
				`SELECT lease_owner FROM person_sweep_work WHERE person_id = ?`),
				first.PersonID).Scan(&leaseOwner))
			assert.Equal("running", attemptStatus)
			assert.Equal("running", batchStatus)
			assert.Equal(first.WorkerID, leaseOwner)
		})
	}
}

func TestPersonSweepConcurrentClaimHasOneWinner(t *testing.T) {
	f := brieftest.NewJournal(t, true, false)
	work := sweep.New(f.Store.Core())
	f.InsertMessage(t, "concurrent-claim", "email", f.AliceID,
		time.Date(2026, 8, 23, 11, 0, 0, 0, time.UTC))
	reconcilePersonSweepFixture(t, f, peoplesweep.SourceConversationText)

	start := make(chan struct{})
	results := make(chan *peoplesweep.Lease, 2)
	errs := make(chan error, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for _, worker := range []string{"worker-a", "worker-b"} {
		go func(worker string) {
			ready.Done()
			<-start
			lease, err := work.ClaimPersonSweep(t.Context(), peoplesweep.ClaimRequest{
				WorkerID: worker, LeaseDuration: time.Minute,
			})
			results <- lease
			errs <- err
		}(worker)
	}
	ready.Wait()
	close(start)

	var winners []*peoplesweep.Lease
	for range 2 {
		require.NoError(t, <-errs)
		if lease := <-results; lease != nil {
			winners = append(winners, lease)
		}
	}
	require.Len(t, winners, 1)
	assert.Equal(t, f.AlicePersonID, winners[0].PersonID)
}

func TestPersonSweepLeaseRenewalRequiresExactFence(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := brieftest.NewJournal(t, true, false)
	work := sweep.New(f.Store.Core())
	f.InsertMessage(t, "renew-lease", "email", f.AliceID,
		time.Date(2026, 8, 23, 11, 0, 0, 0, time.UTC))
	reconcilePersonSweepFixture(t, f, peoplesweep.SourceConversationText)
	lease := brieftest.ClaimSweep(t, f.Store, "worker-a")

	renewed, err := work.RenewPersonSweep(t.Context(), *lease, 2*time.Minute)
	requirements.NoError(err)
	requirements.NotNil(renewed)
	checks.Equal(lease.Fence, renewed.Fence)
	checks.Greater(renewed.ExpiresAt, lease.ExpiresAt)

	stale := *renewed
	stale.Fence--
	_, err = work.RenewPersonSweep(t.Context(), stale, time.Minute)
	requirements.ErrorIs(err, peoplesweep.ErrLeaseLost)
}

func TestPersonSweepRetryAvailabilityUsesDatabaseTime(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := brieftest.NewJournal(t, true, false)
	work := sweep.New(f.Store.Core())
	f.InsertMessage(t, "retry-database-time", "email", f.AliceID,
		time.Date(2026, 8, 23, 11, 0, 0, 0, time.UTC))
	reconcilePersonSweepFixture(t, f, peoplesweep.SourceConversationText)
	lease := brieftest.ClaimSweep(t, f.Store, "worker-a")
	retryAt := time.Now().UTC().Add(time.Hour)
	requirements.NoError(work.FailPersonSweepWork(t.Context(), peoplesweep.WorkFailure{
		Lease: *lease, AttemptID: "attempt-1", Class: peoplesweep.FailureTimeout,
		RetryAt: retryAt,
	}))

	notYet, err := work.ClaimPersonSweep(t.Context(), peoplesweep.ClaimRequest{
		WorkerID: "worker-b", LeaseDuration: time.Minute,
		AvailableAt: retryAt.Add(time.Hour),
	})
	requirements.NoError(err)
	checks.Nil(notYet, "caller time must not make a database-future retry available")

	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE person_sweep_work SET available_at = CURRENT_TIMESTAMP WHERE person_id = ?`),
		f.AlicePersonID)
	requirements.NoError(err)
	checks.NotNil(brieftest.ClaimSweep(t, f.Store, "worker-b"))
}

func TestPersonSweepForcedBackstopMakesFutureRetryClaimable(t *testing.T) {
	requirements := require.New(t)
	f := brieftest.NewJournal(t, true, false)
	work := sweep.New(f.Store.Core())
	now := time.Now().UTC()
	key := peoplesweep.CursorKey{PersonID: f.AlicePersonID,
		SourceLane:         peoplesweep.SourceConversationText,
		ProgramFingerprint: "program-force-backstop",
		CatalogFingerprint: "catalog-force-backstop"}
	_, err := work.EnsurePersonSweepCursors(t.Context(), []peoplesweep.CursorKey{key})
	requirements.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE person_sweep_cursors SET last_backstop_at = ?
		WHERE person_id = ? AND source_lane = ? AND program_fingerprint = ?
		  AND catalog_fingerprint = ?`), now, f.AlicePersonID, key.SourceLane,
		key.ProgramFingerprint, key.CatalogFingerprint)
	requirements.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE person_sweep_work SET available_at = ?, lease_owner = '', lease_until = NULL
		WHERE person_id = ?`), now.Add(time.Hour), f.AlicePersonID)
	requirements.NoError(err)

	_, err = work.ReconcilePersonSweepWorkContext(t.Context(), peoplesweep.GapRequest{
		ProgramFingerprint: key.ProgramFingerprint, CatalogFingerprint: key.CatalogFingerprint,
		SourceLanes: []peoplesweep.SourceClass{key.SourceLane}, Limit: 10, Now: now,
		BackstopInterval: 24 * time.Hour, ForceBackstop: true,
	})
	requirements.NoError(err)
	lease, err := work.ClaimPersonSweep(t.Context(), peoplesweep.ClaimRequest{
		WorkerID: "forced-backstop-worker", LeaseDuration: time.Minute})
	requirements.NoError(err)
	requirements.NotNil(lease)
	assert.Equal(t, f.AlicePersonID, lease.PersonID)
}

func TestPersonSweepForcedBackstopForOnePersonLeavesOthersAlone(t *testing.T) {
	requirements, checks := require.New(t), assert.New(t)
	f := brieftest.NewJournal(t, true, true)
	work := sweep.New(f.Store.Core())
	result, err := work.ReconcilePersonSweepWorkContext(t.Context(), peoplesweep.GapRequest{
		ProgramFingerprint: testSweepProgramFingerprint, CatalogFingerprint: testSweepCatalogFingerprint,
		SourceLanes: []peoplesweep.SourceClass{peoplesweep.SourceConversationText},
		PersonID:    f.BobPersonID, Limit: 10, Now: time.Now().UTC(),
		BackstopInterval: 24 * time.Hour, ForceBackstop: true,
	})
	requirements.NoError(err)
	checks.Equal([]int64{f.BobPersonID}, result.PersonIDs)
	checks.Equal(1, result.WorkCreated)
	var others int
	requirements.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		"SELECT COUNT(*) FROM person_sweep_cursors WHERE person_id <> ?"), f.BobPersonID).Scan(&others))
	checks.Zero(others)
}

func TestPersonSweepWorkCoalescesDirtyHighWater(t *testing.T) {
	checks := assert.New(t)
	f := brieftest.NewJournal(t, true, false)
	for i := range 3 {
		f.InsertMessage(t, fmt.Sprintf("coalesce-%d", i), "email", f.AliceID,
			time.Date(2026, 8, 23, 11, i, 0, 0, time.UTC))
	}
	want := brieftest.LatestSweepSequence(t, f.Store)
	result := reconcilePersonSweepFixture(t, f, peoplesweep.SourceConversationText)

	var (
		rows int
		got  int64
	)
	err := f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT COUNT(*), MAX(dirty_through_sequence)
		FROM person_sweep_work WHERE person_id = ?`), f.AlicePersonID).Scan(&rows, &got)
	require.NoError(t, err)
	checks.Equal(1, rows)
	checks.Equal(want, got)
	checks.Equal(1, result.WorkCreated)
}

func TestPersonSweepCursorCASRejectsStaleSequence(t *testing.T) {
	requirements := require.New(t)
	f := brieftest.NewJournal(t, true, false)
	work := sweep.New(f.Store.Core())
	f.InsertMessage(t, "cursor-cas", "email", f.AliceID,
		time.Date(2026, 8, 23, 11, 0, 0, 0, time.UTC))
	key := brieftest.ConversationCursorKey(f.AlicePersonID)
	cursors, err := work.EnsurePersonSweepCursors(t.Context(), []peoplesweep.CursorKey{key})
	requirements.NoError(err)
	requirements.Len(cursors, 1)
	reconcilePersonSweepFixture(t, f, peoplesweep.SourceConversationText)
	lease := brieftest.ClaimSweep(t, f.Store, "worker-a")

	err = work.AdvancePersonSweepReconciliation(t.Context(), *lease, peoplesweep.GenerationCursor{
		Key: key, Mode: peoplesweep.GenerationCursorOptimistic,
		CursorFrom:    cursors[0].OptimisticSequence + 1,
		CursorThrough: cursors[0].OptimisticSequence + 10,
	})
	requirements.NoError(err)
	assert.Equal(t, cursors[0], brieftest.LoadSweepCursor(t, f.Store, key))
}

func TestPersonSweepCursorSeparatesSourceAndFingerprints(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := brieftest.NewJournal(t, true, false)
	work := sweep.New(f.Store.Core())
	f.InsertMessage(t, "cursor-lanes", "email", f.AliceID,
		time.Date(2026, 8, 23, 11, 0, 0, 0, time.UTC))
	base := brieftest.ConversationCursorKey(f.AlicePersonID)
	meeting := base
	meeting.SourceLane = peoplesweep.SourceMeetingText
	program := base
	program.ProgramFingerprint = "program-v2"
	catalog := base
	catalog.CatalogFingerprint = "catalog-v2"

	cursors, err := work.EnsurePersonSweepCursors(t.Context(), []peoplesweep.CursorKey{
		base, meeting, program, catalog,
	})
	requirements.NoError(err)
	requirements.Len(cursors, 4)
	reconcilePersonSweepFixture(t, f, peoplesweep.SourceConversationText)
	lease := brieftest.ClaimSweep(t, f.Store, "worker-a")

	err = work.AdvancePersonSweepReconciliation(t.Context(), *lease, peoplesweep.GenerationCursor{
		Key: base, Mode: peoplesweep.GenerationCursorOptimistic,
		CursorFrom:    cursors[0].OptimisticSequence,
		CursorThrough: cursors[0].OptimisticSequence + 1,
	})
	requirements.NoError(err)
	checks.Equal(cursors[0].OptimisticSequence+1,
		brieftest.LoadSweepCursor(t, f.Store, base).OptimisticSequence)
	checks.Equal(cursors[1], brieftest.LoadSweepCursor(t, f.Store, meeting))
	checks.Equal(cursors[2], brieftest.LoadSweepCursor(t, f.Store, program))
	checks.Equal(cursors[3], brieftest.LoadSweepCursor(t, f.Store, catalog))
}

func TestPersonSweepReconciliationStopsAtCapturedUpperKey(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := brieftest.NewJournal(t, true, false)
	work := sweep.New(f.Store.Core())
	firstMessage := f.InsertMessage(t, "captured-upper", "email", f.AliceID,
		time.Date(2026, 8, 23, 11, 0, 0, 0, time.UTC))
	key := brieftest.ConversationCursorKey(f.AlicePersonID)
	cursors, err := work.EnsurePersonSweepCursors(t.Context(), []peoplesweep.CursorKey{key})
	requirements.NoError(err)
	requirements.Len(cursors, 1)
	captured := cursors[0]
	checks.Equal(fmt.Sprintf("%020d", firstMessage), captured.ReconcileUpperKey)

	secondMessage := f.InsertMessage(t, "above-upper", "email", f.AliceID,
		time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC))
	liveSequence := brieftest.LatestSweepSequence(t, f.Store)
	reconcilePersonSweepFixture(t, f, peoplesweep.SourceConversationText)
	lease := brieftest.ClaimSweep(t, f.Store, "worker-a")
	requirements.NoError(work.AdvancePersonSweepReconciliation(
		t.Context(), *lease, peoplesweep.GenerationCursor{
			Key: key, Mode: peoplesweep.GenerationCursorReconciliation,
			ReconcileFromKey: "", ReconcileToKey: captured.ReconcileUpperKey,
		}))

	got := brieftest.LoadSweepCursor(t, f.Store, key)
	checks.Equal(captured.ReconcileUpperKey, got.ReconcileUpperKey)
	checks.Equal(captured.ReconcileUpperKey, got.ReconcileAfterKey)
	checks.True(got.ReconciliationComplete)
	checks.Equal(captured.OptimisticSequence, got.OptimisticSequence)
	checks.Greater(fmt.Sprintf("%020d", secondMessage), got.ReconcileUpperKey)
	var dirtyThrough int64
	err = f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT dirty_through_sequence FROM person_sweep_work WHERE person_id = ?`),
		f.AlicePersonID).Scan(&dirtyThrough)
	requirements.NoError(err)
	checks.Equal(liveSequence, dirtyThrough)
	checks.Greater(dirtyThrough, got.OptimisticSequence)
}

func TestPersonSweepCursorMutationRequiresLeasePerson(t *testing.T) {
	requirements := require.New(t)
	f := brieftest.NewJournal(t, true, true)
	work := sweep.New(f.Store.Core())
	f.InsertMessage(t, "lease-person-alice", "email", f.AliceID,
		time.Date(2026, 8, 23, 11, 0, 0, 0, time.UTC))
	f.InsertMessage(t, "lease-person-bob", "email", f.BobID,
		time.Date(2026, 8, 23, 11, 1, 0, 0, time.UTC))
	aliceKey := brieftest.ConversationCursorKey(f.AlicePersonID)
	bobKey := brieftest.ConversationCursorKey(f.BobPersonID)
	cursors, err := work.EnsurePersonSweepCursors(
		t.Context(), []peoplesweep.CursorKey{aliceKey, bobKey})
	requirements.NoError(err)
	requirements.Len(cursors, 2)
	reconcilePersonSweepFixture(t, f, peoplesweep.SourceConversationText)
	aliceLease := brieftest.ClaimSweep(t, f.Store, "shared-worker")
	bobLease := brieftest.ClaimSweep(t, f.Store, "shared-worker")
	requirements.Equal(f.AlicePersonID, aliceLease.PersonID)
	requirements.Equal(f.BobPersonID, bobLease.PersonID)
	requirements.Equal(aliceLease.Fence, bobLease.Fence,
		"the regression requires equal fence numbers on separate work rows")

	err = work.AdvancePersonSweepReconciliation(t.Context(), *aliceLease,
		peoplesweep.GenerationCursor{
			Key: bobKey, Mode: peoplesweep.GenerationCursorOptimistic,
			CursorFrom:    cursors[1].OptimisticSequence,
			CursorThrough: cursors[1].OptimisticSequence + 1,
		})
	requirements.ErrorIs(err, peoplesweep.ErrLeaseLost)
	assert.Equal(t, cursors[1], brieftest.LoadSweepCursor(t, f.Store, bobKey))
}

func personSweepBriefClaim(personID int64) peoplesweep.ClaimRequest {
	return peoplesweep.ClaimRequest{WorkerID: "brief-worker", LeaseDuration: time.Minute,
		AvailableAt: time.Now().UTC(), PersonID: personID}
}

func TestEnsurePersonSweepWorkPublishesClaimableWorkForATrackedPerson(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := brieftest.NewJournal(t, true, false)
	work := sweep.New(f.Store.Core())
	f.InsertMessage(t, "brief-work-1", "chat", f.AliceID,
		time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC))
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`DELETE FROM person_sweep_work WHERE person_id = ?`), f.AlicePersonID)
	requirements.NoError(err)

	published, err := work.EnsurePersonSweepWork(t.Context(), f.AlicePersonID, true)
	requirements.NoError(err)
	checks.True(published)

	lease, err := work.ClaimPersonSweep(t.Context(), personSweepBriefClaim(f.AlicePersonID))
	requirements.NoError(err)
	requirements.NotNil(lease, "the published work must be claimable now")
	checks.Equal(f.AlicePersonID, lease.PersonID)

	var dirtyThrough int64
	requirements.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT dirty_through_sequence FROM person_sweep_work WHERE person_id = ?`),
		f.AlicePersonID).Scan(&dirtyThrough))
	checks.Positive(dirtyThrough, "the published row carries the person's journal high water")

	published, err = work.EnsurePersonSweepWork(t.Context(), f.BobPersonID, true)
	requirements.NoError(err)
	checks.False(published, "an untracked person never gets sweep work")

	_, err = work.EnsurePersonSweepWork(t.Context(), 0, true)
	requirements.Error(err)
}

func TestAutomaticBriefWorkPreservesRetryBackoff(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := brieftest.NewJournal(t, true, false)
	work := sweep.New(f.Store.Core())
	lease, err := work.ClaimPersonSweep(t.Context(), personSweepBriefClaim(f.AlicePersonID))
	require.NoError(err)
	require.NotNil(lease)
	require.NoError(work.FailPersonSweepWork(t.Context(), peoplesweep.WorkFailure{
		Lease: *lease, Class: peoplesweep.FailureProviderHTTP, RetryAt: time.Now().Add(time.Hour),
	}))
	_, err = work.EnsurePersonSweepWork(t.Context(), f.AlicePersonID, false)
	require.NoError(err)
	deferred, err := work.ClaimPersonSweep(t.Context(), personSweepBriefClaim(f.AlicePersonID))
	require.NoError(err)
	assert.Nil(deferred, "automatic brief work preserves the provider retry time")
	_, err = work.EnsurePersonSweepWork(t.Context(), f.AlicePersonID, true)
	require.NoError(err)
	forced, err := work.ClaimPersonSweep(t.Context(), personSweepBriefClaim(f.AlicePersonID))
	require.NoError(err)
	assert.NotNil(forced, "an explicit generation request still runs immediately")
}
