package api

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

type delayedEmbedder struct {
	delay time.Duration
	vec   []float32
	err   error
}

func (e delayedEmbedder) EmbedQuery(ctx context.Context, _ string) ([]float32, error) {
	if e.delay > 0 {
		timer := time.NewTimer(e.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if e.err != nil {
		return nil, e.err
	}
	return e.vec, nil
}

type metadataDelayBackend struct {
	*fakeVectorBackend

	loadDelay   time.Duration
	searchDelay time.Duration
	accelerator string
	hits        []vector.Hit
}

func (b *metadataDelayBackend) LoadVector(ctx context.Context, messageID int64) ([]float32, error) {
	if b.loadDelay > 0 {
		timer := time.NewTimer(b.loadDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return b.fakeVectorBackend.LoadVector(ctx, messageID)
}

func (b *metadataDelayBackend) SearchWithMetadata(
	ctx context.Context,
	_ vector.GenerationID,
	_ []float32,
	_ int,
	_ vector.Filter,
) ([]vector.Hit, vector.SearchMetadata, error) {
	meta := vector.SearchMetadata{Accelerator: b.accelerator}
	if b.searchDelay > 0 {
		timer := time.NewTimer(b.searchDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, meta, ctx.Err()
		}
	}
	return b.hits, meta, nil
}

type blockingHydrationStore struct {
	*mockStore

	hydrationDelay time.Duration
	summaries      []APIMessage
}

func (s *blockingHydrationStore) GetMessagesSummariesByIDsContext(ctx context.Context, ids []int64) ([]APIMessage, error) {
	if s.hydrationDelay > 0 {
		timer := time.NewTimer(s.hydrationDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if s.summaries != nil {
		return s.summaries, nil
	}
	return s.mockStore.GetMessagesSummariesByIDsContext(ctx, ids)
}

func TestVectorAndSimilarSearchDeadlinesAndPrivacySafeDiagnostics(t *testing.T) {
	const (
		secretQuery   = "top-secret-phrase-99182"
		secretBody    = "confidential-body-payload-77412"
		secretAccount = "private.person@example.test"
	)
	vectorCfg := vector.Config{
		Enabled:    true,
		Embeddings: vector.EmbeddingsConfig{Model: "test-model", Dimension: 4, MaxInputChars: 1000},
	}
	fingerprint := vectorCfg.GenerationFingerprint()

	newBaseBackend := func() *fakeVectorBackend {
		return &fakeVectorBackend{
			active: &vector.Generation{
				ID: 1, Model: "test-model", Dimension: 4,
				Fingerprint: fingerprint, State: vector.GenerationActive,
			},
			loadVec: []float32{0.123456, 0.654321, 0, 0},
		}
	}

	assertNoPrivateData := func(t *testing.T, body, logs string) {
		t.Helper()
		for _, needle := range []string{secretQuery, secretBody, secretAccount, "0.123456", "0.654321"} {
			assert.NotContains(t, body, needle, "response body must not leak private data")
			assert.NotContains(t, logs, needle, "logs must not leak private data")
		}
	}

	t.Run("slow embedder hits caller 30s deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logs bytes.Buffer
			backend := &metadataDelayBackend{fakeVectorBackend: newBaseBackend(), accelerator: "exact"}
			engine := hybrid.NewEngine(backend, nil, delayedEmbedder{
				delay: 45 * time.Second,
				vec:   []float32{1, 0, 0, 0},
			}, hybrid.Config{ExpectedFingerprint: fingerprint})
			srv := NewServerWithOptions(ServerOptions{
				Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}, Vector: vectorCfg},
				Store:          &mockStore{},
				HybridEngine:   engine,
				Backend:        backend,
				VectorCfg:      vectorCfg,
				VectorStatus:   VectorStatusReady,
				RequestTimeout: 60 * time.Second,
				Logger:         slog.New(slog.NewTextHandler(&logs, nil)),
			})
			defer func() { require.NoError(t, srv.Shutdown(t.Context())) }()

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet,
				"/api/v1/search?mode=vector&page_size=5&q="+url.QueryEscape(secretQuery), nil)
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)

			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			var resp SearchErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, "embedding_timeout", resp.Error)
			assert.NotContains(t, resp.Message, "[vector.embeddings].timeout")
			require.NotNil(t, resp.Details)
			assert.Equal(t, "embedding", resp.Details.Phase)
			assert.Equal(t, cancellationOriginCallerDeadline, resp.Details.CancellationOrigin)
			assert.GreaterOrEqual(t, resp.Details.QueryEmbeddingMS, int64(30_000))
			assert.Zero(t, resp.Details.RetrievalMS)
			assertNoPrivateData(t, rec.Body.String(), logs.String())
		})
	})

	t.Run("embedder own timeout while caller context stays alive", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logs bytes.Buffer
			backend := &metadataDelayBackend{fakeVectorBackend: newBaseBackend(), accelerator: "exact"}
			engine := hybrid.NewEngine(backend, nil, delayedEmbedder{
				delay: 5 * time.Second,
				err:   context.DeadlineExceeded,
			}, hybrid.Config{ExpectedFingerprint: fingerprint})
			srv := NewServerWithOptions(ServerOptions{
				Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}, Vector: vectorCfg},
				Store:          &mockStore{},
				HybridEngine:   engine,
				Backend:        backend,
				VectorCfg:      vectorCfg,
				VectorStatus:   VectorStatusReady,
				RequestTimeout: 60 * time.Second,
				Logger:         slog.New(slog.NewTextHandler(&logs, nil)),
			})
			defer func() { require.NoError(t, srv.Shutdown(t.Context())) }()

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet,
				"/api/v1/search?mode=vector&page_size=5&q="+url.QueryEscape(secretQuery), nil)
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)

			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			var resp SearchErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, "embedding_timeout", resp.Error)
			require.NotNil(t, resp.Details)
			assert.Equal(t, "embedding", resp.Details.Phase)
			assert.Equal(t, cancellationOriginEmbeddingTimeout, resp.Details.CancellationOrigin)
			assert.GreaterOrEqual(t, resp.Details.QueryEmbeddingMS, int64(5_000))
			assertNoPrivateData(t, rec.Body.String(), logs.String())
		})
	})

	t.Run("slow vector retrieval distinguishes retrieval phase and exact-fallback mode", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logs bytes.Buffer
			backend := &metadataDelayBackend{
				fakeVectorBackend: newBaseBackend(),
				searchDelay:       45 * time.Second,
				accelerator:       "exact-fallback",
			}
			engine := hybrid.NewEngine(backend, nil, delayedEmbedder{
				delay: 2 * time.Second,
				vec:   []float32{1, 0, 0, 0},
			}, hybrid.Config{ExpectedFingerprint: fingerprint})
			srv := NewServerWithOptions(ServerOptions{
				Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}, Vector: vectorCfg},
				Store:          &mockStore{},
				HybridEngine:   engine,
				Backend:        backend,
				VectorCfg:      vectorCfg,
				VectorStatus:   VectorStatusReady,
				RequestTimeout: 60 * time.Second,
				Logger:         slog.New(slog.NewTextHandler(&logs, nil)),
			})
			defer func() { require.NoError(t, srv.Shutdown(t.Context())) }()

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet,
				"/api/v1/search?mode=vector&page_size=5&q="+url.QueryEscape(secretQuery), nil)
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)

			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			var resp SearchErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, "query_timeout", resp.Error)
			require.NotNil(t, resp.Details)
			assert.Equal(t, "retrieval", resp.Details.Phase)
			assert.Equal(t, "exact-fallback", resp.Details.Accelerator)
			assert.Equal(t, cancellationOriginCallerDeadline, resp.Details.CancellationOrigin)
			assert.GreaterOrEqual(t, resp.Details.QueryEmbeddingMS, int64(2_000))
			assert.GreaterOrEqual(t, resp.Details.RetrievalMS, int64(28_000))
			assertNoPrivateData(t, rec.Body.String(), logs.String())
		})
	})

	t.Run("server request timeout sets server_timeout origin", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logs bytes.Buffer
			backend := &metadataDelayBackend{
				fakeVectorBackend: newBaseBackend(),
				searchDelay:       30 * time.Second,
				accelerator:       "exact",
			}
			engine := hybrid.NewEngine(backend, nil, delayedEmbedder{vec: []float32{1, 0, 0, 0}}, hybrid.Config{
				ExpectedFingerprint: fingerprint,
			})
			srv := NewServerWithOptions(ServerOptions{
				Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}, Vector: vectorCfg},
				Store:          &mockStore{},
				HybridEngine:   engine,
				Backend:        backend,
				VectorCfg:      vectorCfg,
				VectorStatus:   VectorStatusReady,
				RequestTimeout: 5 * time.Second,
				Logger:         slog.New(slog.NewTextHandler(&logs, nil)),
			})
			defer func() { require.NoError(t, srv.Shutdown(t.Context())) }()

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"/api/v1/search?mode=vector&page_size=5&q="+url.QueryEscape(secretQuery), nil)
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)

			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			var resp SearchErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, "query_timeout", resp.Error)
			require.NotNil(t, resp.Details)
			assert.Equal(t, cancellationOriginServerTimeout, resp.Details.CancellationOrigin)
			assert.Equal(t, "retrieval", resp.Details.Phase)
			assert.Equal(t, "exact", resp.Details.Accelerator)
			assertNoPrivateData(t, rec.Body.String(), logs.String())
		})
	})

	t.Run("client disconnect sets query_canceled and client_disconnect origin", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logs bytes.Buffer
			backend := &metadataDelayBackend{
				fakeVectorBackend: newBaseBackend(),
				searchDelay:       30 * time.Second,
				accelerator:       "vec1_ivf_opq",
			}
			engine := hybrid.NewEngine(backend, nil, delayedEmbedder{vec: []float32{1, 0, 0, 0}}, hybrid.Config{
				ExpectedFingerprint: fingerprint,
			})
			srv := NewServerWithOptions(ServerOptions{
				Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}, Vector: vectorCfg},
				Store:          &mockStore{},
				HybridEngine:   engine,
				Backend:        backend,
				VectorCfg:      vectorCfg,
				VectorStatus:   VectorStatusReady,
				RequestTimeout: 60 * time.Second,
				Logger:         slog.New(slog.NewTextHandler(&logs, nil)),
			})
			defer func() { require.NoError(t, srv.Shutdown(t.Context())) }()

			ctx, cancel := context.WithCancel(t.Context())
			go func() {
				time.Sleep(3 * time.Second)
				cancel()
			}()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet,
				"/api/v1/search?mode=vector&page_size=5&q="+url.QueryEscape(secretQuery), nil)
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)

			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			var resp SearchErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, "query_canceled", resp.Error)
			require.NotNil(t, resp.Details)
			assert.Equal(t, cancellationOriginClientDisconnect, resp.Details.CancellationOrigin)
			assert.Equal(t, "retrieval", resp.Details.Phase)
			assert.Equal(t, "vec1_ivf_opq", resp.Details.Accelerator)
			assertNoPrivateData(t, rec.Body.String(), logs.String())
		})
	})

	t.Run("similar search reports phase timings on success and typed timeout on seed_lookup, retrieval, hydration", func(t *testing.T) {
		cases := []struct {
			name           string
			loadDelay      time.Duration
			searchDelay    time.Duration
			hydrationDelay time.Duration
			wantStatus     int
			wantPhase      string
		}{
			{
				name:           "success",
				loadDelay:      20 * time.Millisecond,
				searchDelay:    30 * time.Millisecond,
				hydrationDelay: 10 * time.Millisecond,
				wantStatus:     http.StatusOK,
			},
			{
				name:       "seed_lookup timeout",
				loadDelay:  45 * time.Second,
				wantStatus: http.StatusServiceUnavailable,
				wantPhase:  "seed_lookup",
			},
			{
				name:        "retrieval timeout",
				loadDelay:   1 * time.Second,
				searchDelay: 45 * time.Second,
				wantStatus:  http.StatusServiceUnavailable,
				wantPhase:   "retrieval",
			},
			{
				name:           "hydration timeout",
				loadDelay:      1 * time.Second,
				searchDelay:    2 * time.Second,
				hydrationDelay: 45 * time.Second,
				wantStatus:     http.StatusServiceUnavailable,
				wantPhase:      "hydration",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var logs bytes.Buffer
					backend := &metadataDelayBackend{
						fakeVectorBackend: newBaseBackend(),
						loadDelay:         tc.loadDelay,
						searchDelay:       tc.searchDelay,
						accelerator:       "exact",
						hits: []vector.Hit{
							{MessageID: 10, Score: 1.0, Rank: 1},
							{MessageID: 11, Score: 0.9, Rank: 2},
						},
					}
					st := &blockingHydrationStore{
						mockStore:      &mockStore{},
						hydrationDelay: tc.hydrationDelay,
						summaries: []APIMessage{{
							ID: 11, Subject: "Match", Body: secretBody, SentAt: time.Now(),
						}},
					}
					srv := NewServerWithOptions(ServerOptions{
						Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}, Vector: vectorCfg},
						Store:          st,
						Backend:        backend,
						VectorCfg:      vectorCfg,
						VectorStatus:   VectorStatusReady,
						RequestTimeout: 60 * time.Second,
						Logger:         slog.New(slog.NewTextHandler(&logs, nil)),
					})
					defer func() { require.NoError(t, srv.Shutdown(t.Context())) }()

					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/search/similar?message_id=10&limit=1", nil)
					rec := httptest.NewRecorder()
					srv.Router().ServeHTTP(rec, req)

					require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
					if tc.wantStatus == http.StatusOK {
						var okResp similarSearchResponse
						require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &okResp))
						assert.Equal(t, int64(10), okResp.SeedMessageID)
						assert.Equal(t, 1, okResp.Returned)
						assert.Equal(t, "exact", okResp.Accelerator)
						assert.GreaterOrEqual(t, okResp.Timings.SeedLookupMS, int64(20))
						assert.GreaterOrEqual(t, okResp.Timings.RetrievalMS, int64(30))
						assert.GreaterOrEqual(t, okResp.Timings.HydrationMS, int64(10))
						assert.GreaterOrEqual(t, okResp.TookMS, int64(60))
						return
					}

					var errResp SearchErrorResponse
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
					assert.Equal(t, "query_timeout", errResp.Error)
					require.NotNil(t, errResp.Details)
					assert.Equal(t, tc.wantPhase, errResp.Details.Phase)
					assert.Equal(t, cancellationOriginCallerDeadline, errResp.Details.CancellationOrigin)
					if tc.wantPhase != "seed_lookup" {
						assert.Equal(t, "exact", errResp.Details.Accelerator)
					}
					assertNoPrivateData(t, rec.Body.String(), logs.String())
					assert.NotContains(t, logs.String(), fmt.Sprintf("message_id=%d", 10))
					assert.NotContains(t, logs.String(), fmt.Sprintf("message_id=%d", 11))
				})
			})
		}
	})
}
