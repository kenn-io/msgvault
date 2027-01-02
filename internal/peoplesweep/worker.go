package peoplesweep

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/persontiers"
)

const (
	StatusOnlyProvider        = "msgvault_host"
	StatusOnlyProviderVersion = "person-sweep-evidence-status-v1"
	StatusOnlyModel           = "deterministic-evidence-status"
	StatusOnlyModelVersion    = "v1"
)

var ErrPersonSweepConsentRevoked = errors.New("person sweep provider consent is no longer active")

// ErrPersonSweepDeferred leaves changed archive work immediately claimable.
// The attempt was cancelled before provider preparation, without a failure.
var ErrPersonSweepDeferred = errors.New("person sweep archive changed during status apply")

const personSweepCleanupTimeout = 5 * time.Second

type CompletedBatch struct {
	Ordinal            int
	CallOrdinal        int
	Purpose            string
	ReservationID      string
	InputHash          string
	ProviderRequestID  string
	ProviderVersion    string
	ModelVersion       string
	Usage              TokenUsage
	UsageKnown         bool
	ActualCostMicroUSD int64
	Latency            time.Duration
}

type CursorAdvance struct {
	Key                      CursorKey
	Mode                     GenerationCursorMode
	ExpectedSequence         int64
	NextSequence             int64
	ExpectedReconcileKey     string
	NextReconcileKey         string
	ExpectedBackstopUpperKey string
	CapturedBackstopUpperKey string
	ReconciliationDone       bool
	BackstopComplete         bool
	EnvelopeHash             string
}

type ApplyRequest struct {
	Lease              Lease
	RunID              string
	AttemptID          string
	Generation         personfacts.GenerationInput
	CursorEnvelope     []GenerationCursor
	Batches            []CompletedBatch
	Usage              Usage
	Budget             BudgetConfig
	CursorAdvances     []CursorAdvance
	DeferredCursorWork bool
	// Brief is the version this attempt generated, or nil when the attempt ran
	// no brief call or the call produced nothing storable.
	Brief *BriefResult
	// BriefFailureClass records why a brief call produced no version while the
	// attempt itself succeeded. It is empty when no brief was attempted or the
	// brief succeeded, and it licenses the apply to reconcile a brief
	// reservation that never completed.
	BriefFailureClass FailureClass
	// BriefRetryAt retains the work item after a brief-only failure.
	BriefRetryAt time.Time
	CompletedAt  time.Time
}

// StatusOnlyApplyRequest commits evidence support before provider preparation.
// The caller renews Lease first; applying it preserves ownership and cursors.
type StatusOnlyApplyRequest struct {
	AttemptID   string
	Lease       Lease
	Generation  personfacts.GenerationInput
	CompletedAt time.Time
}

type ApplyMutationMetadata struct {
	// BriefVersion is the person brief version this apply stored, or zero.
	BriefVersion               int
	BriefEvidenceRowsInserted  int
	GenerationInserted         bool
	ClaimRowsInserted          int
	EvidenceStatusRowsInserted int
	ResolutionRowsInserted     int
	DecisionRowsInserted       int
	ProjectionRowsWritten      int
	VCardRevisionBumped        bool
	BatchRowsReconciled        int
	CursorRowsAdvanced         int
	AttemptRowsSucceeded       int
	WorkRowsUpdated            int
}

type ApplyResult struct {
	Generation personfacts.GenerationResult
	Mutations  ApplyMutationMetadata
	// AttemptProjectedWrites includes writes committed by an earlier status phase.
	AttemptProjectedWrites int
}

type sequenceCursorCoordinate struct {
	Bound    string `json:"bound"`
	Sequence int64  `json:"sequence"`
}

type sourceKeyCursorCoordinate struct {
	Bound     string `json:"bound"`
	SourceKey string `json:"source_key"`
}

type encodedGenerationCursor struct {
	cursor GenerationCursor
	source personfacts.SourceCursor
}

func PersonFactSourceCursors(cursors []GenerationCursor) ([]personfacts.SourceCursor, string, error) {
	if len(cursors) == 0 {
		return nil, "", errors.New("person fact source cursors require at least one range")
	}
	encoded := make([]encodedGenerationCursor, 0, len(cursors))
	for _, cursor := range cursors {
		item, err := encodePersonFactSourceCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		encoded = append(encoded, encodedGenerationCursor{cursor: cursor, source: item})
	}
	sort.Slice(encoded, func(i, j int) bool {
		left, right := encoded[i].source, encoded[j].source
		if left.Lane != right.Lane {
			return left.Lane < right.Lane
		}
		if left.Start != right.Start {
			return left.Start < right.Start
		}
		return left.End < right.End
	})
	if err := rejectOverlappingPersonFactCursors(encoded); err != nil {
		return nil, "", err
	}
	result := make([]personfacts.SourceCursor, len(encoded))
	for i := range encoded {
		result[i] = encoded[i].source
	}
	canonical, err := json.Marshal(result, json.Deterministic(true))
	if err != nil {
		return nil, "", fmt.Errorf("encode person fact source cursor envelope: %w", err)
	}
	digest := sha256.Sum256(canonical)
	return result, hex.EncodeToString(digest[:]), nil
}

func encodePersonFactSourceCursor(cursor GenerationCursor) (personfacts.SourceCursor, error) {
	if err := validateCursorKey(cursor.Key); err != nil {
		return personfacts.SourceCursor{}, err
	}
	lane := "person-sweep/v1/" + string(cursor.Key.SourceLane) + "/" + string(cursor.Mode)
	var start, end []byte
	var err error
	switch cursor.Mode {
	case GenerationCursorOptimistic:
		if cursor.CursorFrom < 0 || cursor.CursorThrough <= cursor.CursorFrom ||
			cursor.ReconcileFromKey != "" || cursor.ReconcileToKey != "" || cursor.BackstopUpperKey != "" {
			return personfacts.SourceCursor{}, errors.New("person sweep optimistic cursor has an invalid range")
		}
		start, err = json.Marshal(sequenceCursorCoordinate{Bound: "exclusive", Sequence: cursor.CursorFrom}, json.Deterministic(true))
		if err == nil {
			end, err = json.Marshal(sequenceCursorCoordinate{Bound: "inclusive", Sequence: cursor.CursorThrough}, json.Deterministic(true))
		}
	case GenerationCursorReconciliation:
		if cursor.CursorFrom != 0 || cursor.CursorThrough != 0 ||
			cursor.ReconcileToKey <= cursor.ReconcileFromKey || cursor.BackstopUpperKey != "" {
			return personfacts.SourceCursor{}, errors.New("person sweep source-key cursor has an invalid range")
		}
		start, err = json.Marshal(sourceKeyCursorCoordinate{Bound: "exclusive", SourceKey: cursor.ReconcileFromKey}, json.Deterministic(true))
		if err == nil {
			end, err = json.Marshal(sourceKeyCursorCoordinate{Bound: "inclusive", SourceKey: cursor.ReconcileToKey}, json.Deterministic(true))
		}
	case GenerationCursorBackstop:
		if cursor.CursorFrom != 0 || cursor.CursorThrough != 0 ||
			cursor.ReconcileToKey <= cursor.ReconcileFromKey || cursor.BackstopUpperKey == "" ||
			cursor.ReconcileToKey > cursor.BackstopUpperKey {
			return personfacts.SourceCursor{}, errors.New("person sweep backstop cursor has an invalid bounded range")
		}
		start, err = json.Marshal(sourceKeyCursorCoordinate{Bound: "exclusive", SourceKey: cursor.ReconcileFromKey}, json.Deterministic(true))
		if err == nil {
			end, err = json.Marshal(sourceKeyCursorCoordinate{Bound: "inclusive", SourceKey: cursor.ReconcileToKey}, json.Deterministic(true))
		}
	default:
		return personfacts.SourceCursor{}, fmt.Errorf("person sweep cursor has unknown mode %q", cursor.Mode)
	}
	if err != nil {
		return personfacts.SourceCursor{}, fmt.Errorf("encode person sweep cursor range: %w", err)
	}
	return personfacts.SourceCursor{Lane: lane, Start: string(start), End: string(end)}, nil
}

func validateCursorKey(key CursorKey) error {
	if key.PersonID <= 0 || key.ProgramFingerprint == "" || key.CatalogFingerprint == "" {
		return errors.New("person sweep cursor key requires person and fingerprints")
	}
	switch key.SourceLane {
	case SourceConversationText, SourceMeetingText, SourceAttachmentCaption,
		SourceAttachmentOCR:
		return nil
	default:
		return fmt.Errorf("person sweep cursor key has unknown source lane %q", key.SourceLane)
	}
}

func rejectOverlappingPersonFactCursors(cursors []encodedGenerationCursor) error {
	type rangeKey struct {
		Key  CursorKey
		Mode GenerationCursorMode
	}
	byKey := make(map[rangeKey][]GenerationCursor)
	for _, item := range cursors {
		cursor := item.cursor
		key := rangeKey{Key: cursor.Key, Mode: cursor.Mode}
		byKey[key] = append(byKey[key], cursor)
	}
	for _, ranges := range byKey {
		sort.Slice(ranges, func(i, j int) bool {
			if ranges[i].Mode == GenerationCursorOptimistic {
				if ranges[i].CursorFrom != ranges[j].CursorFrom {
					return ranges[i].CursorFrom < ranges[j].CursorFrom
				}
				return ranges[i].CursorThrough < ranges[j].CursorThrough
			}
			if ranges[i].ReconcileFromKey != ranges[j].ReconcileFromKey {
				return ranges[i].ReconcileFromKey < ranges[j].ReconcileFromKey
			}
			return ranges[i].ReconcileToKey < ranges[j].ReconcileToKey
		})
		for i := 1; i < len(ranges); i++ {
			if ranges[i].Mode == GenerationCursorOptimistic {
				if ranges[i].CursorFrom < ranges[i-1].CursorThrough {
					return errors.New("person sweep cursor ranges overlap or duplicate")
				}
			} else if ranges[i].ReconcileFromKey < ranges[i-1].ReconcileToKey {
				return errors.New("person sweep cursor ranges overlap or duplicate")
			}
		}
	}
	return nil
}

func ValidatePersonFactCursorBinding(
	generation personfacts.GenerationInput, cursors []GenerationCursor, advances []CursorAdvance,
) (string, error) {
	sources, envelopeHash, err := PersonFactSourceCursors(cursors)
	if err != nil {
		return "", err
	}
	for _, cursor := range cursors {
		if cursor.Key.PersonID != generation.PersonID ||
			cursor.Key.ProgramFingerprint != generation.ProgramFingerprint ||
			cursor.Key.CatalogFingerprint != generation.CatalogFingerprint {
			return "", errors.New("person sweep cursor does not match generation identity")
		}
	}
	if !reflect.DeepEqual(sources, generation.SourceCursors) {
		return "", errors.New("person sweep generation source cursors do not match cursor envelope")
	}
	if len(advances) != len(cursors) {
		return "", errors.New("person sweep cursor advances do not exactly cover envelope")
	}
	used := make([]bool, len(advances))
	for _, cursor := range cursors {
		matched := -1
		for i, advance := range advances {
			if !used[i] && advance.Key == cursor.Key && advance.Mode == cursor.Mode &&
				advance.EnvelopeHash == envelopeHash && advanceMatchesCursor(advance, cursor) {
				if matched >= 0 {
					return "", errors.New("person sweep cursor advance is duplicated")
				}
				matched = i
			}
		}
		if matched < 0 || used[matched] {
			return "", errors.New("person sweep cursor advance is missing or duplicated")
		}
		used[matched] = true
	}
	return envelopeHash, nil
}

func advanceMatchesCursor(advance CursorAdvance, cursor GenerationCursor) bool {
	switch cursor.Mode {
	case GenerationCursorOptimistic:
		return advance.ExpectedSequence == cursor.CursorFrom &&
			advance.NextSequence == cursor.CursorThrough &&
			advance.ExpectedReconcileKey == "" && advance.NextReconcileKey == "" &&
			!advance.ReconciliationDone && !advance.BackstopComplete
	case GenerationCursorReconciliation:
		return advance.ExpectedSequence == advance.NextSequence &&
			advance.ExpectedReconcileKey == cursor.ReconcileFromKey &&
			advance.NextReconcileKey == cursor.ReconcileToKey &&
			!advance.BackstopComplete
	case GenerationCursorBackstop:
		return advance.ExpectedSequence == advance.NextSequence &&
			advance.ExpectedReconcileKey == cursor.ReconcileFromKey &&
			advance.NextReconcileKey == cursor.ReconcileToKey &&
			advance.CapturedBackstopUpperKey == cursor.BackstopUpperKey &&
			!advance.ReconciliationDone &&
			advance.BackstopComplete == (cursor.ReconcileToKey == cursor.BackstopUpperKey)
	default:
		return false
	}
}

type WorkStore interface {
	// EnsurePersonSweepWork publishes work even when extraction is caught up.
	// forceAvailable clears retry backoff for an explicit generation request;
	// automatic scheduling preserves it. Untracked people return false.
	EnsurePersonSweepWork(ctx context.Context, personID int64, forceAvailable bool) (bool, error)
	StartPersonSweepRun(ctx context.Context, input StartRun) (Run, error)
	FinishPersonSweepRun(ctx context.Context, runID string, status RunStatus, completedAt time.Time) error
	StartPersonSweepAttempt(ctx context.Context, input StartAttempt) error
	RebindPersonSweepAttempt(ctx context.Context, lease Lease, attemptID string, cursors []GenerationCursor) error
	ReconcilePersonSweepWorkContext(ctx context.Context, request GapRequest) (GapResult, error)
	ClaimPersonSweep(ctx context.Context, request ClaimRequest) (*Lease, error)
	RenewPersonSweep(ctx context.Context, lease Lease, duration time.Duration) (*Lease, error)
	EnsurePersonSweepCursors(ctx context.Context, keys []CursorKey) ([]Cursor, error)
	ReservePersonSweepBudget(ctx context.Context, input BudgetReservationRequest) (BudgetReservation, error)
	ReleasePersonSweepBudget(ctx context.Context, reservation BudgetReservation) error
	MarkPersonSweepBudgetStarted(ctx context.Context, reservation BudgetReservation, lease Lease) error
	CompleteIdlePersonSweep(ctx context.Context, lease Lease, programFingerprint, catalogFingerprint string) error
	FailPersonSweepWork(ctx context.Context, failure WorkFailure) error
	FinalizePersonSweepFailure(ctx context.Context, input FailureFinalization) error
	DeferPersonSweepAttempt(ctx context.Context, lease Lease, attemptID string, completedAt time.Time) error
}

type ClaimSink interface {
	RecheckPersonSweepEvidence(ctx context.Context, lease Lease, generation personfacts.GenerationInput) (ApplyMutationMetadata, error)
	ApplyPersonSweep(ctx context.Context, request ApplyRequest) (ApplyResult, error)
	ApplyPersonSweepStatusOnly(ctx context.Context, request StatusOnlyApplyRequest) (Lease, error)
	PersonSweepEvidenceStatusesApplied(
		ctx context.Context, personID int64, changes []personfacts.EvidenceStatusChange,
	) (bool, error)
}

type CatalogSource interface {
	BuildPersonFactCatalogContext(ctx context.Context, includeSensitive bool) (personfacts.Catalog, error)
}

type RunRequest struct {
	Kind     RunKind
	Mode     RunMode
	PersonID int64
	Limit    int
	// Brief selects how this run treats the person brief step. The zero value
	// is auto, which follows the configured cadence.
	Brief BriefMode
}
type RunResult struct {
	RunID                                             string
	PeopleAttempted, PeopleSucceeded, ProjectedWrites int
	Usage                                             Usage
	// People carries one entry per person this run applied, in claim order, so
	// a caller that asked for one person gets that person's attempt ID and
	// brief outcome without querying the attempt journal. A person whose
	// attempt failed has no entry; the returned error describes that case.
	People []PersonRunResult
}
type PersonRunResult struct {
	PersonID        int64
	AttemptID       string
	ProjectedWrites int
	// BriefVersion is the version number this attempt stored, or zero when it
	// stored none.
	BriefVersion int
	// BriefFailureClass is why a brief call produced no version while the
	// attempt succeeded. Empty when no brief ran or the brief was stored.
	BriefFailureClass FailureClass
	CursorAdvances    []CursorAdvance
	Usage             Usage
}

type Worker struct {
	// Tiers supplies the exclusions sweeps share with the tier rules. Nil uses the defaults.
	Tiers   *persontiers.Config
	Config  Config
	Store   WorkStore
	Source  AssemblySource
	Context ContextRetriever
	Sink    ClaimSink
	Runner  StructuredRunner
	Catalog CatalogSource
	// Brief and Archive carry the person brief step. Both nil turns the step
	// off entirely, which is what a caller that predates the brief gets.
	Brief          BriefStore
	Archive        BriefArchive
	SenderAuthPins map[int64][]string
	// Commitments reads promises after the people in a run. Nil turns it off.
	Commitments CommitmentStore
	// OperationGate, when set, is acquired around local store writes and
	// released before model provider calls. Nil runs without a gate.
	OperationGate func(context.Context) (func(), bool)
	// SourceVerifier, when set, checks that sent archive items have not changed
	// before sending a repair request or committing a result. When nil, Sink or
	// Archive is used if it implements SourceVerifier.
	SourceVerifier SourceVerifier
	Clock          func() time.Time
	NewID          func() string
	WorkerID       string
}

func personSweepAttemptEnvelopeHash(cursors []GenerationCursor) (string, error) {
	encoded, err := json.Marshal(cursors, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func canonicalProviderIdentity(value string) bool {
	return strings.TrimSpace(value) != "" && IsSafeProviderMetadata(value)
}

func (w *Worker) Run(ctx context.Context, request RunRequest) (RunResult, error) {
	ctx = WithSweepTiers(ctx, w.Tiers)
	profile, catalog, now, err := w.ready(ctx)
	if err != nil {
		return RunResult{}, err
	}
	if request.Kind != RunScheduled && request.Kind != RunManual {
		return RunResult{}, errors.New("person sweep worker requires a valid run kind")
	}
	if request.Mode != RunIncremental && request.Mode != RunBackstop {
		return RunResult{}, errors.New("person sweep worker requires a valid run mode")
	}
	if !request.Brief.valid() {
		return RunResult{}, errors.New("person sweep worker requires a valid brief mode")
	}
	// A manual forced brief that the lane, the profile policy, or the person's
	// enrollment already rules out can never produce one, so it is refused
	// before the run row exists and before reconciliation publishes any work.
	// The caller gets a typed error to map to a 4xx.
	if w.forcedSinglePersonBrief(request) {
		if err := w.refuseForcedBrief(ctx, request.PersonID, profile); err != nil {
			return RunResult{}, err
		}
	}
	limit := request.Limit
	if limit <= 0 || limit > w.Config.WorkBatchSize {
		limit = w.Config.WorkBatchSize
	}
	runID := w.NewID()
	if runID == "" {
		return RunResult{}, errors.New("person sweep worker generated an empty run ID")
	}
	_, err = w.workStore().StartPersonSweepRun(ctx, StartRun{ID: runID, Kind: request.Kind,
		Mode: request.Mode, ProgramFingerprint: ProgramFingerprint(),
		CatalogFingerprint: catalog.Fingerprint, ProviderFingerprint: profile.Fingerprint,
		StartedAt: now})
	if err != nil {
		return RunResult{}, err
	}
	result := RunResult{RunID: runID}
	if err := w.reconcile(ctx, profile, catalog, now, request); err != nil {
		cleanupCtx, cancel := personSweepCleanupContext(ctx)
		defer cancel()
		finishErr := w.workStore().FinishPersonSweepRun(cleanupCtx, runID, RunFailed, w.now())
		return result, errors.Join(err, finishErr)
	}
	// A forced brief for one person must produce a claim even when the journal
	// has no dirty work: a successful sweep deletes the work row, so nothing
	// would otherwise be claimable and the manual request would silently do
	// nothing. Enrollment was already required above.
	if w.forcedSinglePersonBrief(request) {
		if _, err := w.workStore().EnsurePersonSweepWork(ctx, request.PersonID, true); err != nil {
			cleanupCtx, cancel := personSweepCleanupContext(ctx)
			defer cancel()
			finishErr := w.workStore().FinishPersonSweepRun(cleanupCtx, runID, RunFailed, w.now())
			return result, errors.Join(err, finishErr)
		}
	}
	var firstErr error
	deferred := 0
	deferredPeople := make([]int64, 0)
	for result.PeopleAttempted < limit {
		lease, claimErr := w.workStore().ClaimPersonSweep(ctx, ClaimRequest{
			WorkerID: w.WorkerID, LeaseDuration: w.Config.LeaseDuration,
			AvailableAt: w.now(), PersonID: request.PersonID, ExcludePersonIDs: deferredPeople,
		})
		if claimErr != nil {
			firstErr = claimErr
			break
		}
		if lease == nil {
			// A forced brief published its own work above, so an empty claim
			// here means another worker holds the person's lease. The run has
			// not generated anything, and a 200 that says "no new version"
			// would be a lie; refuse with a retryable typed error instead of
			// waiting on the other worker's lease.
			if w.forcedSinglePersonBrief(request) && result.PeopleAttempted == 0 {
				firstErr = fmt.Errorf("person %d: %w", request.PersonID, ErrPersonBriefBusy)
			}
			break
		}
		if request.PersonID > 0 && lease.PersonID != request.PersonID {
			firstErr = errors.New("person sweep worker claimed a different requested person")
			break
		}
		result.PeopleAttempted++
		person, personErr := w.runPerson(ctx, runID, *lease, request.Mode, request.Brief,
			profile, catalog, now)
		if errors.Is(personErr, ErrPersonSweepDeferred) {
			deferred++
			if w.forcedSinglePersonBrief(request) && result.PeopleSucceeded == 0 {
				firstErr = personErr
			}
			if request.PersonID == 0 {
				// The deferred row remains immediately claimable by the next run.
				// Exclude it here so other due people can use this run's budget.
				deferredPeople = append(deferredPeople, lease.PersonID)
				continue
			}
			break
		}
		if personErr != nil {
			if firstErr == nil {
				firstErr = personErr
			}
			if errors.Is(personErr, ErrLeaseLost) {
				// The claim that took the lease over finishes this run once it
				// has no running attempt, so any later person would be claimed
				// only to fail and be delayed. The person whose lease was lost
				// is left for the next run.
				break
			}
			continue
		}
		result.PeopleSucceeded++
		result.People = append(result.People, person)
		result.ProjectedWrites += person.ProjectedWrites
		result.Usage, err = result.Usage.Add(person.Usage)
		if err != nil {
			firstErr = err
			break
		}
	}
	// A request for one person's brief asks for nothing else. Losing a lease or
	// one person's failure says nothing about messages still to be read.
	unusable := false
	if ctx.Err() == nil && !w.forcedSinglePersonBrief(request) {
		var usage Usage
		usage, unusable, err = w.readCommitments(ctx, runID, request.PersonID, profile, now)
		firstErr = errors.Join(firstErr, err)
		if result.Usage, err = result.Usage.Add(usage); err != nil {
			firstErr = errors.Join(firstErr, err)
		}
	}
	status := RunSucceeded
	if firstErr != nil && result.PeopleSucceeded == 0 {
		status = RunFailed
	} else if firstErr != nil || unusable || (deferred > 0 && result.PeopleSucceeded > 0) ||
		result.PeopleSucceeded+deferred != result.PeopleAttempted {
		status = RunPartial
	}
	cleanupCtx, cancel := personSweepCleanupContext(ctx)
	defer cancel()
	if err := w.workStore().FinishPersonSweepRun(cleanupCtx, runID, status, w.now()); err != nil {
		firstErr = errors.Join(firstErr, err)
	}
	return result, firstErr
}

func (w *Worker) RunPerson(
	ctx context.Context, runID string, lease Lease, mode RunMode,
) (PersonRunResult, error) {
	return w.RunPersonBrief(ctx, runID, lease, mode, BriefModeAuto)
}

// RunPersonBrief runs one leased person with an explicit brief mode. It is the
// single-person entry point a manual "generate this person's brief now" takes.
func (w *Worker) RunPersonBrief(
	ctx context.Context, runID string, lease Lease, mode RunMode, brief BriefMode,
) (PersonRunResult, error) {
	ctx = WithSweepTiers(ctx, w.Tiers)
	profile, catalog, resolvedAt, err := w.ready(ctx)
	if err != nil {
		return PersonRunResult{}, w.failClaim(ctx, lease, "", err)
	}
	if !brief.valid() {
		return PersonRunResult{}, w.failClaim(ctx, lease, "",
			errors.New("person sweep worker requires a valid brief mode"))
	}
	return w.runPerson(ctx, runID, lease, mode, brief, profile, catalog, resolvedAt)
}

func (w *Worker) runPerson(
	ctx context.Context,
	runID string,
	lease Lease,
	mode RunMode,
	briefMode BriefMode,
	profile ProviderProfile,
	catalog personfacts.Catalog,
	resolvedAt time.Time,
) (PersonRunResult, error) {
	ctx, releaseLease := w.holdLease(ctx, lease)
	defer releaseLease()
	recheck, err := withOperationGateValue(ctx, w, func() (ApplyMutationMetadata, error) {
		return w.Sink.RecheckPersonSweepEvidence(withBriefEmailPins(ctx, w.briefEmailPins()), lease,
			statusGeneration(lease.PersonID, profile, catalog, resolvedAt))
	})
	if err != nil {
		return PersonRunResult{}, w.failClaim(ctx, lease, "", err)
	}
	plan, err := w.planPersonBrief(ctx, lease.PersonID, briefMode, profile, resolvedAt)
	if err != nil {
		return PersonRunResult{}, w.failClaim(ctx, lease, "", err)
	}
	if plan.retireVersion > 0 {
		retire := plan.retireOnly || len(plan.emailCheck.Withdrawn) > 0
		if !retire {
			window, windowErr := BuildBriefWindow(ctx, w.Archive,
				w.briefWindowRequest(lease.PersonID, catalog, profile, plan, 0))
			if windowErr != nil && !errors.Is(windowErr, ErrNoBriefEvidence) {
				if fatal := plan.fatalError(ctx, windowErr); fatal != nil {
					return PersonRunResult{}, w.failClaim(ctx, lease, "", fatal)
				}
				plan.preflightFailure, plan.run = windowErr, true
			}
			retire = errors.Is(windowErr, ErrNoBriefEvidence)
			if windowErr == nil {
				plan.preflightWindow = &window
				if briefEventMemoryChanged(plan, window) {
					plan.run = true
				}
			}
		}
		if retire {
			if err := w.withOperationGate(ctx, func() error {
				return w.Brief.ApplyPersonSweepBriefWithdrawal(ctx, lease, plan.retireVersion, resolvedAt, plan.emailCheck.Withdrawn)
			}); err != nil {
				if fatal := plan.fatalError(ctx, err); fatal != nil {
					return PersonRunResult{}, w.failClaim(ctx, lease, "", fatal)
				}
				plan.preflightFailure, plan.run = err, true
			} else {
				plan.retireVersion = 0
				plan.run = !plan.retireOnly && len(plan.emailCheck.Withdrawn) > 0
			}
		}
	}
	keys := make([]CursorKey, 0, len(profile.AllowedSources))
	for _, lane := range profile.AllowedSources {
		keys = append(keys, CursorKey{PersonID: lease.PersonID, SourceLane: lane,
			ProgramFingerprint: ProgramFingerprint(), CatalogFingerprint: catalog.Fingerprint})
	}
	cursors, err := w.workStore().EnsurePersonSweepCursors(ctx, keys)
	if err != nil {
		return PersonRunResult{}, w.failClaim(ctx, lease, "", err)
	}
	// The brief does not shrink the extraction batch budget: a smaller batch
	// cap can make an assembly unschedulable outright, and a brief that cannot
	// be reserved defers to the next run instead of failing the attempt.
	maxBatches := min(w.Config.Budgets.MaxRequestsPerPerson,
		int(w.Config.Budgets.MaxOutputTokensPerPerson/int64(w.Config.ExtractionMaxOutputTokens)))
	assemblyRequest := AssemblyRequest{PersonID: lease.PersonID, Cursors: cursors, Catalog: catalog,
		Profile: profile, Now: resolvedAt, BackstopInterval: w.Config.BackstopInterval,
		ForceBackstop: mode == RunBackstop}
	assembler := Assembler{Source: w.Source, Context: w.Context,
		briefEmailPins: w.briefEmailPins(),
		MaxBytes:       w.Config.EvidenceMaxBytes,
		MaxItems:       w.Config.EvidenceMaxItems, WindowLimit: w.Config.ChangeBatchSize,
		MaxBatches: maxBatches, ContextPerTarget: w.Config.ContextPerTarget,
		HistoricalMessageCap: w.Config.HistoricalMessageCap,
		MaxOutputTokens:      w.Config.ExtractionMaxOutputTokens}
	discoverAssembly := func(selected []Cursor, maxProgressWindows int, forceBackstop bool) (AssemblyProgress, error) {
		request := assemblyRequest
		request.Cursors = selected
		request.ForceBackstop = request.ForceBackstop || forceBackstop
		candidate := assembler
		candidate.MaxProgressWindows = maxProgressWindows
		return candidate.Discover(ctx, request)
	}
	buildPacket := func(selected []Cursor, progress AssemblyProgress, forceBackstop bool) (Assembly, error) {
		request := assemblyRequest
		request.Cursors = selected
		request.ForceBackstop = request.ForceBackstop || forceBackstop
		return assembler.BuildPacket(ctx, request, progress)
	}
	buildAssembly := func(selected []Cursor, maxProgressWindows int, forceBackstop bool) (Assembly, error) {
		progress, err := discoverAssembly(selected, maxProgressWindows, forceBackstop)
		if err != nil {
			return Assembly{}, err
		}
		return buildPacket(selected, progress, forceBackstop)
	}
	progress, err := discoverAssembly(cursors, 0, false)
	if err != nil {
		return PersonRunResult{}, w.failClaim(ctx, lease, "", err)
	}
	// forcedBackstop records that the assembly below came from the brief's
	// fallback, so the batch-narrowing loop rebuilds it the same way.
	forcedBackstop := false
	discoveryLimit := 0
	if len(progress.CursorEnvelope) == 0 && plan.run {
		// A person whose sweep is fully caught up has no cursor progress to
		// bind a generation to, and every generation must name a source range.
		// Re-reading one bounded backstop page gives the attempt a real range
		// without inventing one, which is what lets a manual brief run on a
		// person the scheduled sweep already finished. The store bounds an
		// empty archive with its zero source key, so that attempt can still
		// succeed without a provider call or a new brief version.
		if forced, forcedErr := discoverAssembly(cursors, 1, true); forcedErr == nil &&
			len(forced.CursorEnvelope) > 0 {
			progress, forcedBackstop, discoveryLimit = forced, true, 1
		}
	}
	assembly := Assembly{Windows: progress.Windows, CursorEnvelope: progress.CursorEnvelope,
		EvidenceStatusChanges: progress.EvidenceStatusChanges}
	attemptID, attemptEnvelopeHash := "", ""
	attemptStarted, statusOnlyBeforePacket, statusesAlreadyApplied := false, false, false
	failAttemptOrClaim := func(cause error) error {
		if attemptStarted {
			return w.finalizeFailure(ctx, lease, attemptID, nil, nil, cause, resolvedAt)
		}
		return w.failClaim(ctx, lease, "", cause)
	}
	startAttempt := func(envelope []GenerationCursor) error {
		hash, err := personSweepAttemptEnvelopeHash(envelope)
		if err != nil {
			return w.failClaim(ctx, lease, "", err)
		}
		attemptID = w.NewID()
		if attemptID == "" {
			return w.failClaim(ctx, lease, "",
				errors.New("person sweep worker generated an empty attempt ID"))
		}
		if err := w.workStore().StartPersonSweepAttempt(ctx, StartAttempt{ID: attemptID, RunID: runID,
			PersonID: lease.PersonID, LeaseFence: lease.Fence, Mode: mode,
			CursorEnvelope: envelope, EnvelopeHash: hash, StartedAt: resolvedAt, Recheck: recheck}); err != nil {
			return w.failClaim(ctx, lease, attemptID, err)
		}
		attemptStarted, attemptEnvelopeHash = true, hash
		return nil
	}
	// applyStatusOnly commits support changes under a renewed lease without
	// advancing cursors, so the next packet reads the updated projection.
	applyStatusOnly := func(envelope []GenerationCursor, changes []personfacts.EvidenceStatusChange) error {
		sourceCursors, _, err := PersonFactSourceCursors(envelope)
		if err != nil {
			return w.finalizeFailure(ctx, lease, attemptID, nil, nil, err, resolvedAt)
		}
		renewed, err := w.workStore().RenewPersonSweep(ctx, lease, w.Config.LeaseDuration)
		if err != nil {
			return w.finalizeFailure(ctx, lease, attemptID, nil, nil, err, resolvedAt)
		}
		if renewed == nil {
			return w.finalizeFailure(ctx, lease, attemptID, nil, nil, ErrLeaseLost, resolvedAt)
		}
		generation := statusGeneration(lease.PersonID, profile, catalog, resolvedAt)
		generation.SourceCursors = sourceCursors
		generation.EvidenceStatusChanges = changes
		applied, err := withOperationGateValue(ctx, w, func() (Lease, error) {
			return w.Sink.ApplyPersonSweepStatusOnly(ctx, StatusOnlyApplyRequest{
				AttemptID: attemptID, Lease: *renewed, CompletedAt: w.now(), Generation: generation,
			})
		})
		if err != nil {
			return w.finalizeFailure(ctx, *renewed, attemptID, nil, nil, err, resolvedAt)
		}
		lease = applied
		return nil
	}
	if hasEvidenceRetraction(progress.EvidenceStatusChanges) && len(progress.Seeds) > 0 &&
		len(catalog.Targets) > 0 {
		statusesAlreadyApplied, err = w.Sink.PersonSweepEvidenceStatusesApplied(
			ctx, lease.PersonID, progress.EvidenceStatusChanges)
		if err != nil {
			return PersonRunResult{}, w.failClaim(ctx, lease, "", err)
		}
		if !statusesAlreadyApplied {
			if err := startAttempt(progress.CursorEnvelope); err != nil {
				return PersonRunResult{}, err
			}
			if err := applyStatusOnly(progress.CursorEnvelope, progress.EvidenceStatusChanges); err != nil {
				return PersonRunResult{}, err
			}
			refreshed, refreshErr := discoverAssembly(cursors, discoveryLimit, forcedBackstop)
			if refreshErr != nil {
				return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, nil, nil, refreshErr, resolvedAt)
			}
			if !reflect.DeepEqual(refreshed.CursorEnvelope, progress.CursorEnvelope) ||
				!reflect.DeepEqual(refreshed.EvidenceStatusChanges, progress.EvidenceStatusChanges) {
				return PersonRunResult{}, w.deferAttempt(ctx, lease, attemptID, resolvedAt)
			}
			progress = refreshed
			assembly, err = buildPacket(cursors, progress, forcedBackstop)
			if err != nil {
				return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, nil, nil, err, resolvedAt)
			}
			assembly.EvidenceStatusChanges = nil
			statusOnlyBeforePacket = true
			statusesAlreadyApplied = true
		}
	}
	if !statusOnlyBeforePacket {
		assembly, err = buildPacket(cursors, progress, forcedBackstop)
		if err != nil && !errors.Is(err, ErrNoChangedSeed) {
			return PersonRunResult{}, w.failClaim(ctx, lease, "", err)
		}
		if statusesAlreadyApplied {
			assembly.EvidenceStatusChanges = nil
		}
	}
	deferredCursorWork := false
	selectedCursors, progressLimit := cursors, discoveryLimit
	if len(assembly.Batches) > maxBatches {
		bounded := false
		for index := range cursors {
			candidate, candidateErr := buildAssembly(cursors[index:index+1], 0, forcedBackstop)
			if candidateErr != nil && !errors.Is(candidateErr, ErrNoChangedSeed) {
				return PersonRunResult{}, failAttemptOrClaim(candidateErr)
			}
			if len(candidate.CursorEnvelope) == 0 {
				continue
			}
			if len(candidate.Batches) > maxBatches {
				candidate, candidateErr = buildAssembly(cursors[index:index+1], 1, forcedBackstop)
				progressLimit = 1
				if candidateErr != nil && !errors.Is(candidateErr, ErrNoChangedSeed) {
					return PersonRunResult{}, failAttemptOrClaim(candidateErr)
				}
			}
			if len(candidate.Batches) > maxBatches {
				return PersonRunResult{}, failAttemptOrClaim(
					errors.New("person sweep assembly exceeded its request batch limit"))
			}
			assembly, bounded = candidate, true
			selectedCursors = cursors[index : index+1]
			deferredCursorWork = true
			break
		}
		if !bounded {
			return PersonRunResult{}, failAttemptOrClaim(
				errors.New("person sweep assembly could not select bounded cursor progress"))
		}
	}
	// Narrowing rediscovers the selected lane, so its changes can repeat ones a
	// status phase already committed. Drop them when all are committed. A change
	// found after this attempt's status phase defers the attempt; on a retry the
	// status phase below applies it.
	if len(assembly.EvidenceStatusChanges) > 0 && (attemptStarted || statusesAlreadyApplied) {
		applied, statusErr := w.Sink.PersonSweepEvidenceStatusesApplied(
			ctx, lease.PersonID, assembly.EvidenceStatusChanges)
		if statusErr != nil {
			return PersonRunResult{}, failAttemptOrClaim(statusErr)
		}
		if applied {
			assembly.EvidenceStatusChanges = nil
		} else if attemptStarted {
			return PersonRunResult{}, w.deferAttempt(ctx, lease, attemptID, resolvedAt)
		}
	}
	if attemptStarted {
		selectedHash, hashErr := personSweepAttemptEnvelopeHash(assembly.CursorEnvelope)
		if hashErr != nil {
			return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, nil, nil, hashErr, resolvedAt)
		}
		if selectedHash != attemptEnvelopeHash {
			if err := w.workStore().RebindPersonSweepAttempt(ctx, lease, attemptID, assembly.CursorEnvelope); err != nil {
				return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, nil, nil, err, resolvedAt)
			}
			attemptEnvelopeHash = selectedHash
		}
	}
	if len(assembly.CursorEnvelope) == 0 {
		if !plan.run {
			// A queued brief can become ineligible while waiting to retry. With
			// extraction caught up, finish the idle claim without an inference
			// attempt. The store preserves work that arrived during assembly.
			if err := w.workStore().CompleteIdlePersonSweep(ctx, lease, ProgramFingerprint(), catalog.Fingerprint); err != nil {
				return PersonRunResult{}, failAttemptOrClaim(err)
			}
			return PersonRunResult{PersonID: lease.PersonID, ProjectedWrites: recheck.ProjectionRowsWritten}, nil
		}
		return PersonRunResult{}, failAttemptOrClaim(
			errors.New("person sweep assembly has no cursor progress"))
	}
	sourceCursors, sourceHash, err := PersonFactSourceCursors(assembly.CursorEnvelope)
	if err != nil {
		return PersonRunResult{}, failAttemptOrClaim(err)
	}
	advances, err := cursorAdvances(assembly.CursorEnvelope, cursors, sourceHash)
	if err != nil {
		return PersonRunResult{}, failAttemptOrClaim(err)
	}
	if attemptStarted {
		attemptHash, err := personSweepAttemptEnvelopeHash(assembly.CursorEnvelope)
		if err != nil {
			return PersonRunResult{}, failAttemptOrClaim(err)
		}
		if attemptEnvelopeHash != attemptHash {
			return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, nil, nil,
				errors.New("person sweep status phase changed its attempt cursor envelope"), resolvedAt)
		}
	} else if err := startAttempt(assembly.CursorEnvelope); err != nil {
		return PersonRunResult{}, err
	}

	// Extraction packets must see retractions in the profile before preparation,
	// even when the evidence backs no current value. Brief packets read archive
	// messages, so work without extraction keeps its single completion phase.
	if len(assembly.Batches) > 0 && hasEvidenceRetraction(assembly.EvidenceStatusChanges) {
		if err := applyStatusOnly(assembly.CursorEnvelope, assembly.EvidenceStatusChanges); err != nil {
			return PersonRunResult{}, err
		}
		rebuilt, buildErr := buildAssembly(selectedCursors, progressLimit, forcedBackstop)
		if buildErr != nil {
			return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, nil, nil, buildErr, resolvedAt)
		}
		// A new journal range needs its own status phase. Leave it queued for
		// retry rather than sending a packet over unapplied retractions.
		if !reflect.DeepEqual(rebuilt.CursorEnvelope, assembly.CursorEnvelope) ||
			!reflect.DeepEqual(rebuilt.EvidenceStatusChanges, assembly.EvidenceStatusChanges) {
			return PersonRunResult{}, w.deferAttempt(ctx, lease, attemptID, resolvedAt)
		}
		assembly = rebuilt
		assembly.EvidenceStatusChanges = nil
	}

	reservations := make([]BudgetReservation, 0, len(assembly.Batches)+2)
	admitted := make([]sweepProviderCall, 0, len(assembly.Batches))
	accounting := &sweepCallAccounting{budget: w.Config.Budgets}
	claims := make([]personfacts.ProposedClaim, 0)
	// Prepare and reserve the whole immutable request set before the first paid
	// provider call. A later batch must never discover a run/person/day budget
	// violation after an earlier batch has already crossed the network boundary.
	for _, batch := range assembly.Batches {
		renewed, renewErr := w.workStore().RenewPersonSweep(ctx, lease, w.Config.LeaseDuration)
		if renewErr != nil {
			return PersonRunResult{}, w.finalizePreflightFailure(ctx, lease, attemptID, reservations,
				accounting.completedUsage, renewErr, resolvedAt)
		}
		if renewed == nil {
			return PersonRunResult{}, w.finalizePreflightFailure(ctx, lease, attemptID, reservations,
				accounting.completedUsage, ErrLeaseLost, resolvedAt)
		}
		lease = *renewed
		prepared, prepareErr := w.Runner.PrepareStructured(ctx, batch.Request)
		if prepareErr != nil {
			return PersonRunResult{}, w.finalizePreflightFailure(ctx, lease, attemptID, reservations,
				accounting.completedUsage, prepareErr, resolvedAt)
		}
		estimate, estimateErr := EstimateWireTokenReservation(
			prepared.WireRequest(), batch.Request.MaxOutputTokens)
		if estimateErr != nil {
			return PersonRunResult{}, w.finalizePreflightFailure(ctx, lease, attemptID, reservations,
				accounting.completedUsage, estimateErr, resolvedAt)
		}
		estimatedCost, estimateErr := EstimateCostMicroUSD(estimate, w.Config.Budgets)
		if estimateErr != nil {
			return PersonRunResult{}, w.finalizePreflightFailure(ctx, lease, attemptID, reservations,
				accounting.completedUsage, estimateErr, resolvedAt)
		}
		reservation, reserveErr := w.workStore().ReservePersonSweepBudget(ctx, BudgetReservationRequest{
			RunID: runID, AttemptID: attemptID, BatchOrdinal: batch.Ordinal, CallOrdinal: 0,
			Purpose:  ProviderCallPurposePrimary,
			PersonID: lease.PersonID, ProviderFingerprint: profile.Fingerprint,
			UTCDate: resolvedAt.UTC().Format(time.DateOnly), InputHash: prepared.WireSHA256(),
			ItemCount: len(batch.Packet.Seeds) + len(batch.Packet.Context), EstimatedRequests: 1,
			EstimatedInputTokens: estimate.InputTokens, EstimatedOutputTokens: estimate.OutputTokens,
			EstimatedCostMicroUSD: estimatedCost, Budget: w.Config.Budgets,
		})
		if reserveErr != nil {
			return PersonRunResult{}, w.finalizePreflightFailure(ctx, lease, attemptID, reservations,
				accounting.completedUsage, reserveErr, resolvedAt)
		}
		reservations = append(reservations, reservation)
		admitted = append(admitted, sweepProviderCall{batch: batch, prepared: prepared,
			estimate: estimate, estimatedCost: estimatedCost, reservation: reservation,
			callOrdinal: 0, purpose: ProviderCallPurposePrimary})
	}
	executions := make([]StructuredExecutionSession, len(admitted))
	primaryCalls := make([]PreparedStructuredCall, len(admitted))
	for index := range admitted {
		execution, beginErr := w.Runner.BeginStructuredExecution(ctx, admitted[index].prepared)
		if beginErr != nil {
			return PersonRunResult{}, w.finalizePreflightFailure(ctx, lease, attemptID,
				reservations, accounting.completedUsage, beginErr, resolvedAt)
		}
		primaryCall, callErr := execution.PrimaryCall(admitted[index].prepared)
		if callErr != nil {
			return PersonRunResult{}, w.finalizePreflightFailure(ctx, lease, attemptID,
				reservations, accounting.completedUsage, callErr, resolvedAt)
		}
		executions[index] = execution
		primaryCalls[index] = primaryCall
	}
	for primaryIndex, primary := range admitted {
		execution := executions[primaryIndex]
		call := primary
		preparedCall := primaryCalls[primaryIndex]
		for {
			renewed, renewErr := w.workStore().RenewPersonSweep(ctx, lease, w.Config.LeaseDuration)
			if renewErr != nil {
				return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
					accounting.completedUsage, renewErr, resolvedAt)
			}
			if renewed == nil {
				return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
					accounting.completedUsage, ErrLeaseLost, resolvedAt)
			}
			lease = *renewed
			started := w.now()
			var response StructuredResponse
			var runErr error
			marked := false
			lease, response, runErr = w.runPreparedWithLeaseHeartbeat(ctx, lease,
				func(markCtx context.Context) error {
					if markErr := w.workStore().MarkPersonSweepBudgetStarted(markCtx, call.reservation, lease); markErr != nil {
						return markErr
					}
					marked = true
					return nil
				}, preparedCall)
			if !marked {
				_ = w.workStore().ReleasePersonSweepBudget(ctx, call.reservation)
				return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
					accounting.completedUsage, runErr, resolvedAt)
			}
			latency := max(time.Duration(0), w.now().Sub(started))
			if structuredResponseCompleted(response) {
				if recordErr := accounting.record(call, response, latency); recordErr != nil {
					return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
						accounting.completedUsage, recordErr, resolvedAt)
				}
			}

			var failure *ValidationFailure
			if runErr != nil {
				if !errors.As(runErr, &failure) || call.callOrdinal != 0 || failure.repair {
					return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
						accounting.completedUsage, runErr, resolvedAt)
				}
			} else {
				parsed, parseErr := ParseExtraction(response.Output, call.batch, profile)
				if parseErr == nil {
					if verifyErr := w.verifyPacketSources(ctx, lease.PersonID, primary.batch.Packet); verifyErr != nil {
						return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
							accounting.completedUsage, verifyErr, resolvedAt)
					}
					claims = append(claims, parsed...)
					break
				}
				if call.callOrdinal != 0 {
					failure = newValidationFailure(response.Output,
						"candidate failed extraction semantics", true)
					return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
						accounting.completedUsage, failure, resolvedAt)
				}
				semanticFailure, semanticErr := execution.SemanticValidationFailure(response)
				if semanticErr != nil {
					return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
						accounting.completedUsage, semanticErr, resolvedAt)
				}
				failure = &semanticFailure
			}

			// Other saves can edit or remove source messages while the primary
			// call is waiting on the provider. Do not pay for a repair request
			// against text that no longer matches the archive.
			if verifyErr := w.verifyPacketSources(ctx, lease.PersonID, primary.batch.Packet); verifyErr != nil {
				return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
					accounting.completedUsage, verifyErr, resolvedAt)
			}
			repair, repairErr := execution.PrepareRepair(*failure)
			if repairErr != nil {
				return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
					accounting.completedUsage, repairErr, resolvedAt)
			}
			repairCall, repairErr := execution.RepairCall(repair)
			if repairErr != nil {
				return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
					accounting.completedUsage, repairErr, resolvedAt)
			}
			repairEstimate, estimateErr := EstimateWireTokenReservation(
				repair.WireRequest(), primary.batch.Request.MaxOutputTokens)
			if estimateErr != nil {
				return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
					accounting.completedUsage, estimateErr, resolvedAt)
			}
			repairCost, estimateErr := EstimateCostMicroUSD(repairEstimate, w.Config.Budgets)
			if estimateErr != nil {
				return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
					accounting.completedUsage, estimateErr, resolvedAt)
			}
			repairReservation, reserveErr := w.workStore().ReservePersonSweepBudget(ctx, BudgetReservationRequest{
				RunID: runID, AttemptID: attemptID, BatchOrdinal: primary.batch.Ordinal,
				CallOrdinal: 1, Purpose: ProviderCallPurposeRepair,
				PersonID: lease.PersonID, ProviderFingerprint: profile.Fingerprint,
				UTCDate: resolvedAt.UTC().Format(time.DateOnly), InputHash: repair.WireSHA256(),
				ItemCount:         len(primary.batch.Packet.Seeds) + len(primary.batch.Packet.Context),
				EstimatedRequests: 1, EstimatedInputTokens: repairEstimate.InputTokens,
				EstimatedOutputTokens: repairEstimate.OutputTokens,
				EstimatedCostMicroUSD: repairCost, Budget: w.Config.Budgets,
			})
			if reserveErr != nil {
				return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
					accounting.completedUsage, reserveErr, resolvedAt)
			}
			reservations = append(reservations, repairReservation)
			call = sweepProviderCall{batch: primary.batch, prepared: repair, estimate: repairEstimate,
				estimatedCost: repairCost, reservation: repairReservation,
				callOrdinal: 1, purpose: ProviderCallPurposeRepair}
			preparedCall = repairCall
		}
	}
	// The brief closes the attempt: it summarizes the person's most recent
	// stretch of interaction, so it runs after every extraction batch and takes
	// the next batch ordinal. A brief failure never rolls back the extraction.
	var brief *BriefResult
	var briefPacket EvidencePacket
	var briefFailure FailureClass
	if plan.run {
		var fatal error
		brief, briefPacket, briefFailure, lease, fatal = w.runBriefCall(ctx, briefCall{
			runID: runID, attemptID: attemptID, lease: lease, profile: profile,
			catalog: catalog, resolvedAt: resolvedAt, plan: plan,
			batchOrdinal: len(assembly.Batches),
		}, accounting, &reservations)
		if fatal != nil {
			return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
				accounting.completedUsage, fatal, resolvedAt)
		}
	}

	provider, model := string(profile.Protocol), profile.Model
	providerVersion, modelVersion := accounting.providerVersion, accounting.modelVersion
	if len(accounting.completedBatches) == 0 {
		provider, providerVersion = StatusOnlyProvider, StatusOnlyProviderVersion
		model, modelVersion = StatusOnlyModel, StatusOnlyModelVersion
		claims = nil
	}
	generation := personfacts.GenerationInput{PersonID: lease.PersonID,
		SourceCursors: sourceCursors, ProgramID: ExtractionProgramID,
		ProgramVersion: ExtractionProgramVersion, ProgramFingerprint: ProgramFingerprint(),
		CatalogFingerprint: catalog.Fingerprint, Provider: provider, ProviderVersion: providerVersion,
		Model: model, ModelVersion: modelVersion, ResolvedAt: resolvedAt,
		Policy: personfacts.PolicyContext{AllowSensitive: profile.AllowSensitive,
			ProviderPolicyFingerprint: profile.Fingerprint}, Claims: claims,
		EvidenceStatusChanges: assembly.EvidenceStatusChanges}
	renewed, renewErr := w.workStore().RenewPersonSweep(ctx, lease, w.Config.LeaseDuration)
	if renewErr != nil {
		return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
			accounting.completedUsage, renewErr, resolvedAt)
	}
	if renewed == nil {
		return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
			accounting.completedUsage, ErrLeaseLost, resolvedAt)
	}
	lease = *renewed
	completedAt := w.now()
	var briefRetryAt time.Time
	if briefFailure != "" {
		briefRetryAt = completedAt.Add(personSweepRetryDelay(attemptID, lease.AttemptCount, 0,
			w.Config.RetryBase, w.Config.RetryMax))
	}
	applyRequest := ApplyRequest{Lease: lease, RunID: runID,
		AttemptID: attemptID, Generation: generation, CursorEnvelope: assembly.CursorEnvelope,
		Batches: accounting.completedBatches, Usage: accounting.totalUsage,
		Budget: w.Config.Budgets, CursorAdvances: advances,
		DeferredCursorWork: deferredCursorWork, Brief: brief, BriefFailureClass: briefFailure,
		BriefRetryAt: briefRetryAt, CompletedAt: completedAt}
	var apply ApplyResult
	applyErr := w.withOperationGate(ctx, func() error {
		// Verify under the operation gate that no sent source changed during
		// the provider call before committing extraction or brief results.
		// When a brief ran after extraction, extraction batches were already
		// verified when their calls finished and ApplyPersonSweep aligns every
		// claim citation under the gate, so a change during the brief call
		// drops only the brief rather than rolling back completed extraction.
		if !plan.run {
			for _, batch := range admitted {
				if err := w.verifyPacketSources(ctx, lease.PersonID, batch.batch.Packet); err != nil {
					return err
				}
			}
		}
		if applyRequest.Brief != nil {
			if err := w.verifyPacketSources(withBriefEmailPins(ctx, w.briefEmailPins()), lease.PersonID, briefPacket); err != nil {
				if errors.Is(err, ErrPersonSweepSourceChanged) {
					// Preserve extraction and let the normal brief-only retry
					// rebuild the brief against the updated archive.
					briefFailure = briefFailureClass(err)
					applyRequest.Brief = nil
					applyRequest.BriefFailureClass = briefFailure
					applyRequest.BriefRetryAt = completedAt.Add(personSweepRetryDelay(attemptID,
						lease.AttemptCount, 0, w.Config.RetryBase, w.Config.RetryMax))
				} else {
					return err
				}
			}
		}
		var err error
		apply, err = w.Sink.ApplyPersonSweep(ctx, applyRequest)
		if applyRequest.Brief != nil && (errors.Is(err, ErrBriefEventEvidenceChanged) ||
			errors.Is(err, ErrBriefEventMemoryChanged)) {
			// The first apply refused before writing. Preserve paid usage and
			// extraction, and let the normal brief-only retry retain its work.
			briefFailure = briefFailureClass(err)
			applyRequest.Brief = nil
			applyRequest.BriefFailureClass = briefFailure
			applyRequest.BriefRetryAt = completedAt.Add(personSweepRetryDelay(attemptID,
				lease.AttemptCount, 0, w.Config.RetryBase, w.Config.RetryMax))
			apply, err = w.Sink.ApplyPersonSweep(ctx, applyRequest)
		}
		return err
	})
	if applyErr != nil {
		return PersonRunResult{}, w.finalizeFailure(ctx, lease, attemptID, reservations,
			accounting.completedUsage, applyErr, resolvedAt)
	}
	return PersonRunResult{PersonID: lease.PersonID, AttemptID: attemptID,
		ProjectedWrites: apply.AttemptProjectedWrites, BriefVersion: apply.Mutations.BriefVersion,
		BriefFailureClass: briefFailure,
		CursorAdvances:    advances, Usage: accounting.totalUsage}, nil
}

func hasEvidenceRetraction(changes []personfacts.EvidenceStatusChange) bool {
	for _, change := range changes {
		if !change.Supported {
			return true
		}
	}
	return false
}

type leaseHeartbeatResult struct {
	lease Lease
	err   error
}

// errLeaseHeartbeat distinguishes renewal failures from provider call errors.
// Even a transient store error leaves lease ownership uncertain for this attempt.
var errLeaseHeartbeat = errors.New("person sweep lease heartbeat failed")

// holdLease renews lease in the background until the returned release
// function runs. Assembly alone can outlast a lease on a large archive, and an
// expired lease lets another claim take the person while this one still works
// on it. Renewal never outlives the person's work, so a worker that dies still
// gives the person up when its lease ends.
//
// The returned context is canceled only when the store reports the lease
// lost. Any other renewal error is retried on the next tick: a renewal can
// wait behind this worker's own save, which locks the work row, until a
// database timeout ends it, and canceling then would roll back the save. Every
// write checks the lease, so a lease that expires between ticks is caught by
// the next renewal or write.
func (w *Worker) holdLease(ctx context.Context, lease Lease) (context.Context, func()) {
	leaseCtx, cancel := context.WithCancelCause(ctx)
	stop := make(chan struct{})
	done := make(chan struct{})
	interval := max(time.Millisecond, w.Config.LeaseDuration/3)
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-leaseCtx.Done():
				return
			case <-ticker.C:
				renewed, err := w.workStore().RenewPersonSweep(leaseCtx, lease, w.Config.LeaseDuration)
				if err == nil && renewed != nil {
					lease = *renewed
					continue
				}
				if err == nil || errors.Is(err, ErrLeaseLost) {
					cancel(fmt.Errorf("%w: %w", errLeaseHeartbeat, ErrLeaseLost))
					return
				}
			}
		}
	}()
	return leaseCtx, func() {
		close(stop)
		// Cancel first so a renewal waiting on the database returns now.
		cancel(nil)
		<-done
	}
}

func (w *Worker) runPreparedWithLeaseHeartbeat(
	ctx context.Context,
	lease Lease,
	markStarted func(context.Context) error,
	call PreparedStructuredCall,
) (Lease, StructuredResponse, error) {
	heartbeatCtx, cancel := context.WithCancel(ctx)
	stop := make(chan struct{})
	result := make(chan leaseHeartbeatResult, 1)
	interval := max(time.Millisecond, w.Config.LeaseDuration/3)
	go func(current Lease) {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				result <- leaseHeartbeatResult{lease: current}
				return
			case <-ticker.C:
				renewed, err := w.workStore().RenewPersonSweep(heartbeatCtx, current, w.Config.LeaseDuration)
				if err != nil || renewed == nil {
					select {
					case <-stop:
						result <- leaseHeartbeatResult{lease: current}
					default:
						if err == nil {
							err = ErrLeaseLost
						}
						result <- leaseHeartbeatResult{lease: current, err: err}
					}
					cancel()
					return
				}
				current = *renewed
			}
		}
	}(lease)
	response, runErr := call.Execute(heartbeatCtx, markStarted)
	close(stop)
	cancel()
	heartbeat := <-result
	if heartbeat.err != nil {
		return heartbeat.lease, response, fmt.Errorf("%w: %w", errLeaseHeartbeat, heartbeat.err)
	}
	return heartbeat.lease, response, runErr
}

func (w *Worker) ready(ctx context.Context) (ProviderProfile, personfacts.Catalog, time.Time, error) {
	if w.Store == nil || w.Source == nil || w.Sink == nil || w.Runner == nil || w.Catalog == nil ||
		w.Clock == nil || w.NewID == nil || strings.TrimSpace(w.WorkerID) == "" {
		return ProviderProfile{}, personfacts.Catalog{}, time.Time{}, errors.New("person sweep worker dependencies are incomplete")
	}
	profile, err := w.Config.Profile()
	if err != nil {
		return ProviderProfile{}, personfacts.Catalog{}, time.Time{}, err
	}
	if w.Config.ContextPerTarget > 0 && w.Context == nil {
		return ProviderProfile{}, personfacts.Catalog{}, time.Time{},
			errors.New("person sweep worker context retriever is required")
	}
	catalog, err := w.Catalog.BuildPersonFactCatalogContext(ctx, profile.AllowSensitive)
	if err != nil {
		return ProviderProfile{}, personfacts.Catalog{}, time.Time{}, err
	}
	return profile, catalog, w.now(), nil
}

func (w *Worker) now() time.Time { return w.Clock().UTC() }

func (w *Worker) reconcile(ctx context.Context, profile ProviderProfile,
	catalog personfacts.Catalog, now time.Time, request RunRequest,
) error {
	after := int64(0)
	for {
		page, err := w.workStore().ReconcilePersonSweepWorkContext(ctx, GapRequest{
			ProgramFingerprint: ProgramFingerprint(), CatalogFingerprint: catalog.Fingerprint,
			SourceLanes: profile.AllowedSources, AfterPersonID: after, PersonID: request.PersonID,
			Limit: w.Config.WorkBatchSize, Now: now, BackstopInterval: w.Config.BackstopInterval,
			ForceBackstop: request.Mode == RunBackstop,
		})
		if err != nil {
			return err
		}
		if page.PeopleScanned == 0 || page.NextPersonID <= after {
			return nil
		}
		// Brief cadence and enrollment can become due without an extraction
		// cursor gap. Reuse this tracked-person page to publish eligible work,
		// leaving the bounded backstop fallback to the person actually claimed.
		if w.Config.Brief.IsEnabled() && w.Brief != nil && w.Archive != nil &&
			request.Brief.normalized() != BriefModeSkip && !w.forcedSinglePersonBrief(request) {
			for _, personID := range page.PersonIDs {
				if request.PersonID > 0 && personID != request.PersonID {
					continue
				}
				plan, err := w.planPersonBrief(ctx, personID, request.Brief, profile, now)
				if err != nil {
					return fmt.Errorf("plan person %d brief work: %w", personID, err)
				}
				withdraw := plan.retireOnly || len(plan.emailCheck.Withdrawn) > 0
				if plan.run || plan.retireVersion > 0 {
					// An enrolled person with no admissible text never produces a
					// version. Check the bounded window before publishing work so
					// such a person does not repeat backstop extraction every tick.
					var window BriefWindow
					err := plan.preflightFailure
					if err == nil && !withdraw {
						window, err = BuildBriefWindow(ctx, w.Archive,
							w.briefWindowRequest(personID, catalog, profile, plan, 0))
					}
					if errors.Is(err, ErrNoBriefEvidence) && plan.retireVersion == 0 {
						continue
					}
					if err == nil && !plan.run && !withdraw && !briefEventMemoryChanged(plan, window) {
						continue
					}
					if ctx.Err() != nil {
						return ctx.Err()
					}
					// Other window failures belong to this person's attempt. The
					// normal brief call records them without blocking extraction
					// for everyone else in the run.
					if _, err := w.workStore().EnsurePersonSweepWork(ctx, personID, false); err != nil {
						return fmt.Errorf("publish person %d brief work: %w", personID, err)
					}
				}
			}
		}
		after = page.NextPersonID
	}
}

func cursorAdvances(envelope []GenerationCursor, cursors []Cursor, hash string) ([]CursorAdvance, error) {
	byKey := make(map[CursorKey]Cursor, len(cursors))
	for _, cursor := range cursors {
		byKey[cursor.Key] = cursor
	}
	result := make([]CursorAdvance, 0, len(envelope))
	for _, item := range envelope {
		current, ok := byKey[item.Key]
		if !ok {
			return nil, errors.New("person sweep generation cursor has no durable cursor")
		}
		advance := CursorAdvance{Key: item.Key, Mode: item.Mode, EnvelopeHash: hash}
		switch item.Mode {
		case GenerationCursorOptimistic:
			advance.ExpectedSequence, advance.NextSequence = item.CursorFrom, item.CursorThrough
		case GenerationCursorReconciliation:
			advance.ExpectedSequence, advance.NextSequence = current.OptimisticSequence, current.OptimisticSequence
			advance.ExpectedReconcileKey, advance.NextReconcileKey = item.ReconcileFromKey, item.ReconcileToKey
			advance.ReconciliationDone = item.ReconcileToKey >= current.ReconcileUpperKey
		case GenerationCursorBackstop:
			advance.ExpectedSequence, advance.NextSequence = current.OptimisticSequence, current.OptimisticSequence
			advance.ExpectedReconcileKey, advance.NextReconcileKey = item.ReconcileFromKey, item.ReconcileToKey
			advance.ExpectedBackstopUpperKey = current.BackstopUpperKey
			advance.CapturedBackstopUpperKey = item.BackstopUpperKey
			advance.BackstopComplete = item.ReconcileToKey == item.BackstopUpperKey
		default:
			return nil, errors.New("person sweep generation cursor has unknown mode")
		}
		result = append(result, advance)
	}
	return result, nil
}

type invalidOutputError struct{ error }

func (w *Worker) finalizeFailure(ctx context.Context, lease Lease, attemptID string,
	reservations []BudgetReservation, completed []CompletedUsage, cause error,
	startedAt time.Time,
) error {
	cause = withLeaseHeartbeatCause(ctx, cause)
	class, retryAfter := classifyPersonSweepFailure(cause)
	now := w.now()
	retryAt := now.Add(personSweepRetryDelay(attemptID, lease.AttemptCount, retryAfter,
		w.Config.RetryBase, w.Config.RetryMax))
	cleanupCtx, cancel := personSweepCleanupContext(ctx)
	defer cancel()
	err := w.workStore().FinalizePersonSweepFailure(cleanupCtx, FailureFinalization{Lease: lease,
		AttemptID: attemptID, Class: class, RetryAt: retryAt,
		Reservations: append([]BudgetReservation(nil), reservations...),
		Completed:    append([]CompletedUsage(nil), completed...), FinalizedAt: now})
	if err != nil {
		return errors.Join(cause, err)
	}
	_ = startedAt
	return cause
}

func (w *Worker) finalizePreflightFailure(ctx context.Context, lease Lease, attemptID string,
	reservations []BudgetReservation, completed []CompletedUsage, cause error,
	startedAt time.Time,
) error {
	cleanupCtx, cancel := personSweepCleanupContext(ctx)
	defer cancel()
	var releaseErr error
	for _, reservation := range reservations {
		releaseErr = errors.Join(releaseErr,
			w.workStore().ReleasePersonSweepBudget(cleanupCtx, reservation))
	}
	return w.finalizeFailure(ctx, lease, attemptID, reservations, completed,
		errors.Join(cause, releaseErr), startedAt)
}

// deferAttempt cancels a pre-provider attempt and leaves its work immediately
// claimable. If the store cannot defer it, the attempt is finalized as failed
// so the run can still finish.
func (w *Worker) deferAttempt(ctx context.Context, lease Lease, attemptID string, startedAt time.Time) error {
	cleanupCtx, cancel := personSweepCleanupContext(ctx)
	defer cancel()
	if err := w.workStore().DeferPersonSweepAttempt(cleanupCtx, lease, attemptID, w.now()); err != nil {
		return w.finalizeFailure(ctx, lease, attemptID, nil, nil, err, startedAt)
	}
	return ErrPersonSweepDeferred
}

func (w *Worker) failClaim(ctx context.Context, lease Lease, attemptID string, cause error) error {
	cause = withLeaseHeartbeatCause(ctx, cause)
	if w.Store == nil || w.Clock == nil {
		return cause
	}
	class, retryAfter := classifyPersonSweepFailure(cause)
	now := w.now()
	retryAt := now.Add(personSweepRetryDelay(attemptID, lease.AttemptCount, retryAfter,
		w.Config.RetryBase, w.Config.RetryMax))
	cleanupCtx, cancel := personSweepCleanupContext(ctx)
	defer cancel()
	if err := w.workStore().FailPersonSweepWork(cleanupCtx, WorkFailure{Lease: lease,
		AttemptID: attemptID, Class: class, RetryAt: retryAt}); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

// withLeaseHeartbeatCause names a failed lease renewal as the reason work
// stopped when that renewal is what canceled ctx. Otherwise the failure reads
// as a plain cancellation and is classified as a timeout.
func withLeaseHeartbeatCause(ctx context.Context, cause error) error {
	heartbeat := context.Cause(ctx)
	if !errors.Is(heartbeat, errLeaseHeartbeat) || errors.Is(cause, errLeaseHeartbeat) {
		return cause
	}
	return fmt.Errorf("%w: %w", heartbeat, cause)
}

func personSweepCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), personSweepCleanupTimeout)
}

func classifyPersonSweepFailure(err error) (FailureClass, time.Duration) {
	var provider *ProviderError
	var invalid invalidOutputError
	switch {
	case errors.Is(err, ErrPersonSweepConsentRevoked), errors.Is(err, ErrSharedOfferUnavailable):
		return FailurePolicy, 0
	case errors.Is(err, ErrBudgetExceeded), errors.Is(err, ErrBudgetOverflow):
		return FailureBudget, 0
	case errors.Is(err, ErrLeaseLost):
		return FailureLeaseLost, 0
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), errors.Is(err, ErrOperationGateBusy):
		return FailureTimeout, 0
	case errors.Is(err, ErrInvalidStructuredOutput), errors.Is(err, ErrPersonSweepSourceChanged), errors.As(err, &invalid):
		return FailureInvalidOutput, 0
	case errors.As(err, &provider):
		if provider.StatusCode == http.StatusTooManyRequests {
			return FailureRateLimited, provider.RetryAfter
		}
		return FailureProviderHTTP, provider.RetryAfter
	default:
		return FailureInternal, 0
	}
}

func structuredResponseCompleted(response StructuredResponse) bool {
	return len(response.Output) > 0 || response.ProviderRequestID != "" ||
		response.ProviderVersion != "" || response.ModelVersion != "" ||
		response.Usage != (TokenUsage{}) || response.UsageKnown
}

func accountableTokenUsage(usage TokenUsage) TokenUsage {
	return TokenUsage{InputTokens: max(int64(0), usage.InputTokens),
		OutputTokens: max(int64(0), usage.OutputTokens)}
}

func accountCompletedProviderCall(
	response StructuredResponse,
	reserved TokenUsage,
	reservedCost int64,
	budget BudgetConfig,
) (Usage, int64, error) {
	if response.Usage.InputTokens < 0 || response.Usage.OutputTokens < 0 {
		return Usage{}, 0, errors.New("provider returned negative token usage")
	}
	if !response.UsageKnown {
		return Usage{Requests: 1, InputTokens: reserved.InputTokens,
			OutputTokens: reserved.OutputTokens, EstimatedCostMicroUSD: reservedCost}, reservedCost, nil
	}
	reconciled := TokenUsage{
		InputTokens:  max(reserved.InputTokens, response.Usage.InputTokens),
		OutputTokens: max(reserved.OutputTokens, response.Usage.OutputTokens),
	}
	reconciledCost, err := EstimateCostMicroUSD(reconciled, budget)
	if err != nil {
		return Usage{}, 0, err
	}
	return Usage{Requests: 1, InputTokens: reconciled.InputTokens,
		OutputTokens:          reconciled.OutputTokens,
		EstimatedCostMicroUSD: reconciledCost}, reconciledCost, nil
}

func personSweepRetryDelay(attemptID string, attempt int, retryAfter, base, maximum time.Duration) time.Duration {
	if base <= 0 || maximum <= 0 {
		return 0
	}
	digest := sha256.Sum256([]byte(attemptID))
	jitterNanos := binary.BigEndian.Uint64(digest[:8]) % uint64(base)
	// #nosec G115 -- modulo by a positive time.Duration bounds this to MaxInt64.
	jitter := time.Duration(jitterNanos)
	delay := base
	for i := 0; i < attempt && delay < maximum; i++ {
		if delay > maximum/2 {
			delay = maximum
		} else {
			delay *= 2
		}
	}
	if delay < maximum {
		if jitter > maximum-delay {
			delay = maximum
		} else {
			delay += jitter
		}
	}
	if retryAfter > delay {
		delay = retryAfter
	}
	if delay > maximum || delay < 0 {
		return maximum
	}
	return delay
}

// sweepProviderCall is one admitted provider call: the batch it summarizes, the
// exact prepared request, the reservation it holds, and its call coordinate.
type sweepProviderCall struct {
	batch         PacketBatch
	prepared      PreparedStructuredRequest
	estimate      TokenUsage
	estimatedCost int64
	reservation   BudgetReservation
	callOrdinal   int
	purpose       string
}

// sweepCallAccounting is the usage every call in one attempt contributes to.
// The extraction batches and the brief share it so the attempt reports one
// provider identity and one usage total.
type sweepCallAccounting struct {
	budget           BudgetConfig
	completedUsage   []CompletedUsage
	completedBatches []CompletedBatch
	totalUsage       Usage
	providerVersion  string
	modelVersion     string
}

// record validates and accounts a completed call before recording anything. A
// response rejected below is untrusted, and a completed usage record derived
// from it would either fail failure finalization outright (stranding the
// attempt and lease until expiry) or write untrusted values into durable
// history. Finalizing without a record lets the store conservatively charge the
// reservation instead.
func (a *sweepCallAccounting) record(
	call sweepProviderCall, response StructuredResponse, latency time.Duration,
) error {
	if response.Usage.InputTokens < 0 || response.Usage.OutputTokens < 0 {
		return invalidOutputError{errors.New("provider returned negative token usage")}
	}
	if !canonicalProviderIdentity(response.ProviderVersion) ||
		!canonicalProviderIdentity(response.ModelVersion) ||
		!IsSafeProviderMetadata(response.ProviderRequestID) {
		return invalidOutputError{errors.New("provider returned unsafe identity metadata")}
	}
	if a.providerVersion == "" {
		a.providerVersion, a.modelVersion = response.ProviderVersion, response.ModelVersion
	} else if a.providerVersion != response.ProviderVersion || a.modelVersion != response.ModelVersion {
		return invalidOutputError{errors.New("provider call identities differ")}
	}
	accounted, actualCost, err := accountCompletedProviderCall(
		response, call.estimate, call.estimatedCost, a.budget)
	if err != nil {
		return err
	}
	accountedTotal, err := a.totalUsage.Add(accounted)
	if err != nil {
		return err
	}
	a.completedUsage = append(a.completedUsage, CompletedUsage{
		BatchOrdinal: call.batch.Ordinal, CallOrdinal: call.callOrdinal, Purpose: call.purpose,
		ProviderRequestID: response.ProviderRequestID, Usage: accountableTokenUsage(response.Usage),
		UsageKnown: response.UsageKnown, Latency: latency,
	})
	a.completedBatches = append(a.completedBatches, CompletedBatch{
		Ordinal: call.batch.Ordinal, CallOrdinal: call.callOrdinal, Purpose: call.purpose,
		ReservationID: call.reservation.ID, InputHash: call.prepared.WireSHA256(),
		ProviderRequestID: response.ProviderRequestID, ProviderVersion: response.ProviderVersion,
		ModelVersion: response.ModelVersion, Usage: accountableTokenUsage(response.Usage),
		UsageKnown: response.UsageKnown, ActualCostMicroUSD: actualCost, Latency: latency,
	})
	a.totalUsage = accountedTotal
	return nil
}

func statusGeneration(personID int64, profile ProviderProfile, catalog personfacts.Catalog, resolvedAt time.Time) personfacts.GenerationInput {
	return personfacts.GenerationInput{
		PersonID: personID, ProgramID: ExtractionProgramID,
		ProgramVersion: ExtractionProgramVersion, ProgramFingerprint: ProgramFingerprint(),
		CatalogFingerprint: catalog.Fingerprint, Provider: StatusOnlyProvider,
		ProviderVersion: StatusOnlyProviderVersion, Model: StatusOnlyModel,
		ModelVersion: StatusOnlyModelVersion, ResolvedAt: resolvedAt,
		Policy: personfacts.PolicyContext{AllowSensitive: profile.AllowSensitive,
			ProviderPolicyFingerprint: profile.Fingerprint},
	}
}
