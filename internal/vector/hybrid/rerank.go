package hybrid

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/rerank"
)

// ErrRerankNotConfigured is returned when a request asks for reranking but
// the engine has no rerank stage configured.
var ErrRerankNotConfigured = errors.New("reranking is not configured")

// FailureCandidateText is the fallback category when candidate text cannot be loaded.
const FailureCandidateText = "candidate_text"

// FailurePolicy is the fallback category when conversation policy blocks
// uploading candidate text to the reranker.
const FailurePolicy = "policy"

// CandidateTexts returns the preprocessed text for each message ID in order.
type CandidateTexts func(ctx context.Context, ids []int64) ([]string, error)

// RerankStage reorders the head of a retrieval result using a reranker.
type RerankStage struct {
	Reranker   rerank.Reranker
	Texts      CandidateTexts
	Model      string
	Candidates int
	// PreparePolicy, when set, captures the archive's conversation policy
	// before candidate text is loaded.
	PreparePolicy func(ctx context.Context) (context.Context, error)
	// AdmitPolicy, when set, binds the candidate message IDs about to be
	// uploaded and returns a Request.Admit callback that rechecks eligibility
	// immediately before the provider request leaves.
	AdmitPolicy func(ctx context.Context, ids []int64) (context.Context, func(context.Context) error)
}

func (s *RerankStage) window() int {
	return min(s.Candidates, rerank.MaxCohereCandidates)
}

// RerankMeta describes what the rerank stage did for one search.
type RerankMeta struct {
	Requested  bool
	Applied    bool
	Model      string
	Candidates int
	Duration   time.Duration
	Fallback   string
	Err        error
}

// RerankAvailable reports whether the engine has a rerank stage.
func (e *Engine) RerankAvailable() bool { return e != nil && e.cfg.Rerank != nil }

func (e *Engine) applyRerank(
	ctx context.Context, query string, hits []vector.FusedHit, limit int, meta ResultMeta,
) ([]vector.FusedHit, ResultMeta, error) {
	stage := e.cfg.Rerank
	meta.Rerank = RerankMeta{Requested: true, Model: stage.Model}
	started := time.Now()
	reordered, applied, err := stage.rerank(ctx, query, hits)
	meta.Rerank.Duration = time.Since(started)
	switch {
	case err != nil && ctx.Err() != nil:
		return nil, ResultMeta{}, fmt.Errorf("rerank: %w", ctx.Err())
	case err != nil:
		meta.Rerank.Fallback = failureCategory(err)
		meta.Rerank.Err = err
	default:
		hits = reordered
		meta.Rerank.Applied = true
		meta.Rerank.Candidates = applied
	}
	if len(hits) > limit {
		hits = hits[:limit]
		meta.PoolSaturated = true
	}
	meta.ReturnedCount = len(hits)
	return hits, meta, nil
}

func failureCategory(err error) string {
	if _, ok := errors.AsType[policyAdmitError](err); ok {
		return FailurePolicy
	}
	if _, ok := errors.AsType[candidateTextError](err); ok {
		return FailureCandidateText
	}
	return rerank.FailureCategory(err)
}

type policyAdmitError struct{ err error }

func (e policyAdmitError) Error() string { return "rerank policy admission: " + e.err.Error() }
func (e policyAdmitError) Unwrap() error { return e.err }

type candidateTextError struct{ err error }

func (e candidateTextError) Error() string { return "load candidate text: " + e.err.Error() }
func (e candidateTextError) Unwrap() error { return e.err }

func (s *RerankStage) rerank(ctx context.Context, query string, hits []vector.FusedHit) ([]vector.FusedHit, int, error) {
	window := min(len(hits), s.window())
	if window == 0 {
		return hits, 0, nil
	}
	if s.PreparePolicy != nil {
		var err error
		ctx, err = s.PreparePolicy(ctx)
		if err != nil {
			return nil, 0, candidateTextError{err: err}
		}
	}
	ids := make([]int64, window)
	for i := range window {
		ids[i] = hits[i].MessageID
	}
	texts, err := s.Texts(ctx, ids)
	if err != nil {
		return nil, 0, candidateTextError{err: err}
	}
	if len(texts) != window {
		return nil, 0, candidateTextError{err: fmt.Errorf("loaded %d texts for %d candidates", len(texts), window)}
	}
	scored := make([]int, 0, window)
	scoredIDs := make([]int64, 0, window)
	candidates := make([]string, 0, window)
	var unscored []int
	for i, text := range texts {
		if text == "" {
			unscored = append(unscored, i)
			continue
		}
		scored = append(scored, i)
		scoredIDs = append(scoredIDs, ids[i])
		candidates = append(candidates, text)
	}
	if len(candidates) == 0 {
		return hits, 0, nil
	}
	var admit func(context.Context) error
	if s.AdmitPolicy != nil {
		var rawAdmit func(context.Context) error
		ctx, rawAdmit = s.AdmitPolicy(ctx, scoredIDs)
		if rawAdmit != nil {
			admit = func(admitCtx context.Context) error {
				if err := rawAdmit(admitCtx); err != nil {
					return policyAdmitError{err: err}
				}
				return nil
			}
		}
	}
	result, err := s.Reranker.Rerank(ctx, rerank.Request{Query: query, Candidates: candidates, Admit: admit})
	if err != nil {
		return nil, 0, err
	}
	if len(result.Scores) != len(candidates) {
		return nil, 0, &rerank.Error{Category: rerank.FailureInvalidResponse}
	}
	order, err := orderFiniteScores(result.Scores)
	if err != nil {
		return nil, 0, &rerank.Error{Category: rerank.FailureInvalidResponse}
	}
	out := make([]vector.FusedHit, 0, len(hits))
	for _, position := range order {
		hit := hits[scored[position]]
		score := result.Scores[position]
		hit.RerankScore = &score
		out = append(out, hit)
	}
	for _, i := range unscored {
		out = append(out, hits[i])
	}
	out = append(out, hits[window:]...)
	return out, len(candidates), nil
}

// orderFiniteScores returns stable descending indices for any finite scores
// (including negative or >1 raw logits returned by TEI/vLLM rerankers).
func orderFiniteScores(scores []float64) ([]int, error) {
	for i, score := range scores {
		if math.IsNaN(score) || math.IsInf(score, 0) {
			return nil, fmt.Errorf("score %d is not finite", i)
		}
	}
	indices := make([]int, len(scores))
	for i := range indices {
		indices[i] = i
	}
	slices.SortStableFunc(indices, func(i, j int) int {
		switch {
		case scores[i] > scores[j]:
			return -1
		case scores[i] < scores[j]:
			return 1
		default:
			return 0
		}
	})
	return indices, nil
}
