package api

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/rerank"
)

type stubAPIReranker struct {
	scores   []float64
	err      error
	calls    int
	checkCtx func(context.Context)
}

func (s *stubAPIReranker) Rerank(ctx context.Context, req rerank.Request) (rerank.Result, error) {
	s.calls++
	if s.checkCtx != nil {
		s.checkCtx(ctx)
	}
	if s.err != nil {
		return rerank.Result{}, s.err
	}
	return rerank.Result{Scores: s.scores[:len(req.Candidates)]}, nil
}

func newRerankSearchTestServer(t *testing.T, reranker rerank.Reranker, defaultOn bool) *Server {
	t.Helper()
	vecCfg := vector.Config{
		Enabled: true,
		Backend: "sqlite-vec",
		Embeddings: vector.EmbeddingsConfig{
			Endpoint: "http://127.0.0.1:8080/v1", Model: "fake", Dimension: 4,
		},
		Rerank: vector.RerankConfig{
			Enabled: reranker != nil, Default: defaultOn, Model: "cohere/rerank-4-pro", Candidates: 10,
		},
	}
	vecCfg.ApplyDefaults()
	backend := &fusingFakeVectorBackend{
		fakeVectorBackend: &fakeVectorBackend{
			active: &vector.Generation{
				ID: 1, Model: "fake", Dimension: 4,
				Fingerprint: vecCfg.GenerationFingerprint(), State: vector.GenerationActive,
			},
		},
		fusedHits: []vector.FusedHit{
			{MessageID: 1, RRFScore: 0.9},
			{MessageID: 2, RRFScore: 0.5},
		},
	}
	var stage *hybrid.RerankStage
	if reranker != nil {
		stage = &hybrid.RerankStage{
			Reranker: reranker,
			Texts: func(_ context.Context, ids []int64) ([]string, error) {
				out := make([]string, len(ids))
				for i := range ids {
					out[i] = "candidate"
				}
				return out, nil
			},
			Model: "cohere/rerank-4-pro", Candidates: 10,
		}
	}
	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{
		ExpectedFingerprint: vecCfg.GenerationFingerprint(),
		RRFK:                60,
		KPerSignal:          10,
		Rerank:              stage,
	})
	st := &mockStore{
		messages: []APIMessage{
			{ID: 1, Subject: "First"},
			{ID: 2, Subject: "Second"},
		},
	}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}, Vector: vecCfg}, st, nil, testLogger())
	srv.SetVectorFeatures(engine, nil, backend, vecCfg)
	return srv
}

func TestSearchAPIRerankLifecycleAndErrors(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	reranker := &stubAPIReranker{scores: []float64{0.2, 0.95}}
	srv := newRerankSearchTestServer(t, reranker, false)

	// Explicit rerank=true reorders hits and reports rerank summary + score.
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=budget&mode=hybrid&explain=1&rerank=true", nil))
	require.Equal(http.StatusOK, rec.Code, rec.Body.String())
	var resp hybridSearchResponse
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(resp.Results, 2)
	assert.Equal(int64(2), resp.Results[0].ID)
	require.NotNil(resp.Results[0].Score)
	require.NotNil(resp.Results[0].Score.Rerank)
	assert.InDelta(0.95, *resp.Results[0].Score.Rerank, 1e-9)
	require.NotNil(resp.Rerank)
	assert.True(resp.Rerank.Applied)
	assert.Equal("cohere/rerank-4-pro", resp.Rerank.Model)
	assert.Equal(2, resp.Rerank.Candidates)

	// Provider failure preserves retrieval order and sets rerank.fallback.
	reranker.err = &rerank.Error{Category: rerank.FailureProviderStatus, Status: 502}
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=budget&mode=hybrid&rerank=true", nil))
	require.Equal(http.StatusOK, rec.Code)
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(int64(1), resp.Results[0].ID)
	require.NotNil(resp.Rerank)
	assert.False(resp.Rerank.Applied)
	assert.Equal(rerank.FailureProviderStatus, resp.Rerank.Fallback)

	// mode=fts rejects rerank=true.
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=budget&mode=fts&rerank=true", nil))
	assert.Equal(http.StatusBadRequest, rec.Code)
	assert.Contains(rec.Body.String(), "rerank_unsupported_mode")

	// Missing reranker returns 503 rerank_unavailable on explicit rerank=true.
	noRerankSrv := newRerankSearchTestServer(t, nil, false)
	rec = httptest.NewRecorder()
	noRerankSrv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=budget&mode=hybrid&rerank=true", nil))
	assert.Equal(http.StatusServiceUnavailable, rec.Code)
	assert.Contains(rec.Body.String(), "rerank_unavailable")

	// Default-on rerank runs when omitted and skips when rerank=false.
	defReranker := &stubAPIReranker{scores: []float64{0.1, 0.9}}
	defSrv := newRerankSearchTestServer(t, defReranker, true)
	rec = httptest.NewRecorder()
	defSrv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=budget&mode=hybrid", nil))
	require.Equal(http.StatusOK, rec.Code)
	assert.Equal(1, defReranker.calls)

	rec = httptest.NewRecorder()
	defSrv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=budget&mode=hybrid&rerank=false", nil))
	require.Equal(http.StatusOK, rec.Code)
	assert.Equal(1, defReranker.calls)
}

func TestValidateSafePublicSettingsRejectsDisabledRerankEndpointCredentials(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Vector.Rerank.Enabled = false
	cfg.Vector.Rerank.Endpoint = "https://user:secret@rerank.example.com/v1"
	err := validateSafePublicSettingsEndpoints(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsafe public provider endpoint")
}

func TestSearchAPIRerankAutoModeUsesCallerContext(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	var rerankDeadline time.Time
	var rerankHasDeadline bool
	reranker := &stubAPIReranker{
		scores: []float64{0.1, 0.9},
		checkCtx: func(ctx context.Context) {
			rerankDeadline, rerankHasDeadline = ctx.Deadline()
		},
	}
	srv := newRerankSearchTestServer(t, reranker, false)
	// Embeddings.Timeout creates a shortened retrieval deadline in mode=auto;
	// reranking must receive the caller's deadline rather than that shortened budget.
	srv.vectorCfg.Embeddings.Timeout = 2 * time.Second

	callerCtx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	callerDeadline, ok := callerCtx.Deadline()
	require.True(ok)

	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(callerCtx, http.MethodGet,
		"/api/v1/search?q=budget&mode=auto&rerank=true", nil))
	require.Equal(http.StatusOK, rec.Code, rec.Body.String())
	require.True(rerankHasDeadline)
	assert.Equal(callerDeadline, rerankDeadline, "rerank stage must keep the caller deadline instead of mode=auto's shortened retrieval deadline")
	var resp hybridSearchResponse
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(resp.Results, 2)
	assert.Equal(int64(2), resp.Results[0].ID)
	require.NotNil(resp.Rerank)
	assert.True(resp.Rerank.Applied)
}
