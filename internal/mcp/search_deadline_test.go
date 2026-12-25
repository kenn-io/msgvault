//go:build fts5 && sqlite_vec

package mcp

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/mcptest"
	"go.kenn.io/msgvault/internal/mcp/searchapi"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

type mcpDelayedEmbedder struct {
	delay time.Duration
	vec   []float32
	err   error
}

func (e mcpDelayedEmbedder) EmbedQuery(ctx context.Context, _ string) ([]float32, error) {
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

type mcpMetadataDelayBackend struct {
	*mcptest.FakeBackend

	loadDelay   time.Duration
	searchDelay time.Duration
	accelerator string
	hits        []vector.Hit
}

func (b *mcpMetadataDelayBackend) LoadVector(ctx context.Context, messageID int64) ([]float32, error) {
	if b.loadDelay > 0 {
		timer := time.NewTimer(b.loadDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return b.FakeBackend.LoadVector(ctx, messageID)
}

func (b *mcpMetadataDelayBackend) SearchWithMetadata(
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

func parseDiagnosticsFromToolError(t *testing.T, text string) searchPhaseDiagnostics {
	t.Helper()
	openIdx := strings.LastIndex(text, "({")
	require.Positive(t, openIdx, "expected diagnostics JSON suffix in %q", text)
	closeIdx := strings.LastIndex(text, "})")
	require.Greater(t, closeIdx, openIdx, "expected closing JSON suffix in %q", text)
	var diag searchPhaseDiagnostics
	require.NoError(t, json.Unmarshal([]byte(text[openIdx+1:closeIdx+1]), &diag), "raw=%q", text)
	return diag
}

func TestRequestCancellationMiddlewarePreservesDeadlineAndOrigin(t *testing.T) {
	t.Run("http deadline preserves DeadlineExceeded and caller_deadline origin", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reqCtx, cancelReq := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancelReq()

			method := requestCancellationMiddleware(reqCtx)(func(ctx context.Context, _ string, _ sdkmcp.Request) (sdkmcp.Result, error) {
				<-ctx.Done()
				require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
				assert.Equal(t, mcpCancelOriginCallerDeadline, mcpCancellationOrigin(ctx, ctx.Err(), "", false))
				return nil, ctx.Err()
			})
			_, err := method(t.Context(), "tools/call", nil)
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	})

	t.Run("http disconnect sets client_disconnect origin", func(t *testing.T) {
		reqCtx, cancelReq := context.WithCancel(t.Context())
		cancelReq()

		method := requestCancellationMiddleware(reqCtx)(func(ctx context.Context, _ string, _ sdkmcp.Request) (sdkmcp.Result, error) {
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			assert.Equal(t, mcpCancelOriginClientDisconnect, mcpCancellationOrigin(ctx, ctx.Err(), "", false))
			return nil, ctx.Err()
		})
		_, err := method(t.Context(), "tools/call", nil)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("sdk cancel sets mcp_cancel origin", func(t *testing.T) {
		sdkCtx, cancelSDK := context.WithCancel(t.Context())
		cancelSDK()

		method := requestCancellationMiddleware(t.Context())(func(ctx context.Context, _ string, _ sdkmcp.Request) (sdkmcp.Result, error) {
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			assert.Equal(t, mcpCancelOriginMCPCancel, mcpCancellationOrigin(ctx, ctx.Err(), "", false))
			return nil, ctx.Err()
		})
		_, err := method(sdkCtx, "tools/call", nil)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestMCPSearchDeadlinesDistinguishEmbedderVsRetrievalAndStayPrivacySafe(t *testing.T) {
	const (
		secretQuery   = "classified-mcp-query-44819"
		secretBody    = "classified-mcp-body-33102"
		secretAccount = "sensitive.user@example.test"
	)
	vectorCfg := vector.Config{
		Enabled:    true,
		Embeddings: vector.EmbeddingsConfig{Model: "test-model", Dimension: 4, MaxInputChars: 1000},
	}
	fingerprint := vectorCfg.GenerationFingerprint()

	assertNoPrivateData := func(t *testing.T, text, logs string) {
		t.Helper()
		for _, needle := range []string{secretQuery, secretBody, secretAccount, "0.918273"} {
			assert.NotContains(t, text, needle)
			assert.NotContains(t, logs, needle)
		}
	}

	t.Run("direct slow embedder hitting caller deadline reports embedding_timeout with caller_deadline guidance", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			backend := &mcpMetadataDelayBackend{
				FakeBackend: &mcptest.FakeBackend{
					Active:  vector.Generation{ID: 1, Model: "test-model", Dimension: 4, Fingerprint: fingerprint, State: vector.GenerationActive},
					LoadVec: []float32{0.918273, 0, 0, 0},
				},
				accelerator: "exact",
			}
			h := &handlers{
				engine: &querytest.MockEngine{},
				hybridEngine: hybrid.NewEngine(backend, nil, mcpDelayedEmbedder{
					delay: 45 * time.Second,
					vec:   []float32{1, 0, 0, 0},
				}, hybrid.Config{ExpectedFingerprint: fingerprint}),
				backend:   backend,
				vectorCfg: vectorCfg,
			}

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			res, err := h.semanticSearchMessages(ctx, contract.Request{
				Arguments: map[string]any{"query": secretQuery, "mode": "vector", "limit": 5},
			})
			require.NoError(t, err)
			require.True(t, res.IsError)
			text := mcptest.ResultText(t, res)
			assert.True(t, strings.HasPrefix(text, "embedding_timeout:"), "got %q", text)
			assert.NotContains(t, text, "[vector.embeddings].timeout")
			diag := parseDiagnosticsFromToolError(t, text)
			assert.Equal(t, "embedding", diag.Phase)
			assert.Equal(t, mcpCancelOriginCallerDeadline, diag.CancellationOrigin)
			assert.GreaterOrEqual(t, diag.QueryEmbeddingMS, int64(30_000))
			assert.Zero(t, diag.RetrievalMS)
			assertNoPrivateData(t, text, logs.String())
		})
	})

	t.Run("direct embedder own timeout while caller context stays alive reports embedding_timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			backend := &mcpMetadataDelayBackend{
				FakeBackend: &mcptest.FakeBackend{
					Active:  vector.Generation{ID: 1, Model: "test-model", Dimension: 4, Fingerprint: fingerprint, State: vector.GenerationActive},
					LoadVec: []float32{0.918273, 0, 0, 0},
				},
				accelerator: "exact",
			}
			h := &handlers{
				engine: &querytest.MockEngine{},
				hybridEngine: hybrid.NewEngine(backend, nil, mcpDelayedEmbedder{
					delay: 5 * time.Second,
					err:   context.DeadlineExceeded,
				}, hybrid.Config{ExpectedFingerprint: fingerprint}),
				backend:   backend,
				vectorCfg: vectorCfg,
			}

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			res, err := h.semanticSearchMessages(ctx, contract.Request{
				Arguments: map[string]any{"query": secretQuery, "mode": "vector", "limit": 5},
			})
			require.NoError(t, err)
			require.True(t, res.IsError)
			text := mcptest.ResultText(t, res)
			assert.True(t, strings.HasPrefix(text, "embedding_timeout:"), "got %q", text)
			diag := parseDiagnosticsFromToolError(t, text)
			assert.Equal(t, "embedding", diag.Phase)
			assert.Equal(t, mcpCancelOriginEmbeddingTimeout, diag.CancellationOrigin)
			assert.GreaterOrEqual(t, diag.QueryEmbeddingMS, int64(5_000))
			assert.Zero(t, diag.RetrievalMS)
			assertNoPrivateData(t, text, logs.String())
		})
	})

	t.Run("direct slow retrieval reports query_timeout with retrieval phase and exact-fallback mode", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			backend := &mcpMetadataDelayBackend{
				FakeBackend: &mcptest.FakeBackend{
					Active:  vector.Generation{ID: 1, Model: "test-model", Dimension: 4, Fingerprint: fingerprint, State: vector.GenerationActive},
					LoadVec: []float32{0.918273, 0, 0, 0},
				},
				searchDelay: 45 * time.Second,
				accelerator: "exact-fallback",
			}
			h := &handlers{
				engine: &querytest.MockEngine{},
				hybridEngine: hybrid.NewEngine(backend, nil, mcpDelayedEmbedder{
					delay: 2 * time.Second,
					vec:   []float32{1, 0, 0, 0},
				}, hybrid.Config{ExpectedFingerprint: fingerprint}),
				backend:   backend,
				vectorCfg: vectorCfg,
			}

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			res, err := h.semanticSearchMessages(ctx, contract.Request{
				Arguments: map[string]any{"query": secretQuery, "mode": "vector", "limit": 5},
			})
			require.NoError(t, err)
			require.True(t, res.IsError)
			text := mcptest.ResultText(t, res)
			assert.True(t, strings.HasPrefix(text, "query_timeout:"), "got %q", text)
			diag := parseDiagnosticsFromToolError(t, text)
			assert.Equal(t, "retrieval", diag.Phase)
			assert.Equal(t, "exact-fallback", diag.Accelerator)
			assert.Equal(t, mcpCancelOriginCallerDeadline, diag.CancellationOrigin)
			assert.GreaterOrEqual(t, diag.QueryEmbeddingMS, int64(2_000))
			assert.GreaterOrEqual(t, diag.RetrievalMS, int64(28_000))
			assertNoPrivateData(t, text, logs.String())
		})
	})

	t.Run("direct find_similar_messages preserves seed_lookup and retrieval phases on timeout", func(t *testing.T) {
		for _, phase := range []string{"seed_lookup", "retrieval"} {
			t.Run(phase, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var logs bytes.Buffer
					prev := slog.Default()
					slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
					t.Cleanup(func() { slog.SetDefault(prev) })

					backend := &mcpMetadataDelayBackend{
						FakeBackend: &mcptest.FakeBackend{
							Active:  vector.Generation{ID: 1, Model: "test-model", Dimension: 4, Fingerprint: fingerprint, State: vector.GenerationActive},
							LoadVec: []float32{0.918273, 0, 0, 0},
						},
						accelerator: "exact",
					}
					if phase == "seed_lookup" {
						backend.loadDelay = 45 * time.Second
					} else {
						backend.loadDelay = 1 * time.Second
						backend.searchDelay = 45 * time.Second
					}
					h := &handlers{
						engine:    &querytest.MockEngine{},
						backend:   backend,
						vectorCfg: vectorCfg,
					}

					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					res, err := h.findSimilarMessages(ctx, contract.Request{
						Arguments: map[string]any{"message_id": float64(42), "limit": float64(1)},
					})
					require.NoError(t, err)
					require.True(t, res.IsError)
					text := mcptest.ResultText(t, res)
					assert.True(t, strings.HasPrefix(text, "query_timeout:"), "got %q", text)
					diag := parseDiagnosticsFromToolError(t, text)
					assert.Equal(t, phase, diag.Phase)
					assert.Equal(t, mcpCancelOriginCallerDeadline, diag.CancellationOrigin)
					if phase == "retrieval" {
						assert.Equal(t, "exact", diag.Accelerator)
						assert.GreaterOrEqual(t, diag.SeedLookupMS, int64(1_000))
						assert.GreaterOrEqual(t, diag.RetrievalMS, int64(29_000))
					} else {
						assert.GreaterOrEqual(t, diag.SeedLookupMS, int64(30_000))
					}
					assertNoPrivateData(t, text, logs.String())
				})
			})
		}
	})

	t.Run("daemon-forwarded semantic search reuses daemon summaries without N+1 hydration", func(t *testing.T) {
		hydrationCalls := 0
		engine := &countingHydrationEngine{
			MockEngine: &querytest.MockEngine{},
			onHydrate:  func() { hydrationCalls++ },
		}
		h := &handlers{
			engine: engine,
			hybridSearcher: stubHybridSearcherFunc(func(_ context.Context, _ searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
				return &searchapi.HybridSearchResult{
					Hits: []searchapi.HybridSearchHit{
						{ID: 7, Summary: &query.MessageSummary{ID: 7, Subject: "Already hydrated"}},
					},
					Accelerator: "vec1_ivf_opq",
					Generation:  searchapi.HybridGeneration{ID: 1, Model: "test-model", Dimension: 4, Fingerprint: fingerprint, State: "active"},
					Timings:     searchapi.HybridSearchTimings{QueryEmbeddingMS: 12, RetrievalMS: 34, HydrationMS: 5},
				}, nil
			}),
		}

		resp := mcptest.RunTool[searchMessageBodiesResponse](t, ToolSemanticSearchMessages, h.semanticSearchMessages, map[string]any{
			"query": "chat update",
			"mode":  "vector",
			"limit": 5,
		})
		assert.Zero(t, hydrationCalls, "must reuse daemon-hydrated summaries instead of N+1 GetMessageSummariesByIDs")
		require.Len(t, resp.Data, 1)
		assert.Equal(t, "Already hydrated", resp.Data[0].Subject)
		assert.Equal(t, "vec1_ivf_opq", resp.Accelerator)
		assert.Equal(t, int64(12), resp.Timings.QueryEmbeddingMS)
		assert.Equal(t, int64(34), resp.Timings.RetrievalMS)
		assert.Equal(t, int64(5), resp.Timings.HydrationMS)
	})

	t.Run("daemon-forwarded MCP timeout preserves daemon phase timings and records daemon_forwarding_ms", func(t *testing.T) {
		var logs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		t.Cleanup(func() { slog.SetDefault(prev) })

		detailsJSON, err := json.Marshal(daemonclient.SearchPhaseDiagnostics{
			Phase:              "retrieval",
			Accelerator:        "exact-fallback",
			CancellationOrigin: "server_timeout",
			TookMS:             4100,
			QueryEmbeddingMS:   150,
			RetrievalMS:        3950,
		})
		require.NoError(t, err)
		daemonErr := &daemonclient.APIError{
			Status:  503,
			Code:    "query_timeout",
			Message: "the query exceeded the time limit",
			Details: detailsJSON,
		}
		h := &handlers{
			engine: &querytest.MockEngine{},
			hybridSearcher: stubHybridSearcherFunc(func(_ context.Context, _ searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
				return nil, daemonErr
			}),
		}

		res, err := h.semanticSearchMessages(t.Context(), contract.Request{
			Arguments: map[string]any{"query": secretQuery, "mode": "vector", "limit": 5},
		})
		require.NoError(t, err)
		require.True(t, res.IsError)
		text := mcptest.ResultText(t, res)
		assert.True(t, strings.HasPrefix(text, "query_timeout:"), "got %q", text)
		diag := parseDiagnosticsFromToolError(t, text)
		assert.Equal(t, "retrieval", diag.Phase)
		assert.Equal(t, "exact-fallback", diag.Accelerator)
		assert.Equal(t, "server_timeout", diag.CancellationOrigin)
		assert.Equal(t, int64(150), diag.QueryEmbeddingMS)
		assert.Equal(t, int64(3950), diag.RetrievalMS)
		assertNoPrivateData(t, text, logs.String())
	})

	t.Run("daemon-forwarded embedding_timeout with server_timeout origin does not recommend raising embedding timeout", func(t *testing.T) {
		var logs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		t.Cleanup(func() { slog.SetDefault(prev) })

		detailsJSON, err := json.Marshal(daemonclient.SearchPhaseDiagnostics{
			Phase:              "embedding",
			CancellationOrigin: "server_timeout",
			TookMS:             30000,
			QueryEmbeddingMS:   30000,
		})
		require.NoError(t, err)
		daemonErr := &daemonclient.APIError{
			Status:  503,
			Code:    "embedding_timeout",
			Message: "the request timed out while embedding the query; retry or raise the request deadline",
			Details: detailsJSON,
		}
		h := &handlers{
			engine: &querytest.MockEngine{},
			hybridSearcher: stubHybridSearcherFunc(func(_ context.Context, _ searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
				return nil, daemonErr
			}),
		}

		res, err := h.semanticSearchMessages(t.Context(), contract.Request{
			Arguments: map[string]any{"query": secretQuery, "mode": "vector", "limit": 5},
		})
		require.NoError(t, err)
		require.True(t, res.IsError)
		text := mcptest.ResultText(t, res)
		assert.True(t, strings.HasPrefix(text, "embedding_timeout:"), "got %q", text)
		assert.NotContains(t, text, "[vector.embeddings].timeout")
		diag := parseDiagnosticsFromToolError(t, text)
		assert.Equal(t, "embedding", diag.Phase)
		assert.Equal(t, "server_timeout", diag.CancellationOrigin)
		assert.Equal(t, int64(30000), diag.QueryEmbeddingMS)
		assertNoPrivateData(t, text, logs.String())
	})

	t.Run("collection resolution timeout returns typed query_timeout filter phase while preserving validation errors", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			h := &handlers{
				engine: &delayedCollectionScopeEngine{
					MockEngine: &querytest.MockEngine{},
					delay:      45 * time.Second,
				},
				hybridSearcher: stubHybridSearcherFunc(func(_ context.Context, _ searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
					t.Fatal("hybridSearcher must not be called when collection lookup times out")
					return &searchapi.HybridSearchResult{}, nil
				}),
			}

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			res, err := h.semanticSearchMessages(ctx, contract.Request{
				Arguments: map[string]any{"query": secretQuery, "mode": "vector", "limit": 5, "collection": "work"},
			})
			require.NoError(t, err)
			require.True(t, res.IsError)
			text := mcptest.ResultText(t, res)
			assert.True(t, strings.HasPrefix(text, "query_timeout:"), "got %q", text)
			diag := parseDiagnosticsFromToolError(t, text)
			assert.Equal(t, "filter", diag.Phase)
			assert.Equal(t, mcpCancelOriginCallerDeadline, diag.CancellationOrigin)
			assert.GreaterOrEqual(t, diag.TookMS, int64(30_000))
			assertNoPrivateData(t, text, logs.String())

			// Existing collection validation errors remain unchanged.
			valRes, err := h.semanticSearchMessages(t.Context(), contract.Request{
				Arguments: map[string]any{"query": secretQuery, "mode": "vector", "account": secretAccount, "collection": "work"},
			})
			require.NoError(t, err)
			require.True(t, valRes.IsError)
			assert.Equal(t, "account and collection are mutually exclusive", mcptest.ResultText(t, valRes))
		})
	})
}

type delayedCollectionScopeEngine struct {
	*querytest.MockEngine

	delay time.Duration
}

func (e *delayedCollectionScopeEngine) GetCollectionScope(ctx context.Context, _ string) (query.CollectionScope, error) {
	if e.delay > 0 {
		timer := time.NewTimer(e.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return query.CollectionScope{}, ctx.Err()
		}
	}
	return query.CollectionScope{}, nil
}

type countingHydrationEngine struct {
	*querytest.MockEngine

	onHydrate func()
}

func (e *countingHydrationEngine) GetMessageSummariesByIDs(ctx context.Context, ids []int64) ([]query.MessageSummary, error) {
	if e.onHydrate != nil {
		e.onHydrate()
	}
	return e.MockEngine.GetMessageSummariesByIDs(ctx, ids)
}

type stubHybridSearcherFunc func(context.Context, searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error)

func (f stubHybridSearcherFunc) SearchHybrid(ctx context.Context, req searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
	return f(ctx, req)
}
