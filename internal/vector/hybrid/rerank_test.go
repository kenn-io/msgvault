//go:build sqlite_vec

package hybrid

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/rerank"
)

type scriptedReranker struct {
	requests []rerank.Request
	scores   map[string]float64
	err      error
	onCall   func()
}

func (s *scriptedReranker) Rerank(ctx context.Context, request rerank.Request) (rerank.Result, error) {
	if request.Admit != nil {
		if err := request.Admit(ctx); err != nil {
			return rerank.Result{}, err
		}
	}
	s.requests = append(s.requests, request)
	if s.onCall != nil {
		s.onCall()
	}
	if s.err != nil {
		return rerank.Result{}, s.err
	}
	if err := ctx.Err(); err != nil {
		return rerank.Result{}, err
	}
	scores := make([]float64, len(request.Candidates))
	for i, candidate := range request.Candidates {
		scores[i] = s.scores[candidate]
	}
	return rerank.Result{Scores: scores, Usage: rerank.Usage{Requests: 1}}, nil
}

var fixtureTexts = map[int64]string{1: "meeting tomorrow", 2: "lunch plans", 3: "travel itinerary"}

func textsFrom(texts map[int64]string) CandidateTexts {
	return func(_ context.Context, ids []int64) ([]string, error) {
		out := make([]string, len(ids))
		for i, id := range ids {
			out[i] = texts[id]
		}
		return out, nil
	}
}

func withRerank(f *engineFixture, reranker rerank.Reranker, texts CandidateTexts, candidates int) {
	f.Engine.cfg.Rerank = &RerankStage{
		Reranker: reranker, Texts: texts, Model: "test/reranker", Candidates: candidates,
	}
}

func hitIDs(hits []vector.FusedHit) []int64 {
	ids := make([]int64, len(hits))
	for i, hit := range hits {
		ids[i] = hit.MessageID
	}
	return ids
}

func baselineOrder(t *testing.T, f *engineFixture) []int64 {
	t.Helper()
	hits, _, err := f.Engine.Search(t.Context(), SearchRequest{Mode: ModeHybrid, FreeText: "meeting", Terms: []string{"meeting"}, Limit: 3})
	require.NoError(t, err)
	return hitIDs(hits)
}

func TestEngineRerankReordersWidensAndTrims(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newEngineFixture(t)
	f.Engine.cfg.KPerSignal = 1 // Verify reranking widens KPerSignal to at least Candidates.
	reranker := &scriptedReranker{scores: map[string]float64{
		"travel itinerary": 3.5, "lunch plans": 0.0, "meeting tomorrow": -1.25,
	}}
	withRerank(f, reranker, textsFrom(fixtureTexts), 3)

	hits, meta, err := f.Engine.Search(t.Context(), SearchRequest{
		Mode: ModeHybrid, FreeText: "meeting", Terms: []string{"meeting"}, Limit: 1, Rerank: true,
	})
	require.NoError(err)
	assert.Equal([]int64{3}, hitIDs(hits))
	require.NotNil(hits[0].RerankScore)
	assert.InDelta(3.5, *hits[0].RerankScore, 1e-9)
	assert.True(meta.Rerank.Requested)
	assert.True(meta.Rerank.Applied)
	assert.Equal("test/reranker", meta.Rerank.Model)
	assert.Equal(3, meta.Rerank.Candidates)
	assert.True(meta.PoolSaturated)
	assert.Equal(1, meta.ReturnedCount)
	require.Len(reranker.requests, 1)
	assert.Len(reranker.requests[0].Candidates, 3)
}

func TestEngineRerankTailAndEmptyTexts(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newEngineFixture(t)
	baseline := baselineOrder(t, f)
	require.Len(baseline, 3)

	// Tail hit outside the rerank window stays in retrieval order with nil RerankScore.
	reranker := &scriptedReranker{scores: map[string]float64{
		fixtureTexts[baseline[0]]: 0.2, fixtureTexts[baseline[1]]: 0.8,
	}}
	withRerank(f, reranker, textsFrom(fixtureTexts), 2)
	hits, _, err := f.Engine.Search(t.Context(), SearchRequest{Mode: ModeHybrid, FreeText: "meeting", Terms: []string{"meeting"}, Limit: 3, Rerank: true})
	require.NoError(err)
	assert.Equal([]int64{baseline[1], baseline[0], baseline[2]}, hitIDs(hits))
	assert.Nil(hits[2].RerankScore)

	// Missing candidate text is skipped from provider call and follows scored hits.
	texts := map[int64]string{baseline[0]: "first", baseline[2]: "third"}
	reranker2 := &scriptedReranker{scores: map[string]float64{"first": 0.1, "third": 0.7}}
	withRerank(f, reranker2, textsFrom(texts), 10)
	hits, meta, err := f.Engine.Search(t.Context(), SearchRequest{Mode: ModeHybrid, FreeText: "meeting", Terms: []string{"meeting"}, Limit: 3, Rerank: true})
	require.NoError(err)
	assert.Equal([]int64{baseline[2], baseline[0], baseline[1]}, hitIDs(hits))
	assert.Equal(2, meta.Rerank.Candidates)
}

func TestEngineRerankFallbackCancellationAndNotConfigured(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reranker *scriptedReranker
		texts    CandidateTexts
		fallback string
	}{
		{"provider error", &scriptedReranker{err: &rerank.Error{Category: rerank.FailureProviderStatus, Status: 502}}, textsFrom(fixtureTexts), rerank.FailureProviderStatus},
		{"timeout", &scriptedReranker{err: &rerank.Error{Category: rerank.FailureTimeout}}, textsFrom(fixtureTexts), rerank.FailureTimeout},
		{"invalid response", &scriptedReranker{err: &rerank.Error{Category: rerank.FailureInvalidResponse}}, textsFrom(fixtureTexts), rerank.FailureInvalidResponse},
		{"candidate text failure", &scriptedReranker{}, func(context.Context, []int64) ([]string, error) { return nil, errors.New("db locked") }, FailureCandidateText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEngineFixture(t)
			baseline := baselineOrder(t, f)
			withRerank(f, tc.reranker, tc.texts, 10)
			hits, meta, err := f.Engine.Search(t.Context(), SearchRequest{Mode: ModeHybrid, FreeText: "meeting", Terms: []string{"meeting"}, Limit: 3, Rerank: true})
			require.NoError(t, err)
			assert.Equal(t, baseline, hitIDs(hits))
			assert.True(t, meta.Rerank.Requested)
			assert.False(t, meta.Rerank.Applied)
			assert.Equal(t, tc.fallback, meta.Rerank.Fallback)
			assert.Error(t, meta.Rerank.Err)
		})
	}

	t.Run("caller cancellation", func(t *testing.T) {
		f := newEngineFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		withRerank(f, &scriptedReranker{onCall: cancel}, textsFrom(fixtureTexts), 10)
		_, _, err := f.Engine.Search(ctx, SearchRequest{Mode: ModeHybrid, FreeText: "meeting", Terms: []string{"meeting"}, Limit: 3, Rerank: true})
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("not configured", func(t *testing.T) {
		f := newEngineFixture(t)
		assert.False(t, f.Engine.RerankAvailable())
		_, _, err := f.Engine.Search(t.Context(), SearchRequest{Mode: ModeHybrid, FreeText: "meeting", Terms: []string{"meeting"}, Limit: 3, Rerank: true})
		require.ErrorIs(t, err, ErrRerankNotConfigured)
	})

	t.Run("policy admit blocks upload", func(t *testing.T) {
		f := newEngineFixture(t)
		baseline := baselineOrder(t, f)
		reranker := &scriptedReranker{scores: map[string]float64{"meeting tomorrow": 1.0, "lunch plans": 2.0, "travel itinerary": 3.0}}
		var prepared bool
		var admittedIDs []int64
		f.Engine.cfg.Rerank = &RerankStage{
			Reranker:   reranker,
			Texts:      textsFrom(fixtureTexts),
			Model:      "test/reranker",
			Candidates: 10,
			PreparePolicy: func(ctx context.Context) (context.Context, error) {
				prepared = true
				return ctx, nil
			},
			AdmitPolicy: func(ctx context.Context, ids []int64) (context.Context, func(context.Context) error) {
				admittedIDs = append([]int64(nil), ids...)
				return ctx, func(context.Context) error { return errors.New("conversation excluded") }
			},
		}
		hits, meta, err := f.Engine.Search(t.Context(), SearchRequest{Mode: ModeHybrid, FreeText: "meeting", Terms: []string{"meeting"}, Limit: 3, Rerank: true})
		require.NoError(t, err)
		assert.True(t, prepared)
		assert.Equal(t, baseline, admittedIDs)
		assert.Empty(t, reranker.requests, "provider must not be called when Admit fails")
		assert.Equal(t, baseline, hitIDs(hits))
		assert.False(t, meta.Rerank.Applied)
		assert.Equal(t, FailurePolicy, meta.Rerank.Fallback)
	})
}

func TestEngineRerankPaginationStabilityAndSeparateRerankContext(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newEngineFixture(t)
	ctx := t.Context()

	// Build an overlapping 5-message corpus where message 12 sits at rank 3 in
	// both BM25 and vector legs:
	//   BM25 top-3:   10 (rank 1), 11 (rank 2), 12 (rank 3)
	//   Vector top-3: 13 (rank 1), 14 (rank 2), 12 (rank 3)
	// At KPerSignal=2, message 12 is absent from both legs so {10, 13} form the
	// top-2 rerank window. If pagination past Candidates=2 expanded KPerSignal
	// to Limit=3, message 12 would score 2/(60+3) > 1/(60+1), jump to #1 in RRF
	// fusion, enter the top-2 rerank window, and reshuffle pages 1-2.
	rows := []struct {
		id      int64
		subject string
		body    string
		vec     []float32
	}{
		{10, "notes", "ledger ledger ledger alpha", []float32{0.1, 0.995, 0, 0}},
		{11, "notes", "ledger ledger alpha beta gamma delta", []float32{0, 1, 0, 0}},
		{12, "notes", "ledger alpha beta gamma delta epsilon zeta eta theta iota", []float32{0.7, 0.714, 0, 0}},
		{13, "quarterly", "review summary", []float32{1, 0, 0, 0}},
		{14, "annual", "planning overview", []float32{0.9, 0.436, 0, 0}},
	}
	gid, err := f.Backend.CreateGeneration(ctx, "fake-model", 4, "")
	require.NoError(err)
	chunks := make([]vector.Chunk, 0, len(rows))
	texts := make(map[int64]string, len(rows))
	for _, r := range rows {
		_, err := f.MainDB.ExecContext(ctx, `INSERT INTO messages (id, subject) VALUES (?, ?)`, r.id, r.subject)
		require.NoError(err)
		_, err = f.MainDB.ExecContext(ctx, `INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)`, r.id, r.body)
		require.NoError(err)
		_, err = f.MainDB.ExecContext(ctx, `INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`, r.id, r.subject, r.body)
		require.NoError(err)
		chunks = append(chunks, vector.Chunk{MessageID: r.id, Vector: r.vec, SourceCharLen: len(r.body)})
		texts[r.id] = r.body
	}
	require.NoError(f.Backend.Upsert(ctx, gid, chunks))
	require.NoError(f.Backend.ActivateGeneration(ctx, gid, true))

	scores := map[string]float64{
		texts[10]: -0.5,
		texts[11]: 0.5,
		texts[12]: 9.0, // Highest score if it ever enters the rerank window.
		texts[13]: 2.5,
		texts[14]: 1.0,
	}

	// KPerSignal < Candidates so reranking widens KPerSignal to Candidates (2),
	// and keeps it fixed at 2 even when Limit grows to 3 for deeper pages.
	f.Engine.cfg.KPerSignal = 1
	withRerank(f, &scriptedReranker{scores: scores}, textsFrom(texts), 2)

	page1, _, err := f.Engine.Search(ctx, SearchRequest{Mode: ModeHybrid, FreeText: "ledger", Terms: []string{"ledger"}, Limit: 1, Rerank: true})
	require.NoError(err)
	page2, _, err := f.Engine.Search(ctx, SearchRequest{Mode: ModeHybrid, FreeText: "ledger", Terms: []string{"ledger"}, Limit: 2, Rerank: true})
	require.NoError(err)
	page3, _, err := f.Engine.Search(ctx, SearchRequest{Mode: ModeHybrid, FreeText: "ledger", Terms: []string{"ledger"}, Limit: 3, Rerank: true})
	require.NoError(err)

	require.Len(page1, 1)
	require.Len(page2, 2)
	require.Len(page3, 3)
	assert.Equal([]int64{13, 10}, hitIDs(page2), "fixed KPerSignal=2 keeps {10, 13} in the top-2 rerank window")
	assert.Equal(hitIDs(page1), hitIDs(page2[:1]), "page 2 prefix must match page 1")
	assert.Equal(hitIDs(page2), hitIDs(page3[:2]), "page 3 prefix must match page 2 without reshuffling")

	// Prove the corpus actually flips when KPerSignal grows to 3 (the regression
	// this test guards against): message 12 jumps into the top-2 rerank window.
	f.Engine.cfg.KPerSignal = 3
	deeper, _, err := f.Engine.Search(ctx, SearchRequest{Mode: ModeHybrid, FreeText: "ledger", Terms: []string{"ledger"}, Limit: 3, Rerank: true})
	require.NoError(err)
	require.Len(deeper, 3)
	assert.Equal(int64(12), deeper[0].MessageID, "deeper KPerSignal=3 must promote dual-signal message 12 into the rerank window")

	// Separate rerankCtx keeps reranking alive when retrievalCtx is canceled
	// after retrieval completes (such as mode=auto's shortened retrieval budget).
	f.Engine.cfg.KPerSignal = 1
	retrievalCtx, cancelRetrieval := context.WithCancel(ctx)
	defer cancelRetrieval()
	reranker := &scriptedReranker{
		scores: scores,
		onCall: cancelRetrieval,
	}
	withRerank(f, reranker, textsFrom(texts), 2)
	hits, meta, err := f.Engine.SearchWithRerankContext(retrievalCtx, ctx, SearchRequest{
		Mode: ModeHybrid, FreeText: "ledger", Terms: []string{"ledger"}, Limit: 2, Rerank: true,
	})
	require.NoError(err)
	assert.True(meta.Rerank.Applied)
	assert.Equal(hitIDs(page2), hitIDs(hits))

	// Vector mode must keep its candidate budget fixed across pages so an
	// approximate backend whose recall pool grows with k cannot discover a new
	// high-rerank candidate on later pages and repeat or skip messages across
	// page boundaries.
	approxBackend := &expandingApproxVectorBackend{
		Backend: f.Backend,
		byK: func(k int) []vector.Hit {
			pool := []vector.Hit{
				{MessageID: 13, Score: 0.95, Rank: 1},
				{MessageID: 14, Score: 0.90, Rank: 2},
			}
			if k >= 3 {
				pool = []vector.Hit{
					{MessageID: 12, Score: 0.98, Rank: 1},
					{MessageID: 13, Score: 0.95, Rank: 2},
					{MessageID: 14, Score: 0.90, Rank: 3},
				}
			}
			if k >= 4 {
				pool = []vector.Hit{
					{MessageID: 11, Score: 0.99, Rank: 1},
					{MessageID: 12, Score: 0.98, Rank: 2},
					{MessageID: 13, Score: 0.95, Rank: 3},
					{MessageID: 14, Score: 0.90, Rank: 4},
				}
			}
			if len(pool) > k {
				pool = pool[:k]
			}
			return pool
		},
	}
	vecScores := map[string]float64{
		texts[11]: 10.0,
		texts[12]: 9.0,
		texts[13]: 2.5,
		texts[14]: 1.0,
	}
	vecEngine := NewEngine(approxBackend, f.MainDB, &fakeEmbedder{dim: 4}, Config{
		ExpectedFingerprint: f.Fingerprint,
		RRFK:                60,
		KPerSignal:          3,
		SubjectBoost:        1.0,
		Rerank: &RerankStage{
			Reranker:   &scriptedReranker{scores: vecScores},
			Texts:      textsFrom(texts),
			Model:      "test/reranker",
			Candidates: 2,
		},
	})
	vecPage1, _, err := vecEngine.Search(ctx, SearchRequest{Mode: ModeVector, FreeText: "ledger", Limit: 1, Rerank: true})
	require.NoError(err)
	vecPage2, _, err := vecEngine.Search(ctx, SearchRequest{Mode: ModeVector, FreeText: "ledger", Limit: 2, Rerank: true})
	require.NoError(err)
	vecPage3, _, err := vecEngine.Search(ctx, SearchRequest{Mode: ModeVector, FreeText: "ledger", Limit: 3, Rerank: true})
	require.NoError(err)
	vecPage4, _, err := vecEngine.Search(ctx, SearchRequest{Mode: ModeVector, FreeText: "ledger", Limit: 4, Rerank: true})
	require.NoError(err)

	require.Len(vecPage1, 1)
	require.Len(vecPage2, 2)
	require.Len(vecPage3, 3)
	require.Len(vecPage4, 3)
	assert.Equal([]int{3, 3, 3, 3}, approxBackend.seenK, "vector rerank must keep retrieval budget fixed across pages")
	assert.Equal([]int64{12, 13, 14}, hitIDs(vecPage3))
	assert.Nil(vecPage3[2].RerankScore, "tail hit past rerank window must keep retrieval order without rerank score")
	assert.Equal(hitIDs(vecPage1), hitIDs(vecPage2[:1]), "vector page 2 prefix must match page 1")
	assert.Equal(hitIDs(vecPage2), hitIDs(vecPage3[:2]), "vector page 3 prefix must match page 2 across rerank window boundary")
	assert.Equal(hitIDs(vecPage3), hitIDs(vecPage4), "vector page 4 must not expand past fixed candidate budget")
}

type expandingApproxVectorBackend struct {
	vector.Backend

	seenK []int
	byK   func(k int) []vector.Hit
}

func (b *expandingApproxVectorBackend) SearchWithMetadata(
	_ context.Context, _ vector.GenerationID, _ []float32, k int, _ vector.Filter,
) ([]vector.Hit, vector.SearchMetadata, error) {
	b.seenK = append(b.seenK, k)
	hits := b.byK(k)
	return hits, vector.SearchMetadata{PoolSaturated: len(hits) >= k, Accelerator: "vec1_ivf_opq"}, nil
}
