//go:build fts5 && sqlite_vec

package api

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

// BenchmarkSearchModes measures GET /api/v1/search end to end for each mode
// against a real SQLite archive with FTS5 and a real sqlite-vec index. The
// synthetic archive has 5,000 emails; "budget" matches a quarter of them. The
// embedder is an in-process stub, so hybrid timings exclude model latency.
// Fixture creation and a warm request are excluded. This is a measurement, not
// a wall-clock CI assertion.
func BenchmarkSearchModes(b *testing.B) {
	const (
		messageCount = 5_000
		dimension    = 4
	)
	ctx := b.Context()
	archivePath := filepath.Join(b.TempDir(), "archive.db")
	st, err := store.OpenForTest(ctx, archivePath)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, st.Close()) })
	require.NoError(b, st.InitSchema())
	require.True(b, st.FTS5Available())

	for _, statement := range []string{
		`INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'archive-a@example.com')`,
		`INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type) VALUES (101, 1, 'c1', 'email')`,
		`INSERT INTO participants (id, email_address, domain, display_name) VALUES (1, 'alice@example.com', 'example.com', 'Alice')`,
		fmt.Sprintf(`WITH RECURSIVE ids(id) AS (SELECT 1 UNION ALL SELECT id + 1 FROM ids WHERE id < %d)
			INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, subject, snippet, sent_at, sender_id, size_estimate)
			SELECT id, 1, 'm' || id, 101, 'email', 'Message ' || id, 'Synthetic correspondence',
				'2026-07-18 10:00:00', 1, 1000 FROM ids`, messageCount),
		`INSERT INTO message_bodies (message_id, body_text)
			SELECT id, 'Project discussion and the delivery schedule. '
				|| CASE WHEN id % 4 = 0 THEN 'Budget planning for the next quarter. ' ELSE '' END
				|| CASE WHEN id <= 20 THEN 'Quartz review. ' ELSE '' END FROM messages`,
		`INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name, email_address)
			SELECT id, 1, 'from', 'Alice', 'alice@example.com' FROM messages`,
	} {
		_, err := st.DB().ExecContext(ctx, statement)
		require.NoError(b, err)
	}
	indexed, err := st.BackfillFTS(nil)
	require.NoError(b, err)
	require.Equal(b, int64(messageCount), indexed)

	vectorCfg := vector.Config{
		Enabled:    true,
		Embeddings: vector.EmbeddingsConfig{Model: "bench-model", Dimension: dimension, MaxInputChars: 1000},
	}
	backend, err := sqlitevec.Open(ctx, sqlitevec.Options{
		Path: filepath.Join(b.TempDir(), "vectors.db"), Dimension: dimension, MainDB: st.DB(), MainPath: archivePath,
	})
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, backend.Close()) })
	generationID, err := backend.CreateGeneration(ctx, "bench-model", dimension, vectorCfg.GenerationFingerprint())
	require.NoError(b, err)
	chunks := make([]vector.Chunk, 0, messageCount)
	ids := make([]int64, 0, messageCount)
	for id := int64(1); id <= messageCount; id++ {
		angle := float64(id) / messageCount * math.Pi / 2
		chunks = append(chunks, vector.Chunk{
			MessageID: id,
			Vector:    []float32{float32(math.Cos(angle)), float32(math.Sin(angle)), 0, 0},
		})
		ids = append(ids, id)
	}
	require.NoError(b, backend.Upsert(ctx, generationID, chunks))
	require.NoError(b, st.SetEmbedGen(ctx, ids, int64(generationID)))
	require.NoError(b, backend.ActivateGeneration(ctx, generationID, true))

	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: dimension}, hybrid.Config{
		ExpectedFingerprint: vectorCfg.GenerationFingerprint(),
		RRFK:                60,
		KPerSignal:          100,
		BuildScope:          vectorCfg.Embed.Scope.BuildScope(),
	})
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}, Vector: vectorCfg},
		Store:  st, HybridEngine: engine, Backend: backend,
		VectorCfg: vectorCfg, VectorStatus: VectorStatusReady, Logger: testLogger(),
	})
	router := srv.Router()

	for _, tc := range []struct {
		name, query string
	}{
		{name: "fts", query: "q=budget"},
		{name: "fts_or", query: "q=" + url.QueryEscape("budget | quartz")},
		{name: "hybrid", query: "q=budget&mode=hybrid"},
		{name: "auto_hybrid", query: "q=budget&mode=auto"},
		{name: "auto_fallback_or", query: "q=" + url.QueryEscape("budget | quartz") + "&mode=auto"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			target := "/api/v1/search?" + tc.query
			// Loopback requests from an authorized local client skip the
			// per-IP rate limiter, as they do for the CLI and Web UI.
			newRequest := func() *http.Request {
				request := httptest.NewRequestWithContext(b.Context(), http.MethodGet, target, nil)
				request.RemoteAddr = "127.0.0.1:50000"
				return request
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, newRequest())
			require.Equal(b, http.StatusOK, response.Code, response.Body.String())
			b.ReportAllocs()
			for b.Loop() {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, newRequest())
				require.Equal(b, http.StatusOK, response.Code)
			}
		})
	}
}
