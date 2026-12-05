//go:build fts5 && sqlite_vec

package mcp

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"math"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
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
	*fakeBackend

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
	return b.fakeBackend.LoadVector(ctx, messageID)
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

type daemonHybridBridge struct {
	client *daemonclient.Client
}

func (b daemonHybridBridge) SearchHybrid(ctx context.Context, req HybridSearchRequest) (*HybridSearchResult, error) {
	resp, err := b.client.GetCLIHybridSearch(ctx, daemonclient.CLIHybridSearchRequest{
		Query:          req.Query,
		Account:        req.Account,
		Filter:         query.MessageFilter{AccountScopes: search.CloneAccountScopes(req.AccountScopes)},
		Mode:           req.Mode,
		Limit:          req.Limit,
		Offset:         req.Offset,
		IncludeMatches: req.IncludeMatches,
		MinScore:       req.MinScore,
	})
	if err != nil {
		return nil, err
	}
	hits := make([]HybridSearchHit, len(resp.Results))
	for i, hit := range resp.Results {
		hits[i] = HybridSearchHit{
			ID:          hit.ID,
			Summary:     new(hit.Message),
			RRFScore:    hit.RRFScore,
			BM25Score:   hit.BM25Score,
			VectorScore: hit.VectorScore,
		}
	}
	return &HybridSearchResult{
		Hits:          hits,
		PoolSaturated: resp.PoolSaturated,
		Accelerator:   resp.Accelerator,
		HasMore:       resp.HasMore,
		TookMS:        resp.TookMS,
		Timings: HybridSearchTimings{
			QueryEmbeddingMS: resp.Timings.QueryEmbeddingMS,
			RetrievalMS:      resp.Timings.RetrievalMS,
			HydrationMS:      resp.Timings.HydrationMS,
		},
		Generation: HybridGeneration{
			ID:          resp.Generation.ID,
			Model:       resp.Generation.Model,
			Dimension:   resp.Generation.Dimension,
			Fingerprint: resp.Generation.Fingerprint,
			State:       resp.Generation.State,
		},
	}, nil
}

type daemonSimilarBridge struct {
	client *daemonclient.Client
}

func (b daemonSimilarBridge) FindSimilar(ctx context.Context, req SimilarSearchRequest) (*SimilarSearchResult, error) {
	resp, err := b.client.FindSimilarMessages(ctx, daemonclient.SimilarSearchRequest{
		AccountScopes: search.CloneAccountScopes(req.AccountScopes),
		MessageID:     req.MessageID,
		Limit:         req.Limit,
		Account:       req.Account,
		MessageType:   req.MessageType,
		After:         req.After,
		Before:        req.Before,
		HasAttachment: req.HasAttachment,
	})
	if err != nil {
		return nil, err
	}
	return &SimilarSearchResult{
		SeedMessageID: resp.SeedMessageID,
		Accelerator:   resp.Accelerator,
		Generation: HybridGeneration{
			ID:          resp.Generation.ID,
			Model:       resp.Generation.Model,
			Dimension:   resp.Generation.Dimension,
			Fingerprint: resp.Generation.Fingerprint,
			State:       resp.Generation.State,
		},
		TookMS: resp.TookMS,
		Timings: SimilarSearchTimings{
			SeedLookupMS: resp.Timings.SeedLookupMS,
			RetrievalMS:  resp.Timings.RetrievalMS,
			HydrationMS:  resp.Timings.HydrationMS,
		},
		Messages: resp.Messages,
	}, nil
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

	t.Run("direct slow embedder reports embedding_timeout with embedding phase", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			backend := &mcpMetadataDelayBackend{
				fakeBackend: &fakeBackend{
					active:  vector.Generation{ID: 1, Model: "test-model", Dimension: 4, Fingerprint: fingerprint, State: vector.GenerationActive},
					loadVec: []float32{0.918273, 0, 0, 0},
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
			res, err := h.semanticSearchMessages(ctx, toolRequest{
				arguments: map[string]any{"query": secretQuery, "mode": "vector", "limit": 5},
			})
			require.NoError(t, err)
			require.True(t, res.isError)
			text := resultText(t, res)
			assert.True(t, strings.HasPrefix(text, "embedding_timeout:"), "got %q", text)
			diag := parseDiagnosticsFromToolError(t, text)
			assert.Equal(t, "embedding", diag.Phase)
			assert.Equal(t, mcpCancelOriginCallerDeadline, diag.CancellationOrigin)
			assert.GreaterOrEqual(t, diag.QueryEmbeddingMS, int64(30_000))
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
				fakeBackend: &fakeBackend{
					active:  vector.Generation{ID: 1, Model: "test-model", Dimension: 4, Fingerprint: fingerprint, State: vector.GenerationActive},
					loadVec: []float32{0.918273, 0, 0, 0},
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
			res, err := h.semanticSearchMessages(ctx, toolRequest{
				arguments: map[string]any{"query": secretQuery, "mode": "vector", "limit": 5},
			})
			require.NoError(t, err)
			require.True(t, res.isError)
			text := resultText(t, res)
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
						fakeBackend: &fakeBackend{
							active:  vector.Generation{ID: 1, Model: "test-model", Dimension: 4, Fingerprint: fingerprint, State: vector.GenerationActive},
							loadVec: []float32{0.918273, 0, 0, 0},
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
					res, err := h.findSimilarMessages(ctx, toolRequest{
						arguments: map[string]any{"message_id": float64(42), "limit": float64(1)},
					})
					require.NoError(t, err)
					require.True(t, res.isError)
					text := resultText(t, res)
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
			hybridSearcher: stubHybridSearcherFunc(func(_ context.Context, _ HybridSearchRequest) (*HybridSearchResult, error) {
				return &HybridSearchResult{
					Hits: []HybridSearchHit{
						{ID: 7, Summary: &query.MessageSummary{ID: 7, Subject: "Already hydrated"}},
					},
					Accelerator: "vec1_ivf_opq",
					Generation:  HybridGeneration{ID: 1, Model: "test-model", Dimension: 4, Fingerprint: fingerprint, State: "active"},
					Timings:     HybridSearchTimings{QueryEmbeddingMS: 12, RetrievalMS: 34, HydrationMS: 5},
				}, nil
			}),
		}

		resp := runTool[searchMessageBodiesResponse](t, ToolSemanticSearchMessages, h.semanticSearchMessages, map[string]any{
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
			hybridSearcher: stubHybridSearcherFunc(func(_ context.Context, _ HybridSearchRequest) (*HybridSearchResult, error) {
				return nil, daemonErr
			}),
		}

		res, err := h.semanticSearchMessages(t.Context(), toolRequest{
			arguments: map[string]any{"query": secretQuery, "mode": "vector", "limit": 5},
		})
		require.NoError(t, err)
		require.True(t, res.isError)
		text := resultText(t, res)
		assert.True(t, strings.HasPrefix(text, "query_timeout:"), "got %q", text)
		diag := parseDiagnosticsFromToolError(t, text)
		assert.Equal(t, "retrieval", diag.Phase)
		assert.Equal(t, "exact-fallback", diag.Accelerator)
		assert.Equal(t, "server_timeout", diag.CancellationOrigin)
		assert.Equal(t, int64(150), diag.QueryEmbeddingMS)
		assert.Equal(t, int64(3950), diag.RetrievalMS)
		assertNoPrivateData(t, text, logs.String())
	})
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

type stubHybridSearcherFunc func(context.Context, HybridSearchRequest) (*HybridSearchResult, error)

func (f stubHybridSearcherFunc) SearchHybrid(ctx context.Context, req HybridSearchRequest) (*HybridSearchResult, error) {
	return f(ctx, req)
}

type staticQueryEmbedder struct {
	vec []float32
}

func (e staticQueryEmbedder) EmbedQuery(_ context.Context, _ string) ([]float32, error) {
	return e.vec, nil
}

// TestDaemonVsMCPChatSourceWith30sCallerDeadline compares direct daemon/CLI
// requests against daemon-forwarded MCP calls with a 30-second caller deadline
// on a large, fully embedded chat source: unscoped and scoped, at limits 1 and
// 5, with and without the Vec1 accelerator, and during concurrent indexing.
func TestDaemonVsMCPChatSourceWith30sCallerDeadline(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite daemon+MCP regression requires SQLite")
	const (
		totalMessages = 5_200
		chatMessages  = 600
		dimension     = 8
	)
	ctx := t.Context()
	root := t.TempDir()
	mainPath := filepath.Join(root, "main.db")
	st, err := store.OpenForTest(ctx, mainPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	require.NoError(t, st.InitSchema())

	_, err = st.DB().ExecContext(ctx, `INSERT INTO sources (id, source_type, identifier)
		VALUES (1, 'gmail', 'mail@example.test'), (2, 'whatsapp', 'chat@example.test')`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
		VALUES (1, 1, 'email-thread', 'email'), (2, 2, 'chat-room', 'chat')`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `INSERT INTO participants (id, email_address, domain, display_name)
		VALUES (1, 'sender@example.test', 'example.test', 'Sender')`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, fmt.Sprintf(`WITH RECURSIVE ids(id) AS (
		SELECT 1 UNION ALL SELECT id + 1 FROM ids WHERE id < %d
	) INSERT INTO messages (id, source_id, source_message_id, conversation_id, subject, snippet, sent_at, sender_id, size_estimate, message_type)
		SELECT id, CASE WHEN id <= %d THEN 2 ELSE 1 END, 'msg-' || id,
		       CASE WHEN id <= %d THEN 2 ELSE 1 END, 'Subject ' || id, 'Snippet ' || id,
		       '2026-10-01 12:00:00', 1, 512, CASE WHEN id <= %d THEN 'chat' ELSE 'email' END
		FROM ids`, totalMessages, chatMessages, chatMessages, chatMessages))
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `INSERT INTO message_bodies (message_id, body_text)
		SELECT id, 'Synthetic archive content ' || id FROM messages`)
	require.NoError(t, err)

	vectorCfg := vector.Config{
		Enabled:    true,
		Embeddings: vector.EmbeddingsConfig{Model: "synthetic", Dimension: dimension, MaxInputChars: 1000},
	}
	fingerprint := vectorCfg.GenerationFingerprint()

	backend, err := sqlitevec.Open(ctx, sqlitevec.Options{
		Path:      filepath.Join(root, "vectors.db"),
		MainPath:  mainPath,
		MainDB:    st.DB(),
		Dimension: dimension,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backend.Close()) })

	gen, err := backend.CreateGeneration(ctx, "synthetic", dimension, fingerprint)
	require.NoError(t, err)

	makeVec := func(id int64) []float32 {
		v := make([]float32, dimension)
		if id <= chatMessages {
			v[1] = 1
			v[2] = float32(id) / float32(chatMessages)
		} else {
			v[0] = 1
			v[2] = float32(id-chatMessages) / float32(totalMessages-chatMessages)
		}
		var norm float64
		for _, x := range v {
			norm += float64(x) * float64(x)
		}
		s := float32(1 / math.Sqrt(norm))
		for i := range v {
			v[i] *= s
		}
		return v
	}

	allIDs := make([]int64, 0, totalMessages)
	for start := int64(1); start <= totalMessages; start += 1000 {
		end := min(start+999, int64(totalMessages))
		chunks := make([]vector.Chunk, 0, end-start+1)
		for id := start; id <= end; id++ {
			chunks = append(chunks, vector.Chunk{MessageID: id, Vector: makeVec(id)})
			allIDs = append(allIDs, id)
		}
		require.NoError(t, backend.Upsert(ctx, gen, chunks))
	}
	require.NoError(t, st.SetEmbedGen(ctx, allIDs, int64(gen)))
	require.NoError(t, backend.ActivateGeneration(ctx, gen, true))

	queryAxis0 := make([]float32, dimension)
	queryAxis0[0] = 1
	hybridEngine := hybrid.NewEngine(backend, st.DB(), staticQueryEmbedder{vec: queryAxis0}, hybrid.Config{
		ExpectedFingerprint: fingerprint,
		RRFK:                60,
		KPerSignal:          50,
	})

	apiSrv := api.NewServerWithOptions(api.ServerOptions{
		Config:       &config.Config{Server: config.ServerConfig{APIPort: 8080}, Vector: vectorCfg},
		Store:        st,
		Engine:       query.NewSQLiteEngine(st.DB()),
		HybridEngine: hybridEngine,
		Backend:      backend,
		VectorCfg:    vectorCfg,
		VectorStatus: api.VectorStatusReady,
		Logger:       slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { _ = apiSrv.Shutdown(context.WithoutCancel(ctx)) })
	httpSrv := httptest.NewServer(apiSrv.Router())
	t.Cleanup(httpSrv.Close)

	client, err := daemonclient.New(daemonclient.Config{
		URL:           httpSrv.URL,
		AllowInsecure: true,
		RequestMode:   daemonclient.RequestModeCLI,
	})
	require.NoError(t, err)

	mcpHandlers := &handlers{
		engine:          daemonclient.NewEngineAdapter(client),
		hybridSearcher:  daemonHybridBridge{client: client},
		similarSearcher: daemonSimilarBridge{client: client},
		vectorCfg:       vectorCfg,
	}

	runMatrix := func(t *testing.T, wantUnscopedAccel, wantScopedAccel string) {
		t.Helper()
		for _, limit := range []int{1, 5} {
			for _, account := range []string{"", "chat@example.test"} {
				wantAccel := wantUnscopedAccel
				if account != "" {
					wantAccel = wantScopedAccel
				}

				callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				// Direct daemon/CLI vector search
				cliRes, err := client.GetCLIHybridSearch(callCtx, daemonclient.CLIHybridSearchRequest{
					Query:   "release status",
					Mode:    "vector",
					Account: account,
					Limit:   limit,
				})
				require.NoError(t, err, "CLI vector search limit=%d account=%q", limit, account)
				require.Len(t, cliRes.Results, limit)
				assert.Equal(t, wantAccel, cliRes.Accelerator)

				// MCP daemon-forwarded vector search
				mcpArgs := map[string]any{"query": "release status", "mode": "vector", "limit": float64(limit)}
				if account != "" {
					mcpArgs["account"] = account
				}
				mcpRes, err := mcpHandlers.semanticSearchMessages(callCtx, toolRequest{arguments: mcpArgs})
				require.NoError(t, err)
				require.False(t, mcpRes.isError, "MCP vector search failed: %s", resultText(t, mcpRes))
				var decodedMCP searchMessageBodiesResponse
				require.NoError(t, json.Unmarshal([]byte(resultText(t, mcpRes)), &decodedMCP))
				require.Len(t, decodedMCP.Data, limit)
				assert.Equal(t, wantAccel, decodedMCP.Accelerator)
				assert.GreaterOrEqual(t, decodedMCP.TookMS, int64(0))

				// Direct daemon/CLI stored-vector similar search
				cliSim, err := client.FindSimilarMessages(callCtx, daemonclient.SimilarSearchRequest{
					MessageID: 1,
					Account:   account,
					Limit:     limit,
				})
				require.NoError(t, err, "CLI similar search limit=%d account=%q", limit, account)
				require.Len(t, cliSim.Messages, limit)
				assert.Equal(t, wantAccel, cliSim.Accelerator)

				// MCP daemon-forwarded stored-vector similar search
				simArgs := map[string]any{"message_id": float64(1), "limit": float64(limit)}
				if account != "" {
					simArgs["account"] = account
				}
				mcpSim, err := mcpHandlers.findSimilarMessages(callCtx, toolRequest{arguments: simArgs})
				require.NoError(t, err)
				require.False(t, mcpSim.isError, "MCP similar search failed: %s", resultText(t, mcpSim))
				var decodedSim similarMessagesResponse
				require.NoError(t, json.Unmarshal([]byte(resultText(t, mcpSim)), &decodedSim))
				require.Len(t, decodedSim.Messages, limit)
				assert.Equal(t, wantAccel, decodedSim.Accelerator)
				assert.GreaterOrEqual(t, decodedSim.Timings.SeedLookupMS, int64(0))
				assert.GreaterOrEqual(t, decodedSim.Timings.RetrievalMS, int64(0))
				cancel()
			}
		}
	}

	t.Run("without accelerator", func(t *testing.T) {
		runMatrix(t, "exact", "exact")
	})

	plan, err := backend.PrepareAccelerator(ctx, gen, sqlitevec.OptimizeOptions{Threads: 1})
	require.NoError(t, err)
	require.True(t, plan.Applicable)
	require.NoError(t, sqlitevec.RunAcceleratorWorker(ctx, filepath.Join(root, "vectors.db"), gen, 1))
	_, err = backend.PublishAccelerator(ctx, gen)
	require.NoError(t, err)

	t.Run("with trained accelerator", func(t *testing.T) {
		runMatrix(t, "vec1_ivf_opq", "exact-filter")
	})

	t.Run("during concurrent indexing", func(t *testing.T) {
		const extra = 32
		for i := 1; i <= extra; i++ {
			id := int64(totalMessages + i)
			_, err := st.DB().ExecContext(ctx,
				`INSERT INTO messages (id, source_id, source_message_id, conversation_id, subject, snippet, sent_at, sender_id, size_estimate, message_type)
				 VALUES (?, 2, ?, 2, 'Live chat', 'Live snippet', '2026-10-02 12:00:00', 1, 512, 'chat')`,
				id, fmt.Sprintf("live-%d", id))
			require.NoError(t, err)
		}
		var wg sync.WaitGroup
		writeErr := make(chan error, 1)
		wg.Go(func() {
			for i := 1; i <= extra; i += 8 {
				batch := make([]vector.Chunk, 0, 8)
				for j := i; j < i+8 && j <= extra; j++ {
					id := int64(totalMessages + j)
					batch = append(batch, vector.Chunk{MessageID: id, Vector: makeVec(1)})
				}
				if err := backend.Upsert(ctx, gen, batch); err != nil {
					writeErr <- err
					return
				}
			}
			writeErr <- nil
		})
		runMatrix(t, "vec1_ivf_opq", "exact-filter")
		wg.Wait()
		require.NoError(t, <-writeErr)
	})
}
