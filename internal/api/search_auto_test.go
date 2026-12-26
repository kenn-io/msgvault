package api

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

type fusingFakeVectorBackend struct {
	*fakeVectorBackend

	fusedHits []vector.FusedHit
	fusedMeta vector.SearchMetadata
	fusedErr  error
	// blockFused makes FusedSearch wait for its context to end, like a slow
	// retrieval query.
	blockFused bool
	lastFused  vector.FusedRequest
	fusedRuns  int

	// changeAfterLookup, when set, changes the index state right after the
	// next active-generation lookup, so the mode=auto pre-check sees a ready
	// index and the hybrid search that follows sees the changed one.
	changeAfterLookup func(*fakeVectorBackend)
	activeLookups     int
}

func (f *fusingFakeVectorBackend) ActiveGeneration(ctx context.Context) (vector.Generation, error) {
	f.activeLookups++
	generation, err := f.fakeVectorBackend.ActiveGeneration(ctx)
	if change := f.changeAfterLookup; change != nil {
		f.changeAfterLookup = nil
		change(f.fakeVectorBackend)
	}
	return generation, err
}

func (f *fusingFakeVectorBackend) FusedSearch(
	ctx context.Context, req vector.FusedRequest,
) ([]vector.FusedHit, vector.SearchMetadata, error) {
	f.fusedRuns++
	f.lastFused = req
	if f.blockFused {
		<-ctx.Done()
		return nil, vector.SearchMetadata{}, fmt.Errorf("fused search: %w", ctx.Err())
	}
	if f.fusedErr != nil {
		return nil, vector.SearchMetadata{}, f.fusedErr
	}
	return f.fusedHits, f.fusedMeta, nil
}

// changeIndexDuringSearch runs /health once so the throttled freshness check
// does not look up the index during the next request, then arranges for the
// index to change between the mode=auto pre-check and the hybrid search.
func changeIndexDuringSearch(t *testing.T, srv *Server, backend *fusingFakeVectorBackend, change func(*fakeVectorBackend)) {
	t.Helper()
	healthRec := httptest.NewRecorder()
	srv.Router().ServeHTTP(healthRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil))
	require.Equal(t, http.StatusOK, healthRec.Code)
	backend.activeLookups = 0
	backend.changeAfterLookup = change
}

type failingEmbedder struct {
	err error
}

func (e failingEmbedder) Embed(_ context.Context, _ []string) ([][]float32, error) {
	return nil, e.err
}

type offsetRecordingStore struct {
	*mockStore

	lastQueryOffset int
	lastQueryLimit  int
}

func (s *offsetRecordingStore) SearchMessagesQuery(q *search.Query, offset, limit int) ([]APIMessage, int64, error) {
	s.lastQueryOffset = offset
	s.lastQueryLimit = limit
	return s.mockStore.SearchMessagesQuery(q, offset, limit)
}

func (s *offsetRecordingStore) SearchMessagesQueryContext(_ context.Context, q *search.Query, offset, limit int) ([]APIMessage, int64, error) {
	return s.SearchMessagesQuery(q, offset, limit)
}

func newReadyAutoSearchServer(
	t *testing.T,
	st MessageStore,
	backend *fusingFakeVectorBackend,
	embedder any,
	vectorCfg vector.Config,
) *Server {
	t.Helper()
	if backend.active == nil {
		backend.active = &vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: vectorCfg.GenerationFingerprint(),
			State:       vector.GenerationActive,
		}
	}
	if embedder == nil {
		embedder = realEmbedder{dim: 4}
	}
	engine := hybrid.NewEngine(backend, nil, embedder, hybrid.Config{
		ExpectedFingerprint: vectorCfg.GenerationFingerprint(),
		RRFK:                60,
		KPerSignal:          10,
		BuildScope:          vectorCfg.Embed.Scope.BuildScope(),
	})
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Logger: testLogger(),
	})
	srv.SetVectorFeatures(engine, nil, backend, vectorCfg)
	return srv
}

func TestHandleSearch_AutoRunsHybridWhenReady(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	st := &mockStore{
		messages: []APIMessage{
			{ID: 10, Subject: "Budget review", SentAt: time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC)},
			{ID: 11, Subject: "Budget follow-up", SentAt: time.Date(2026, 2, 2, 9, 0, 0, 0, time.UTC)},
		},
		total: 2,
	}
	backend := &fusingFakeVectorBackend{
		fakeVectorBackend: &fakeVectorBackend{},
		fusedHits: []vector.FusedHit{
			{MessageID: 11, RRFScore: 0.032, BM25Score: 5.5, VectorScore: 0.91, SubjectBoosted: true},
			{MessageID: 10, RRFScore: 0.021, BM25Score: math.NaN(), VectorScore: 0.77},
		},
	}
	vectorCfg := vector.Config{
		Enabled:    true,
		Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
	}
	srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=budget&mode=auto&explain=1&source_id=77", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, w.Body.String())
	var resp hybridSearchResponse
	require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal("hybrid", resp.Mode)
	assert.Equal("budget", resp.Query)
	assert.Equal(2, resp.Returned)
	require.Len(resp.Results, 2)
	assert.Equal(int64(11), resp.Results[0].ID)
	require.NotNil(resp.Results[0].Score)
	assert.True(resp.Results[0].Score.SubjectBoosted)
	assert.Equal([]int64{77}, backend.lastFused.Filter.SourceIDs)
	assert.Equal(1, backend.fusedRuns)
	assert.Zero(st.searchMessagesCalls.Load(), "ready auto search must not run FTS fallback")
	assert.Zero(st.searchMessagesQueryCalls.Load(), "ready auto search must not run FTS query fallback")
}

func TestHandleSearch_AutoFallbackReasons(t *testing.T) {
	t.Parallel()

	t.Run("vector_not_enabled_disabled", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		srv, _ := newTestServerWithMockStore(t)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=invoice&mode=auto", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("vector_not_enabled", resp.FallbackReason)
		assert.Equal("invoice", resp.Query)
	})

	t.Run("vector_not_enabled_ready_without_text_engine", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		srv, _ := newTestServerWithMockStore(t)
		// Multimodal-only servers have vectorStatus == Ready while hybridEngine == nil.
		srv.vectorMu.Lock()
		srv.vectorStatus = VectorStatusReady
		srv.vectorMu.Unlock()

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=invoice&mode=auto", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("vector_not_enabled", resp.FallbackReason)
	})

	t.Run("vector_not_enabled_from_engine", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := &mockStore{messages: []APIMessage{{ID: 1, Subject: "invoice"}}, total: 1}
		backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		}
		srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)
		// The generation disappears after the pre-check, so hybridEngine.Search
		// itself returns vector.ErrNotEnabled.
		changeIndexDuringSearch(t, srv, backend, func(b *fakeVectorBackend) { b.active = nil })

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=invoice&mode=auto", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("vector_not_enabled", resp.FallbackReason)
		assert.Equal(int64(1), resp.Total)
		assert.Equal(2, backend.activeLookups, "pre-check and hybrid search must each look up the index")
	})

	t.Run("vector_initializing", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		srv, _ := newTestServerWithMockStore(t)
		srv.SetVectorInitializing()

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=invoice&mode=auto", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("vector_initializing", resp.FallbackReason)
	})

	t.Run("vector_init_failed", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		srv, _ := newTestServerWithMockStore(t)
		srv.SetVectorInitError(errors.New("embedder unreachable"))

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=invoice&mode=auto", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("vector_init_failed", resp.FallbackReason)
	})

	t.Run("index_stale_preflight_scope_drift", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := &mockStore{messages: []APIMessage{{ID: 2, Subject: "invoice"}}, total: 1}
		backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		}
		srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)
		srv.SetVectorScopeCheck(func(context.Context) (string, error) {
			return "scope drifted", nil
		})

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=invoice&mode=auto", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("index_stale", resp.FallbackReason)
		assert.Zero(backend.fusedRuns, "drifted status must fall back before hybrid search")
		status, _ := srv.VectorStatus()
		assert.Equal(VectorStatusStale, status)
	})

	t.Run("index_stale_from_engine_marks_server_stale", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := &mockStore{messages: []APIMessage{{ID: 3, Subject: "invoice"}}, total: 1}
		backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		}
		srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)
		// A rebuild with other settings activates after the pre-check, so
		// hybridEngine.Search itself returns ErrIndexStale.
		changeIndexDuringSearch(t, srv, backend, func(b *fakeVectorBackend) {
			b.active = &vector.Generation{
				ID: 2, Model: "other", Dimension: 4,
				Fingerprint: "other:4",
				State:       vector.GenerationActive,
			}
		})

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=invoice&mode=auto", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("index_stale", resp.FallbackReason)
		assert.Equal(3, backend.activeLookups, "pre-check, hybrid search, and recovery advice must each look up the index")
		status, detail := srv.VectorStatus()
		assert.Equal(VectorStatusStale, status, "ErrIndexStale fallback must still mark server stale")
		assert.NotEmpty(detail)
	})

	t.Run("index_building_from_engine", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := &mockStore{messages: []APIMessage{{ID: 4, Subject: "invoice"}}, total: 1}
		backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		}
		srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)
		// The active generation is retired for a rebuild after the pre-check,
		// so hybridEngine.Search itself returns ErrIndexBuilding.
		changeIndexDuringSearch(t, srv, backend, func(b *fakeVectorBackend) {
			b.active = nil
			b.building = &vector.Generation{
				ID: 1, Model: "fake", Dimension: 4,
				Fingerprint: vectorCfg.GenerationFingerprint(),
				State:       vector.GenerationBuilding,
			}
		})

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=invoice&mode=auto", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("index_building", resp.FallbackReason)
		assert.Equal(int64(1), resp.Total)
		assert.Equal(2, backend.activeLookups, "pre-check and hybrid search must each look up the index")
	})

	t.Run("embedding_timeout_from_engine", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := &mockStore{messages: []APIMessage{{ID: 5, Subject: "invoice"}}, total: 1}
		backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		}
		srv := newReadyAutoSearchServer(t, st, backend, failingEmbedder{err: context.DeadlineExceeded}, vectorCfg)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=invoice&mode=auto", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("embedding_timeout", resp.FallbackReason)
		assert.Equal(int64(1), resp.Total)
	})

	t.Run("embedding_unavailable_from_engine", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := &mockStore{messages: []APIMessage{{ID: 6, Subject: "invoice"}}, total: 1}
		backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		}
		embedder := failingEmbedder{err: errors.New("dial tcp 127.0.0.1:11434: connection refused")}
		srv := newReadyAutoSearchServer(t, st, backend, embedder, vectorCfg)
		var logs bytes.Buffer
		srv.logger = slog.New(slog.NewTextHandler(&logs, nil))

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=invoice&mode=auto", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("embedding_unavailable", resp.FallbackReason)
		assert.Equal(int64(1), resp.Total)
		assert.Contains(logs.String(), "reason=embedding_unavailable")
		assert.Contains(logs.String(), "connection refused", "operators need the embedding failure that caused the fallback")

		// Explicit hybrid has no fallback and still reports the failure.
		req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=invoice&mode=hybrid", nil)
		w = httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		requireErrorCode(t, w, http.StatusInternalServerError, "internal_error")

		vectorCfg.Embeddings.LocalOnly = true
		srv = newReadyAutoSearchServer(t, st, backend, embedder, vectorCfg)
		req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=invoice&mode=vector", nil)
		w = httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		assert.Contains(w.Body.String(), "being restored")
		requireErrorCode(t, w, http.StatusServiceUnavailable, "embedding_unavailable")

		w = httptest.NewRecorder()
		srv.writeExploreVectorError(t.Context(), w, vector.ErrEmbeddingUnavailable)
		assert.Contains(w.Body.String(), "being restored")
		requireErrorCode(t, w, http.StatusServiceUnavailable, "embedding_unavailable")
	})

	t.Run("missing_free_text_bypasses_hybrid_window_cap", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := &offsetRecordingStore{
			mockStore: &mockStore{messages: []APIMessage{{ID: 6, Subject: "from alice"}}, total: 10},
		}
		backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
			Search:     vector.SearchConfig{MaxPageSizeHybrid: new(2)},
		}
		srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)

		// page=4 with page_size=2 computes offset=6 (> MaxPageSizeHybrid=2),
		// which must fall back straight to FTS instead of returning 400 pagination_limit.
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=after:2020-01-01&mode=auto&page=4&page_size=2", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("missing_free_text", resp.FallbackReason)
		assert.Equal(4, resp.Page)
		assert.Equal(2, resp.PageSize)
		assert.Equal(6, st.lastQueryOffset)
		assert.Equal(2, st.lastQueryLimit)
		assert.Zero(backend.fusedRuns)
	})

	t.Run("include_cold_lexical_only_bypasses_hybrid_window_cap", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := &offsetRecordingStore{
			mockStore: &mockStore{messages: []APIMessage{{ID: 7, Subject: "cold needle"}}, total: 10},
		}
		backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
			Search:     vector.SearchConfig{MaxPageSizeHybrid: new(2)},
		}
		srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q="+url.QueryEscape("include:cold needle")+"&mode=auto&page=4&page_size=2", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("include_cold_lexical_only", resp.FallbackReason)
		require.NotNil(st.searchMessagesQueryLast)
		assert.True(st.searchMessagesQueryLast.IncludeCold)
		assert.Equal(6, st.lastQueryOffset)
		assert.Zero(backend.fusedRuns)
	})
}

func TestHandleSearch_ExplicitFTSOmitsModeAndFallbackReason(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		"/api/v1/search?q=invoice",
		"/api/v1/search?q=invoice&mode=fts",
	} {
		t.Run(path, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			srv, _ := newTestServerWithMockStore(t)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)

			require.Equal(http.StatusOK, w.Code, w.Body.String())
			var raw map[string]any
			require.NoError(json.Unmarshal(w.Body.Bytes(), &raw))
			assert.NotContains(raw, "mode")
			assert.NotContains(raw, "fallback_reason")
		})
	}
}

func TestHandleSearch_AutoFallbackReparsesORAndPreservesFilters(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	st := &mockStore{
		messages: []APIMessage{{ID: 1, Subject: "alpha"}},
		total:    1,
		sourcesByLookup: map[string][]*store.Source{
			"alice@example.test": {
				{ID: 77, SourceType: "gmail", Identifier: "alice@example.test"},
			},
		},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Logger: testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q="+url.QueryEscape("alpha | beta")+"&mode=auto&message_type=email,sms&conversation_id=42&account=alice@example.test", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, w.Body.String())
	var resp SearchResult
	require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal("fts", resp.Mode)
	assert.Equal("vector_not_enabled", resp.FallbackReason)
	require.NotNil(st.searchMessagesQueryLast)
	assert.True(st.searchMessagesQueryLast.HasOR())
	assert.True(st.searchMessagesQueryLast.HideDeleted)
	assert.Equal([]string{"email", "sms"}, st.searchMessagesQueryLast.MessageTypes)
	assert.Equal([]int64{77}, st.searchMessagesQueryLast.AccountIDs)
	assert.Equal([]int64{42}, st.searchMessagesQueryLast.ConversationIDs)

	// Invalid pipe-OR syntax must fail with 400 invalid_query on FTS fallback.
	badReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q="+url.QueryEscape("| beta")+"&mode=auto", nil)
	badW := httptest.NewRecorder()
	srv.Router().ServeHTTP(badW, badReq)
	requireErrorCode(t, badW, http.StatusBadRequest, "invalid_query")
}

func TestHandleSearch_AutoRejectsSemanticFiltersOnFallback(t *testing.T) {
	t.Parallel()

	t.Run("disabled", func(t *testing.T) {
		srv, _ := newTestServerWithMockStore(t)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=budget&mode=auto&sender=alice@example.test", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		requireErrorCode(t, w, http.StatusBadRequest, "unsupported_filter_mode")
	})

	t.Run("runtime_embedding_timeout", func(t *testing.T) {
		st := &mockStore{messages: []APIMessage{{ID: 1}}, total: 1}
		backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		}
		srv := newReadyAutoSearchServer(t, st, backend, failingEmbedder{err: context.DeadlineExceeded}, vectorCfg)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=budget&mode=auto&source_id=77", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		requireErrorCode(t, w, http.StatusBadRequest, "unsupported_filter_mode")
		assert.Zero(t, st.searchMessagesCalls.Load(), "rejected fallback must not query store")
	})

	t.Run("missing_free_text", func(t *testing.T) {
		st := &mockStore{messages: []APIMessage{{ID: 1}}, total: 1}
		backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		}
		srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=from:alice@example.test&mode=auto&label=work", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		requireErrorCode(t, w, http.StatusBadRequest, "unsupported_filter_mode")
	})
}

func TestHandleSearch_AutoPaginationParity(t *testing.T) {
	t.Parallel()

	t.Run("hybrid_page_derives_offset", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := &mockStore{
			messages: []APIMessage{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}, {ID: 5}},
		}
		backend := &fusingFakeVectorBackend{
			fakeVectorBackend: &fakeVectorBackend{},
			fusedHits: []vector.FusedHit{
				{MessageID: 1}, {MessageID: 2}, {MessageID: 3}, {MessageID: 4}, {MessageID: 5},
			},
		}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		}
		srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=budget&mode=auto&page=2&page_size=2", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp hybridSearchResponse
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("hybrid", resp.Mode)
		require.Len(resp.Results, 2)
		assert.Equal(int64(3), resp.Results[0].ID)
		assert.Equal(int64(4), resp.Results[1].ID)
		assert.True(resp.HasMore)
	})

	t.Run("hybrid_explicit_offset", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := &mockStore{
			messages: []APIMessage{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}},
		}
		backend := &fusingFakeVectorBackend{
			fakeVectorBackend: &fakeVectorBackend{},
			fusedHits: []vector.FusedHit{
				{MessageID: 1}, {MessageID: 2}, {MessageID: 3}, {MessageID: 4},
			},
		}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		}
		srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=budget&mode=auto&offset=1&page_size=2", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp hybridSearchResponse
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		require.Len(resp.Results, 2)
		assert.Equal(int64(2), resp.Results[0].ID)
		assert.Equal(int64(3), resp.Results[1].ID)
	})

	t.Run("hybrid_exceeding_window_returns_pagination_limit", func(t *testing.T) {
		st := &mockStore{messages: []APIMessage{{ID: 1}}}
		backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
			Search:     vector.SearchConfig{MaxPageSizeHybrid: new(4)},
		}
		srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)

		for _, path := range []string{
			"/api/v1/search?q=budget&mode=auto&offset=4&page_size=2",
			"/api/v1/search?q=budget&mode=auto&page=3&page_size=2",
		} {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			requireErrorCode(t, w, http.StatusBadRequest, "pagination_limit")
		}
	})

	t.Run("fts_fallback_explicit_offset_computes_page", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := &offsetRecordingStore{
			mockStore: &mockStore{messages: []APIMessage{{ID: 6}, {ID: 7}}, total: 10},
		}
		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:  st,
			Logger: testLogger(),
		})

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=budget&mode=auto&offset=5&page_size=2", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("vector_not_enabled", resp.FallbackReason)
		assert.Equal(3, resp.Page)
		assert.Equal(2, resp.PageSize)
		assert.Equal(5, st.lastQueryOffset)
		assert.Equal(2, st.lastQueryLimit)
	})

	t.Run("fts_fallback_page_derives_offset_without_window_cap", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := &offsetRecordingStore{
			mockStore: &mockStore{messages: []APIMessage{{ID: 7}, {ID: 8}}, total: 10},
		}
		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:  st,
			VectorCfg: vector.Config{
				Search: vector.SearchConfig{MaxPageSizeHybrid: new(2)},
			},
			Logger: testLogger(),
		})

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=budget&mode=auto&page=4&page_size=2", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(4, resp.Page)
		assert.Equal(6, st.lastQueryOffset)
	})

	t.Run("negative_offset_rejected", func(t *testing.T) {
		srv, _ := newTestServerWithMockStore(t)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=budget&mode=auto&offset=-1", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	})

	t.Run("page_offset_overflow_rejected_without_panic", func(t *testing.T) {
		st := &mockStore{messages: []APIMessage{{ID: 1}}, total: 1}
		backend := &fusingFakeVectorBackend{
			fakeVectorBackend: &fakeVectorBackend{},
			fusedHits:         []vector.FusedHit{{MessageID: 1}},
		}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
			Search:     vector.SearchConfig{MaxPageSizeHybrid: new(50)},
		}
		readySrv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)
		disabledSrv, _ := newTestServerWithMockStore(t)

		// 461168601842738792 * 20 overflows int64 to a negative number if unchecked.
		for _, tc := range []struct {
			name string
			srv  *Server
			path string
			code string
		}{
			{"ready_auto_page_overflow", readySrv, "/api/v1/search?q=budget&mode=auto&page=461168601842738792&page_size=20", "invalid_page"},
			{"fallback_auto_page_overflow", disabledSrv, "/api/v1/search?q=budget&mode=auto&page=4611686018427387905&page_size=2", "invalid_page"},
			{"fts_page_overflow", disabledSrv, "/api/v1/search?q=budget&mode=fts&page=461168601842738792&page_size=20", "invalid_page"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
				w := httptest.NewRecorder()
				tc.srv.Router().ServeHTTP(w, req)
				requireErrorCode(t, w, http.StatusBadRequest, tc.code)
			})
		}

		// Uncapped hybrid search must reject offset+page_size+1 overflow cleanly.
		uncappedSrv := newReadyAutoSearchServer(t, st, backend, nil, vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=budget&mode=auto&offset=9223372036854775807&page_size=20", nil)
		w := httptest.NewRecorder()
		uncappedSrv.Router().ServeHTTP(w, req)
		requireErrorCode(t, w, http.StatusBadRequest, "invalid_offset")
	})

	t.Run("unavailable_generation_bypasses_hybrid_window_cap", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			setup      func(backend *fusingFakeVectorBackend, srv *Server)
			wantReason string
			wantStale  bool
		}{
			{
				name: "index_building",
				setup: func(backend *fusingFakeVectorBackend, _ *Server) {
					backend.active = nil
					backend.building = &vector.Generation{
						ID: 1, Model: "fake", Dimension: 4,
						Fingerprint: "fake:4", State: vector.GenerationBuilding,
					}
				},
				wantReason: "index_building",
			},
			{
				name: "vector_not_enabled",
				setup: func(backend *fusingFakeVectorBackend, _ *Server) {
					backend.active = nil
					backend.building = nil
				},
				wantReason: "vector_not_enabled",
			},
			{
				name: "throttled_index_stale",
				setup: func(backend *fusingFakeVectorBackend, srv *Server) {
					healthRec := httptest.NewRecorder()
					srv.Router().ServeHTTP(healthRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil))
					require.Equal(t, http.StatusOK, healthRec.Code)
					backend.active = &vector.Generation{
						ID: 2, Model: "other", Dimension: 4,
						Fingerprint: "other:4", State: vector.GenerationActive,
					}
				},
				wantReason: "index_stale",
				wantStale:  true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				st := &offsetRecordingStore{
					mockStore: &mockStore{messages: []APIMessage{{ID: 7}, {ID: 8}}, total: 10},
				}
				backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
				vectorCfg := vector.Config{
					Enabled:    true,
					Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
					Search:     vector.SearchConfig{MaxPageSizeHybrid: new(2)},
				}
				srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)
				tc.setup(backend, srv)

				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
					"/api/v1/search?q=budget&mode=auto&page=4&page_size=2", nil)
				w := httptest.NewRecorder()
				srv.Router().ServeHTTP(w, req)

				require.Equal(http.StatusOK, w.Code, w.Body.String())
				var resp SearchResult
				require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal("fts", resp.Mode)
				assert.Equal(tc.wantReason, resp.FallbackReason)
				assert.Equal(4, resp.Page)
				assert.Equal(6, st.lastQueryOffset)
				assert.Zero(backend.fusedRuns)
				if tc.wantStale {
					status, _ := srv.VectorStatus()
					assert.Equal(VectorStatusStale, status)
				}
			})
		}
	})
}

func TestHandleSearch_AutoRejectsSourceIDsOnFallback(t *testing.T) {
	t.Parallel()

	t.Run("auto_disabled", func(t *testing.T) {
		srv, st := newTestServerWithMockStore(t)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=budget&mode=auto&source_ids=77", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		requireErrorCode(t, w, http.StatusBadRequest, "unsupported_filter_mode")
		assert.Zero(t, st.searchMessagesCalls.Load())
	})

	t.Run("auto_runtime_fallback", func(t *testing.T) {
		st := &mockStore{messages: []APIMessage{{ID: 1}}, total: 1}
		backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		}
		srv := newReadyAutoSearchServer(t, st, backend, failingEmbedder{err: context.DeadlineExceeded}, vectorCfg)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=budget&mode=auto&source_ids=77,88", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		requireErrorCode(t, w, http.StatusBadRequest, "unsupported_filter_mode")
		assert.Zero(t, st.searchMessagesCalls.Load())
	})
}

type ctxCheckingSearchStore struct {
	*mockStore
}

func (s *ctxCheckingSearchStore) SearchMessagesContext(ctx context.Context, q string, offset, limit int) ([]APIMessage, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	return s.SearchMessages(q, offset, limit)
}

func (s *ctxCheckingSearchStore) SearchMessagesQueryContext(ctx context.Context, q *search.Query, offset, limit int) ([]APIMessage, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	return s.SearchMessagesQuery(q, offset, limit)
}

func TestHandleSearch_AutoBlockingEmbedderKeepsBudgetForFTSFallback(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		st := &ctxCheckingSearchStore{
			mockStore: &mockStore{messages: []APIMessage{{ID: 9, Subject: "invoice"}}, total: 1},
		}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		}
		backend := &fusingFakeVectorBackend{
			fakeVectorBackend: &fakeVectorBackend{
				active: &vector.Generation{
					ID: 1, Model: "fake", Dimension: 4,
					Fingerprint: vectorCfg.GenerationFingerprint(),
					State:       vector.GenerationActive,
				},
			},
		}
		engine := hybrid.NewEngine(backend, nil, blockingEmbedder{}, hybrid.Config{
			ExpectedFingerprint: vectorCfg.GenerationFingerprint(),
			RRFK:                60,
			KPerSignal:          10,
		})
		srv := NewServerWithOptions(ServerOptions{
			Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:          st,
			Logger:         testLogger(),
			RequestTimeout: 200 * time.Millisecond,
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()
		srv.SetVectorFeatures(engine, nil, backend, vectorCfg)

		// blockingEmbedder hangs until its sub-deadline fires at half the request
		// timeout (100ms), leaving 100ms of live request context for FTS fallback.
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=invoice&mode=auto", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("embedding_timeout", resp.FallbackReason)
		assert.Equal(int64(1), resp.Total)
		require.Len(resp.Messages, 1)
		assert.Equal(int64(9), resp.Messages[0].ID)
	})
}

func TestHandleSearch_AutoSlowRetrievalFallsBackToWordSearch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		st := &ctxCheckingSearchStore{
			mockStore: &mockStore{messages: []APIMessage{{ID: 9, Subject: "invoice"}}, total: 1},
		}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		}
		backend := &fusingFakeVectorBackend{
			fakeVectorBackend: &fakeVectorBackend{
				active: &vector.Generation{
					ID: 1, Model: "fake", Dimension: 4,
					Fingerprint: vectorCfg.GenerationFingerprint(),
					State:       vector.GenerationActive,
				},
			},
			blockFused: true,
		}
		engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{
			ExpectedFingerprint: vectorCfg.GenerationFingerprint(),
			RRFK:                60,
			KPerSignal:          10,
		})
		srv := NewServerWithOptions(ServerOptions{
			Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:          st,
			Logger:         testLogger(),
			RequestTimeout: 200 * time.Millisecond,
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()
		srv.SetVectorFeatures(engine, nil, backend, vectorCfg)

		// Embedding succeeds, then retrieval hangs until the hybrid budget (half
		// the request timeout) runs out, leaving 100ms for word search.
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=invoice&mode=auto", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp SearchResult
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("fts", resp.Mode)
		assert.Equal("hybrid_timeout", resp.FallbackReason)
		assert.Equal(1, backend.fusedRuns)
		require.Len(resp.Messages, 1)
		assert.Equal(int64(9), resp.Messages[0].ID)
	})
}

func TestHandleSearch_AutoOrQueryUsesWordSearch(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	st := &mockStore{messages: []APIMessage{{ID: 1}}, total: 1}
	backend := &fusingFakeVectorBackend{
		fakeVectorBackend: &fakeVectorBackend{},
		fusedHits:         []vector.FusedHit{{MessageID: 1}},
	}
	srv := newReadyAutoSearchServer(t, st, backend, nil, vector.Config{
		Enabled:    true,
		Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?mode=auto&q="+url.QueryEscape("budget | invoice"), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, w.Body.String())
	var resp SearchResult
	require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal("fts", resp.Mode)
	assert.Equal("or_query_lexical_only", resp.FallbackReason)
	assert.Zero(backend.fusedRuns, "an OR query must not run hybrid search")
	require.NotNil(st.searchMessagesQueryLast)
	assert.Len(st.searchMessagesQueryLast.Alternatives, 2, "word search must receive both OR branches")
}

// A filter only hybrid search applies cannot ride a word-search fallback. The
// 400 must name the fallback and the change that works, since mode=hybrid
// would fail the same way.
func TestHandleSearch_AutoFallbackFilterErrorNamesNextStep(t *testing.T) {
	t.Parallel()
	vectorCfg := vector.Config{
		Enabled:    true,
		Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		Embed:      vector.EmbedConfig{Scope: vector.EmbedScopeConfig{MessageTypes: []string{"email"}}},
	}
	for _, tc := range []struct {
		name      string
		query     string
		noIndex   bool
		embedder  any
		want      []string
		doNotWant string
	}{
		{
			name:  "index_scope_mismatch",
			query: "q=budget&sender=alice%40example.com",
			want:  []string{`"sender"`, "index_scope_mismatch", "message_type=email", "remove the parameter to use word search"},
		},
		{
			name:  "or_query",
			query: "message_type=email&sender=alice%40example.com&q=" + url.QueryEscape("budget | invoice"),
			want:  []string{`"sender"`, "or_query_lexical_only", `remove "|"`},
		},
		{
			name:      "embedding_unavailable",
			query:     "message_type=email&sender=alice%40example.com&q=budget",
			embedder:  failingEmbedder{err: errors.New("connection refused")},
			want:      []string{`"sender"`, "embedding_unavailable", "check the embedding endpoint"},
			doNotWant: "retry",
		},
		{
			// Retrying cannot help a server with no vector index.
			name:      "vector_not_enabled",
			query:     "message_type=email&sender=alice%40example.com&q=budget",
			noIndex:   true,
			want:      []string{`"sender"`, "vector_not_enabled", "vector search is not configured"},
			doNotWant: "retry",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := &mockStore{messages: []APIMessage{{ID: 1}}, total: 1}
			backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
			srv := newReadyAutoSearchServer(t, st, backend, tc.embedder, vectorCfg)
			if tc.noIndex {
				backend.active = nil
			}

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"/api/v1/search?mode=auto&"+tc.query, nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)

			require.Equal(http.StatusBadRequest, w.Code, w.Body.String())
			var resp ErrorResponse
			require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal("unsupported_filter_mode", resp.Error)
			for _, want := range tc.want {
				assert.Contains(resp.Message, want)
			}
			assert.NotContains(resp.Message, "mode=hybrid")
			if tc.doNotWant != "" {
				assert.NotContains(resp.Message, tc.doNotWant)
			}
			assert.Zero(backend.fusedRuns)
			assert.Zero(st.searchMessagesCalls.Load())
		})
	}
}

func TestHandleSearch_AutoScopeMismatchUsesWordSearch(t *testing.T) {
	t.Parallel()
	vectorCfg := vector.Config{
		Enabled:    true,
		Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		Embed:      vector.EmbedConfig{Scope: vector.EmbedScopeConfig{MessageTypes: []string{"email"}}},
		Search:     vector.SearchConfig{MaxPageSizeHybrid: new(2)},
	}

	// An email-only index cannot answer an unscoped query. Page 4 sits past the
	// hybrid ranking window and must fall back the same way as page 1.
	for _, page := range []int{1, 4} {
		t.Run(fmt.Sprintf("page_%d", page), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := &offsetRecordingStore{
				mockStore: &mockStore{messages: []APIMessage{{ID: 7}}, total: 10},
			}
			backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
			srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				fmt.Sprintf("/api/v1/search?q=budget&mode=auto&page=%d&page_size=2", page), nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)

			require.Equal(http.StatusOK, w.Code, w.Body.String())
			var resp SearchResult
			require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal("fts", resp.Mode)
			assert.Equal("index_scope_mismatch", resp.FallbackReason)
			assert.Equal(page, resp.Page)
			assert.Equal((page-1)*2, st.lastQueryOffset)
			assert.Zero(backend.fusedRuns)
		})
	}

	t.Run("matching_message_type_runs_hybrid", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := &mockStore{messages: []APIMessage{{ID: 7}}, total: 1}
		backend := &fusingFakeVectorBackend{
			fakeVectorBackend: &fakeVectorBackend{},
			fusedHits:         []vector.FusedHit{{MessageID: 7}},
		}
		srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=budget&mode=auto&message_type=email", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var resp hybridSearchResponse
		require.NoError(json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal("hybrid", resp.Mode)
		assert.Equal(1, backend.fusedRuns)
		assert.Equal([]string{"email"}, backend.lastFused.Filter.MessageTypes)
	})
}

func TestHandleSearch_AutoPreservesNonFallbackErrors(t *testing.T) {
	t.Parallel()

	t.Run("explicit_hybrid_scope_mismatch_returns_400", func(t *testing.T) {
		st := &mockStore{messages: []APIMessage{{ID: 1}}, total: 1}
		backend := &fusingFakeVectorBackend{fakeVectorBackend: &fakeVectorBackend{}}
		srv := newReadyAutoSearchServer(t, st, backend, nil, vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
			Embed:      vector.EmbedConfig{Scope: vector.EmbedScopeConfig{MessageTypes: []string{"email"}}},
		})

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=budget&mode=hybrid", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		requireErrorCode(t, w, http.StatusBadRequest, "index_scope_mismatch")
		assert.Zero(t, st.searchMessagesCalls.Load())
	})

	t.Run("internal_error_returns_500", func(t *testing.T) {
		st := &mockStore{messages: []APIMessage{{ID: 1}}, total: 1}
		backend := &fusingFakeVectorBackend{
			fakeVectorBackend: &fakeVectorBackend{},
			fusedErr:          errors.New("disk I/O error"),
		}
		vectorCfg := vector.Config{
			Enabled:    true,
			Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
		}
		srv := newReadyAutoSearchServer(t, st, backend, nil, vectorCfg)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/v1/search?q=budget&mode=auto", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		requireErrorCode(t, w, http.StatusInternalServerError, "internal_error")
		assert.Zero(t, st.searchMessagesCalls.Load())
	})
}

func TestHandleSearch_AgentGrantRejectsAutoMode(t *testing.T) {
	t.Parallel()
	require := require.New(t)

	st := testutil.NewTestStore(t)
	source, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "msg-1", "Project plan", "")
	require.NoError(err)

	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{
			HomeDir: t.TempDir(),
			Server:  config.ServerConfig{APIKey: "owner", AgentAccess: true},
		},
		Store:  st,
		Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()),
		Logger: testLogger(),
	})
	t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	_, token, _, err := srv.agentGrants.Issue(
		"reader",
		[]agentgrant.Permission{agentgrant.PermissionSearchRead},
		[]agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}},
		time.Time{},
	)
	require.NoError(err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=plan&mode=auto", nil)
	req.Header.Set(apiprotocol.AgentTokenHeader, token)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	body := w.Body.String()
	requireErrorCode(t, w, http.StatusBadRequest, "unsupported_agent_scope")
	assert.Contains(t, body, "Agent search supports fts mode only")
}

func TestHandleSearch_UnknownModeListsAuto(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServerWithMockStore(t)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=test&mode=bogus", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	body := w.Body.String()
	requireErrorCode(t, w, http.StatusBadRequest, "invalid_mode")
	assert.Contains(t, body, "fts|vector|hybrid|auto")
}
