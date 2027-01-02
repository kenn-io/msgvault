package peoplesweep

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"
)

type ContextArchive interface {
	ListPersonSweepHistoricalCandidates(ctx context.Context, request HistoricalCandidateRequest) ([]int64, error)
	SearchPersonSweepMessages(ctx context.Context, request ContextRequest) ([]EvidenceItem, error)
}

type MultiTargetContextArchive interface {
	SearchPersonSweepMessagesForTargets(ctx context.Context, request MultiTargetContextRequest) ([][]EvidenceItem, error)
}

type ContextRetriever interface {
	RetrievePersonSweepContext(ctx context.Context, request ContextRequest) ([]EvidenceItem, error)
}

type MultiTargetContextRetriever interface {
	RetrievePersonSweepContextForTargets(ctx context.Context, request MultiTargetContextRequest) ([][]EvidenceItem, error)
}

type contextRetriever struct {
	archive ContextArchive
}

var _ MultiTargetContextRetriever = (*contextRetriever)(nil)

func NewContextRetriever(archive ContextArchive) ContextRetriever {
	return &contextRetriever{archive: archive}
}

type resolvedContextPopulation struct {
	candidates []int64
	allowed    map[int64]struct{}
	after      *time.Time
	before     *time.Time
	limit      int
}

func (r *contextRetriever) resolveContextPopulation(
	ctx context.Context,
	personID int64,
	sourceClasses []SourceClass,
	sourceSince, sourceUntil string,
	throughSequence int64,
	candidateIDs []int64,
	historicalCandidateLimit, limit int,
) (resolvedContextPopulation, error) {
	if r.archive == nil || personID <= 0 {
		return resolvedContextPopulation{}, errors.New("person sweep context requires archive and person")
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 2000 {
		return resolvedContextPopulation{}, errors.New("person sweep context limit exceeds 2000 items")
	}
	candidates := append([]int64(nil), candidateIDs...)
	if len(candidates) == 0 {
		candidateLimit := historicalCandidateLimit
		if candidateLimit <= 0 {
			candidateLimit = 2000
		}
		candidateLimit = min(candidateLimit, 2000)
		var err error
		candidates, err = r.archive.ListPersonSweepHistoricalCandidates(ctx, HistoricalCandidateRequest{
			PersonID: personID, SourceClasses: append([]SourceClass(nil), sourceClasses...),
			SourceSince: sourceSince, SourceUntil: sourceUntil,
			ThroughSequence: throughSequence, Limit: candidateLimit,
		})
		if err != nil {
			return resolvedContextPopulation{}, fmt.Errorf("list person sweep candidates: %w", err)
		}
	}
	if len(candidates) > 2000 {
		return resolvedContextPopulation{}, errors.New("person sweep candidate population exceeds 2000 IDs")
	}
	for _, id := range candidates {
		if id <= 0 {
			return resolvedContextPopulation{}, errors.New("person sweep candidate IDs must be positive")
		}
	}
	candidates = stableUniquePositive(candidates)
	after, before, err := contextDateBounds(sourceSince, sourceUntil)
	if err != nil {
		return resolvedContextPopulation{}, err
	}
	allowed := make(map[int64]struct{}, len(candidates))
	for _, id := range candidates {
		allowed[id] = struct{}{}
	}
	return resolvedContextPopulation{
		candidates: candidates,
		allowed:    allowed,
		after:      after,
		before:     before,
		limit:      limit,
	}, nil
}

func (r *contextRetriever) RetrievePersonSweepContext(ctx context.Context, request ContextRequest) ([]EvidenceItem, error) {
	pop, err := r.resolveContextPopulation(
		ctx, request.PersonID, request.SourceClasses, request.SourceSince, request.SourceUntil,
		request.ThroughSequence, request.CandidateMessageIDs, request.HistoricalCandidateLimit, request.Limit,
	)
	if err != nil {
		return nil, err
	}
	if len(pop.candidates) == 0 {
		return []EvidenceItem{}, nil
	}
	request.CandidateMessageIDs = pop.candidates
	request.Limit = pop.limit
	lexical, err := r.archive.SearchPersonSweepMessages(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("search person sweep messages: %w", err)
	}
	return rankPersonSweepContext(request.PersonID, request.SourceClasses, pop.allowed, pop.after, pop.before, lexical, pop.limit)
}

func (r *contextRetriever) RetrievePersonSweepContextForTargets(
	ctx context.Context,
	request MultiTargetContextRequest,
) ([][]EvidenceItem, error) {
	if len(request.Targets) == 0 {
		if r.archive == nil || request.PersonID <= 0 {
			return nil, errors.New("person sweep context requires archive and person")
		}
		if request.Limit > 2000 {
			return nil, errors.New("person sweep context limit exceeds 2000 items")
		}
		if _, _, err := contextDateBounds(request.SourceSince, request.SourceUntil); err != nil {
			return nil, err
		}
		return [][]EvidenceItem{}, nil
	}
	pop, err := r.resolveContextPopulation(
		ctx, request.PersonID, request.SourceClasses, request.SourceSince, request.SourceUntil,
		request.ThroughSequence, request.CandidateMessageIDs, request.HistoricalCandidateLimit, request.Limit,
	)
	if err != nil {
		return nil, err
	}
	out := make([][]EvidenceItem, len(request.Targets))
	if len(pop.candidates) == 0 {
		for index := range out {
			out[index] = []EvidenceItem{}
		}
		return out, nil
	}
	if multi, ok := r.archive.(MultiTargetContextArchive); ok {
		batchReq := request
		batchReq.CandidateMessageIDs = pop.candidates
		batchReq.Limit = pop.limit
		perTarget, searchErr := multi.SearchPersonSweepMessagesForTargets(ctx, batchReq)
		if searchErr != nil {
			return nil, fmt.Errorf("search person sweep messages: %w", searchErr)
		}
		if len(perTarget) != len(request.Targets) {
			return nil, fmt.Errorf("search person sweep messages returned %d target lists, want %d",
				len(perTarget), len(request.Targets))
		}
		for index, lexical := range perTarget {
			ranked, rankErr := rankPersonSweepContext(
				request.PersonID, request.SourceClasses, pop.allowed, pop.after, pop.before, lexical, pop.limit)
			if rankErr != nil {
				return nil, rankErr
			}
			out[index] = ranked
		}
		return out, nil
	}
	for index, target := range request.Targets {
		lexical, searchErr := r.archive.SearchPersonSweepMessages(ctx, ContextRequest{
			PersonID:                 request.PersonID,
			Target:                   target,
			CandidateMessageIDs:      append([]int64(nil), pop.candidates...),
			SourceClasses:            append([]SourceClass(nil), request.SourceClasses...),
			SourceSince:              request.SourceSince,
			SourceUntil:              request.SourceUntil,
			HistoricalCandidateLimit: request.HistoricalCandidateLimit,
			Limit:                    pop.limit,
			ThroughSequence:          request.ThroughSequence,
		})
		if searchErr != nil {
			return nil, fmt.Errorf("search person sweep messages: %w", searchErr)
		}
		ranked, rankErr := rankPersonSweepContext(
			request.PersonID, request.SourceClasses, pop.allowed, pop.after, pop.before, lexical, pop.limit)
		if rankErr != nil {
			return nil, rankErr
		}
		out[index] = ranked
	}
	return out, nil
}

func rankPersonSweepContext(
	personID int64,
	sourceClasses []SourceClass,
	allowed map[int64]struct{},
	after, before *time.Time,
	lexical []EvidenceItem,
	limit int,
) ([]EvidenceItem, error) {
	type ranked struct {
		item  EvidenceItem
		score float64
		order int
	}
	byKey := make(map[string]*ranked)
	order := 0
	add := func(item EvidenceItem, rank int) error {
		if item.PersonID != personID {
			return fmt.Errorf("archive result %d belongs to person %d, not requested person %d",
				item.Ref.MessageID, item.PersonID, personID)
		}
		if err := ValidatePersonSweepEvidenceItem(item); err != nil {
			return fmt.Errorf("invalid person sweep archive item: %w", err)
		}
		if _, ok := allowed[item.Ref.MessageID]; !ok {
			return fmt.Errorf("archive result %d escaped person candidate scope", item.Ref.MessageID)
		}
		if !contextAllowsItem(item, sourceClasses, after, before) {
			return nil
		}
		key := evidenceCoordinateKey(item.Ref)
		entry, ok := byKey[key]
		if !ok {
			entry = &ranked{item: item, order: order}
			byKey[key] = entry
			order++
		}
		entry.score += 1 / float64(60+rank)
		return nil
	}
	seenLexical := make(map[string]struct{}, len(lexical))
	lexicalRank := 0
	for _, item := range lexical {
		if item.PersonID != personID {
			return nil, fmt.Errorf("archive result %d belongs to person %d, not requested person %d",
				item.Ref.MessageID, item.PersonID, personID)
		}
		key := evidenceCoordinateKey(item.Ref)
		if _, ok := seenLexical[key]; ok {
			continue
		}
		seenLexical[key] = struct{}{}
		lexicalRank++
		if err := add(item, lexicalRank); err != nil {
			return nil, err
		}
	}
	results := make([]ranked, 0, len(byKey))
	for _, entry := range byKey {
		results = append(results, *entry)
	}
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].score != results[j].score {
			return results[i].score > results[j].score
		}
		return results[i].order < results[j].order
	})

	out := make([]EvidenceItem, 0, min(limit, len(results)))
	seen := make(map[string]struct{})
	for _, entry := range results {
		key := evidenceCoordinateKey(entry.item.Ref)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, entry.item)
		if len(out) == limit {
			return out, nil
		}
	}
	return out, nil
}

func stableUniquePositive(ids []int64) []int64 {
	seen := make(map[int64]struct{}, len(ids))
	out := ids[:0]
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func contextDateBounds(since, until string) (*time.Time, *time.Time, error) {
	var after, before *time.Time
	if since != "" {
		value, err := time.Parse("2006-01-02", since)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid source since date: %w", err)
		}
		value = value.UTC()
		after = &value
	}
	if until != "" {
		value, err := time.Parse("2006-01-02", until)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid source until date: %w", err)
		}
		value = value.UTC().AddDate(0, 0, 1)
		before = &value
	}
	if after != nil && before != nil && !after.Before(*before) {
		return nil, nil, errors.New("invalid source date range")
	}
	return after, before, nil
}

func sweepClassAllowed(classes []SourceClass, lane SourceClass) bool {
	if len(classes) == 0 {
		return true
	}
	return slices.Contains(classes, lane)
}

func contextAllowsItem(item EvidenceItem, classes []SourceClass, after, before *time.Time) bool {
	if !sweepClassAllowed(classes, item.SourceClass) {
		return false
	}
	if after != nil && item.EventTime.Before(*after) {
		return false
	}
	if before != nil && !item.EventTime.Before(*before) {
		return false
	}
	return true
}

func evidenceCoordinateKey(ref EvidenceRef) string {
	return fmt.Sprintf("%s/%d/%d/%d/%s/%s/%d/%d", ref.SourceLane, ref.SourceID,
		ref.MessageID, ref.AttachmentID, ref.OccurrenceKey, ref.ChunkKey, ref.SpanStart, ref.SpanEnd)
}
