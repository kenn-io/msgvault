//go:build pgvector

package pgvector

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
)

// fusedFixture wires up a per-test schema with a richer messages
// table than backend_testhelpers_test.go's stripped-down version —
// fused search needs subject + search_fts + sent_at — and seeds a
// small synthetic corpus plus a matching set of embeddings.
type fusedFixture struct {
	b   *Backend
	ctx context.Context
	db  *sql.DB
	gen vector.GenerationID
}

func newFusedFixture(t *testing.T) *fusedFixture {
	t.Helper()
	db := openPGTestDB(t)
	// The shared minimal test schema lacks the inline search_fts column
	// the fused query reads, so add it here. In production this column
	// lives on the messages table from the main store schema.
	_, err := db.ExecContext(t.Context(), `ALTER TABLE messages ADD COLUMN IF NOT EXISTS search_fts TSVECTOR, ADD COLUMN IF NOT EXISTS search_fts_fields TEXT[], ADD COLUMN IF NOT EXISTS indexing_version INTEGER`)
	require.NoError(t, err, "add search_fts")
	_, err = db.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS attachments (
        id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
        message_id BIGINT NOT NULL,
        filename TEXT
    )`)
	require.NoError(t, err, "create attachments")
	_, err = db.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS voice_transcripts (
        message_id BIGINT NOT NULL,
        attachment_id BIGINT NOT NULL,
        vault_uid TEXT NOT NULL,
        source_id TEXT NOT NULL,
        source_version_id TEXT NOT NULL,
        content_version_id TEXT NOT NULL,
        transcript_text TEXT NOT NULL
    )`)
	require.NoError(t, err, "create voice_transcripts")
	ctx := t.Context()
	b, err := Open(ctx, Options{DB: db, Dimension: 4})
	require.NoError(t, err, "Open")
	t.Cleanup(func() { _ = b.Close() })
	return &fusedFixture{b: b, ctx: ctx, db: db}
}

// seedMsg inserts a row in messages, optionally an attachment, and
// updates search_fts using the same 'simple' config the fused query
// uses on its side.
func (f *fusedFixture) seedMsg(t *testing.T, id int64, subject, body string, sourceID int64, sentAt time.Time, hasAttachment bool) {
	t.Helper()
	_, err := f.db.ExecContext(f.ctx,
		`INSERT INTO messages (id, source_id, subject, sent_at, has_attachments)
         VALUES ($1, $2, $3, $4, $5)`,
		id, sourceID, subject, sentAt, hasAttachment)
	require.NoErrorf(t, err, "insert msg %d", id)
	_, err = f.db.ExecContext(f.ctx,
		`UPDATE messages SET search_fts =
            setweight(to_tsvector('simple', COALESCE($2, '')), 'A') ||
            to_tsvector('simple', COALESCE($3, ''))
         WHERE id = $1`,
		id, subject, body)
	require.NoErrorf(t, err, "update search_fts %d", id)
	if hasAttachment {
		_, err := f.db.ExecContext(f.ctx,
			`INSERT INTO attachments (message_id, filename) VALUES ($1, 'doc.pdf')`,
			id)
		require.NoErrorf(t, err, "insert attachment %d", id)
	}
}

// embedAll creates a generation sized to the first vector and
// upserts every supplied chunk. The fixture-seeded message ids must
// exist before this is called.
func (f *fusedFixture) embedAll(t *testing.T, vecs map[int64][]float32) {
	t.Helper()
	gen, err := f.b.CreateGeneration(f.ctx, "m", 4, "")
	require.NoError(t, err, "CreateGeneration")
	f.gen = gen
	chunks := make([]vector.Chunk, 0, len(vecs))
	for id, v := range vecs {
		chunks = append(chunks, vector.Chunk{MessageID: id, Vector: v})
	}
	require.NoError(t, f.b.Upsert(f.ctx, gen, chunks), "Upsert")
	require.NoError(t, f.b.ActivateGeneration(f.ctx, gen, true), "Activate")
}

// embedChunks creates a generation sized to the first chunk's vector
// and upserts the supplied chunks verbatim, preserving each chunk's
// ChunkIndex. Unlike embedAll (one vector per message), this lets a
// single message carry several chunks so multi-chunk dedup can be
// exercised. The fixture-seeded message ids must exist beforehand.
func (f *fusedFixture) embedChunks(t *testing.T, chunks []vector.Chunk) {
	t.Helper()
	require.NotEmpty(t, chunks, "embedChunks: no chunks supplied")
	gen, err := f.b.CreateGeneration(f.ctx, "m", len(chunks[0].Vector), "")
	require.NoError(t, err, "CreateGeneration")
	f.gen = gen
	require.NoError(t, f.b.Upsert(f.ctx, gen, chunks), "Upsert")
	require.NoError(t, f.b.ActivateGeneration(f.ctx, gen, true), "Activate")
}

// seedThree wires up a 3-message corpus with distinct vectors and
// distinct keyword content so each test below can mix-and-match
// signal/filter combinations on the same data shape.
func seedThree(t *testing.T) *fusedFixture {
	t.Helper()
	f := newFusedFixture(t)
	base := time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC)
	f.seedMsg(t, 1, "alpha quantum project update", "discussing the quantum roadmap", 10, base, false)
	f.seedMsg(t, 2, "beta vector indexing notes", "notes about hybrid search and ranking", 20, base.AddDate(0, 0, 1), true)
	f.seedMsg(t, 3, "gamma project retrospective", "retro covering the quantum milestone", 10, base.AddDate(0, 0, 2), false)
	f.embedAll(t, map[int64][]float32{
		1: unitVec(4, 0),
		2: unitVec(4, 1),
		3: unitVec(4, 2),
	})
	return f
}

func TestFusedSearch_FTSOnly(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f := seedThree(t)
	hits, metadata, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms:   []string{"quantum"},
		Generation: f.gen,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
	})
	require.NoError(
		err, "FusedSearch")

	assert.False(metadata.PoolSaturated, "saturated should be false (pool size 2 < KPerSignal 10)")
	require.Len(hits, 2, "hits should be msgs 1 and 3 (mention 'quantum'); hits=%+v", hits)
	seen := map[int64]bool{}
	for i, h := range hits {
		seen[h.MessageID] = true
		assert.Truef(math.IsNaN(h.VectorScore), "hit[%d].VectorScore = %v, want NaN (FTS-only)", i, h.VectorScore)
		assert.Falsef(math.IsNaN(h.BM25Score), "hit[%d].BM25Score = NaN, want a number (FTS-only)", i)
		assert.Greaterf(h.RRFScore, 0.0, "hit[%d].RRFScore = %v, want > 0", i, h.RRFScore)
	}
	assert.True(seen[1] && seen[3], "expected msgs 1 and 3, got %v", seen)
	// Hits ordered by RRFScore descending.
	for i := 1; i < len(hits); i++ {
		assert.GreaterOrEqualf(hits[i-1].RRFScore, hits[i].RRFScore,
			"RRF not descending at %d: %v then %v", i, hits[i-1].RRFScore, hits[i].RRFScore)
	}
}

func TestFusedSearch_MessageTypeFilter(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f := newFusedFixture(t)
	base := time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC)
	f.seedMsg(t, 1, "lunch plan", "sms lunch details", 10, base, false)
	f.seedMsg(t, 2, "lunch receipt", "email lunch details", 10, base.Add(time.Hour), false)
	f.seedMsg(t, 3, "dinner plan", "sms dinner details", 10, base.Add(2*time.Hour), false)
	_, err := f.db.ExecContext(f.ctx, `UPDATE messages SET message_type = CASE id WHEN 2 THEN 'email' ELSE 'sms' END`)
	require.NoError(
		err, "seed message_type")

	f.embedAll(t, map[int64][]float32{
		1: unitVec(4, 0),
		2: unitVec(4, 1),
		3: unitVec(4, 2),
	})

	hits, metadata, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms:   []string{"lunch"},
		Generation: f.gen,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
		Filter:     vector.Filter{MessageTypes: []string{"sms"}},
	})
	require.NoError(
		err, "FusedSearch")

	assert.False(metadata.PoolSaturated, "saturated should be false")
	require.Len(hits, 1, "message_type filter should exclude email FTS hits; hits=%+v", hits)
	assert.Equal(int64(1), hits[0].MessageID)
}

func TestFusedSearch_ANNOnly(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f := seedThree(t)
	hits, metadata, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		QueryVec:   unitVec(4, 0),
		Generation: f.gen,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
	})
	require.NoError(
		err, "FusedSearch")

	assert.False(metadata.PoolSaturated, "saturated should be false")
	require.NotEmpty(hits, "expected hits, got none")
	assert.Equal(int64(1), hits[0].MessageID, "top hit should be 1 (query points along axis 0)")
	for i, h := range hits {
		assert.Truef(math.IsNaN(h.BM25Score), "hit[%d].BM25Score = %v, want NaN (ANN-only)", i, h.BM25Score)
		assert.Falsef(math.IsNaN(h.VectorScore), "hit[%d].VectorScore = NaN, want a number (ANN-only)", i)
	}
}

func TestFusedSearch_Hybrid(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f := seedThree(t)
	hits, metadata, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms:   []string{"quantum"},
		QueryVec:   unitVec(4, 1), // points at msg 2 (no 'quantum')
		Generation: f.gen,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
	})
	require.NoError(
		err, "FusedSearch")

	assert.False(metadata.PoolSaturated, "saturated should be false")
	require. // Expect: msg 2 via ANN; msgs 1 and 3 via FTS — union of 3.
			Len(hits, 3, "hits should be the union of 3; hits=%+v", hits)
	for i := 1; i < len(hits); i++ {
		assert.GreaterOrEqualf(hits[i-1].RRFScore, hits[i].RRFScore,
			"RRF not descending at %d: %v then %v", i, hits[i-1].RRFScore, hits[i].RRFScore)
	}
}

// TestFusedSearch_MultiChunk_OneHitPerMessage regression-guards the
// ANN pool's per-message dedup. The ann_pool CTE collapses chunks via
// GROUP BY message_id + MIN(distance) (fused.go ~line 114-123). Without
// that collapse a multi-chunk message yields one ann_pool row per chunk;
// the FULL OUTER JOIN ... USING (message_id) in the fused CTE then emits
// duplicate message_id rows and the per-chunk ranks distort RRF.
//
// Setup mirrors backend_test.go's TestBackend_Search_MultiChunk_OneHitPerMessage:
// msg 1 has TWO chunks (chunk_index 0 close to the query along axis 0,
// chunk_index 1 far along axis 2); msg 2 is a single-chunk competitor on
// axis 1. The query points along axis 0.
func TestFusedSearch_MultiChunk_OneHitPerMessage(t *testing.T) {
	f := newFusedFixture(t)
	base := time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC)
	// Both messages match the FTS query so the hybrid path joins ann/fts;
	// distinct subjects keep the corpus realistic.
	f.seedMsg(t, 1, "alpha report rollup", "the report covers everything", 10, base, false)
	f.seedMsg(t, 2, "beta report digest", "another report entirely", 20, base, false)
	f.embedChunks(t, []vector.Chunk{
		{MessageID: 1, ChunkIndex: 0, Vector: unitVec(4, 0)}, // CLOSE to query → distance 0
		{MessageID: 1, ChunkIndex: 1, Vector: unitVec(4, 2)}, // FAR from query  → distance 1
		{MessageID: 2, ChunkIndex: 0, Vector: unitVec(4, 1)}, // single-chunk competitor
	})

	// ANN-only: isolates the ann_pool dedup from any FTS contribution.
	t.Run("ann_only", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		hits, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
			QueryVec:   unitVec(4, 0),
			Generation: f.gen,
			KPerSignal: 10,
			Limit:      10,
			RRFK:       60,
		})
		require.NoError(
			err, "FusedSearch")

		require. // Exactly two rows — one per message, no duplicate for msg 1's
			// second chunk.
			Len(hits, 2, "want one row per message; hits=%+v", hits)
		counts := map[int64]int{}
		for _, h := range hits {
			counts[h.MessageID]++
		}
		assert.Equal(1, counts[1], "msg 1 must appear exactly once (its two chunks collapse)")
		assert.Equal(1, counts[2], "msg 2 must appear exactly once")
		assert. // The close chunk (distance 0) wins the MIN, so msg 1's
			// VectorScore (= 1 - distance) is ~1.0 and it ranks first.
			Equal(int64(1), hits[0].MessageID, "msg 1 wins on its close chunk")
		var msg1 vector.FusedHit
		for _, h := range hits {
			if h.MessageID == 1 {
				msg1 = h
			}
		}
		assert.InDelta(1.0, msg1.VectorScore, 1e-6,
			"msg 1 effective VectorScore must reflect MIN distance (close chunk), got %v", msg1.VectorScore)
	})

	// Hybrid: the far chunk must not earn msg 1 a second ann_ranked row
	// that would give it extra RRF weight and crowd out the competitor.
	t.Run("hybrid", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		hits, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
			FTSTerms:   []string{"report"},
			QueryVec:   unitVec(4, 0),
			Generation: f.gen,
			KPerSignal: 10,
			Limit:      10,
			RRFK:       60,
		})
		require.NoError(
			err, "FusedSearch")

		require.Len(hits, 2, "want exactly msgs 1 and 2, each once; hits=%+v", hits)
		counts := map[int64]int{}
		for _, h := range hits {
			counts[h.MessageID]++
		}
		assert.Equal(1, counts[1], "msg 1 must appear exactly once in hybrid mode")
		assert.Equal(1, counts[2], "competitor msg 2 must not be crowded out")
		// RRF descending invariant holds.
		for i := 1; i < len(hits); i++ {
			assert.GreaterOrEqualf(hits[i-1].RRFScore, hits[i].RRFScore,
				"RRF not descending at %d: %v then %v", i, hits[i-1].RRFScore, hits[i].RRFScore)
		}
	})
}

func TestFusedSearch_Saturated(t *testing.T) {
	f := seedThree(t)
	hits, metadata, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms:   []string{"quantum"},
		Generation: f.gen,
		KPerSignal: 1, // smaller than the 2-row FTS pool → saturates
		Limit:      10,
		RRFK:       60,
	})
	require.NoError(t, err, "FusedSearch")
	assert.True(t, metadata.PoolSaturated, "saturated should be true (KPerSignal=1, pool=2)")
	assert.Len(t, hits, 1, "hits should be trimmed to KPerSignal")
}

func TestFusedSearchLatePhrase(t *testing.T) {
	f := seedThree(t)
	body := strings.Repeat("annual report ", 300) + "annual plan"
	f.seedMsg(t, 7, "", body, 10, time.Now(), false)
	require.NoError(t, (&store.PostgreSQLDialect{}).FTSUpsert(f.db, store.FTSDoc{MessageID: 7, Body: body}))

	hits, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{FTSTerms: []string{"annual plan"}, Generation: f.gen, KPerSignal: 1, Limit: 1, RRFK: 60})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, int64(7), hits[0].MessageID)
}

func TestFusedSearchFiltersPhrasesBeforePoolLimit(t *testing.T) {
	f := seedThree(t)
	base := time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC)
	// Rows 7-9 fill the pool unless the phrase check runs first; only row 10 matches.
	for id, tail := range map[int64]string{7: "middle example alice", 8: "middle example alice", 9: "middle example alice", 10: "alice example"} {
		body := tail
		subject := ""
		if id != 10 {
			subject = strings.Repeat("alice middle example ", 8)
		}
		f.seedMsg(t, id, subject, body, 10, base, false)
		require.NoError(t, (&store.PostgreSQLDialect{}).FTSUpsert(f.db, store.FTSDoc{MessageID: id, Subject: subject, Body: body}))
	}
	var higherRank bool
	require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT min(rank) FILTER (WHERE id BETWEEN 7 AND 9) > max(rank) FILTER (WHERE id = 10) FROM (SELECT id, ts_rank_cd(ARRAY[0.1, 0.1, 0.4, 1.0]::real[], search_fts, to_tsquery('simple', 'alice & example:*'), 32) AS rank FROM messages WHERE id BETWEEN 7 AND 10) ranked`).Scan(&higherRank))
	require.True(t, higherRank, "nonmatching candidates must outrank the true phrase")
	hits, metadata, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{FTSTerms: []string{"alice@example"}, Generation: f.gen, KPerSignal: 1, Limit: 1, RRFK: 60})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, int64(10), hits[0].MessageID)
	assert.False(t, metadata.CandidatePoolOmitted)
}

func TestFusedSearch_FilterBySource(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f := seedThree(t)
	hits, metadata, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms:   []string{"quantum"},
		Generation: f.gen,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
		Filter:     vector.Filter{SourceIDs: []int64{20}},
	})
	require.NoError(
		err, "FusedSearch")

	assert. // SourceIDs={20} only allows msg 2 through, which doesn't match 'quantum'.
		Empty(hits, "want empty (source 20 has no quantum match)")
	assert. // Empty result drives the saturation fallback: with an empty pool
		// (0 ≤ KPerSignal=10) there is no overflow, so saturated must be false.
		False(metadata.PoolSaturated, "empty filtered pool cannot saturate")

	hits, metadata, err = f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms:   []string{"quantum"},
		Generation: f.gen,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
		Filter:     vector.Filter{SourceIDs: []int64{10}},
	})
	require.NoError(
		err, "FusedSearch (source 10)")

	assert.Len(hits, 2, "want msgs 1+3 in source 10 that match quantum")
	assert.False(metadata.PoolSaturated, "pool size 2 < KPerSignal 10 must not saturate")
}

func TestFusedSearch_FilterByDateRange(t *testing.T) {
	f := seedThree(t)
	after := time.Date(2025, 1, 16, 0, 0, 0, 0, time.UTC) // exclude msg 1
	hits, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms:   []string{"quantum"},
		Generation: f.gen,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
		Filter:     vector.Filter{After: &after},
	})
	require.NoError(t, err, "FusedSearch")
	// After 2025-01-16: msg 2 (2025-01-16) and msg 3 (2025-01-17) survive
	// the filter, but only msg 3 mentions 'quantum'.
	require.Len(t, hits, 1, "want exactly msg 3")
	assert.Equal(t, int64(3), hits[0].MessageID, "want exactly msg 3")
}

func TestFusedSearch_FilterByLabel(t *testing.T) {
	require := require.New(t)

	f := seedThree(t)
	// Tag msg 3 with label_id 42 only.
	_, err := f.db.ExecContext(f.ctx,
		`INSERT INTO message_labels (message_id, label_id) VALUES (3, 42)`)
	require.NoError(
		err, "insert label")

	hits, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms:   []string{"quantum"},
		Generation: f.gen,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
		Filter:     vector.Filter{LabelGroups: [][]int64{{42}}},
	})
	require.NoError(
		err, "FusedSearch")

	require.Len(hits, 1, "want exactly msg 3 (labeled 42)")
	assert.Equal(t, int64(3), hits[0].MessageID, "want exactly msg 3 (labeled 42)")
}

func TestFusedSearch_FilterBySender(t *testing.T) {
	require := require.New(t)

	f := seedThree(t)
	// Add a 'from' recipient row for msg 1 only, participant_id=99.
	_, err := f.db.ExecContext(f.ctx,
		`INSERT INTO message_recipients (message_id, recipient_type, participant_id)
         VALUES (1, 'from', 99)`)
	require.NoError(
		err, "insert from-recipient")

	hits, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms:   []string{"quantum"},
		Generation: f.gen,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
		Filter:     vector.Filter{SenderGroups: [][]int64{{99}}},
	})
	require.NoError(
		err, "FusedSearch")

	require.Len(hits, 1, "want exactly msg 1 (only from=99)")
	assert.Equal(t, int64(1), hits[0].MessageID, "want exactly msg 1 (only from=99)")
}

// TestFusedSearch_FilterBySender_NoMatch verifies the negative parity: a
// SenderGroups filter whose participant_id is NOT linked as a from-recipient
// on any message correctly returns zero hits. This guards against the filter
// accidentally degrading to an unfiltered search when the participant is absent.
func TestFusedSearch_FilterBySender_NoMatch(t *testing.T) {
	f := seedThree(t)
	// participant_id=777 is not a from-recipient on any of the three seeded
	// messages — the filter should exclude every candidate.
	hits, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms:   []string{"quantum"},
		Generation: f.gen,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
		Filter:     vector.Filter{SenderGroups: [][]int64{{777}}},
	})
	require.NoError(t, err, "FusedSearch")
	assert.Empty(t, hits, "expected zero hits: participant 777 is not a from-recipient")
}

func TestFusedSearch_HasAttachment(t *testing.T) {
	f := seedThree(t)
	yes := true
	hits, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		QueryVec:   unitVec(4, 1),
		Generation: f.gen,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
		Filter:     vector.Filter{HasAttachment: &yes},
	})
	require.NoError(t, err, "FusedSearch")
	// Only msg 2 has an attachment.
	require.Len(t, hits, 1, "want exactly msg 2")
	assert.Equal(t, int64(2), hits[0].MessageID, "want exactly msg 2")
}

func TestFusedSearch_RejectsEmptyRequest(t *testing.T) {
	f := seedThree(t)
	_, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		Generation: f.gen,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
	})
	assert.Error(t, err, "expected error for empty fts/vec")
}

func TestFusedSearch_UnknownGeneration(t *testing.T) {
	f := newFusedFixture(t)
	_, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms:   []string{"anything"},
		Generation: 999,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
	})
	assert.Error(t, err, "expected error for unknown generation")
}

func TestFusedSearch_DimensionMismatch(t *testing.T) {
	f := seedThree(t)
	_, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		QueryVec:   []float32{1, 2, 3}, // 3-dim, gen is 4-dim
		Generation: f.gen,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
	})
	assert.Error(t, err, "expected dimension-mismatch error")
}

// TestFusedSearch_SubjectBoost asserts that an entry with a matching
// subject substring is re-ranked above one that would otherwise win
// on RRF alone. Msg 2 (vector match) has the boosted subject token
// "vector"; msgs 1 and 3 win on FTS but don't contain "vector".
func TestFusedSearch_SubjectBoost(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f := seedThree(t)
	hits, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms:     []string{"quantum"},
		QueryVec:     unitVec(4, 1),
		Generation:   f.gen,
		KPerSignal:   10,
		Limit:        10,
		RRFK:         60,
		SubjectBoost: 50.0,
		SubjectTerms: []string{"vector"},
	})
	require.NoError(
		err, "FusedSearch")

	require.NotEmpty(hits, "expected hits")
	assert.Equal(int64(2), hits[0].MessageID, "top hit should be msg 2 (subject boosted)")
	assert.True(hits[0].SubjectBoosted, "hit[0].SubjectBoosted should be true")
}

// TestFusedSearch_SkipsDeletedMessages confirms the live-message
// predicate is applied — a soft-deleted message must not appear in
// either signal's pool.
func TestFusedSearch_SkipsDeletedMessages(t *testing.T) {
	f := seedThree(t)
	_, err := f.db.ExecContext(f.ctx,
		`UPDATE messages SET deleted_from_source_at = NOW() WHERE id = 1`)
	require.NoError(t, err, "soft-delete")
	hits, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms:   []string{"quantum"},
		QueryVec:   unitVec(4, 0),
		Generation: f.gen,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
	})
	require.NoError(t, err, "FusedSearch")
	for _, h := range hits {
		assert.NotEqualf(t, int64(1), h.MessageID, "hits include soft-deleted msg 1: %+v", h)
	}
}

func TestFusedSearch_CandidatePoolOmission(t *testing.T) {
	f := newFusedFixture(t)
	for id, rank := range map[int64]int{1: 1, 2: 2, 3: 3, 4: 5, 5: 4} {
		f.seedMsg(t, id, "", strings.Repeat("invoice ", 6-rank)+strings.Repeat("filler ", rank), 1, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), false)
	}
	f.embedAll(t, map[int64][]float32{1: {1, 0.3, 0, 0}, 2: {1, 0.5, 0, 0}, 3: {1, 0.1, 0, 0}, 4: {1, 0.2, 0, 0}, 5: {1, 0.4, 0, 0}})
	b, ctx, gen := f.b, f.ctx, f.gen

	for _, tc := range []struct {
		name       string
		ids        []int64
		deleted    bool
		unembedded bool
		term       string
		limit      int
		omitted    bool
		wantIDs    []int64
		wantScores []float64
	}{
		{"recovered_probes_later_omission", []int64{1, 2, 3, 4, 5}, false, false, "invoice", 10, true, []int64{1, 3, 2, 4}, []float64{1.0 / 61, 1.0 / 61, 1.0 / 62, 1.0 / 62}},
		{"complete_union", []int64{1, 2, 3, 4}, false, false, "invoice", 10, false, []int64{1, 3, 2, 4}, []float64{1.0 / 61, 1.0 / 61, 1.0 / 62, 1.0 / 62}},
		{"deleted_omission", []int64{1, 2, 3, 4, 5}, true, false, "invoice", 10, false, []int64{1, 3, 2, 4}, []float64{1.0 / 61, 1.0 / 61, 1.0 / 62, 1.0 / 62}},
		{"page_inside_union", []int64{1, 2, 3, 4, 5}, false, false, "invoice", 1, false, []int64{1}, []float64{1.0 / 61}},
		{"empty_lexical_leg", []int64{1, 2, 3, 4, 5}, false, false, "missing", 10, true, []int64{3, 4}, []float64{1.0 / 61, 1.0 / 62}},
		{"unembedded_lexical_omission", nil, false, true, "invoice", 10, true, []int64{1, 3, 2, 4}, []float64{1.0 / 61, 1.0 / 61, 1.0 / 62, 1.0 / 62}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			_, err := f.db.ExecContext(t.Context(), `UPDATE messages SET deleted_at = CASE WHEN $1::boolean THEN CURRENT_TIMESTAMP END WHERE id=5`, tc.deleted)
			require.NoError(err)
			if tc.unembedded {
				require.NoError(b.Delete(ctx, gen, []int64{5}))
			}
			req := vector.FusedRequest{Generation: gen, FTSTerms: []string{tc.term}, QueryVec: []float32{1, 0, 0, 0}, KPerSignal: 2, Limit: tc.limit, RRFK: 60, Filter: vector.Filter{MessageIDs: tc.ids}}
			hits, meta, err := b.FusedSearch(ctx, req)
			require.NoError(err)
			assert.Equal(tc.omitted, meta.CandidatePoolOmitted)
			gotIDs := make([]int64, len(hits))
			for i, hit := range hits {
				gotIDs[i] = hit.MessageID
			}
			require.Equal(tc.wantIDs, gotIDs)
			for i, hit := range hits {
				assert.InDelta(tc.wantScores[i], hit.RRFScore, 1e-12)
				switch hit.MessageID {
				case 1, 2:
					assert.True(math.IsNaN(hit.VectorScore))
					assert.False(math.IsNaN(hit.BM25Score))
				case 3:
					assert.True(math.IsNaN(hit.BM25Score))
					assert.InDelta(0.99503719, hit.VectorScore, 1e-6)
				case 4:
					assert.True(math.IsNaN(hit.BM25Score))
					assert.InDelta(0.98058068, hit.VectorScore, 1e-6)
				}
			}
		})
	}
}

func TestHybridRareTermWinsBeforePoolLimit(t *testing.T) {
	f := newFusedFixture(t)
	for i := int64(1); i <= 3; i++ {
		f.seedMsg(t, i, "there there there", "there there", 1, time.Now(), false)
	}
	f.seedMsg(t, 4, "note", "zebra", 1, time.Now(), false)
	f.embedAll(t, map[int64][]float32{4: {1, 0, 0, 0}})
	hits, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{Generation: f.gen, FTSTerms: []string{"there", "zebra"}, KPerSignal: 1, Limit: 1, RRFK: 60})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, int64(4), hits[0].MessageID)
}

func TestFusedSearchLongPaste(t *testing.T) {
	f := seedThree(t)
	var terms []string
	for i := range 1699 {
		terms = append(terms, fmt.Sprintf("word%d", i))
	}
	terms = append(terms, "quantum")
	hits, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{FTSTerms: terms, Generation: f.gen, KPerSignal: 10, Limit: 10, RRFK: 60})
	require.NoError(t, err)
	require.Len(t, hits, 2)
}

func TestFusedSearchMixedTerms(t *testing.T) {
	f := seedThree(t)
	hits, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{FTSTerms: []string{"quantum roadmap", "vector"}, Generation: f.gen, KPerSignal: 10, Limit: 10, RRFK: 60})
	require.NoError(t, err)
	require.Len(t, hits, 2)
}
