package peoplesweep

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personfacts"
)

// recordingGate is a real mutual-exclusion gate that tracks active ownership
// so tests can verify both that provider calls run outside the gate and that
// local store writes run inside it.
type recordingGate struct {
	sem          chan struct{}
	held         atomic.Bool
	acquisitions atomic.Int32
	refuse       atomic.Bool
}

func newRecordingGate() *recordingGate {
	return &recordingGate{sem: make(chan struct{}, 1)}
}

func (g *recordingGate) acquire(ctx context.Context) (func(), bool) {
	if g.refuse.Load() {
		return nil, false
	}
	select {
	case g.sem <- struct{}{}:
		g.held.Store(true)
		g.acquisitions.Add(1)
		var once sync.Once
		return func() {
			once.Do(func() {
				g.held.Store(false)
				<-g.sem
			})
		}, true
	case <-ctx.Done():
		return nil, false
	}
}

func (g *recordingGate) tryAcquireImmediate() bool {
	select {
	case g.sem <- struct{}{}:
		<-g.sem
		return true
	default:
		return false
	}
}

type gateAssertingWorkStore struct {
	WorkStore

	gate     *recordingGate
	ungated  atomic.Int32
	writeOps atomic.Int32
}

func (s *gateAssertingWorkStore) checkGate() {
	s.writeOps.Add(1)
	if !s.gate.held.Load() {
		s.ungated.Add(1)
	}
}

func (s *gateAssertingWorkStore) EnsurePersonSweepWork(ctx context.Context, personID int64, forceAvailable bool) (bool, error) {
	s.checkGate()
	return s.WorkStore.EnsurePersonSweepWork(ctx, personID, forceAvailable)
}

func (s *gateAssertingWorkStore) StartPersonSweepRun(ctx context.Context, input StartRun) (Run, error) {
	s.checkGate()
	return s.WorkStore.StartPersonSweepRun(ctx, input)
}

func (s *gateAssertingWorkStore) FinishPersonSweepRun(ctx context.Context, runID string, status RunStatus, completedAt time.Time) error {
	s.checkGate()
	return s.WorkStore.FinishPersonSweepRun(ctx, runID, status, completedAt)
}

func (s *gateAssertingWorkStore) StartPersonSweepAttempt(ctx context.Context, input StartAttempt) error {
	s.checkGate()
	return s.WorkStore.StartPersonSweepAttempt(ctx, input)
}

func (s *gateAssertingWorkStore) RebindPersonSweepAttempt(ctx context.Context, lease Lease, attemptID string, cursors []GenerationCursor) error {
	s.checkGate()
	return s.WorkStore.RebindPersonSweepAttempt(ctx, lease, attemptID, cursors)
}

func (s *gateAssertingWorkStore) ReconcilePersonSweepWorkContext(ctx context.Context, request GapRequest) (GapResult, error) {
	s.checkGate()
	return s.WorkStore.ReconcilePersonSweepWorkContext(ctx, request)
}

func (s *gateAssertingWorkStore) ClaimPersonSweep(ctx context.Context, request ClaimRequest) (*Lease, error) {
	s.checkGate()
	return s.WorkStore.ClaimPersonSweep(ctx, request)
}

func (s *gateAssertingWorkStore) RenewPersonSweep(ctx context.Context, lease Lease, duration time.Duration) (*Lease, error) {
	s.checkGate()
	return s.WorkStore.RenewPersonSweep(ctx, lease, duration)
}

func (s *gateAssertingWorkStore) EnsurePersonSweepCursors(ctx context.Context, keys []CursorKey) ([]Cursor, error) {
	s.checkGate()
	return s.WorkStore.EnsurePersonSweepCursors(ctx, keys)
}

func (s *gateAssertingWorkStore) ReservePersonSweepBudget(ctx context.Context, input BudgetReservationRequest) (BudgetReservation, error) {
	s.checkGate()
	return s.WorkStore.ReservePersonSweepBudget(ctx, input)
}

func (s *gateAssertingWorkStore) ReleasePersonSweepBudget(ctx context.Context, reservation BudgetReservation) error {
	s.checkGate()
	return s.WorkStore.ReleasePersonSweepBudget(ctx, reservation)
}

func (s *gateAssertingWorkStore) MarkPersonSweepBudgetStarted(ctx context.Context, reservation BudgetReservation, lease Lease) error {
	s.checkGate()
	return s.WorkStore.MarkPersonSweepBudgetStarted(ctx, reservation, lease)
}

func (s *gateAssertingWorkStore) CompleteIdlePersonSweep(ctx context.Context, lease Lease, programFingerprint, catalogFingerprint string) error {
	s.checkGate()
	return s.WorkStore.CompleteIdlePersonSweep(ctx, lease, programFingerprint, catalogFingerprint)
}

func (s *gateAssertingWorkStore) FailPersonSweepWork(ctx context.Context, failure WorkFailure) error {
	s.checkGate()
	return s.WorkStore.FailPersonSweepWork(ctx, failure)
}

func (s *gateAssertingWorkStore) FinalizePersonSweepFailure(ctx context.Context, input FailureFinalization) error {
	s.checkGate()
	return s.WorkStore.FinalizePersonSweepFailure(ctx, input)
}

func (s *gateAssertingWorkStore) DeferPersonSweepAttempt(ctx context.Context, lease Lease, attemptID string, completedAt time.Time) error {
	s.checkGate()
	return s.WorkStore.DeferPersonSweepAttempt(ctx, lease, attemptID, completedAt)
}

type gateAssertingSink struct {
	ClaimSink

	gate    *recordingGate
	ungated atomic.Int32
}

func (s *gateAssertingSink) RecheckPersonSweepEvidence(ctx context.Context, lease Lease, generation personfacts.GenerationInput) (ApplyMutationMetadata, error) {
	if !s.gate.held.Load() {
		s.ungated.Add(1)
	}
	return s.ClaimSink.RecheckPersonSweepEvidence(ctx, lease, generation)
}

func (s *gateAssertingSink) ApplyPersonSweep(ctx context.Context, request ApplyRequest) (ApplyResult, error) {
	if !s.gate.held.Load() {
		s.ungated.Add(1)
	}
	return s.ClaimSink.ApplyPersonSweep(ctx, request)
}

func (s *gateAssertingSink) ApplyPersonSweepStatusOnly(ctx context.Context, request StatusOnlyApplyRequest) (Lease, error) {
	if !s.gate.held.Load() {
		s.ungated.Add(1)
	}
	return s.ClaimSink.ApplyPersonSweepStatusOnly(ctx, request)
}

type gateHookDriver struct {
	responses []DriverResponse
	onCall    func(callIndex int)
	calls     atomic.Int32
}

func (d *gateHookDriver) Prepare(profile ProviderProfile, request StructuredRequest) (PreparedStructuredRequest, error) {
	wire, err := json.Marshal(request)
	if err != nil {
		return PreparedStructuredRequest{}, err
	}
	return NewPreparedStructuredRequest(request, wire)
}

func (d *gateHookDriver) GeneratePrepared(
	_ context.Context, _ ProviderProfile, _ Credential, _ PreparedStructuredRequest,
) (DriverResponse, error) {
	index := int(d.calls.Add(1)) - 1
	if d.onCall != nil {
		d.onCall(index)
	}
	if index >= len(d.responses) {
		return DriverResponse{}, errors.New("unexpected provider call")
	}
	return d.responses[index], nil
}

type mutableSourceVerifier struct {
	mu      sync.Mutex
	changed map[int64]bool
	calls   atomic.Int32
}

func (v *mutableSourceVerifier) markChanged(messageID int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.changed == nil {
		v.changed = make(map[int64]bool)
	}
	v.changed[messageID] = true
}

func (v *mutableSourceVerifier) VerifyPersonSweepSources(_ context.Context, _ int64, items []EvidenceItem) (bool, error) {
	v.calls.Add(1)
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, item := range items {
		if v.changed[item.Ref.MessageID] {
			return false, nil
		}
	}
	return true, nil
}

type gateCommitmentStore struct {
	gate     *recordingGate
	ungated  atomic.Int32
	saved    []CommitmentRead
	settled  int
	reserved int
}

func (*gateCommitmentStore) HasActivePersonCommitmentConsent(context.Context, string) (bool, error) {
	return true, nil
}

func (*gateCommitmentStore) PersonTracked(context.Context, int64) (bool, error) {
	return true, nil
}

func (*gateCommitmentStore) UnreadCommitments(context.Context, time.Time) (map[int64][]int64, error) {
	return map[int64][]int64{7: {501}}, nil
}

func (*gateCommitmentStore) CommitmentSources(_ context.Context, _ CommitmentQuery) ([]CommitmentSource, []int64, error) {
	return []CommitmentSource{{
		MessageID:  501,
		BodySHA256: "hash-501",
		FromOwner:  true,
		SentAt:     time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC),
		Body:       "I will send the contract tomorrow.",
		Authored:   "I will send the contract tomorrow.",
	}}, nil, nil
}

func (s *gateCommitmentStore) SaveCommitmentReads(_ context.Context, reads []CommitmentRead) error {
	if !s.gate.held.Load() {
		s.ungated.Add(1)
	}
	s.saved = append(s.saved, reads...)
	return nil
}

func (s *gateCommitmentStore) ReserveCommitmentBudget(_ context.Context, _ CommitmentReservation) error {
	if !s.gate.held.Load() {
		s.ungated.Add(1)
	}
	s.reserved++
	return nil
}

func (s *gateCommitmentStore) SettleCommitmentRunBudget(_ context.Context, _ CommitmentReservation, _ Usage) error {
	if !s.gate.held.Load() {
		s.ungated.Add(1)
	}
	s.settled++
	return nil
}

type gateTestAuthority struct {
	workerRepairAuthority
}

func (gateTestAuthority) HasActivePersonCommitmentConsent(context.Context, string) (bool, error) {
	return true, nil
}

type gateTestHarness struct {
	worker      Worker
	rawStore    *workerFailureStore
	gatedStore  *gateAssertingWorkStore
	rawSink     *workerProductionSink
	gatedSink   *gateAssertingSink
	driver      *gateHookDriver
	commitStore *gateCommitmentStore
}

func newGateTestWorker(
	t *testing.T,
	responses []DriverResponse,
	onCall func(int),
	verifier SourceVerifier,
	gate *recordingGate,
	withCommitments bool,
) gateTestHarness {
	t.Helper()
	config, catalog := workerTestConfig(t)
	mutateTestProvider(&config, func(provider *ProviderConfig) { provider.AllowSensitive = true })
	config.Budgets.MaxRequestsPerPerson = 4
	config.Budgets.MaxRequestsPerRun = 4
	config.Budgets.MaxRequestsPerDay = 4
	config.Budgets.MaxInputTokensPerPerson = 4_000_000
	config.Budgets.MaxInputTokensPerRun = 4_000_000
	config.Budgets.MaxInputTokensPerDay = 4_000_000
	config.Budgets.MaxOutputTokensPerPerson = 4 * extractionMaxOutputTokens
	config.Budgets.MaxOutputTokensPerRun = 4 * extractionMaxOutputTokens
	config.Budgets.MaxOutputTokensPerDay = 4 * extractionMaxOutputTokens
	if withCommitments {
		config.Commitments.Enabled = true
	}

	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	rawStore := &workerFailureStore{cursor: Cursor{ReconciliationComplete: true, LastBackstopAt: &now}}
	lease := Lease{PersonID: 7, WorkerID: "worker-fixture", Fence: 1, ExpiresAt: now.Add(time.Hour)}
	rawStore.lease = &lease
	seed := packetTestEvidence(71, SourceConversationText, "changed seed")
	source := &workerProductionSource{windows: map[GenerationCursorMode]PersonWindow{
		GenerationCursorOptimistic: {Seeds: []EvidenceItem{seed}, Changes: []ArchiveChange{{
			Sequence: 1, PersonID: 7, SourceLane: SourceConversationText}}, NextSequence: 1},
	}}
	driver := &gateHookDriver{responses: responses, onCall: onCall}
	rawSink := &workerProductionSink{}
	archive := &briefFakeArchive{items: briefWorkerArchiveItems()}

	var workStore WorkStore = rawStore
	var gatedStore *gateAssertingWorkStore
	var claimSink ClaimSink = rawSink
	var gatedSink *gateAssertingSink
	var gateFn func(context.Context) (func(), bool)
	var commitStore *gateCommitmentStore
	if gate != nil {
		gatedStore = &gateAssertingWorkStore{WorkStore: rawStore, gate: gate}
		gatedSink = &gateAssertingSink{ClaimSink: rawSink, gate: gate}
		workStore = gatedStore
		claimSink = gatedSink
		gateFn = gate.acquire
	}
	if withCommitments {
		commitStore = &gateCommitmentStore{gate: gate}
	}

	worker := Worker{
		Config:  config,
		Store:   workStore,
		Source:  source,
		Context: NewContextRetriever(source),
		Sink:    claimSink,
		Runner: newWorkerRepairRunnerWithDependencies(t, config, driver, gateTestAuthority{},
			NewCredentialResolver(nil, func(string) (string, bool) { return "test-key", true })),
		Brief:          &briefFakeStore{enrolled: true},
		Archive:        archive,
		Catalog:        workerFailureCatalog{catalog: catalog},
		OperationGate:  gateFn,
		SourceVerifier: verifier,
		Clock:          func() time.Time { return now },
		NewID:          func() string { return "attempt-gate" },
		WorkerID:       "worker-fixture",
	}
	if commitStore != nil {
		worker.Commitments = commitStore
	}
	return gateTestHarness{
		worker:      worker,
		rawStore:    rawStore,
		gatedStore:  gatedStore,
		rawSink:     rawSink,
		gatedSink:   gatedSink,
		driver:      driver,
		commitStore: commitStore,
	}
}

func TestWorkerReleasesOperationGateDuringProviderCalls(t *testing.T) {
	checks, required := assert.New(t), require.New(t)
	gate := newRecordingGate()
	items := briefWorkerArchiveItems()
	inProvider := make(chan int, 3)
	releaseProvider := make(chan struct{})
	gateHeldDuringCall := make([]bool, 3)
	concurrentAcquired := make([]bool, 3)

	h := newGateTestWorker(
		t,
		[]DriverResponse{
			briefDriverResponse(json.RawMessage(`{"claims":[]}`), "req-extract"),
			briefDriverResponse(briefWorkerCandidate(items), "req-brief"),
			briefDriverResponse(json.RawMessage(`{"promises":[]}`), "req-commit"),
		},
		func(callIndex int) {
			gateHeldDuringCall[callIndex] = gate.held.Load()
			inProvider <- callIndex
			<-releaseProvider
		},
		&mutableSourceVerifier{},
		gate,
		true,
	)

	done := make(chan error, 1)
	go func() {
		_, err := h.worker.Run(t.Context(), RunRequest{Kind: RunScheduled, Mode: RunIncremental, Limit: 1})
		done <- err
	}()

	for expected := range 3 {
		select {
		case got := <-inProvider:
			required.Equal(expected, got)
			// Another save must be able to take the operation gate immediately while
			// the worker waits for the model provider.
			concurrentAcquired[expected] = gate.tryAcquireImmediate()
			releaseProvider <- struct{}{}
		case err := <-done:
			t.Fatalf("worker exited after %d provider calls (wanted 3): %v", expected, err)
		}
	}
	required.NoError(<-done)

	checks.Equal(int32(3), h.driver.calls.Load())
	checks.Equal([]bool{false, false, false}, gateHeldDuringCall, "operation gate must not be held during provider calls")
	checks.Equal([]bool{true, true, true}, concurrentAcquired, "other saves must acquire the gate while waiting on the provider")
	checks.Positive(h.gatedStore.writeOps.Load())
	checks.Zero(h.gatedStore.ungated.Load(), "every work store write must hold the operation gate")
	checks.Zero(h.gatedSink.ungated.Load(), "every sink write must hold the operation gate")
	checks.Zero(h.commitStore.ungated.Load(), "every commitment write must hold the operation gate")
	required.Len(h.rawSink.requests, 1)
	checks.NotNil(h.rawSink.requests[0].Brief)
	checks.Equal(1, h.commitStore.reserved)
	checks.Equal(1, h.commitStore.settled)
	checks.Len(h.commitStore.saved, 1)
}

func TestWorkerFailsCleanlyWhenOperationGateRefuses(t *testing.T) {
	gate := newRecordingGate()
	gate.refuse.Store(true)
	h := newGateTestWorker(
		t,
		[]DriverResponse{briefDriverResponse(json.RawMessage(`{"claims":[]}`), "req-extract")},
		nil,
		&mutableSourceVerifier{},
		gate,
		false,
	)
	_, err := h.worker.Run(t.Context(), RunRequest{Kind: RunScheduled, Mode: RunIncremental, Limit: 1})
	require.ErrorIs(t, err, ErrOperationGateBusy)
	assert.Zero(t, h.gatedStore.writeOps.Load(), "refused gate must prevent store writes")
	assert.Zero(t, h.driver.calls.Load(), "refused gate must prevent provider calls")
	assert.Empty(t, h.rawSink.requests)
}

func TestWorkerStopsExtractionRepairWhenSourceChanges(t *testing.T) {
	checks, required := assert.New(t), require.New(t)
	verifier := &mutableSourceVerifier{}
	h := newGateTestWorker(
		t,
		[]DriverResponse{
			// Invalid output would normally trigger a repair call.
			briefDriverResponse(json.RawMessage(`{"claims":[{"target_key":"unknown"}]}`), "req-extract-bad"),
			briefDriverResponse(json.RawMessage(`{"claims":[]}`), "req-extract-repair-should-not-run"),
		},
		func(callIndex int) {
			if callIndex == 0 {
				verifier.markChanged(71)
			}
		},
		verifier,
		newRecordingGate(),
		false,
	)

	_, err := h.worker.Run(t.Context(), RunRequest{Kind: RunScheduled, Mode: RunIncremental, Limit: 1})
	required.ErrorIs(err, ErrPersonSweepSourceChanged)
	checks.Equal(int32(1), h.driver.calls.Load(), "repair request must not be sent after source text changed")
	checks.Empty(h.rawSink.requests, "stale extraction must not be applied")
	required.Len(h.rawStore.finalized, 1)
	checks.Equal(FailureInvalidOutput, h.rawStore.finalized[0].Class)
}

func TestWorkerRejectsExtractionApplyWhenSourceChanges(t *testing.T) {
	checks, required := assert.New(t), require.New(t)
	verifier := &mutableSourceVerifier{}
	items := briefWorkerArchiveItems()
	h := newGateTestWorker(
		t,
		[]DriverResponse{
			briefDriverResponse(json.RawMessage(`{"claims":[]}`), "req-extract-ok"),
			briefDriverResponse(briefWorkerCandidate(items), "req-brief-ok"),
		},
		func(callIndex int) {
			if callIndex == 0 {
				verifier.markChanged(71)
			}
		},
		verifier,
		newRecordingGate(),
		false,
	)

	_, err := h.worker.Run(t.Context(), RunRequest{Kind: RunScheduled, Mode: RunIncremental, Limit: 1})
	required.ErrorIs(err, ErrPersonSweepSourceChanged)
	checks.Equal(int32(1), h.driver.calls.Load(), "stale extraction must stop before spending a brief call")
	checks.Empty(h.rawSink.requests, "stale extraction must not be applied or advance cursors")
	required.Len(h.rawStore.finalized, 1)
	checks.Equal(FailureInvalidOutput, h.rawStore.finalized[0].Class)
}

func TestWorkerStopsBriefRepairWhenSourceChanges(t *testing.T) {
	checks, required := assert.New(t), require.New(t)
	verifier := &mutableSourceVerifier{}
	items := briefWorkerArchiveItems()
	h := newGateTestWorker(
		t,
		[]DriverResponse{
			briefDriverResponse(json.RawMessage(`{"claims":[]}`), "req-extract-ok"),
			// Invalid brief output would normally trigger a brief repair call.
			briefDriverResponse(json.RawMessage(`{"highlights":[{"text":"bad"}]}`), "req-brief-bad"),
			briefDriverResponse(briefWorkerCandidate(items), "req-brief-repair-should-not-run"),
		},
		func(callIndex int) {
			if callIndex == 1 {
				verifier.markChanged(items[0].Ref.MessageID)
			}
		},
		verifier,
		newRecordingGate(),
		false,
	)

	_, err := h.worker.Run(t.Context(), RunRequest{Kind: RunScheduled, Mode: RunIncremental, Limit: 1})
	required.NoError(err, "brief source change must preserve completed extraction")
	checks.Equal(int32(2), h.driver.calls.Load(), "brief repair request must not be sent after source text changed")
	required.Len(h.rawSink.requests, 1)
	checks.Nil(h.rawSink.requests[0].Brief)
	checks.Equal(FailureInvalidOutput, h.rawSink.requests[0].BriefFailureClass)
	checks.False(h.rawSink.requests[0].BriefRetryAt.IsZero())
}

func TestWorkerDropsBriefWhenSourceChangesBeforeApply(t *testing.T) {
	checks, required := assert.New(t), require.New(t)
	verifier := &mutableSourceVerifier{}
	items := briefWorkerArchiveItems()
	h := newGateTestWorker(
		t,
		[]DriverResponse{
			briefDriverResponse(json.RawMessage(`{"claims":[]}`), "req-extract-ok"),
			briefDriverResponse(briefWorkerCandidate(items), "req-brief-ok"),
		},
		func(callIndex int) {
			if callIndex == 1 {
				verifier.markChanged(items[1].Ref.MessageID)
			}
		},
		verifier,
		newRecordingGate(),
		false,
	)

	_, err := h.worker.Run(t.Context(), RunRequest{Kind: RunScheduled, Mode: RunIncremental, Limit: 1})
	required.NoError(err, "brief source change must preserve completed extraction")
	checks.Equal(int32(2), h.driver.calls.Load())
	required.Len(h.rawSink.requests, 1)
	checks.Nil(h.rawSink.requests[0].Brief, "stale brief must not be saved")
	checks.Equal(FailureInvalidOutput, h.rawSink.requests[0].BriefFailureClass)
	checks.False(h.rawSink.requests[0].BriefRetryAt.IsZero())
}
