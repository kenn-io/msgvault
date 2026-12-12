//go:build fts5 && sqlite_vec

package cmd

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

type staticQueryEmbedder struct {
	vec []float32
}

func (e staticQueryEmbedder) EmbedQuery(_ context.Context, _ string) ([]float32, error) {
	return e.vec, nil
}

func mcpToolResultText(t *testing.T, res *sdkmcp.CallToolResult) string {
	t.Helper()
	require.NotNil(t, res)
	require.NotEmpty(t, res.Content)
	tc, ok := res.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok, "expected text content, got %T", res.Content[0])
	return tc.Text
}

// TestDaemonVsMCPChatSourceWith30sCallerDeadline compares direct daemon/CLI
// requests against daemon-forwarded MCP calls using the production
// daemonMCPServeOptions adapters (daemonMCPHybridSearcher and
// daemonMCPSimilarSearcher) with a 30-second caller deadline on a large, fully
// embedded chat source: unscoped and scoped, at limits 1 and 5, with and
// without the Vec1 accelerator, and during concurrent indexing. It also
// rejects any extra /api/v1/messages/ detail requests during semantic search
// so summary forwarding regressions fail the integration test immediately.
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

	var rejectMessageDetails atomic.Bool
	var messageDetailRequests atomic.Int64
	router := apiSrv.Router()
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rejectMessageDetails.Load() && strings.HasPrefix(r.URL.Path, "/api/v1/messages/") {
			messageDetailRequests.Add(1)
			http.Error(w, "unexpected N+1 message detail fetch during semantic search", http.StatusInternalServerError)
			return
		}
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(httpSrv.Close)

	client, err := daemonclient.New(daemonclient.Config{
		URL:           httpSrv.URL,
		AllowInsecure: true,
		RequestMode:   daemonclient.RequestModeCLI,
	})
	require.NoError(t, err)

	opts := daemonMCPServeOptions(ctx, client, nil)
	require.NotNil(t, opts.HybridSearcher, "expected production daemonMCPHybridSearcher")
	require.NotNil(t, opts.SimilarSearcher, "expected production daemonMCPSimilarSearcher")

	mcpCtx, cancelMCP := context.WithCancel(ctx)
	clientTransport, serverTransport := sdkmcp.NewInMemoryTransports()
	serveDone := make(chan error, 1)
	go func() { serveDone <- mcpserver.ServeTransport(mcpCtx, opts, serverTransport) }()
	mcpClient := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "search-deadline-test", Version: "1"}, nil)
	session, err := mcpClient.Connect(mcpCtx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = session.Close()
		cancelMCP()
		if err := <-serveDone; err != nil {
			assert.ErrorIs(t, err, context.Canceled)
		}
	})

	type semanticMCPResp struct {
		Data        []map[string]any `json:"data"`
		Accelerator string           `json:"accelerator"`
		TookMS      int64            `json:"took_ms"`
	}
	type similarMCPResp struct {
		Messages    []map[string]any `json:"messages"`
		Accelerator string           `json:"accelerator"`
		Timings     struct {
			SeedLookupMS int64 `json:"seed_lookup_ms"`
			RetrievalMS  int64 `json:"retrieval_ms"`
			HydrationMS  int64 `json:"hydration_ms"`
		} `json:"timings"`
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

				// MCP daemon-forwarded vector search through production adapter;
				// reject any /api/v1/messages/ fetches so summary forwarding is verified.
				mcpArgs := map[string]any{"query": "release status", "mode": "vector", "limit": limit}
				if account != "" {
					mcpArgs["account"] = account
				}
				messageDetailRequests.Store(0)
				rejectMessageDetails.Store(true)
				mcpRes, err := session.CallTool(callCtx, &sdkmcp.CallToolParams{
					Name:      mcpserver.ToolSemanticSearchMessages,
					Arguments: mcpArgs,
				})
				rejectMessageDetails.Store(false)
				require.NoError(t, err)
				require.Zero(t, messageDetailRequests.Load(), "semantic_search_messages must reuse daemon-hydrated summaries")
				require.False(t, mcpRes.IsError, "MCP vector search failed: %s", mcpToolResultText(t, mcpRes))
				var decodedMCP semanticMCPResp
				require.NoError(t, json.Unmarshal([]byte(mcpToolResultText(t, mcpRes)), &decodedMCP))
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

				// MCP daemon-forwarded stored-vector similar search through production adapter
				simArgs := map[string]any{"message_id": 1, "limit": limit}
				if account != "" {
					simArgs["account"] = account
				}
				mcpSim, err := session.CallTool(callCtx, &sdkmcp.CallToolParams{
					Name:      mcpserver.ToolFindSimilarMessages,
					Arguments: simArgs,
				})
				require.NoError(t, err)
				require.False(t, mcpSim.IsError, "MCP similar search failed: %s", mcpToolResultText(t, mcpSim))
				var decodedSim similarMCPResp
				require.NoError(t, json.Unmarshal([]byte(mcpToolResultText(t, mcpSim)), &decodedSim))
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
