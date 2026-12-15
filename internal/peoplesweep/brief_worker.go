package peoplesweep

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/personfacts"
)

// BriefMode selects how one run treats the person brief step.
//
//   - auto follows the cadence rules: enrolled, new activity past the current
//     brief's boundary, and either an old enough brief or a cadence due inside
//     the pre-call window.
//   - force keeps enrollment and budget but bypasses the min-interval and
//     new-activity checks, which is what a manual "generate now" asks for.
//   - skip omits the brief step entirely.
type BriefMode string

const (
	BriefModeAuto  BriefMode = "auto"
	BriefModeForce BriefMode = "force"
	BriefModeSkip  BriefMode = "skip"
)

// normalized treats the zero value as auto so a caller that never heard of the
// brief keeps the scheduled behavior.
func (m BriefMode) normalized() BriefMode {
	if m == "" {
		return BriefModeAuto
	}
	return m
}

func (m BriefMode) valid() bool {
	switch m.normalized() {
	case BriefModeAuto, BriefModeForce, BriefModeSkip:
		return true
	default:
		return false
	}
}

// Brief version statuses, mirroring the values the store writes to
// person_briefs.status. The worker needs them because a rejected version is an
// explicit request for a new one.
const (
	BriefStatusCurrent    = "current"
	BriefStatusSuperseded = "superseded"
	BriefStatusRejected   = "rejected"
)

// The refusals a manual "generate this person's brief now" can hit before it
// does any work. Each is a caller error rather than a run failure: the sweep
// refuses before it publishes work or spends anything, and the API turns each
// into its own 409 so a request that could never produce a brief never answers
// 200 with version 0 and no failure class.
var (
	// ErrPersonBriefNotEnrolled reports that the person has no enrollment row.
	ErrPersonBriefNotEnrolled = errors.New("person is not enrolled for briefs")
	// ErrPersonBriefLaneDisabled reports that [people.sweep.brief] enabled is
	// false, which turns the lane off globally without unenrolling anybody.
	ErrPersonBriefLaneDisabled = errors.New("person brief lane is disabled")
	// ErrPersonBriefPolicyRefused reports that the consented provider profile
	// sets allow_sensitive = false. A brief packet always carries verbatim
	// archive text, so that profile can never generate one.
	ErrPersonBriefPolicyRefused = errors.New(
		"person brief is refused by the provider profile's sensitive-content policy")
	// ErrPersonBriefNoSupportedLane reports that the consented provider
	// profile's allowed_sources share no lane with the brief window. The window
	// reads conversation_text only in this version, so a profile limited to
	// meeting_text has nothing a brief could be built from.
	ErrPersonBriefNoSupportedLane = errors.New(
		"person brief has no supported source lane in the provider profile")
	// ErrPersonBriefBusy reports that the person's sweep work could not be
	// claimed because another worker holds the lease. The requested generation
	// did not run; the caller retries once that worker has finished.
	ErrPersonBriefBusy = errors.New("person brief is held by another worker")
)

// BriefEmailCitation binds a message to the exact version and text in a saved packet.
type BriefEmailCitation struct {
	Ref              EvidenceRef
	PacketEvidenceID string
}

// BriefEligibility is one enrolled and tracked person's current brief state, in
// the sweep's own vocabulary. Version is zero when the person has no brief yet;
// otherwise the fields describe the latest version, whose status is current,
// rejected by the owner, or superseded after automatic event-evidence retirement.
type BriefEligibility struct {
	EmailCitations []BriefEmailCitation
	ProgramVersion string

	PersonID              int64
	EnabledAt             time.Time
	Version               int
	Status                string
	GeneratedAt           *time.Time
	SupersededAt          *time.Time
	LastBriefFailureClass FailureClass
	LastBriefFailureAt    *time.Time
	// Boundary is the latest version's stored input boundary, or nil when the
	// person has no brief yet. Its ThroughSequence bounds the new-activity
	// check and its ThroughEventTime bounds the overlap window.
	Boundary *BriefBoundary
}

// BriefStore is the durable brief state the worker reads, plus the work
// publication a forced single-person run needs. It is deliberately narrow: the
// worker never sees enrollment writes or stored brief text.
type BriefStore interface {
	// PersonSweepBriefEligibility reports nothing when the person is not both
	// enrolled and tracked.
	PersonSweepBriefEligibility(ctx context.Context, personID int64) (BriefEligibility, bool, error)
	// PersonSweepCadenceDueAt reports person_contact_state's cadence due date,
	// and false when the person has no contact state or no due date.
	PersonSweepCadenceDueAt(ctx context.Context, personID int64, now time.Time) (time.Time, bool, error)
	// HasPersonSweepChangesAfter reports whether the person's change journal
	// holds a row past a durable sequence.
	HasPersonSweepChangesAfter(ctx context.Context, personID, sequence int64) (bool, error)
	// LatestPersonSweepChangeSequence is the archive's commit high water, which
	// the brief records as its window's through_sequence.
	LatestPersonSweepChangeSequence(ctx context.Context) (int64, error)
	RetirePersonSweepBrief(ctx context.Context, lease Lease, expectedVersion int, at time.Time, withdrawn ...string) error
	// EnsurePersonSweepWork publishes work even when extraction is caught up.
	// forceAvailable clears retry backoff for an explicit generation request;
	// automatic scheduling preserves it. Untracked people return false.
	EnsurePersonSweepWork(ctx context.Context, personID int64, forceAvailable bool) (bool, error)
}

// BriefResult is one generated brief, ready to be stored in the same
// transaction as the attempt's extraction result. Possible attributes remain
// suggestions in Structured; they do not enter the profile fact generation.
type BriefResult struct {
	emailPins          map[int64][]string
	ProgramID          string
	ProgramVersion     string
	ProgramFingerprint string
	// EventMemorySourceVersion names the prior brief whose retained events
	// informed this result. Apply refuses to supersede that version if it is no
	// longer current, so a concurrent owner rejection cannot restore its events.
	EventMemorySourceVersion int
	Boundary                 BriefBoundary
	Structured               jsontext.Value
	Rendered                 RenderedBrief
	// Evidence is the archive evidence the structure cites, in citation order.
	// The store aligns each input and writes the surviving rows as the brief's
	// evidence pointers.
	Evidence         []personfacts.EvidenceInput
	DroppedItemCount int
	GeneratedAt      time.Time
}

// EvidenceContext scopes the same receiver trust to citation alignment at
// commit time. The attempt's profile claims never use this context.
func (b *BriefResult) EvidenceContext(ctx context.Context) context.Context {
	return withBriefEmailPins(ctx, b.emailPins)
}

func (w *Worker) briefEmailPins() map[int64][]string {
	if !w.Config.Brief.VerifiedEmail {
		return nil
	}
	return w.SenderAuthPins
}

// briefPlan is the decision the worker made before spending anything.
type briefPlan struct {
	preflightFailure        error
	preflightWindow         *BriefWindow
	bootstrap               bool
	earlyEventRefresh       bool
	run                     bool
	previous                *BriefBoundary
	throughSequence         int64
	asOf                    time.Time
	retireVersion           int
	priorEventMemoryVersion int
	retireOnly              bool
	withdrawnEmails         []string
}

// planPersonBrief decides whether this attempt should append a brief call. It
// runs before the assembly so an eligible brief can reserve one of the person's
// request slots. It checks existing email citations locally because receiver
// pins can change without a journal entry.
func (w *Worker) planPersonBrief(
	ctx context.Context, personID int64, mode BriefMode, profile ProviderProfile, now time.Time,
) (briefPlan, error) {
	if !w.Config.Brief.IsEnabled() || w.Brief == nil || w.Archive == nil ||
		mode.normalized() == BriefModeSkip {
		return briefPlan{}, nil
	}
	preflightFailure := func(err error) (briefPlan, error) {
		if fatal := briefFatalError(ctx, err); fatal != nil {
			return briefPlan{}, fatal
		}
		return briefPlan{run: true, preflightFailure: err}, nil
	}
	eligibility, enrolled, err := w.Brief.PersonSweepBriefEligibility(ctx, personID)
	if err != nil {
		return preflightFailure(err)
	}
	if !enrolled {
		return briefPlan{}, nil
	}
	// A refused profile needs no archive reads to withdraw its events or email.
	profileAllowed := profile.AllowSensitive && len(briefWindowLanes(profile.AllowedSources)) > 0
	if !profileAllowed {
		hasEvents := eligibility.Boundary != nil && len(eligibility.Boundary.EventMemory) > 0
		if eligibility.Status == BriefStatusCurrent && (hasEvents || len(eligibility.EmailCitations) > 0) {
			return briefPlan{retireVersion: eligibility.Version, retireOnly: true}, nil
		}
		return briefPlan{}, nil
	}
	through, err := w.Brief.LatestPersonSweepChangeSequence(ctx)
	if err != nil {
		return preflightFailure(err)
	}
	plan := briefPlan{previous: eligibility.Boundary, throughSequence: through, asOf: now.UTC()}
	if len(eligibility.EmailCitations) > 0 {
		plan.withdrawnEmails, err = w.unsupportedBriefEmails(ctx, personID, eligibility.EmailCitations)
		if err != nil {
			return preflightFailure(err)
		}
		if len(plan.withdrawnEmails) > 0 {
			// Withdraw stale prose before another provider call. Rebuild from
			// the remaining eligible messages in this same attempt.
			plan.retireVersion = eligibility.Version
			plan.run, plan.bootstrap = true, true
			return plan, nil
		}
	}
	plan.bootstrap = eligibility.Status == BriefStatusCurrent && eligibility.ProgramVersion == "v1"
	if eligibility.Status == BriefStatusCurrent && eligibility.Boundary != nil && len(eligibility.Boundary.EventMemory) > 0 {
		plan.retireVersion = eligibility.Version
		plan.priorEventMemoryVersion = eligibility.Version
	}
	if eligibility.Status == BriefStatusRejected && plan.previous != nil {
		previous := *plan.previous
		previous.EventMemory = nil
		previous.NextEventAt = nil
		plan.previous = &previous
	}
	if mode.normalized() == BriefModeForce {
		plan.run = true
		return plan, nil
	}
	// Ruling R10: a rejected version is the owner asking for a different brief,
	// so it counts as "no brief yet" for the cadence rules. Its boundary still
	// seeds the overlap, because the window it summarized is still the stretch
	// the next brief should recognize as already covered.
	if eligibility.Version == 0 || eligibility.Boundary == nil ||
		eligibility.Status == BriefStatusRejected {
		plan.run = true
		return plan, nil
	}
	// A retired version has no current paragraph. Recheck the bounded window so
	// restored sources can recover it without another journal row, but wait out
	// min_interval after an empty or unusable replacement so a retired brief
	// does not repeat paid provider calls on every sweep.
	if eligibility.Status == BriefStatusSuperseded {
		if eligibility.LastBriefFailureClass == FailureInvalidOutput &&
			eligibility.LastBriefFailureAt != nil &&
			eligibility.LastBriefFailureAt.Add(w.Config.Brief.MinInterval).After(now) {
			return plan, nil
		}
		plan.run = true
		return plan, nil
	}
	if eligibility.Status == BriefStatusCurrent && eligibility.Boundary.NextEventAt != nil &&
		!eligibility.Boundary.NextEventAt.After(now) {
		plan.run = true
		return plan, nil
	}
	fresh, err := w.Brief.HasPersonSweepChangesAfter(
		ctx, personID, eligibility.Boundary.ThroughSequence)
	if err != nil {
		return preflightFailure(err)
	}
	if !fresh {
		return plan, nil
	}
	if eligibility.GeneratedAt == nil ||
		!eligibility.GeneratedAt.Add(w.Config.Brief.MinInterval).After(now) {
		plan.run = true
		return plan, nil
	}
	dueAt, hasDue, err := w.Brief.PersonSweepCadenceDueAt(ctx, personID, now)
	if err != nil {
		return preflightFailure(err)
	}
	// A cadence that is already overdue is inside the window too: the owner is
	// about to reach out and the brief is what they need before they do.
	if hasDue && !dueAt.After(now.Add(w.Config.Brief.PreCallWindow)) {
		plan.run = true
		return plan, nil
	}
	eventInterval := min(briefEventRefreshMinInterval, w.Config.Brief.MinInterval)
	if hasEligibleUnresolvedBriefEvent(eligibility.Boundary.EventMemory) &&
		!eligibility.GeneratedAt.Add(eventInterval).After(now) {
		plan.run = true
		plan.earlyEventRefresh = true
	}
	return plan, nil
}

// A receiver can be removed or replaced without changing the archive. Apply
// the same per-message check even when the refresh interval has not elapsed.
func (w *Worker) unsupportedBriefEmails(ctx context.Context, personID int64, citations []BriefEmailCitation) ([]string, error) {
	pins := w.briefEmailPins()
	ids := make([]int64, 0, len(citations))
	for _, citation := range citations {
		if len(pins[citation.Ref.SourceID]) > 0 {
			ids = append(ids, citation.Ref.MessageID)
		}
	}
	// Search skips missing rows individually. Never pass an empty list,
	// which would ask the archive to select its own candidates.
	supported := make(map[string]bool, len(ids))
	if len(ids) > 0 {
		items, err := w.Archive.SearchPersonSweepMessages(withBriefEmailPins(ctx, pins), ContextRequest{
			PersonID: personID, SourceClasses: briefLanes, CandidateMessageIDs: ids, Limit: len(ids),
		})
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if item.SubjectPersonID != nil && *item.SubjectPersonID == personID {
				supported[packetEvidenceID(item)] = true
			}
		}
	}
	var lost []string
	for _, citation := range citations {
		if !supported[citation.PacketEvidenceID] {
			lost = append(lost, citation.PacketEvidenceID)
		}
	}
	return lost, nil
}

// Only unresolved events within their early-refresh budget can trigger a
// sub-min_interval refresh on fresh activity. All retained events still undergo
// source revalidation through retireVersion.
func hasEligibleUnresolvedBriefEvent(memory []BriefEventMemory) bool {
	for _, item := range memory {
		if item.Highlight.LifeEvent != nil &&
			item.Highlight.LifeEvent.State != BriefEventResolved &&
			item.EarlyRefreshes < briefEventMaxEarlyRefreshes {
			return true
		}
	}
	return false
}

// briefWindowRequest turns the plan and the configuration into the window the
// brief call will summarize.
func (w *Worker) briefWindowRequest(
	personID int64, catalog personfacts.Catalog, profile ProviderProfile,
	plan briefPlan, batchOrdinal int,
) BriefWindowRequest {
	return BriefWindowRequest{
		EmailPins:               w.briefEmailPins(),
		initialWindow:           plan.bootstrap,
		earlyEventRefresh:       plan.earlyEventRefresh,
		priorEventMemoryVersion: plan.priorEventMemoryVersion,
		PersonID:                personID, Catalog: catalog, Profile: profile, AsOf: plan.asOf,
		MaxItems: w.Config.Brief.MaxItems, MaxBytes: w.Config.Brief.MaxBytes,
		OverlapItems:     w.Config.Brief.OverlapItems,
		MaxOutputTokens:  w.Config.Brief.MaxOutputTokens,
		MaxRenderedRunes: w.Config.Brief.MaxRenderedRunes,
		ThroughSequence:  plan.throughSequence,
		Previous:         plan.previous, BatchOrdinal: batchOrdinal,
	}
}

// briefEvidenceInputs is the citation-ordered evidence the store must align and
// point at. It is separated so the worker never hands the store a slice it
// still owns.
func briefEvidenceInputs(parsed ParsedBrief) []personfacts.EvidenceInput {
	inputs := make([]personfacts.EvidenceInput, len(parsed.Evidence))
	copy(inputs, parsed.Evidence)
	return inputs
}

// renderBriefResult renders, trims, and freezes one validated brief. The
// paragraph targets the configured rune count by dropping ordinary structured
// items from the tail; retained events can exceed it. It reports
// ErrEmptyBrief when every structured item was dropped, which the caller
// records as a brief failure rather than storing a blank version.
func renderBriefResult(
	parsed ParsedBrief, window BriefWindow, generatedAt time.Time,
) (BriefResult, error) {
	trimmed, rendered, err := trimRenderedBrief(parsed, window, window.Request.MaxRenderedRunes)
	if err != nil {
		return BriefResult{}, err
	}
	return newBriefResult(trimmed, rendered, window, generatedAt)
}

// newBriefResult freezes one validated, rendered brief into the durable shape
// the apply transaction stores.
func newBriefResult(
	parsed ParsedBrief, rendered RenderedBrief, window BriefWindow, generatedAt time.Time,
) (BriefResult, error) {
	eventMemory := make([]BriefHighlight, 0, len(parsed.Output.Highlights))
	for _, highlight := range parsed.Output.Highlights {
		if highlight.LifeEvent != nil {
			eventMemory = append(eventMemory, highlight)
		}
	}
	structured, err := json.Marshal(parsed.Output, json.Deterministic(true))
	if err != nil {
		return BriefResult{}, fmt.Errorf("encode person brief structure: %w", err)
	}
	if len(rendered.Sentences) == 0 || rendered.Text == "" {
		return BriefResult{}, ErrEmptyBrief
	}
	evidence, err := extractionEvidenceByID(window.Batch.Packet)
	if err != nil {
		return BriefResult{}, err
	}
	return BriefResult{
		emailPins: window.Request.EmailPins,
		ProgramID: BriefProgramID, ProgramVersion: BriefProgramVersion,
		ProgramFingerprint:       BriefProgramFingerprint(),
		EventMemorySourceVersion: window.Request.retainedEventMemoryVersion,
		Boundary:                 freezeBriefEventMemory(window, eventMemory, evidence), Structured: structured, Rendered: rendered,
		Evidence: briefEvidenceInputs(parsed), DroppedItemCount: parsed.DroppedItemCount,
		GeneratedAt: generatedAt.UTC(),
	}, nil
}

// ValidateBriefResult rejects a brief that is not internally complete. The
// store calls it before it writes anything, so a malformed result fails the
// apply rather than storing a version a reader cannot interpret.
func ValidateBriefResult(personID int64, result *BriefResult) error {
	if result == nil {
		return nil
	}
	if result.ProgramID != BriefProgramID || result.ProgramVersion != BriefProgramVersion ||
		result.ProgramFingerprint != BriefProgramFingerprint() {
		return errors.New("person brief result does not use the frozen brief program")
	}
	if result.Rendered.Policy != BriefRendererPolicyV2 || result.Rendered.Text == "" ||
		len(result.Rendered.Sentences) == 0 {
		return errors.New("person brief result has no rendered paragraph")
	}
	if !result.Structured.IsValid() {
		return errors.New("person brief result structure is not JSON")
	}
	if result.DroppedItemCount < 0 || result.EventMemorySourceVersion < 0 || result.GeneratedAt.IsZero() {
		return errors.New("person brief result has an invalid drop count or generation time")
	}
	if result.Boundary.PacketSHA256 == "" || result.Boundary.ItemCount <= 0 {
		return errors.New("person brief result has an incomplete input boundary")
	}
	for _, evidence := range result.Evidence {
		if evidence.PersonID != personID {
			return errors.New("person brief evidence belongs to another person")
		}
	}
	return nil
}

// briefCall is everything the brief step needs from the attempt that owns it.
type briefCall struct {
	runID        string
	attemptID    string
	lease        Lease
	profile      ProviderProfile
	catalog      personfacts.Catalog
	resolvedAt   time.Time
	plan         briefPlan
	batchOrdinal int
}

// runBriefCall appends the person brief to an attempt whose extraction batches
// already ran.
//
// Everything that can fail cheaply happens before the reservation, so a brief
// that cannot run never leaves a stranded budget row. After the reservation the
// step is deliberately forgiving: a provider failure, an unusable candidate, or
// a brief where every item was dropped is recorded as a brief failure class and
// the extraction still applies, because a brief is derived context and the
// facts the attempt already paid for are not.
//
// The returned error is fatal to the attempt and is reserved for the cases
// where the store itself could not record what happened.
func (w *Worker) runBriefCall(
	ctx context.Context, call briefCall, accounting *sweepCallAccounting,
	reservations *[]BudgetReservation,
) (*BriefResult, FailureClass, Lease, error) {
	lease := call.lease
	if err := call.plan.preflightFailure; err != nil {
		return nil, briefFailureClass(err), lease, briefFatalError(ctx, err)
	}
	var window BriefWindow
	var err error
	if call.plan.preflightWindow != nil {
		// The preflight already froze this attempt's bounded packet. Only the
		// call coordinate becomes known after extraction; it is not wire data.
		window = *call.plan.preflightWindow
		window.Request.BatchOrdinal = call.batchOrdinal
		window.Batch.Ordinal = call.batchOrdinal
	} else {
		window, err = BuildBriefWindow(ctx, w.Archive, w.briefWindowRequest(
			lease.PersonID, call.catalog, call.profile, call.plan, call.batchOrdinal))
	}
	if err != nil {
		if errors.Is(err, ErrNoBriefEvidence) {
			// Nothing to summarize is not a failure: the person is enrolled but
			// has no eligible evidence in the profile's lanes and dates.
			return nil, "", lease, nil
		}
		return nil, briefFailureClass(err), lease, briefFatalError(ctx, err)
	}

	prepared, err := w.Runner.PrepareStructured(ctx, window.Batch.Request)
	if err != nil {
		return nil, briefFailureClass(err), lease, briefFatalError(ctx, err)
	}
	estimate, err := EstimateWireTokenReservation(
		prepared.WireRequest(), window.Batch.Request.MaxOutputTokens)
	if err != nil {
		return nil, briefFailureClass(err), lease, briefFatalError(ctx, err)
	}
	estimatedCost, err := EstimateCostMicroUSD(estimate, w.Config.Budgets)
	if err != nil {
		return nil, briefFailureClass(err), lease, briefFatalError(ctx, err)
	}
	execution, err := w.Runner.BeginStructuredExecution(ctx, prepared)
	if err != nil {
		return nil, briefFailureClass(err), lease, briefFatalError(ctx, err)
	}
	preparedCall, err := execution.PrimaryCall(prepared)
	if err != nil {
		return nil, briefFailureClass(err), lease, briefFatalError(ctx, err)
	}

	reservation, err := w.Store.ReservePersonSweepBudget(ctx, BudgetReservationRequest{
		RunID: call.runID, AttemptID: call.attemptID, BatchOrdinal: call.batchOrdinal,
		CallOrdinal: 0, Purpose: ProviderCallPurposeBrief, PersonID: lease.PersonID,
		ProviderFingerprint: call.profile.Fingerprint,
		UTCDate:             call.resolvedAt.UTC().Format(time.DateOnly),
		InputHash:           prepared.WireSHA256(),
		ItemCount:           len(window.Batch.Packet.Seeds) + len(window.Batch.Packet.Context),
		EstimatedRequests:   1, EstimatedInputTokens: estimate.InputTokens,
		EstimatedOutputTokens: estimate.OutputTokens, EstimatedCostMicroUSD: estimatedCost,
		Budget: w.Config.Budgets,
	})
	if err != nil {
		// Budget exhaustion defers the brief to the next run; the reservation
		// rolled back, so there is nothing to reconcile.
		return nil, briefFailureClass(err), lease, briefFatalError(ctx, err)
	}
	*reservations = append(*reservations, reservation)

	current := sweepProviderCall{batch: window.Batch, prepared: prepared, estimate: estimate,
		estimatedCost: estimatedCost, reservation: reservation, callOrdinal: 0,
		purpose: ProviderCallPurposeBrief}
	for {
		renewed, renewErr := w.Store.RenewPersonSweep(ctx, lease, w.Config.LeaseDuration)
		if renewErr != nil {
			return nil, "", lease, renewErr
		}
		if renewed == nil {
			return nil, "", lease, ErrLeaseLost
		}
		lease = *renewed
		started := w.now()
		marked := false
		updated, response, runErr := w.runPreparedWithLeaseHeartbeat(ctx, lease,
			func(markCtx context.Context) error {
				if markErr := w.Store.MarkPersonSweepBudgetStarted(
					markCtx, current.reservation, lease); markErr != nil {
					return markErr
				}
				marked = true
				return nil
			}, preparedCall)
		lease = updated
		if !marked {
			// The store never recorded the call as started, so the reservation
			// is still refundable and the attempt cannot be trusted to finish.
			_ = w.Store.ReleasePersonSweepBudget(ctx, current.reservation)
			return nil, "", lease, briefMarkFailure(runErr)
		}
		latency := max(time.Duration(0), w.now().Sub(started))
		if structuredResponseCompleted(response) {
			if recordErr := accounting.record(current, response, latency); recordErr != nil {
				return nil, briefFailureClass(recordErr), lease, briefFatalError(ctx, recordErr)
			}
		}

		var failure *ValidationFailure
		if runErr != nil {
			if !errors.As(runErr, &failure) || current.callOrdinal != 0 || failure.repair {
				return nil, briefFailureClass(runErr), lease, briefFatalError(ctx, runErr)
			}
		} else {
			parsed, parseErr := ParseBrief(response.Output, window, call.profile)
			if parseErr == nil {
				// A valid empty result may follow loss of previously supported memory.
				// The paid call is still reconciled and its failure is recorded.
				result, buildErr := renderBriefResult(parsed, window, w.now())
				if buildErr != nil {
					if errors.Is(buildErr, ErrEmptyBrief) && parsed.DroppedItemCount == 0 &&
						call.plan.retireVersion > 0 && briefEventMemoryChanged(call.plan, window) {
						if err := w.Brief.RetirePersonSweepBrief(ctx, lease, call.plan.retireVersion, call.resolvedAt); err != nil {
							return nil, briefFailureClass(err), lease, briefFatalError(ctx, err)
						}
					}
					return nil, FailureInvalidOutput, lease, nil
				}
				// Brief text and citations do not independently establish a profile
				// fact. Keep possible attributes in the saved structure as suggestions.
				return &result, "", lease, nil
			}
			if current.callOrdinal != 0 {
				return nil, FailureInvalidOutput, lease, nil
			}
			semanticFailure, semanticErr := execution.SemanticValidationFailure(response)
			if semanticErr != nil {
				return nil, briefFailureClass(semanticErr), lease, briefFatalError(ctx, semanticErr)
			}
			failure = &semanticFailure
		}

		repair, repairErr := execution.PrepareRepair(*failure)
		if repairErr != nil {
			return nil, briefFailureClass(repairErr), lease, briefFatalError(ctx, repairErr)
		}
		repairCall, repairErr := execution.RepairCall(repair)
		if repairErr != nil {
			return nil, briefFailureClass(repairErr), lease, briefFatalError(ctx, repairErr)
		}
		repairEstimate, estimateErr := EstimateWireTokenReservation(
			repair.WireRequest(), window.Batch.Request.MaxOutputTokens)
		if estimateErr != nil {
			return nil, briefFailureClass(estimateErr), lease, briefFatalError(ctx, estimateErr)
		}
		repairCost, estimateErr := EstimateCostMicroUSD(repairEstimate, w.Config.Budgets)
		if estimateErr != nil {
			return nil, briefFailureClass(estimateErr), lease, briefFatalError(ctx, estimateErr)
		}
		repairReservation, reserveErr := w.Store.ReservePersonSweepBudget(ctx, BudgetReservationRequest{
			RunID: call.runID, AttemptID: call.attemptID, BatchOrdinal: call.batchOrdinal,
			CallOrdinal: 1, Purpose: ProviderCallPurposeBriefRepair, PersonID: lease.PersonID,
			ProviderFingerprint: call.profile.Fingerprint,
			UTCDate:             call.resolvedAt.UTC().Format(time.DateOnly),
			InputHash:           repair.WireSHA256(),
			ItemCount:           len(window.Batch.Packet.Seeds) + len(window.Batch.Packet.Context),
			EstimatedRequests:   1, EstimatedInputTokens: repairEstimate.InputTokens,
			EstimatedOutputTokens: repairEstimate.OutputTokens,
			EstimatedCostMicroUSD: repairCost, Budget: w.Config.Budgets,
		})
		if reserveErr != nil {
			return nil, briefFailureClass(reserveErr), lease, briefFatalError(ctx, reserveErr)
		}
		*reservations = append(*reservations, repairReservation)
		current = sweepProviderCall{batch: window.Batch, prepared: repair, estimate: repairEstimate,
			estimatedCost: repairCost, reservation: repairReservation, callOrdinal: 1,
			purpose: ProviderCallPurposeBriefRepair}
		preparedCall = repairCall
	}
}

// briefFatalError reports the causes that must fail the whole attempt rather
// than be recorded as a brief failure. A failed heartbeat, lost lease, or
// cancelled parent context prevents apply; a provider timeout does not.
func briefFatalError(ctx context.Context, cause error) error {
	if errors.Is(cause, ErrLeaseLost) || errors.Is(cause, errLeaseHeartbeat) {
		return cause
	}
	return ctx.Err()
}

// briefMarkFailure names the cause when the pre-call budget mark never
// happened. A nil cause still fails the attempt: the store refused to record
// the call and the reason is not observable here.
func briefMarkFailure(cause error) error {
	if cause != nil {
		return cause
	}
	return errors.New("person brief call could not be marked as started")
}

func briefFailureClass(cause error) FailureClass {
	class, _ := classifyPersonSweepFailure(cause)
	return class
}

// forcedSinglePersonBrief reports whether the request is a manual "generate
// this person's brief now": the one shape that both requires enrollment up
// front and publishes work of its own.
func (w *Worker) forcedSinglePersonBrief(request RunRequest) bool {
	return w.Brief != nil && request.Kind == RunManual && request.PersonID > 0 &&
		request.Brief.normalized() == BriefModeForce
}

// refuseForcedBrief rejects a manual brief request that could never produce a
// brief. planPersonBrief treats a disabled lane, a profile that refuses
// sensitive content, a profile with no brief lane, and a missing enrollment
// alike: it plans no brief and the attempt runs extraction only. That is the
// right answer for a scheduled run, which should not fail because one lane is
// off, but for an explicit "generate now" it is a silent no-op. So the same
// four gates are checked here, before the run row exists and before
// reconciliation publishes any work, and each one refuses with its own typed
// error.
func (w *Worker) refuseForcedBrief(
	ctx context.Context, personID int64, profile ProviderProfile,
) error {
	if !w.Config.Brief.IsEnabled() {
		return fmt.Errorf("person %d: %w", personID, ErrPersonBriefLaneDisabled)
	}
	if !profile.AllowSensitive {
		return fmt.Errorf("person %d: %w", personID, ErrPersonBriefPolicyRefused)
	}
	if len(briefWindowLanes(profile.AllowedSources)) == 0 {
		return fmt.Errorf("person %d: %w", personID, ErrPersonBriefNoSupportedLane)
	}
	_, enrolled, err := w.Brief.PersonSweepBriefEligibility(ctx, personID)
	if err != nil {
		return err
	}
	if !enrolled {
		return fmt.Errorf("person %d: %w", personID, ErrPersonBriefNotEnrolled)
	}
	return nil
}
