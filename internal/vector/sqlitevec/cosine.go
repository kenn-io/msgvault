//go:build sqlite_vec

package sqlitevec

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"math"

	"go.kenn.io/msgvault/internal/vector"
)

// MessageCosines returns, for each listed message embedded in gen, the
// cosine similarity of its closest chunk to queryVec. Search scores a hit as
// 1 - L2 distance, whose ordering matches cosine for unit-length vectors. The
// embedding client stores provider vectors as they come. A zero vector scores
// 0. Messages with no current chunk in gen, such as an edited message
// awaiting re-embedding, are left out. queryVec must have gen's dimension, as
// the search that returned the messages checked.
func (b *Backend) MessageCosines(
	ctx context.Context, gen vector.Generation, queryVec []float32, messageIDs []int64,
) (vector.CosineScores, error) {
	queryNorm := norm(queryVec)
	out := vector.CosineScores{Scores: map[int64]float64{}}
	if len(messageIDs) == 0 {
		return out, nil
	}
	dim := gen.Dimension
	encoded, err := json.Marshal(messageIDs, json.Deterministic(true))
	if err != nil {
		return vector.CosineScores{}, fmt.Errorf("encode cosine message ids: %w", err)
	}
	rows, err := b.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT e.message_id, e.embedding_revision, v.embedding
		  FROM embeddings e
		  JOIN %s v ON v.embedding_id = e.embedding_id
		 WHERE v.generation_id = ?
		   AND e.message_id IN (SELECT value FROM json_each(?))`, VectorTableName(dim)),
		int64(gen.ID), string(encoded))
	if err != nil {
		return vector.CosineScores{}, fmt.Errorf("load message chunks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var chunks []revisionHit
	for rows.Next() {
		var chunk revisionHit
		var blob []byte
		if err := rows.Scan(&chunk.messageID, &chunk.revision, &blob); err != nil {
			return vector.CosineScores{}, fmt.Errorf("scan chunk row: %w", err)
		}
		vec, err := blobToFloat32(blob, dim)
		if err != nil {
			return vector.CosineScores{}, fmt.Errorf("decode message %d chunk vector: %w", chunk.messageID, err)
		}
		chunk.score = cosine(vec, queryVec, norm(vec), queryNorm)
		chunks = append(chunks, chunk)
	}
	if err := rows.Err(); err != nil {
		return vector.CosineScores{}, fmt.Errorf("iterate chunk rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return vector.CosineScores{}, fmt.Errorf("close chunk rows: %w", err)
	}
	// Search drops chunks built from an older message revision; scoring
	// keeps the same rule so a keyword hit cannot score stale content.
	current, err := b.filterCurrentRevisionHits(ctx, chunks)
	if err != nil {
		return vector.CosineScores{}, err
	}
	for _, chunk := range current {
		if best, seen := out.Scores[chunk.MessageID]; !seen || chunk.Score > best {
			out.Scores[chunk.MessageID] = chunk.Score
		}
	}
	return out, nil
}

// norm returns the length of v.
func norm(v []float32) float64 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	return math.Sqrt(sum)
}

// cosine returns the cosine similarity of two equal-length vectors with
// lengths normA and normB, or 0 when either is zero.
func cosine(a, b []float32, normA, normB float64) float64 {
	if normA == 0 || normB == 0 {
		return 0
	}
	var dot float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
	}
	return dot / (normA * normB)
}
