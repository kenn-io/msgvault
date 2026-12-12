package peoplesweep

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// leaseClockStore keeps one person's work row under the production lease
// rules, timed by the synctest clock: a claim takes the row only once it is
// due and its lease has expired, and renewal or failure needs the current
// owner and fence and an unexpired lease.
type leaseClockStore struct {
	*workerFailureStore

	mu          sync.Mutex
	personID    int64
	owner       string
	fence       int64
	leaseUntil  time.Time
	availableAt time.Time
	claimCalls  int
	claimedBy   []string
	failures    []WorkFailure
	// renewFailures is how many of the next renewals fail with renewErr
	// before reaching the row, as a database timeout does.
	renewFailures int
	renewErr      error
}

func (s *leaseClockStore) ClaimPersonSweep(_ context.Context, request ClaimRequest) (*Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claimCalls++
	now := time.Now()
	if slices.Contains(request.ExcludePersonIDs, s.personID) ||
		now.Before(s.leaseUntil) || now.Before(s.availableAt) {
		return nil, nil //nolint:nilnil // A nil lease is the production Store contract for no available work.
	}
	s.fence++
	s.owner = request.WorkerID
	s.leaseUntil = now.Add(request.LeaseDuration)
	s.claimedBy = append(s.claimedBy, request.WorkerID)
	return &Lease{PersonID: s.personID, WorkerID: s.owner, Fence: s.fence,
		ExpiresAt: s.leaseUntil}, nil
}

func (s *leaseClockStore) current(lease Lease) bool {
	return lease.PersonID == s.personID && lease.WorkerID == s.owner &&
		lease.Fence == s.fence && time.Now().Before(s.leaseUntil)
}

func (s *leaseClockStore) RenewPersonSweep(_ context.Context, lease Lease, duration time.Duration) (*Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.renewFailures > 0 {
		s.renewFailures--
		return nil, s.renewErr
	}
	if !s.current(lease) {
		return nil, ErrLeaseLost
	}
	s.leaseUntil = time.Now().Add(duration)
	lease.ExpiresAt = s.leaseUntil
	return &lease, nil
}

func (s *leaseClockStore) FailPersonSweepWork(_ context.Context, failure WorkFailure) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.current(failure.Lease) {
		return ErrLeaseLost
	}
	s.availableAt = failure.RetryAt
	s.owner, s.leaseUntil = "", time.Time{}
	s.failures = append(s.failures, failure)
	return nil
}

// expireLease models a renewal that could not land before the lease ran out.
func (s *leaseClockStore) expireLease() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.leaseUntil = time.Now()
}

// slowAssemblySource stalls the first window load, the way a large archive's
// provenance query can outlast a whole lease.
type slowAssemblySource struct {
	*workerProductionSource

	started chan<- struct{}
	stall   time.Duration
	// interrupted records that cancellation, not the stall's end, stopped
	// the load.
	interrupted atomic.Bool
}

func (s *slowAssemblySource) LoadPersonSweepWindow(ctx context.Context, request WindowRequest) (PersonWindow, error) {
	if stall := s.stall; stall > 0 {
		s.stall = 0
		s.started <- struct{}{}
		select {
		case <-ctx.Done():
			s.interrupted.Store(true)
			return PersonWindow{}, ctx.Err()
		case <-time.After(stall):
		}
	}
	return s.workerProductionSource.LoadPersonSweepWindow(ctx, request)
}

func leaseTestWorker(t *testing.T, lease time.Duration, stall time.Duration) (
	Worker, *leaseClockStore, *slowAssemblySource, <-chan struct{},
) {
	t.Helper()
	config, catalog := workerTestConfig(t)
	config.LeaseDuration = lease
	now := time.Now()
	store := &leaseClockStore{personID: 7, workerFailureStore: &workerFailureStore{
		cursor: Cursor{ReconciliationComplete: true, LastBackstopAt: &now}}}
	started := make(chan struct{}, 1)
	source := &slowAssemblySource{started: started, stall: stall,
		workerProductionSource: &workerProductionSource{windows: map[GenerationCursorMode]PersonWindow{
			GenerationCursorOptimistic: {Changes: []ArchiveChange{{Sequence: 1,
				PersonID: 7, SourceLane: SourceConversationText}}, NextSequence: 1},
		}}}
	ids := 0
	worker := Worker{Config: config, Store: store, Source: source,
		Context: NewContextRetriever(source), Sink: &workerProductionSink{},
		Runner: &workerProductionRunner{}, Catalog: workerFailureCatalog{catalog: catalog},
		Clock: time.Now, NewID: func() string {
			ids++
			return fmt.Sprintf("lease-fixture-%d", ids)
		}, WorkerID: "worker-fixture"}
	return worker, store, source, started
}

type leaseRunOutcome struct {
	result RunResult
	err    error
}

func startLeaseTestRun(t *testing.T, worker Worker) <-chan leaseRunOutcome {
	t.Helper()
	done := make(chan leaseRunOutcome, 1)
	go func() {
		result, err := worker.Run(t.Context(), RunRequest{Kind: RunScheduled,
			Mode: RunIncremental, Brief: BriefModeAuto})
		done <- leaseRunOutcome{result: result, err: err}
	}()
	return done
}

func TestPersonSweepWorkerHoldsLeaseThroughSlowAssembly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const lease = 15 * time.Minute
		worker, store, _, started := leaseTestWorker(t, lease, 3*lease)
		done := startLeaseTestRun(t, worker)
		<-started
		synctest.Sleep(2 * lease)
		competing, err := store.ClaimPersonSweep(t.Context(), ClaimRequest{
			WorkerID: "worker-other", LeaseDuration: lease, AvailableAt: time.Now()})
		require.NoError(t, err)
		assert.Nil(t, competing, "a person still being assembled must not be claimable")

		got := <-done
		require.NoError(t, got.err)
		assert.Equal(t, 1, got.result.PeopleSucceeded)
		assert.Equal(t, []string{"worker-fixture"}, store.claimedBy)

		// Renewal ends with the person's work, so a worker that stops
		// heartbeating gives the person up once its lease runs out.
		synctest.Sleep(lease)
		taken, err := store.ClaimPersonSweep(t.Context(), ClaimRequest{
			WorkerID: "worker-other", LeaseDuration: lease, AvailableAt: time.Now()})
		require.NoError(t, err)
		require.NotNil(t, taken)
		assert.Equal(t, "worker-other", taken.WorkerID)
	})
}

func TestPersonSweepWorkerKeepsWorkingThroughFailedRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const lease = 15 * time.Minute
		worker, store, source, started := leaseTestWorker(t, lease, 3*lease)
		// A renewal that waits behind the worker's own save, which locks the
		// work row, ends in a statement timeout while the lease is still held.
		store.renewFailures = 1
		store.renewErr = errors.New("canceling statement due to statement timeout")
		done := startLeaseTestRun(t, worker)
		<-started
		synctest.Sleep(2 * lease)
		competing, err := store.ClaimPersonSweep(t.Context(), ClaimRequest{
			WorkerID: "worker-other", LeaseDuration: lease, AvailableAt: time.Now()})
		require.NoError(t, err)
		assert.Nil(t, competing, "a later renewal must keep the lease")

		got := <-done
		require.NoError(t, got.err)
		assert.Equal(t, 1, got.result.PeopleSucceeded)
		assert.False(t, source.interrupted.Load(), "one failed renewal must not stop the work")
	})
}

func TestPersonSweepWorkerEndsRunWhenLeaseIsLost(t *testing.T) {
	const lease = 15 * time.Minute
	tests := []struct {
		name        string
		expireLease bool
		prepare     func(*leaseClockStore)
		// workingAt is a time after claim when the work must still be
		// running because the store has not yet reported the loss.
		workingAt time.Duration
	}{
		{
			name:        "store reports the lease lost",
			expireLease: true,
			prepare:     func(*leaseClockStore) {},
		},
		{
			// Renewals time out at a third, two thirds, and the whole of the
			// lease. Only the fourth, at four thirds, reaches the store and
			// learns that the lease expired.
			name: "renewals fail until the lease expires",
			prepare: func(store *leaseClockStore) {
				store.renewFailures = 3
				store.renewErr = errors.New("canceling statement due to statement timeout")
			},
			workingAt: lease + lease/6,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				worker, store, source, started := leaseTestWorker(t, lease, 10*lease)
				test.prepare(store)
				done := startLeaseTestRun(t, worker)
				<-started
				if test.expireLease {
					store.expireLease()
				}
				if test.workingAt > 0 {
					synctest.Sleep(test.workingAt)
					assert.False(t, source.interrupted.Load(),
						"failed renewals alone must not stop the work")
				}

				got := <-done
				require.ErrorIs(t, got.err, ErrLeaseLost)
				assert.True(t, source.interrupted.Load(), "losing the lease must stop assembly")
				assert.Equal(t, 1, got.result.PeopleAttempted)
				assert.Zero(t, got.result.PeopleSucceeded)
				assert.Equal(t, 1, store.claimCalls,
					"a run that lost a lease must stop claiming people")
				assert.Empty(t, store.failures, "an expired lease cannot record a retry")
			})
		})
	}
}
