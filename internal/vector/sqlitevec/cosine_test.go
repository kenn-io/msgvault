//go:build sqlite_vec

package sqlitevec

import (
	"math"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/vector"
)

func TestMessageCosinesScoresAnyVectorLength(t *testing.T) {
	ctx := t.Context()
	main := openMainDBWithOneMessage(t)
	_, err := main.ExecContext(ctx, `INSERT INTO messages (id) VALUES (2), (3), (4)`)
	require.NoError(t, err)
	b, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "vectors.db"), Dimension: 768, MainDB: main})
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	gen, err := b.CreateGeneration(ctx, "model", 768, "")
	require.NoError(t, err)
	vec := func(x, y float32) []float32 {
		v := make([]float32, 768)
		v[0], v[1] = x, y
		return v
	}
	require.NoError(t, b.Upsert(ctx, gen, []vector.Chunk{
		{MessageID: 1, ChunkIndex: 0, Vector: vec(3, 0)},
		{MessageID: 2, ChunkIndex: 0, Vector: vec(1, 1)},
		{MessageID: 3, ChunkIndex: 0, Vector: vec(0, 0)},
		{MessageID: 4, ChunkIndex: 0, Vector: vec(0, 2)},
		{MessageID: 4, ChunkIndex: 1, Vector: vec(2, 2)},
	}))

	got, err := b.MessageCosines(ctx, vector.Generation{ID: gen, Dimension: 768}, vec(1, 0), []int64{1, 2, 3, 4, 5})
	require.NoError(t, err)
	require.Len(t, got.Scores, 4, "a message with no chunk is left out")
	assert.InDelta(t, 1, got.Scores[1], 1e-9, "length does not matter")
	assert.InDelta(t, 1/math.Sqrt2, got.Scores[2], 1e-6)
	assert.Zero(t, got.Scores[3], "a zero vector scores 0")
	assert.InDelta(t, 1/math.Sqrt2, got.Scores[4], 1e-6, "the closest chunk scores the message")
}

func TestMessageCosinesSkipsVectorsFromAnOlderRevision(t *testing.T) {
	b, st, sourceID, id, gen := newPolicyBackend(t)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sourceID, "room", "full"))
	require.NoError(t, b.Upsert(t.Context(), gen, []vector.Chunk{policyChunk(t, st, id, unitVec(4, 0))}))
	generation := vector.Generation{ID: gen, Dimension: 4}

	got, err := b.MessageCosines(t.Context(), generation, unitVec(4, 0), []int64{id})
	require.NoError(t, err)
	assert.InDelta(t, 1, got.Scores[id], 1e-9, "a current vector scores")

	// An edit bumps the message revision; its vector waits for re-embedding.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET embedding_revision=embedding_revision+1 WHERE id=?`), id)
	require.NoError(t, err)
	got, err = b.MessageCosines(t.Context(), generation, unitVec(4, 0), []int64{id})
	require.NoError(t, err)
	assert.NotContains(t, got.Scores, id, "a vector from an older revision does not score")
}
