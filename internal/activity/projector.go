package activity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/activityrepo"
)

const (
	DefaultBatchSize             = 500
	DefaultMaxDirectCounterparts = activityrecord.DefaultMaxDirectCounterparts
	MaxProjectionBatchSize       = 10_000
	projectorStaleRetries        = 3
	projectorPassRetries         = 8
	defaultProjectorTimezone     = "UTC"
)

var (
	// ErrWorkRemaining reports a completed bounded pass with more work to drain.
	ErrWorkRemaining                = errors.New("activity projection has more work")
	errProjectionEpochChanged       = errors.New("activity projection epoch changed")
	errProjectionTimezoneChanged    = errors.New("activity projection timezone changed")
	errProjectionDirectLimitChanged = errors.New(
		"activity projection direct-counterpart limit changed")
	// ErrActivityTimezoneTransitionActive is returned by exact-ID projection
	// when finishing the persisted transition requires a full archive pass.
	ErrActivityTimezoneTransitionActive = errors.New(
		"activity timezone transition has a different active target")
)

type projectorStore interface {
	ActivityProjectionCursorContext(ctx context.Context, pass, target string) (int64, error)
	SetActivityProjectionCursorContext(ctx context.Context, pass, target string, afterID int64) error
	ExpandActivityConversationQueueContext(ctx context.Context, checkpoint func() error) (bool, error)
	LoadQueuedActivityCandidatesContext(ctx context.Context, limit int) ([]activityrecord.Candidate, error)
	ScanForActivityProjectionContext(ctx context.Context, afterID int64, limit int) ([]activityrecord.Candidate, error)
	ScanAllActivityCandidatesContext(ctx context.Context, afterID int64, limit int) ([]activityrecord.Candidate, error)
	LoadActivityCandidatesByIDContext(ctx context.Context, messageIDs []int64) ([]activityrecord.Candidate, error)
	ProjectActivityBatchContext(ctx context.Context, items []activityrepo.Projection) (activityrepo.ProjectionResult, error)
	ContactRevisionsContext(ctx context.Context) (activityrecord.Revisions, error)
	ActivityReconciledRevisionsContext(ctx context.Context) (activityrecord.Revisions, bool, error)
	CompareAndSetActivityReconciledRevisionsContext(ctx context.Context, expected activityrecord.Revisions) error
	StaleContactStatePersonsContext(ctx context.Context, limit int) ([]int64, error)
	MarkAllContactStateDirtyContext(ctx context.Context) error
	RecomputeContactStateContext(ctx context.Context, personIDs []int64, revisions activityrecord.Revisions) error
	ActivityWatermarkContext(ctx context.Context) (int64, error)
	SetActivityWatermarkContext(ctx context.Context, messageID int64) error
	ActivityTimezoneTransitionContext(ctx context.Context) (activityrecord.TimezoneTransition, error)
	ClaimActivityTimezoneTransitionContext(ctx context.Context, target string) (activityrecord.TimezoneTransition, error)
	CompleteActivityTimezoneTransitionContext(ctx context.Context, observed activityrecord.TimezoneTransition) error
	ActivityDirectLimitTransitionContext(ctx context.Context) (activityrecord.DirectLimitTransition, error)
	ClaimActivityDirectLimitTransitionContext(ctx context.Context, target int) (activityrecord.DirectLimitTransition, error)
	CompleteActivityDirectLimitTransitionContext(ctx context.Context, observed activityrecord.DirectLimitTransition) error
}
type Options struct {
	Timezone              string
	MaxDirectCounterparts int
	BatchSize             int
	// MaxBatches bounds a RunOnce pass. Zero preserves unbounded manual builds.
	MaxBatches int
	Log        *slog.Logger
}

type RunResult struct {
	EventsProjected   int
	PersonsTouched    int
	PersonsRecomputed int
	Batches           int
	Watermark         int64

	Processed       int
	EventsWritten   int
	EventsRetracted int
	ContactPersons  int
}

func (result *RunResult) add(batch activityrepo.ProjectionResult) {
	if batch.Processed > 0 {
		result.Batches++
	}
	result.EventsProjected += batch.EventsWritten + batch.EventsRetracted
	result.PersonsTouched += batch.ContactPersons
	result.Processed += batch.Processed
	result.EventsWritten += batch.EventsWritten
	result.EventsRetracted += batch.EventsRetracted
	result.ContactPersons += batch.ContactPersons
}

type Projector struct {
	store                 projectorStore
	timezone              string
	location              *time.Location
	maxDirectCounterparts int
	batchSize             int
	maxBatches            int
	log                   *slog.Logger
}

func NewProjector(st projectorStore, options Options) (*Projector, error) {
	if st == nil {
		return nil, errors.New("activity projector store is required")
	}
	timezone := options.Timezone
	if timezone == "" {
		timezone = defaultProjectorTimezone
	}
	location, err := LoadZone(timezone)
	if err != nil {
		return nil, err
	}
	batchSize := options.BatchSize
	if batchSize == 0 {
		batchSize = DefaultBatchSize
	}
	maxDirect := options.MaxDirectCounterparts
	if maxDirect == 0 {
		maxDirect = DefaultMaxDirectCounterparts
	}
	if options.MaxBatches < 0 {
		return nil, errors.New("activity: max batches must be non-negative")
	}
	if batchSize < 0 || batchSize > MaxProjectionBatchSize {
		return nil, fmt.Errorf("activity: batch size must be between 1 and %d",
			MaxProjectionBatchSize)
	}
	if maxDirect < 0 || maxDirect > MaxProjectionBatchSize {
		return nil, fmt.Errorf(
			"activity: max direct counterparts must be between 1 and %d",
			MaxProjectionBatchSize)
	}
	log := options.Log
	if log == nil {
		log = slog.Default()
	}
	return &Projector{
		store:                 st,
		timezone:              timezone,
		location:              location,
		maxDirectCounterparts: maxDirect,
		batchSize:             batchSize,
		maxBatches:            options.MaxBatches,
		log:                   log,
	}, nil
}

type projectionBudgetKey struct{}
type projectionBudget struct{ remaining int }

func projectionCheckpoint(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if jobctx.PreemptionRequested(ctx) {
		return ErrWorkRemaining
	}
	if budget, ok := ctx.Value(projectionBudgetKey{}).(*projectionBudget); ok && budget.remaining <= 0 {
		return ErrWorkRemaining
	}
	return nil
}

func useProjectionBatch(ctx context.Context) {
	jobctx.RecordProgress(ctx)
	if budget, ok := ctx.Value(projectionBudgetKey{}).(*projectionBudget); ok {
		budget.remaining--
	}
}

func (p *Projector) RunOnce(ctx context.Context) (RunResult, error) {
	if p.maxBatches > 0 {
		ctx = context.WithValue(ctx, projectionBudgetKey{}, &projectionBudget{remaining: p.maxBatches})
	}
	var result RunResult
	if err := p.convergeTimezone(ctx, &result); err != nil {
		return result, err
	}
	if err := p.convergeDirectLimit(ctx, &result); err != nil {
		return result, err
	}
	transition, err := p.configuredTransition(ctx)
	if err != nil {
		return result, err
	}
	directTransition, err := p.configuredDirectLimitTransition(ctx)
	if err != nil {
		return result, err
	}
	// Queue-first is a correctness boundary: repair-driven dirtiness must not
	// be cleared from old spine rows before the queued redates commit.
	if err := p.drainQueue(ctx, nil, &transition, &directTransition,
		p.location, p.maxDirectCounterparts, &result); err != nil {
		return result, err
	}
	if err := p.reconcileRevisions(
		ctx, transition, directTransition, &result); err != nil {
		return result, err
	}
	if err := p.drainQueue(ctx, nil, &transition, &directTransition,
		p.location, p.maxDirectCounterparts, &result); err != nil {
		return result, err
	}
	watermark, err := p.store.ActivityWatermarkContext(ctx)
	if err != nil {
		p.log.Warn("activity: read watermark failed; scanning from start", "error", err)
		watermark = 0
	}
	result.Watermark = watermark
	for {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		candidates, scanErr := p.store.ScanForActivityProjectionContext(
			ctx, result.Watermark, p.batchSize)
		if scanErr != nil {
			return result, scanErr
		}
		if len(candidates) == 0 {
			break
		}
		if err := p.projectCandidates(
			ctx, candidates, nil, &transition, &directTransition,
			p.location, p.maxDirectCounterparts, &result); err != nil {
			if errors.Is(err, errProjectionTimezoneChanged) {
				return result, fmt.Errorf(
					"activity: timezone changed during forward scan: %w", err)
			}
			return result, err
		}
	}
	if err := p.drainQueue(ctx, nil, &transition, &directTransition,
		p.location, p.maxDirectCounterparts, &result); err != nil {
		return result, err
	}
	return result, nil
}

func (p *Projector) RunBackstop(ctx context.Context) (RunResult, error) {
	var result RunResult
	if err := p.convergeTimezone(ctx, &result); err != nil {
		return result, err
	}
	if err := p.convergeDirectLimit(ctx, &result); err != nil {
		return result, err
	}
	transition, err := p.configuredTransition(ctx)
	if err != nil {
		return result, err
	}
	directTransition, err := p.configuredDirectLimitTransition(ctx)
	if err != nil {
		return result, err
	}
	if err := p.drainQueue(ctx, nil, &transition, &directTransition,
		p.location, p.maxDirectCounterparts, &result); err != nil {
		return result, err
	}
	if err := p.reconcileRevisions(
		ctx, transition, directTransition, &result); err != nil {
		return result, err
	}
	if err := p.store.MarkAllContactStateDirtyContext(ctx); err != nil {
		return result, err
	}
	if err := p.forceScan(ctx, nil, &transition, &directTransition,
		p.location, p.maxDirectCounterparts, &result); err != nil {
		return result, err
	}
	if err := p.drainQueue(ctx, nil, &transition, &directTransition,
		p.location, p.maxDirectCounterparts, &result); err != nil {
		return result, err
	}
	recomputed, err := p.RecomputeStale(ctx)
	result.merge(recomputed)
	return result, err
}

func (p *Projector) ProjectMessages(
	ctx context.Context,
	messageIDs []int64,
) (RunResult, error) {
	var result RunResult
	transition, err := p.store.ActivityTimezoneTransitionContext(ctx)
	if err != nil {
		return result, err
	}
	if transition.Active && transition.Target != p.timezone {
		return result, fmt.Errorf("%w: persisted target %q",
			ErrActivityTimezoneTransitionActive, transition.Target)
	}
	if !transition.Active &&
		(transition.Target != p.timezone || transition.Generation <= 0) {
		return result, fmt.Errorf(
			"activity: timezone %q is not reconciled; run the backstop first",
			p.timezone)
	}
	directTransition, err := p.store.ActivityDirectLimitTransitionContext(ctx)
	if err != nil {
		return result, err
	}
	if directTransition.Active ||
		directTransition.Target != p.maxDirectCounterparts ||
		directTransition.Generation <= 0 {
		return result, fmt.Errorf(
			"activity: max direct counterparts %d is not reconciled; run the backstop first",
			p.maxDirectCounterparts)
	}
	unique := make(map[int64]struct{}, len(messageIDs))
	for _, messageID := range messageIDs {
		if messageID <= 0 {
			return result, errors.New("activity: message id must be positive")
		}
		unique[messageID] = struct{}{}
	}
	sorted := make([]int64, 0, len(unique))
	for messageID := range unique {
		sorted = append(sorted, messageID)
	}
	slices.Sort(sorted)
	for start := 0; start < len(sorted); start += p.batchSize {
		end := min(start+p.batchSize, len(sorted))
		candidates, loadErr := p.store.LoadActivityCandidatesByIDContext(
			ctx, sorted[start:end])
		if loadErr != nil {
			return result, loadErr
		}
		if err := p.projectCandidates(
			ctx, candidates, nil, &transition, &directTransition,
			p.location, p.maxDirectCounterparts, &result); err != nil {
			return result, err
		}
	}
	return result, nil
}

func (p *Projector) RecomputeStale(ctx context.Context) (RunResult, error) {
	var result RunResult
	// A single person's history can span many message batches. Scheduled
	// runs commit each person before checking for a yield or deadline.
	limit := p.batchSize
	if p.maxBatches > 0 {
		limit = 1
	}
	for {
		current, err := p.store.ContactRevisionsContext(ctx)
		if err != nil {
			return result, err
		}
		reconciled, ok, err := p.store.ActivityReconciledRevisionsContext(ctx)
		if err != nil {
			return result, err
		}
		if !ok || current != reconciled {
			return result, errProjectionEpochChanged
		}
		personIDs, err := p.store.StaleContactStatePersonsContext(ctx, limit)
		if err != nil {
			return result, err
		}
		if len(personIDs) == 0 {
			return result, nil
		}
		if err := projectionCheckpoint(ctx); err != nil {
			return result, err
		}
		if err := p.store.RecomputeContactStateContext(
			ctx, personIDs, current); err != nil {
			if _, ok := errors.AsType[*activityrepo.ErrProjectionStale](err); ok {
				return result, errProjectionEpochChanged
			}
			return result, err
		}
		result.PersonsRecomputed += len(personIDs)
		useProjectionBatch(ctx)
		result.Batches++
	}
}

func (p *Projector) convergeTimezone(
	ctx context.Context,
	result *RunResult,
) error {
	for range projectorPassRetries {
		current, err := p.store.ActivityTimezoneTransitionContext(ctx)
		if err != nil {
			return err
		}
		if !current.Active &&
			current.Target == p.timezone &&
			current.Generation > 0 {
			return nil
		}
		if !current.Active {
			current, err = p.store.ClaimActivityTimezoneTransitionContext(
				ctx, p.timezone)
			if err != nil {
				return err
			}
			if !current.Active &&
				current.Target == p.timezone &&
				current.Generation > 0 {
				return nil
			}
		}
		location, err := LoadZone(current.Target)
		if err != nil {
			return fmt.Errorf("activity: persisted timezone transition: %w", err)
		}
		direct, err := p.store.ActivityDirectLimitTransitionContext(ctx)
		if err != nil {
			return err
		}
		if !direct.Active && direct.Generation == 0 {
			direct, err = p.store.ClaimActivityDirectLimitTransitionContext(
				ctx, p.maxDirectCounterparts)
			if err != nil {
				return err
			}
		}
		maxDirect := direct.Target
		if maxDirect <= 0 {
			maxDirect = p.maxDirectCounterparts
		}
		if err := p.forceScan(ctx, nil, &current, &direct,
			location, maxDirect, result); err != nil {
			if errors.Is(err, errProjectionTimezoneChanged) ||
				errors.Is(err, errProjectionDirectLimitChanged) {
				continue
			}
			return err
		}
		if err := p.drainQueue(ctx, nil, &current, &direct,
			location, maxDirect, result); err != nil {
			if errors.Is(err, errProjectionTimezoneChanged) ||
				errors.Is(err, errProjectionDirectLimitChanged) {
				continue
			}
			return err
		}
		if err := p.store.CompleteActivityTimezoneTransitionContext(
			ctx, current); err != nil {
			if _, ok := errors.AsType[*activityrepo.ErrProjectionStale](err); ok {
				continue
			}
			return err
		}
		if direct.Active {
			if err := p.store.CompleteActivityDirectLimitTransitionContext(
				ctx, direct); err != nil {
				if _, ok := errors.AsType[*activityrepo.ErrProjectionStale](err); ok {
					continue
				}
				return err
			}
		}
	}
	return fmt.Errorf("activity: timezone convergence did not stabilize after %d passes",
		projectorPassRetries)
}

func (p *Projector) convergeDirectLimit(
	ctx context.Context,
	result *RunResult,
) error {
	for range projectorPassRetries {
		current, err := p.store.ActivityDirectLimitTransitionContext(ctx)
		if err != nil {
			return err
		}
		if !current.Active && current.Target == p.maxDirectCounterparts &&
			current.Generation > 0 {
			return nil
		}
		if !current.Active {
			current, err = p.store.ClaimActivityDirectLimitTransitionContext(
				ctx, p.maxDirectCounterparts)
			if err != nil {
				return err
			}
			if !current.Active && current.Target == p.maxDirectCounterparts &&
				current.Generation > 0 {
				return nil
			}
		}
		timezone, err := p.configuredTransition(ctx)
		if err != nil {
			return err
		}
		if err := p.forceScan(ctx, nil, &timezone, &current,
			p.location, current.Target, result); err != nil {
			if errors.Is(err, errProjectionTimezoneChanged) ||
				errors.Is(err, errProjectionDirectLimitChanged) {
				continue
			}
			return err
		}
		if err := p.drainQueue(ctx, nil, &timezone, &current,
			p.location, current.Target, result); err != nil {
			if errors.Is(err, errProjectionTimezoneChanged) ||
				errors.Is(err, errProjectionDirectLimitChanged) {
				continue
			}
			return err
		}
		if err := p.store.CompleteActivityDirectLimitTransitionContext(
			ctx, current); err != nil {
			if _, ok := errors.AsType[*activityrepo.ErrProjectionStale](err); ok {
				continue
			}
			return err
		}
	}
	return fmt.Errorf(
		"activity: direct-counterpart convergence did not stabilize after %d passes",
		projectorPassRetries)
}

func (p *Projector) reconcileRevisions(
	ctx context.Context,
	timezoneTransition activityrecord.TimezoneTransition,
	directTransition activityrecord.DirectLimitTransition,
	result *RunResult,
) error {
	for attempt := 0; attempt < projectorPassRetries; attempt++ {
		current, err := p.store.ContactRevisionsContext(ctx)
		if err != nil {
			return err
		}
		target := current
		if err := p.drainQueue(
			ctx, &target, &timezoneTransition, &directTransition,
			p.location, p.maxDirectCounterparts, result); err != nil {
			if errors.Is(err, errProjectionEpochChanged) {
				continue
			}
			return err
		}
		current, err = p.store.ContactRevisionsContext(ctx)
		if err != nil {
			return err
		}
		if current != target {
			continue
		}
		reconciled, ok, err := p.store.ActivityReconciledRevisionsContext(ctx)
		if err != nil {
			return err
		}
		if ok && current == reconciled {
			var recomputed RunResult
			recomputed, err = p.RecomputeStale(ctx)
			result.merge(recomputed)
			if errors.Is(err, errProjectionEpochChanged) {
				continue
			}
			return err
		}
		// Keep committed progress across identity changes. Row revision stamps,
		// the final scan from zero, and the revision CAS establish freshness.
		afterID, err := p.store.ActivityProjectionCursorContext(ctx, "revisions", "")
		if err != nil {
			return err
		}
		resumed := afterID > 0
		restart := false
		for {
			candidates, loadErr := p.store.ScanForActivityProjectionContext(
				ctx, afterID, p.batchSize)
			if loadErr != nil {
				return loadErr
			}
			if len(candidates) == 0 {
				break
			}
			if err := p.projectCandidates(
				ctx, candidates, &target, &timezoneTransition, &directTransition,
				p.location, p.maxDirectCounterparts, result); err != nil {
				if errors.Is(err, errProjectionEpochChanged) {
					restart = true
					break
				}
				return err
			}
			afterID = candidates[len(candidates)-1].MessageID
			if err := p.store.SetActivityProjectionCursorContext(ctx, "revisions", "", afterID); err != nil {
				return err
			}
		}
		if restart {
			continue
		}
		if err := p.drainQueue(
			ctx, &target, &timezoneTransition, &directTransition,
			p.location, p.maxDirectCounterparts, result); err != nil {
			if errors.Is(err, errProjectionEpochChanged) {
				continue
			}
			return err
		}
		remaining, err := p.store.ScanForActivityProjectionContext(
			ctx, 0, 1)
		if err != nil {
			return err
		}
		if len(remaining) != 0 {
			if err := p.store.SetActivityProjectionCursorContext(ctx, "revisions", "", 0); err != nil {
				return err
			}
			// A resumed walk gets one wrap without spending an epoch retry.
			// A walk starting at zero still consumes a retry if it stays stale.
			if resumed {
				attempt--
			}
			continue
		}
		if err := p.store.CompareAndSetActivityReconciledRevisionsContext(
			ctx, target); err != nil {
			if _, ok := errors.AsType[*activityrepo.ErrProjectionStale](err); ok {
				continue
			}
			return err
		}
		recomputed, err := p.RecomputeStale(ctx)
		result.merge(recomputed)
		if err != nil {
			if errors.Is(err, errProjectionEpochChanged) {
				continue
			}
			return err
		}
		return nil
	}
	return fmt.Errorf("activity: identity reconciliation did not stabilize after %d passes",
		projectorPassRetries)
}

func (p *Projector) forceScan(
	ctx context.Context,
	expected *activityrecord.Revisions,
	expectedTimezone *activityrecord.TimezoneTransition,
	expectedDirectLimit *activityrecord.DirectLimitTransition,
	location *time.Location,
	maxDirectCounterparts int,
	result *RunResult,
) error {
	afterID := int64(0)
	pass, token := "", ""
	if expectedTimezone != nil && expectedTimezone.Active {
		pass = "timezone"
	} else if expectedDirectLimit != nil && expectedDirectLimit.Active {
		pass = "direct_limit"
	}
	if pass != "" {
		// The token names only the configuration transition. Rows projected
		// before an identity change keep their old revision stamp, and
		// reconcileRevisions re-projects them afterward, so an identity change
		// must not restart this full-archive scan.
		var timezone activityrecord.TimezoneTransition
		if expectedTimezone != nil {
			timezone = *expectedTimezone
		}
		var directLimit activityrecord.DirectLimitTransition
		if expectedDirectLimit != nil {
			directLimit = *expectedDirectLimit
		}
		token = fmt.Sprintf("%t/%q/%d/%t/%d/%d", timezone.Active, timezone.Target, timezone.Generation,
			directLimit.Active, directLimit.Target, directLimit.Generation)
		var err error
		afterID, err = p.store.ActivityProjectionCursorContext(ctx, pass, token)
		if err != nil {
			return err
		}
	}
	for {
		candidates, err := p.store.ScanAllActivityCandidatesContext(
			ctx, afterID, p.batchSize)
		if err != nil {
			return err
		}
		if len(candidates) == 0 {
			return nil
		}
		if err := p.projectCandidates(
			ctx, candidates, expected, expectedTimezone, expectedDirectLimit,
			location, maxDirectCounterparts, result); err != nil {
			return err
		}
		afterID = candidates[len(candidates)-1].MessageID
		if pass != "" {
			if err := p.store.SetActivityProjectionCursorContext(ctx, pass, token, afterID); err != nil {
				return err
			}
		}
	}
}

func (p *Projector) drainQueue(
	ctx context.Context,
	expected *activityrecord.Revisions,
	expectedTimezone *activityrecord.TimezoneTransition,
	expectedDirectLimit *activityrecord.DirectLimitTransition,
	location *time.Location,
	maxDirectCounterparts int,
	result *RunResult,
) error {
	for {
		expanded, err := p.store.ExpandActivityConversationQueueContext(ctx, func() error { return projectionCheckpoint(ctx) })
		if err != nil {
			return err
		}
		if expanded {
			useProjectionBatch(ctx)
		}
		candidates, err := p.store.LoadQueuedActivityCandidatesContext(
			ctx, p.batchSize)
		if err != nil {
			return err
		}
		if len(candidates) == 0 {
			if expanded {
				continue
			}
			return nil
		}
		if err := p.projectCandidates(
			ctx, candidates, expected, expectedTimezone, expectedDirectLimit,
			location, maxDirectCounterparts, result); err != nil {
			return err
		}
	}
}

func (p *Projector) projectCandidates(
	ctx context.Context,
	candidates []activityrecord.Candidate,
	expected *activityrecord.Revisions,
	expectedTimezone *activityrecord.TimezoneTransition,
	expectedDirectLimit *activityrecord.DirectLimitTransition,
	location *time.Location,
	maxDirectCounterparts int,
	result *RunResult,
) error {
	if len(candidates) == 0 {
		return nil
	}
	if err := projectionCheckpoint(ctx); err != nil {
		return err
	}
	current := candidates
	for attempt := range projectorStaleRetries {
		if expected != nil && !candidatesAtRevision(current, *expected) {
			return errProjectionEpochChanged
		}
		if expectedTimezone != nil &&
			!candidatesAtTimezone(current, *expectedTimezone) {
			return errProjectionTimezoneChanged
		}
		if expectedDirectLimit != nil &&
			!candidatesAtDirectLimit(current, *expectedDirectLimit) {
			return errProjectionDirectLimitChanged
		}
		projections, err := p.projections(
			current, location, maxDirectCounterparts)
		if err != nil {
			return err
		}
		batch, err := p.store.ProjectActivityBatchContext(ctx, projections)
		if err == nil {
			result.add(batch)
			useProjectionBatch(ctx)
			p.advanceWatermark(ctx, current, result)
			return nil
		}
		if _, ok := errors.AsType[*activityrepo.ErrProjectionStale](err); !ok {
			return err
		}
		if attempt+1 == projectorStaleRetries {
			return fmt.Errorf(
				"activity: projection stayed stale after %d attempts: %w",
				projectorStaleRetries, err)
		}
		ids := make([]int64, len(current))
		for index := range current {
			ids[index] = current[index].MessageID
		}
		current, err = p.store.LoadActivityCandidatesByIDContext(ctx, ids)
		if err != nil {
			return err
		}
	}
	return nil
}

func candidatesAtRevision(
	candidates []activityrecord.Candidate,
	expected activityrecord.Revisions,
) bool {
	for _, candidate := range candidates {
		if candidate.IdentityRevision != expected.IdentityRevision ||
			candidate.AccountIdentityRevision != expected.AccountIdentityRevision {
			return false
		}
	}
	return true
}

func candidatesAtTimezone(
	candidates []activityrecord.Candidate,
	expected activityrecord.TimezoneTransition,
) bool {
	for _, candidate := range candidates {
		if candidate.TimezoneTransition != expected {
			return false
		}
	}
	return true
}

func candidatesAtDirectLimit(
	candidates []activityrecord.Candidate,
	expected activityrecord.DirectLimitTransition,
) bool {
	for _, candidate := range candidates {
		if candidate.DirectLimitTransition != expected {
			return false
		}
	}
	return true
}

func (p *Projector) configuredTransition(
	ctx context.Context,
) (activityrecord.TimezoneTransition, error) {
	transition, err := p.store.ActivityTimezoneTransitionContext(ctx)
	if err != nil {
		return activityrecord.TimezoneTransition{}, err
	}
	if transition.Active ||
		transition.Target != p.timezone ||
		transition.Generation <= 0 {
		return activityrecord.TimezoneTransition{},
			fmt.Errorf("%w: expected completed timezone %q",
				errProjectionTimezoneChanged, p.timezone)
	}
	return transition, nil
}

func (p *Projector) configuredDirectLimitTransition(
	ctx context.Context,
) (activityrecord.DirectLimitTransition, error) {
	transition, err := p.store.ActivityDirectLimitTransitionContext(ctx)
	if err != nil {
		return activityrecord.DirectLimitTransition{}, err
	}
	if transition.Active || transition.Target != p.maxDirectCounterparts ||
		transition.Generation <= 0 {
		return activityrecord.DirectLimitTransition{}, fmt.Errorf(
			"%w: expected completed max direct counterparts %d",
			errProjectionDirectLimitChanged, p.maxDirectCounterparts)
	}
	return transition, nil
}

func (p *Projector) advanceWatermark(
	ctx context.Context,
	candidates []activityrecord.Candidate,
	result *RunResult,
) {
	if len(candidates) == 0 {
		return
	}
	messageID := candidates[len(candidates)-1].MessageID
	if messageID <= result.Watermark {
		return
	}
	if err := p.store.SetActivityWatermarkContext(ctx, messageID); err != nil {
		p.log.Warn("activity: advance watermark failed; committed work will be rescanned",
			"message_id", messageID, "error", err)
		return
	}
	result.Watermark = messageID
}

func (result *RunResult) merge(other RunResult) {
	result.EventsProjected += other.EventsProjected
	result.PersonsTouched += other.PersonsTouched
	result.PersonsRecomputed += other.PersonsRecomputed
	result.Batches += other.Batches
	if other.Watermark > result.Watermark {
		result.Watermark = other.Watermark
	}
	result.Processed += other.Processed
	result.EventsWritten += other.EventsWritten
	result.EventsRetracted += other.EventsRetracted
	result.ContactPersons += other.ContactPersons
}

func (p *Projector) projections(
	candidates []activityrecord.Candidate,
	location *time.Location,
	maxDirectCounterparts int,
) ([]activityrepo.Projection, error) {
	result := make([]activityrepo.Projection, 0, len(candidates))
	for _, candidate := range candidates {
		token := activityrepo.ProjectionToken{
			MessageID:               candidate.MessageID,
			Unsent:                  candidate.Unsent,
			SourceID:                candidate.SourceID,
			LastModified:            candidate.LastModified,
			Queue:                   candidate.Queue,
			TimezoneTransition:      candidate.TimezoneTransition,
			DirectLimitTransition:   candidate.DirectLimitTransition,
			IdentityRevision:        candidate.IdentityRevision,
			AccountIdentityRevision: candidate.AccountIdentityRevision,
			ConversationID:          candidate.ConversationID,
			ConversationType:        candidate.ConversationType,
			MessageType:             candidate.MessageType,
		}
		projection := activityrepo.Projection{Token: token}
		if !candidate.Eligible {
			result = append(result, projection)
			continue
		}
		dating, err := DateEvent(Timestamps{
			SentAt:       candidate.SentAt,
			ReceivedAt:   candidate.ReceivedAt,
			InternalDate: candidate.InternalDate,
			DateOnly:     candidate.DateOnly,
		}, location)
		if err != nil {
			return nil, fmt.Errorf(
				"activity: date message %d: %w", candidate.MessageID, err)
		}
		classification := activityrecord.Classify(candidate, maxDirectCounterparts)
		projection.Event = &activityrecord.Event{
			MessageID:                        candidate.MessageID,
			RefKind:                          classification.RefKind,
			SourceID:                         candidate.SourceID,
			ConversationID:                   candidate.ConversationID,
			Channel:                          classification.Channel,
			OccurredAt:                       dating.OccurredAt,
			DateOrigin:                       string(dating.Origin),
			DatePrecision:                    string(dating.Precision),
			Timezone:                         dating.Timezone,
			UTCOffsetMinutes:                 dating.UTCOffsetMinutes,
			LocalDate:                        dating.LocalDate,
			Direction:                        classification.Direction,
			OwnerSourceID:                    classification.OwnerSourceID,
			OwnerAddress:                     classification.OwnerAddress,
			ProjectedLastModified:            candidate.LastModified,
			ProjectedIdentityRevision:        candidate.IdentityRevision,
			ProjectedAccountIdentityRevision: candidate.AccountIdentityRevision,
			Persons:                          classification.Persons,
		}
		result = append(result, projection)
	}
	return result, nil
}
