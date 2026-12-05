//go:build fts5 && sqlite_vec

package sqlitevec

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
)

// BenchmarkVectorRetrieval isolates local retrieval from query embedding and
// HTTP projection. It uses 100,000 synthetic messages with one 64-dimensional
// vector each and no accelerator. Setup and the first request are untimed.
func BenchmarkVectorRetrieval(b *testing.B) {
	requirements := require.New(b)
	const messages, dimension = 100_000, 64
	root := b.TempDir()
	mainPath := filepath.Join(root, "main.db")
	st, err := store.OpenForTest(b.Context(), mainPath)
	requirements.NoError(err)
	b.Cleanup(func() { require.NoError(b, st.Close()) })
	requirements.NoError(st.InitSchema())
	_, err = st.DB().ExecContext(b.Context(), `INSERT INTO sources (id, source_type, identifier)
		VALUES (1, 'gmail', 'archive@example.test'), (2, 'whatsapp', 'chat@example.test')`)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(b.Context(), `INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
		VALUES (1, 1, 'synthetic-thread', 'email'), (2, 2, 'synthetic-chat', 'chat')`)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(b.Context(), fmt.Sprintf(`WITH RECURSIVE ids(id) AS (
		SELECT 1 UNION ALL SELECT id + 1 FROM ids WHERE id < %d
	) INSERT INTO messages (id, source_id, source_message_id, conversation_id, subject, message_type)
		SELECT id, CASE WHEN id <= 10000 THEN 2 ELSE 1 END, 'message-' || id,
		       CASE WHEN id <= 10000 THEN 2 ELSE 1 END, 'Synthetic correspondence',
		       CASE WHEN id <= 10000 THEN 'chat' ELSE 'email' END FROM ids`, messages))
	requirements.NoError(err)
	_, err = st.DB().ExecContext(b.Context(), `INSERT INTO messages_fts (rowid, subject, body)
		SELECT id, subject, 'project update ' || CASE WHEN id <= 20 THEN 'quartz' ELSE '' END FROM messages`)
	requirements.NoError(err)
	backend, err := Open(b.Context(), Options{
		Path: filepath.Join(root, "vectors.db"), MainPath: mainPath,
		MainDB: st.DB(), Dimension: dimension, AcceleratorMode: "exact",
	})
	requirements.NoError(err)
	b.Cleanup(func() { require.NoError(b, backend.Close()) })
	generation, err := backend.CreateGeneration(b.Context(), "synthetic", dimension, "")
	requirements.NoError(err)
	for start := 0; start < messages; start += 1000 {
		chunks := make([]vector.Chunk, 1000)
		for i := range chunks {
			id := int64(start + i + 1)
			values := make([]float32, dimension)
			if id <= 10000 {
				values[1], values[2] = 1, float32(id)/10000
			} else {
				values[0], values[1] = 1, float32(start+i)/messages
			}
			chunks[i] = vector.Chunk{MessageID: id, Vector: values}
		}
		requirements.NoError(backend.Upsert(b.Context(), generation, chunks))
	}
	requirements.NoError(backend.ActivateGeneration(b.Context(), generation, true))
	query := unitVec(dimension, 0)
	chatFilter := vector.Filter{SourceIDs: []int64{2}}
	for _, name := range []string{"Semantic", "ScopedChatExact", "LoadVector", "HybridRare", "HybridCommon"} {
		b.Run(name, func(b *testing.B) {
			run := func() {
				switch name {
				case "Semantic":
					hits, meta, err := backend.SearchWithMetadata(b.Context(), generation, query, 500, vector.Filter{})
					require.NoError(b, err)
					require.Len(b, hits, 500)
					require.Equal(b, "exact", meta.Accelerator)
					return
				case "ScopedChatExact":
					hits, meta, err := backend.SearchWithMetadata(b.Context(), generation, query, 5, chatFilter)
					require.NoError(b, err)
					require.Len(b, hits, 5)
					require.Equal(b, "exact", meta.Accelerator)
					return
				case "LoadVector":
					vec, err := backend.LoadVector(b.Context(), 5000)
					require.NoError(b, err)
					require.Len(b, vec, dimension)
					return
				}
				term := "quartz"
				if name == "HybridCommon" {
					term = "project"
				}
				hits, meta, err := backend.FusedSearch(b.Context(), vector.FusedRequest{
					Generation: generation, QueryVec: query, FTSTerms: []string{term},
					KPerSignal: 100, Limit: 50, RRFK: 60,
				})
				require.NoError(b, err)
				require.Len(b, hits, 50)
				require.True(b, meta.PoolSaturated)
			}
			run()
			b.ReportAllocs()
			for b.Loop() {
				run()
			}
		})
	}
}
