//go:build fts5 && sqlite_vec

package sqlitevec

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
)

// TestSearchExactScopedChatBeyondVec0KNNLimit reproduces the selective-source
// failure where an archived chat source sits outside the global top vectors
// across the full archive. It lowers the 4,096-vector fetch limit to 8 to
// stay small. With v.embedding_id IN (...) pushed down into vec0, scoped exact
// search and stored-vector lookup succeed at limits 1 and 5 both with and
// without an accelerator and during concurrent indexing.
func TestSearchExactScopedChatBeyondVec0KNNLimit(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite vector regression requires SQLite")
	const (
		totalMessages = 512
		chatMessages  = 6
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
	_, err = st.DB().ExecContext(ctx, fmt.Sprintf(`WITH RECURSIVE ids(id) AS (
		SELECT 1 UNION ALL SELECT id + 1 FROM ids WHERE id < %d
	) INSERT INTO messages (id, source_id, source_message_id, conversation_id, subject, message_type)
		SELECT id, CASE WHEN id <= %d THEN 2 ELSE 1 END, 'msg-' || id,
		       CASE WHEN id <= %d THEN 2 ELSE 1 END, 'Subject ' || id,
		       CASE WHEN id <= %d THEN 'chat' ELSE 'email' END
		FROM ids`, totalMessages, chatMessages, chatMessages, chatMessages))
	require.NoError(t, err)

	backend, err := openFixtureBackend(ctx, Options{
		Path:      filepath.Join(root, "vectors.db"),
		MainPath:  mainPath,
		MainDB:    st.DB(),
		Dimension: dimension,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backend.Close()) })
	backend.maxVec0KNN = 8

	gen, err := backend.CreateGeneration(ctx, "test-model", dimension, "test-model:8")
	require.NoError(t, err)

	makeVec := func(id int64) []float32 {
		v := make([]float32, dimension)
		if id <= chatMessages {
			// Place chat vectors near axis 1, orthogonal to axis 0.
			v[1] = 1
			v[2] = float32(id) / float32(chatMessages)
		} else {
			// Place all email vectors near axis 0 so they fill the global top
			// vectors for an axis-0 query.
			v[0] = 1
			v[2] = float32(id-chatMessages) / float32(totalMessages-chatMessages)
		}
		var norm float64
		for _, x := range v {
			norm += float64(x) * float64(x)
		}
		scale := float32(1 / math.Sqrt(norm))
		for i := range v {
			v[i] *= scale
		}
		return v
	}

	for start := int64(1); start <= totalMessages; start += 1000 {
		end := min(start+999, int64(totalMessages))
		chunks := make([]vector.Chunk, 0, end-start+1)
		for id := start; id <= end; id++ {
			chunks = append(chunks, vector.Chunk{MessageID: id, Vector: makeVec(id)})
		}
		require.NoError(t, backend.Upsert(ctx, gen, chunks))
	}
	require.NoError(t, backend.ActivateGeneration(ctx, gen, true))

	queryAxis0 := unitVec(dimension, 0)
	chatFilter := vector.Filter{SourceIDs: []int64{2}}

	assertSearch := func(t *testing.T, wantUnscopedAccel, wantScopedAccel string) {
		t.Helper()
		for _, limit := range []int{1, 5} {
			hits, meta, err := backend.SearchWithMetadata(ctx, gen, queryAxis0, limit, vector.Filter{})
			require.NoError(t, err, "unscoped limit=%d", limit)
			require.Len(t, hits, limit)
			assert.Equal(t, wantUnscopedAccel, meta.Accelerator)

			hits, meta, err = backend.SearchWithMetadata(ctx, gen, queryAxis0, limit, chatFilter)
			require.NoError(t, err, "scoped limit=%d", limit)
			require.Len(t, hits, limit)
			assert.Equal(t, wantScopedAccel, meta.Accelerator)
			for _, hit := range hits {
				assert.LessOrEqual(t, hit.MessageID, int64(chatMessages), "scoped hit must belong to chat source")
			}

			seed, err := backend.LoadVector(ctx, 1)
			require.NoError(t, err)
			similarHits, meta, err := backend.SearchWithMetadata(ctx, gen, seed, limit+1, chatFilter)
			require.NoError(t, err, "stored-vector scoped limit=%d", limit)
			require.Len(t, similarHits, limit+1)
			assert.Equal(t, wantScopedAccel, meta.Accelerator)
		}
	}

	t.Run("exact without accelerator", func(t *testing.T) {
		assertSearch(t, "exact", "exact")
	})

	// Build and publish a real trained Vec1 accelerator.
	plan, err := backend.PrepareAccelerator(ctx, gen, OptimizeOptions{Threads: 1})
	require.NoError(t, err)
	require.True(t, plan.Applicable)
	require.NoError(t, RunAcceleratorWorker(ctx, backend.path, gen, 1))
	_, err = backend.PublishAccelerator(ctx, gen)
	require.NoError(t, err)

	t.Run("accelerated exact-filter below threshold", func(t *testing.T) {
		assertSearch(t, acceleratorKind, "exact-filter")
	})

	t.Run("accelerated ANN above exact-filter threshold", func(t *testing.T) {
		prevThreshold := backend.exactFilterVectorThreshold
		backend.exactFilterVectorThreshold = 1
		t.Cleanup(func() { backend.exactFilterVectorThreshold = prevThreshold })
		queryAxis1 := unitVec(dimension, 1)
		for _, limit := range []int{1, 5} {
			hits, meta, err := backend.SearchWithMetadata(ctx, gen, queryAxis0, limit, vector.Filter{})
			require.NoError(t, err, "unscoped limit=%d", limit)
			require.Len(t, hits, limit)
			assert.Equal(t, acceleratorKind, meta.Accelerator)

			hits, meta, err = backend.SearchWithMetadata(ctx, gen, queryAxis1, limit, chatFilter)
			require.NoError(t, err, "scoped chat query limit=%d", limit)
			require.Len(t, hits, limit)
			assert.Equal(t, acceleratorKind, meta.Accelerator)
			for _, hit := range hits {
				assert.LessOrEqual(t, hit.MessageID, int64(chatMessages))
			}

			// Stored-vector lookup from the chat source scoped to the chat source.
			seed, err := backend.LoadVector(ctx, 1)
			require.NoError(t, err)
			similarHits, meta, err := backend.SearchWithMetadata(ctx, gen, seed, limit+1, chatFilter)
			require.NoError(t, err, "stored-vector scoped limit=%d", limit)
			require.Len(t, similarHits, limit+1)
			assert.Equal(t, acceleratorKind, meta.Accelerator)
		}
	})

	t.Run("concurrent indexing during search and seed lookup", func(t *testing.T) {
		// Insert extra messages in main.db for the concurrent embed writer.
		const extra = 64
		for i := 1; i <= extra; i++ {
			id := int64(totalMessages + i)
			_, err := st.DB().ExecContext(ctx,
				`INSERT INTO messages (id, source_id, source_message_id, conversation_id, subject, message_type)
				 VALUES (?, 2, ?, 2, 'Live chat', 'chat')`, id, fmt.Sprintf("live-%d", id))
			require.NoError(t, err)
		}

		writerDone := make(chan error, 1)
		go func() {
			for i := 1; i <= extra; i += 8 {
				batch := make([]vector.Chunk, 0, 8)
				for j := i; j < i+8 && j <= extra; j++ {
					id := int64(totalMessages + j)
					batch = append(batch, vector.Chunk{MessageID: id, Vector: unitVec(dimension, 1)})
				}
				if err := backend.Upsert(ctx, gen, batch); err != nil {
					writerDone <- err
					return
				}
			}
			writerDone <- nil
		}()

		var wg sync.WaitGroup
		readErrs := make(chan error, 20)
		for range 4 {
			wg.Go(func() {
				for range 5 {
					if _, err := backend.LoadVector(ctx, 1); err != nil {
						readErrs <- err
						return
					}
					if _, _, err := backend.SearchWithMetadata(ctx, gen, queryAxis0, 5, chatFilter); err != nil {
						readErrs <- err
						return
					}
					if _, _, err := backend.SearchWithMetadata(ctx, gen, queryAxis0, 5, vector.Filter{}); err != nil {
						readErrs <- err
						return
					}
				}
			})
		}
		wg.Wait()
		close(readErrs)
		require.NoError(t, <-writerDone)
		for err := range readErrs {
			require.NoError(t, err)
		}
	})
}

func TestSearchWithMetadataPreservesDeadlineError(t *testing.T) {
	backend, generationID, _ := openAcceleratedSearchBackend(t, 4, 4, Options{})
	require.NoError(t, backend.Upsert(t.Context(), generationID, []vector.Chunk{
		{MessageID: 1, Vector: unitVec(4, 0)},
		{MessageID: 2, Vector: unitVec(4, 1)},
	}))

	expiredCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()

	_, meta, err := backend.SearchWithMetadata(expiredCtx, generationID, unitVec(4, 0), 2, vector.Filter{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Empty(t, meta.Accelerator, "deadline before accelerator check returns without falling back")

	installReadyFlatAccelerator(t, backend, generationID, 4)
	_, _, err = backend.SearchWithMetadata(expiredCtx, generationID, unitVec(4, 0), 2, vector.Filter{SourceIDs: []int64{1}})
	require.ErrorIs(t, err, context.DeadlineExceeded)

	_, err = backend.LoadVector(expiredCtx, 1)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// TestLoadVectorSnapshotConsistentDuringConcurrentUpsert verifies that
// LoadVector keeps the generation, embeddings metadata, and vec0 lookups in
// one read snapshot so replacing a message's vector concurrently never raises
// a spurious "no embedding" error.
func TestLoadVectorSnapshotConsistentDuringConcurrentUpsert(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite vector regression requires SQLite")
	ctx := t.Context()
	root := t.TempDir()
	mainPath := filepath.Join(root, "main.db")
	st, err := store.OpenForTest(ctx, mainPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	require.NoError(t, st.InitSchema())

	_, err = st.DB().ExecContext(ctx,
		`INSERT INTO sources (id, source_type, identifier) VALUES (1, 'chat', 'chat-1')`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx,
		`INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title) VALUES (1, 1, 'conv-1', 'chat', 'Chat')`)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx,
		`INSERT INTO messages (id, source_id, source_message_id, conversation_id, subject, message_type)
		 VALUES (1, 1, 'msg-1', 1, 'Seed', 'chat')`)
	require.NoError(t, err)

	backend, err := openFixtureBackend(ctx, Options{
		Path:      filepath.Join(root, "vectors.db"),
		MainDB:    st.DB(),
		MainPath:  mainPath,
		Dimension: 4,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backend.Close()) })

	gen, err := backend.CreateGeneration(ctx, "test-model", 4, "test-model:4")
	require.NoError(t, err)
	require.NoError(t, backend.ActivateGeneration(ctx, gen, true))

	vecA := unitVec(4, 0)
	vecB := unitVec(4, 1)
	require.NoError(t, backend.Upsert(ctx, gen, []vector.Chunk{{MessageID: 1, Vector: vecA}}))

	stopReaders := make(chan struct{})
	errCh := make(chan error, 8)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				got, loadErr := backend.LoadVector(ctx, 1)
				if loadErr != nil {
					errCh <- loadErr
					return
				}
				matchesA := math.Abs(float64(got[0]-1)) < 1e-5 && math.Abs(float64(got[1])) < 1e-5
				matchesB := math.Abs(float64(got[0])) < 1e-5 && math.Abs(float64(got[1]-1)) < 1e-5
				if !matchesA && !matchesB {
					errCh <- fmt.Errorf("unexpected torn vector: %v", got)
					return
				}
			}
		})
	}

	for i := range 60 {
		v := vecA
		if i%2 == 1 {
			v = vecB
		}
		require.NoError(t, backend.Upsert(ctx, gen, []vector.Chunk{{MessageID: 1, Vector: v}}))
	}
	close(stopReaders)
	wg.Wait()
	close(errCh)
	for loadErr := range errCh {
		require.NoError(t, loadErr)
	}
}

// TestFusedSearchExactFallsBackPastVec0KNNLimit verifies that filtered exact
// fused search falls back to direct L2 scoring whenever vec0's KNN chunk limit
// leaves the requested ANN message pool incomplete, preserving exact ranking,
// scores, pagination fill, saturation, and candidate-omission reporting.
func TestFusedSearchExactFallsBackPastVec0KNNLimit(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite vector regression requires SQLite")
	ctx := t.Context()
	root := t.TempDir()
	mainPath := filepath.Join(root, "main.db")
	st, err := store.OpenForTest(ctx, mainPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	require.NoError(t, st.InitSchema())

	_, err = st.DB().ExecContext(ctx, `
		INSERT INTO sources (id, source_type, identifier) VALUES
			(1, 'gmail', 'owner@example.com'),
			(2, 'chat', 'chat-archive');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title) VALUES
			(1, 1, 'email-conv', 'email', 'Mail'),
			(2, 2, 'chat-conv', 'chat', 'Chat');
	`)
	require.NoError(t, err)

	const (
		chatMessages  = 12
		emailMessages = 8
		chunksPerMsg  = 4
		dimension     = 4
	)
	for i := 1; i <= chatMessages+emailMessages; i++ {
		sourceID := int64(2)
		convID := int64(2)
		msgType := "chat"
		if i > chatMessages {
			sourceID = 1
			convID = 1
			msgType = "email"
		}
		subject := fmt.Sprintf("general update %d", i)
		body := "regular status note"
		if i%2 == 0 {
			subject = fmt.Sprintf("quarterly budget review %d", i)
			body = "budget forecast and quarterly milestones"
		}
		_, err := st.DB().ExecContext(ctx,
			`INSERT INTO messages (id, source_id, source_message_id, conversation_id, subject, snippet, message_type)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			int64(i), sourceID, fmt.Sprintf("m-%d", i), convID, subject, body, msgType)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(ctx,
			`INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`,
			int64(i), subject, body)
		require.NoError(t, err)
	}

	backend, err := openFixtureBackend(ctx, Options{
		Path:            filepath.Join(root, "vectors.db"),
		MainDB:          st.DB(),
		MainPath:        mainPath,
		Dimension:       dimension,
		AcceleratorMode: "exact",
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backend.Close()) })

	gen, err := backend.CreateGeneration(ctx, "test-model", dimension, "test-model:4")
	require.NoError(t, err)
	require.NoError(t, backend.ActivateGeneration(ctx, gen, true))

	var chunks []vector.Chunk
	for i := 1; i <= chatMessages+emailMessages; i++ {
		// Give each message a distinct angle relative to query [1,0,0,0] across
		// its 4 chunks so chunk collapse forces widening past the lowered cap.
		baseAngle := float64(i) * 0.08
		for c := range chunksPerMsg {
			angle := baseAngle + float64(c)*0.005
			chunks = append(chunks, vector.Chunk{
				MessageID:  int64(i),
				ChunkIndex: c,
				Vector:     []float32{float32(math.Cos(angle)), float32(math.Sin(angle)), 0, 0},
			})
		}
	}
	require.NoError(t, backend.Upsert(ctx, gen, chunks))

	queryVec := unitVec(dimension, 0)
	chatFilter := vector.Filter{SourceIDs: []int64{2}}

	cases := []struct {
		name            string
		kPerSignal      int
		limit           int
		wantLen         int
		wantSaturated   bool
		wantPoolOmitted bool
	}{
		{
			name:            "multi-chunk collapse past knn cap preserves ranking, saturation, and omission",
			kPerSignal:      6,
			limit:           12,
			wantLen:         9,
			wantSaturated:   true,
			wantPoolOmitted: true,
		},
		{
			name:            "kPlus1 exceeding knn cap directly preserves ranking, fill, and omission",
			kPerSignal:      10,
			limit:           15,
			wantLen:         11,
			wantSaturated:   true,
			wantPoolOmitted: true,
		},
		{
			name:            "full filtered pool past knn cap fills page without false saturation",
			kPerSignal:      20,
			limit:           20,
			wantLen:         chatMessages,
			wantSaturated:   false,
			wantPoolOmitted: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := vector.FusedRequest{
				Generation: gen,
				FTSTerms:   []string{"budget"},
				QueryVec:   queryVec,
				Filter:     chatFilter,
				KPerSignal: tc.kPerSignal,
				Limit:      tc.limit,
				RRFK:       60,
			}

			backend.maxVec0KNN = 0
			wantHits, wantMeta, err := backend.FusedSearch(ctx, req)
			require.NoError(t, err)

			backend.maxVec0KNN = 8
			t.Cleanup(func() { backend.maxVec0KNN = 0 })
			gotHits, gotMeta, err := backend.FusedSearch(ctx, req)
			require.NoError(t, err)

			require.Len(t, gotHits, tc.wantLen)
			require.Len(t, gotHits, len(wantHits))
			assert.Equal(t, tc.wantSaturated, gotMeta.PoolSaturated)
			assert.Equal(t, wantMeta.PoolSaturated, gotMeta.PoolSaturated)
			assert.Equal(t, tc.wantPoolOmitted, gotMeta.CandidatePoolOmitted)
			assert.Equal(t, wantMeta.CandidatePoolOmitted, gotMeta.CandidatePoolOmitted)

			for i := range wantHits {
				assert.Equal(t, wantHits[i].MessageID, gotHits[i].MessageID, "hit %d message_id", i)
				assert.InDelta(t, wantHits[i].RRFScore, gotHits[i].RRFScore, 1e-6, "hit %d rrf_score", i)
				assert.Equal(t, math.IsNaN(wantHits[i].BM25Score), math.IsNaN(gotHits[i].BM25Score), "hit %d bm25 nan", i)
				if !math.IsNaN(wantHits[i].BM25Score) {
					assert.InDelta(t, wantHits[i].BM25Score, gotHits[i].BM25Score, 1e-6, "hit %d bm25_score", i)
				}
				assert.Equal(t, math.IsNaN(wantHits[i].VectorScore), math.IsNaN(gotHits[i].VectorScore), "hit %d vector nan", i)
				if !math.IsNaN(wantHits[i].VectorScore) {
					assert.InDelta(t, wantHits[i].VectorScore, gotHits[i].VectorScore, 1e-5, "hit %d vector_score", i)
				}
			}
		})
	}
}

// TestSearchExactFallsBackPastVec0KNNLimit exercises searchExactFilteredDirect
// and searchExactUnfilteredDirect by comparing exact search with maxVec0KNN=8
// against uncapped vec0 across multi-chunk collapse, k > knnLimit, and dense
// soft-deletes in the top ranks.
func TestSearchExactFallsBackPastVec0KNNLimit(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite vector regression requires SQLite")
	ctx := t.Context()
	root := t.TempDir()
	mainPath := filepath.Join(root, "main.db")
	st, err := store.OpenForTest(ctx, mainPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	require.NoError(t, st.InitSchema())

	_, err = st.DB().ExecContext(ctx, `
		INSERT INTO sources (id, source_type, identifier) VALUES
			(1, 'gmail', 'owner@example.com'),
			(2, 'chat', 'chat-archive');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title) VALUES
			(1, 1, 'email-conv', 'email', 'Mail'),
			(2, 2, 'chat-conv', 'chat', 'Chat');
	`)
	require.NoError(t, err)

	const (
		chatMessages  = 12
		emailMessages = 8
		chunksPerMsg  = 4
		dimension     = 4
	)
	for i := 1; i <= chatMessages+emailMessages; i++ {
		sourceID := int64(2)
		convID := int64(2)
		msgType := "chat"
		if i > chatMessages {
			sourceID = 1
			convID = 1
			msgType = "email"
		}
		_, err := st.DB().ExecContext(ctx,
			`INSERT INTO messages (id, source_id, source_message_id, conversation_id, subject, message_type)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			int64(i), sourceID, fmt.Sprintf("m-%d", i), convID, fmt.Sprintf("Msg %d", i), msgType)
		require.NoError(t, err)
	}

	backend, err := openFixtureBackend(ctx, Options{
		Path:            filepath.Join(root, "vectors.db"),
		MainDB:          st.DB(),
		MainPath:        mainPath,
		Dimension:       dimension,
		AcceleratorMode: "exact",
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backend.Close()) })

	gen, err := backend.CreateGeneration(ctx, "test-model", dimension, "test-model:4")
	require.NoError(t, err)
	require.NoError(t, backend.ActivateGeneration(ctx, gen, true))

	var chunks []vector.Chunk
	for i := 1; i <= chatMessages+emailMessages; i++ {
		baseAngle := float64(i) * 0.08
		for c := range chunksPerMsg {
			angle := baseAngle + float64(c)*0.005
			chunks = append(chunks, vector.Chunk{
				MessageID:  int64(i),
				ChunkIndex: c,
				Vector:     []float32{float32(math.Cos(angle)), float32(math.Sin(angle)), 0, 0},
			})
		}
	}
	require.NoError(t, backend.Upsert(ctx, gen, chunks))

	queryVec := unitVec(dimension, 0)
	chatFilter := vector.Filter{SourceIDs: []int64{2}}

	assertMatchesUncapped := func(t *testing.T, filter vector.Filter, k int) {
		t.Helper()
		backend.maxVec0KNN = 0
		want, err := backend.Search(ctx, gen, queryVec, k, filter)
		require.NoError(t, err)

		backend.maxVec0KNN = 8
		t.Cleanup(func() { backend.maxVec0KNN = 0 })
		got, err := backend.Search(ctx, gen, queryVec, k, filter)
		require.NoError(t, err)

		require.Len(t, got, len(want))
		for i := range want {
			assert.Equal(t, want[i].MessageID, got[i].MessageID, "hit %d message_id", i)
			assert.Equal(t, want[i].Rank, got[i].Rank, "hit %d rank", i)
			assert.InDelta(t, want[i].Score, got[i].Score, 1e-5, "hit %d score", i)
		}
	}

	t.Run("filtered multi-chunk collapse past knn cap", func(t *testing.T) {
		assertMatchesUncapped(t, chatFilter, 6)
	})

	t.Run("filtered k exceeding knn cap directly", func(t *testing.T) {
		assertMatchesUncapped(t, chatFilter, 10)
	})

	t.Run("unfiltered multi-chunk collapse past knn cap", func(t *testing.T) {
		assertMatchesUncapped(t, vector.Filter{}, 6)
	})

	t.Run("unfiltered k exceeding knn cap directly", func(t *testing.T) {
		assertMatchesUncapped(t, vector.Filter{}, 10)
	})

	t.Run("unfiltered with dense soft-deletes in top ranks", func(t *testing.T) {
		_, err := st.DB().ExecContext(ctx,
			`UPDATE messages SET deleted_from_source_at = '2026-10-05T00:00:00Z' WHERE id IN (1, 2, 3, 4)`)
		require.NoError(t, err)
		assertMatchesUncapped(t, vector.Filter{}, 5)
	})
}
