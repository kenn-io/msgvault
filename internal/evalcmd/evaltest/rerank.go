//go:build fts5 && sqlite_vec

package evaltest

import (
	"context"
	"errors"
	"strings"

	"go.kenn.io/msgvault/internal/vector/rerank"
)

type Recorder struct {
	Requests     map[string][]rerank.Request
	FailAt       map[string]int
	PromoteText  string
	FactoryCalls int
}

type RecordingReranker struct {
	shape    string
	recorder *Recorder
}

func (r *Recorder) ForShape(shape string) *RecordingReranker {
	r.FactoryCalls++
	if r.Requests == nil {
		r.Requests = make(map[string][]rerank.Request)
	}
	return &RecordingReranker{shape: shape, recorder: r}
}

func (r *RecordingReranker) Rerank(ctx context.Context, request rerank.Request) (rerank.Result, error) {
	request.Candidates = append([]string(nil), request.Candidates...)
	r.recorder.Requests[r.shape] = append(r.recorder.Requests[r.shape], request)
	if r.recorder.FailAt[r.shape] == len(r.recorder.Requests[r.shape]) {
		return rerank.Result{}, errors.New("fake provider failure")
	}
	scores := make([]float64, len(request.Candidates))
	for i := range scores {
		if r.recorder.PromoteText != "" {
			if strings.Contains(strings.ToLower(request.Candidates[i]), r.recorder.PromoteText) {
				scores[i] = 1
			}
			continue
		}
		scores[i] = float64(len(scores)-i) / float64(len(scores))
	}
	input, output := int64(5), int64(2)
	requests := 1
	if r.shape == "per-candidate" {
		requests = len(request.Candidates)
	}
	return rerank.Result{Scores: scores, Usage: rerank.Usage{
		Requests: requests, InputTokens: &input, OutputTokens: &output, Complete: true,
	}}, nil
}
