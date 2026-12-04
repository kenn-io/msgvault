package archive_test

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/pkg/archive"
)

type archiveStubEmbedder struct{}

func (archiveStubEmbedder) Embed(_ context.Context, inputs []string) ([][]float32, error) {
	out := make([][]float32, len(inputs))
	for i := range inputs {
		out[i] = []float32{1, 0, 0, 0}
	}
	return out, nil
}

type archiveFusingBackend struct {
	vector.Backend

	active    vector.Generation
	building  *vector.Generation
	bySource  map[int64][]int64
	lastScope []int64
}

func (b *archiveFusingBackend) ActiveGeneration(_ context.Context) (vector.Generation, error) {
	return b.active, nil
}

func (b *archiveFusingBackend) BuildingGeneration(_ context.Context) (*vector.Generation, error) {
	return b.building, nil
}

func (b *archiveFusingBackend) FusedSearch(
	_ context.Context, req vector.FusedRequest,
) ([]vector.FusedHit, vector.SearchMetadata, error) {
	b.lastScope = slices.Clone(req.Filter.SourceIDs)
	var hits []vector.FusedHit
	for sourceID, msgIDs := range b.bySource {
		if len(req.Filter.SourceIDs) > 0 && !slices.Contains(req.Filter.SourceIDs, sourceID) {
			continue
		}
		for _, id := range msgIDs {
			hits = append(hits, vector.FusedHit{MessageID: id, RRFScore: 0.05})
		}
	}
	slices.SortFunc(hits, func(a, b vector.FusedHit) int {
		if a.MessageID < b.MessageID {
			return -1
		}
		if a.MessageID > b.MessageID {
			return 1
		}
		return 0
	})
	return hits, vector.SearchMetadata{}, nil
}

func TestArchiveServerVectorStatusTransitionsAndScopedAutoSearch(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, engine, _, sources := newSourceScopeFixture(t)
	allowed, other := sources[0], sources[1]

	srv := archive.NewServer(archive.ServerOptions{Store: st, Engine: engine})
	t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	handler := srv.Handler(nil)

	allowedCtx := archive.WithSourceScope(t.Context(), []int64{allowed.source.ID})
	emptyCtx := archive.WithSourceScope(t.Context(), nil)

	// Disabled state: mode=auto falls back to FTS with source scope enforced.
	w := sourceScopeRequest(allowedCtx, t, handler, "/api/v1/search?q=telescope&mode=auto")
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	var ftsResp struct {
		Mode           string `json:"mode"`
		FallbackReason string `json:"fallback_reason"`
		Total          int64  `json:"total"`
		Messages       []struct {
			ID int64 `json:"id"`
		} `json:"messages"`
	}
	require.NoError(json.Unmarshal(w.Body.Bytes(), &ftsResp))
	assert.Equal("fts", ftsResp.Mode)
	assert.Equal("vector_not_enabled", ftsResp.FallbackReason)
	assert.Equal(int64(2), ftsResp.Total)
	for _, msg := range ftsResp.Messages {
		assert.Contains(allowed.messages, msg.ID)
	}
	assert.NotContains(w.Body.String(), other.source.Identifier)

	// Empty scope returns zero messages on FTS fallback.
	w = sourceScopeRequest(emptyCtx, t, handler, "/api/v1/search?q=telescope&mode=auto")
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	ftsResp = struct {
		Mode           string `json:"mode"`
		FallbackReason string `json:"fallback_reason"`
		Total          int64  `json:"total"`
		Messages       []struct {
			ID int64 `json:"id"`
		} `json:"messages"`
	}{}
	require.NoError(json.Unmarshal(w.Body.Bytes(), &ftsResp))
	assert.Equal("fts", ftsResp.Mode)
	assert.Equal("vector_not_enabled", ftsResp.FallbackReason)
	assert.Zero(ftsResp.Total)
	assert.Empty(ftsResp.Messages)

	// In-place Disabled -> Initializing -> Disabled transitions on the same archive.Server.
	srv.SetVectorInitializing()
	w = sourceScopeRequest(allowedCtx, t, handler, "/api/v1/search?q=telescope&mode=auto")
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	require.NoError(json.Unmarshal(w.Body.Bytes(), &ftsResp))
	assert.Equal("fts", ftsResp.Mode)
	assert.Equal("vector_initializing", ftsResp.FallbackReason)

	w = sourceScopeRequest(allowedCtx, t, handler, "/api/v1/health")
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	assert.Contains(w.Body.String(), `"status":"initializing"`)

	srv.SetVectorDisabled()
	w = sourceScopeRequest(allowedCtx, t, handler, "/api/v1/search?q=telescope&mode=auto")
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	require.NoError(json.Unmarshal(w.Body.Bytes(), &ftsResp))
	assert.Equal("vector_not_enabled", ftsResp.FallbackReason)

	// Transition to ready hybrid search on the same archive.Server.
	vectorCfg := vector.Config{
		Enabled:    true,
		Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
	}
	backend := &archiveFusingBackend{
		active: vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: vectorCfg.GenerationFingerprint(),
			State:       vector.GenerationActive,
		},
		bySource: map[int64][]int64{
			allowed.source.ID: allowed.messages,
			other.source.ID:   other.messages,
		},
	}
	hybridEngine := hybrid.NewEngine(backend, st.DB(), archiveStubEmbedder{}, hybrid.Config{
		ExpectedFingerprint: vectorCfg.GenerationFingerprint(),
		RRFK:                60,
		KPerSignal:          10,
		Rebind:              st.Rebind,
	})
	srv.SetVectorFeatures(hybridEngine, nil, backend, vectorCfg)

	// Once ready, SetVectorInitializing and SetVectorDisabled are no-ops.
	srv.SetVectorInitializing()
	srv.SetVectorDisabled()
	status, _ := srv.VectorStatus()
	assert.Equal(api.VectorStatusReady, status)

	w = sourceScopeRequest(allowedCtx, t, handler, "/api/v1/search?q=telescope&mode=auto")
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	var hybridResp struct {
		Mode     string `json:"mode"`
		Returned int    `json:"returned"`
		Results  []struct {
			ID int64 `json:"id"`
		} `json:"results"`
	}
	require.NoError(json.Unmarshal(w.Body.Bytes(), &hybridResp))
	assert.Equal("hybrid", hybridResp.Mode)
	assert.Equal(2, hybridResp.Returned)
	assert.Equal([]int64{allowed.source.ID}, backend.lastScope)
	for _, item := range hybridResp.Results {
		assert.Contains(allowed.messages, item.ID)
	}
	assert.NotContains(w.Body.String(), other.source.Identifier)
}

func TestLibrarySourceScopeHealthSkipsReadSnapshot(t *testing.T) {
	t.Run("does_not_require_native_store_snapshot", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := testutil.NewTestStore(t)
		srv := archive.NewServer(archive.ServerOptions{
			Store:         &sourceScopeCustomStore{st},
			Engine:        query.NewEngine(st.DB(), st.IsPostgreSQL()),
			AnalyticsMode: api.AnalyticsModeDuckDB,
		})
		t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
		handler := srv.Handler(nil)

		scoped := archive.WithSourceScope(t.Context(), []int64{1})
		w := sourceScopeRequest(scoped, t, handler, "/api/v1/health")
		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var health api.HealthResponse
		require.NoError(json.Unmarshal(w.Body.Bytes(), &health))
		assert.Equal(api.HealthStatusOK, health.Status)
		assert.Equal(api.APISchemaVersion, health.APISchemaVersion)
		assert.Equal(api.AnalyticsModeSQL, health.AnalyticsEngine, "scoped reads run on live SQL")

		unscoped := sourceScopeRequest(t.Context(), t, handler, "/api/v1/health")
		require.Equal(http.StatusOK, unscoped.Code, unscoped.Body.String())
		require.NoError(json.Unmarshal(unscoped.Body.Bytes(), &health))
		assert.Equal(api.AnalyticsModeDuckDB, health.AnalyticsEngine)
	})

	t.Run("succeeds_while_read_snapshot_slots_are_saturated", func(t *testing.T) {
		require := require.New(t)
		st, _, handler, sources := newSourceScopeFixture(t)
		allowed := sources[0]

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		scoped := archive.WithSourceScope(ctx, []int64{allowed.source.ID})

		// Export streams from its read snapshot until the response write completes,
		// so holding two concurrent exports saturates both readSnapshotSlots.
		const slots = 2
		const exportPath = "/api/v1/cli/messages/export?start=2025-12-01T00:00:00Z&end=2026-02-01T00:00:00Z"
		held, release := make(chan struct{}, slots), make(chan struct{})
		var wg sync.WaitGroup
		finish := sync.OnceFunc(func() {
			close(release)
			wg.Wait()
		})
		t.Cleanup(finish)

		for range slots {
			writer := &sourceScopeBlockedResponseWriter{
				ResponseRecorder: httptest.NewRecorder(),
				beforeWrite: sync.OnceFunc(func() {
					held <- struct{}{}
					<-release
				}),
			}
			wg.Go(func() {
				handler.ServeHTTP(writer, httptest.NewRequestWithContext(scoped, http.MethodGet, exportPath, nil))
			})
		}
		for range slots {
			select {
			case <-held:
			case <-ctx.Done():
				require.FailNow("exports did not saturate read snapshot slots")
			}
		}

		// With all read snapshot slots held, a scoped health probe must still answer 200
		// without waiting on a slot.
		healthCtx, healthCancel := context.WithTimeout(ctx, 2*time.Second)
		defer healthCancel()
		w := sourceScopeRequest(archive.WithSourceScope(healthCtx, []int64{allowed.source.ID}), t, handler, "/api/v1/health")
		require.Equal(http.StatusOK, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), `"api_schema_version"`)

		finish()
		_ = st
	})
}
