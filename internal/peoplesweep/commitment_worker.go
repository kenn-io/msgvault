package peoplesweep

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"time"
)

// maxInvalidCommitmentReads ends a pass whose provider keeps returning output
// that cannot be used, so a broken provider costs a few calls a night.
const maxInvalidCommitmentReads = 5

// ErrPersonBudgetExceeded means one person's share is spent while the run and
// day still have room for other people.
var ErrPersonBudgetExceeded = fmt.Errorf("%w for this person", ErrBudgetExceeded)

// errPersonUntracked means the owner stopped tracking a person during the pass.
var errPersonUntracked = errors.New("person is no longer tracked")

// CommitmentQuery fills one provider call from one person's unread messages.
type CommitmentQuery struct {
	PersonID   int64
	MessageIDs []int64
	// SourceSince and SourceUntil are the consented UTC date range.
	SourceSince, SourceUntil string
	MaxItems, MaxBytes       int
}

// CommitmentReservation is one provider call and what this pass already spent.
type CommitmentReservation struct {
	RunID                           string
	PersonID                        int64
	UTCDate                         string
	PersonUsage, RunUsage, Estimate Usage
	Budget                          BudgetConfig
}

// CommitmentStore finds unread messages and keeps what was read from them.
type CommitmentStore interface {
	HasActivePersonCommitmentConsent(ctx context.Context, fingerprint string) (bool, error)
	PersonTracked(ctx context.Context, personID int64) (bool, error)
	// UnreadCommitments lists unread message IDs for each tracked person.
	UnreadCommitments(ctx context.Context, since time.Time) (map[int64][]int64, error)
	// CommitmentSources takes messages from the front of a person's list, and
	// returns the IDs it left.
	CommitmentSources(ctx context.Context, q CommitmentQuery) ([]CommitmentSource, []int64, error)
	SaveCommitmentReads(ctx context.Context, reads []CommitmentRead) error
	ReserveCommitmentBudget(ctx context.Context, r CommitmentReservation) error
	SettleCommitmentRunBudget(ctx context.Context, r CommitmentReservation, actual Usage) error
}

// commitmentPass reads unread messages once, after the people in a run.
type commitmentPass struct {
	*Worker

	runID   string
	profile ProviderProfile
	now     time.Time
	usage   Usage
	person  Usage
	invalid int
	// unusable is set when provider output that could not be used leaves
	// messages unread.
	unusable bool
}

// readCommitments looks for messages no sweep has read, person by person. It
// keeps no position: a message that becomes eligible later, for any reason, is
// simply still unread on the next run. It reports unusable when provider output
// it could not use left messages unread.
func (w *Worker) readCommitments(ctx context.Context, runID string, personID int64, profile ProviderProfile, now time.Time) (usage Usage, unusable bool, err error) {
	if w.Commitments == nil || !w.Config.Commitments.Enabled || !profile.AllowSensitive ||
		!slices.Contains(profile.AllowedSources, SourceConversationText) {
		return Usage{}, false, nil
	}
	active, err := w.Commitments.HasActivePersonCommitmentConsent(ctx, profile.Fingerprint)
	if err != nil || !active {
		return Usage{}, false, err
	}
	unread, err := w.Commitments.UnreadCommitments(ctx, now.Add(-w.Config.Commitments.Window))
	if err != nil {
		return Usage{}, false, err
	}
	var people []int64
	for _, id := range slices.Sorted(maps.Keys(unread)) {
		if len(unread[id]) > 0 && (personID == 0 || id == personID) {
			people = append(people, id)
		}
	}
	// A run that spends its budget must not always reach the same people first.
	day := uint64(now.Unix() / int64((24*time.Hour)/time.Second))                                                      //nolint:gosec // The current day is positive.
	rand.New(rand.NewPCG(day, 0)).Shuffle(len(people), func(i, j int) { people[i], people[j] = people[j], people[i] }) //nolint:gosec // Ordering, not security.
	pass := &commitmentPass{Worker: w, runID: runID, profile: profile, now: now}
	for _, id := range people {
		pass.person = Usage{}
		err := pass.readPerson(ctx, id, unread[id])
		if errors.Is(err, ErrPersonBudgetExceeded) || errors.Is(err, errPersonUntracked) {
			continue
		}
		if errors.Is(err, ErrBudgetExceeded) {
			// The rest stays unread for the next run.
			return pass.usage, pass.unusable, nil
		}
		if err != nil {
			return pass.usage, pass.unusable, fmt.Errorf("read promises for person %d: %w", id, err)
		}
	}
	return pass.usage, pass.unusable, nil
}

// readPerson goes through one person's unread messages once. A message whose
// output is unusable, or whose text changed during the call, stays unread and
// waits for the next run.
func (p *commitmentPass) readPerson(ctx context.Context, personID int64, ids []int64) error {
	cfg := p.Config.Commitments
	for len(ids) > 0 {
		sources, rest, err := p.Commitments.CommitmentSources(ctx, CommitmentQuery{
			PersonID: personID, MessageIDs: ids,
			SourceSince: p.profile.SourceSince, SourceUntil: p.profile.SourceUntil,
			MaxItems: cfg.MaxItems, MaxBytes: cfg.MaxBytes,
		})
		if err != nil {
			return err
		}
		ids = rest
		// Unusable output is retried in halves, widest first. However few calls
		// the budget allows, one awkward message then still lets most of the
		// others through each night.
		split := false
		for queue := [][]CommitmentSource{sources}; len(queue) > 0; queue = queue[1:] {
			batch := queue[0]
			if len(batch) == 0 {
				continue
			}
			usable, err := p.readBatch(ctx, personID, batch)
			if err != nil {
				p.unusable = p.unusable || split
				return err
			}
			if usable {
				continue
			}
			split = true
			if half := len(batch) / 2; half > 0 {
				queue = append(queue, batch[:half], batch[half:])
			} else {
				p.unusable = true
			}
		}
	}
	return nil
}

// readBatch reads the messages in one call and saves the result. It reports
// false when the provider's output could not be used.
func (p *commitmentPass) readBatch(ctx context.Context, personID int64, sources []CommitmentSource) (bool, error) {
	reads, err := p.call(ctx, personID, sources)
	if _, invalid := errors.AsType[*ValidationFailure](err); invalid || errors.Is(err, ErrInvalidStructuredOutput) {
		p.invalid++
		if p.invalid >= maxInvalidCommitmentReads {
			return false, err
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	p.invalid = 0
	return true, p.withOperationGate(ctx, func() error {
		active, err := p.Commitments.HasActivePersonCommitmentConsent(ctx, p.profile.Fingerprint)
		if err != nil {
			return err
		}
		if !active {
			return ErrPersonSweepConsentRevoked
		}
		return p.Commitments.SaveCommitmentReads(ctx, reads)
	})
}

func (p *commitmentPass) call(ctx context.Context, personID int64, sources []CommitmentSource) ([]CommitmentRead, error) {
	budget := p.Config.Budgets
	request, err := commitmentRequest(sources, p.Config.Commitments)
	if err != nil {
		return nil, err
	}
	prepared, err := p.Runner.PrepareStructured(ctx, request)
	if err != nil {
		return nil, err
	}
	tokens, err := EstimateWireTokenReservation(prepared.WireRequest(), request.MaxOutputTokens)
	if err != nil {
		return nil, err
	}
	cost, err := EstimateCostMicroUSD(tokens, budget)
	if err != nil {
		return nil, err
	}
	execution, err := p.Runner.BeginStructuredExecution(ctx, prepared)
	if err != nil {
		return nil, err
	}
	call, err := execution.PrimaryCall(prepared)
	if err != nil {
		return nil, err
	}
	// Tracking may have ended since the pass listed its people.
	if tracked, err := p.Commitments.PersonTracked(ctx, personID); err != nil {
		return nil, err
	} else if !tracked {
		return nil, errPersonUntracked
	}
	estimate := Usage{Requests: 1, InputTokens: tokens.InputTokens, OutputTokens: tokens.OutputTokens, EstimatedCostMicroUSD: cost}
	day := p.now.UTC().Format(time.DateOnly)
	reservation := CommitmentReservation{
		RunID: p.runID, PersonID: personID, UTCDate: day,
		PersonUsage: p.person, RunUsage: p.usage, Estimate: estimate, Budget: budget,
	}
	if err := p.withOperationGate(ctx, func() error {
		return p.Commitments.ReserveCommitmentBudget(ctx, reservation)
	}); err != nil {
		return nil, err
	}
	started := false
	response, runErr := call.Execute(ctx, func(context.Context) error {
		started = true
		return nil
	})
	// A call that never left costs nothing. One that may have left counts in
	// full unless the provider reported what it used.
	actual := Usage{}
	if started {
		actual = estimate
		if structuredResponseCompleted(response) {
			if accounted, _, err := accountCompletedProviderCall(response, tokens, cost, budget); err == nil {
				actual = accounted
			}
		}
	}
	settleCtx, cancel := personSweepCleanupContext(ctx)
	defer cancel()
	if err := p.withOperationGate(settleCtx, func() error {
		return p.Commitments.SettleCommitmentRunBudget(settleCtx, reservation, actual)
	}); err != nil {
		return nil, errors.Join(runErr, err)
	}
	if p.usage, err = p.usage.Add(actual); err != nil {
		return nil, err
	}
	if p.person, err = p.person.Add(actual); err != nil {
		return nil, err
	}
	if runErr != nil {
		return nil, runErr
	}
	reads, err := ParseCommitments(response.Output, sources)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidStructuredOutput, err)
	}
	return reads, nil
}
