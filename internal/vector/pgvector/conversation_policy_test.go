//go:build pgvector

package pgvector

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/embed"
)

func newPolicyBackend(t *testing.T) (*Backend, *store.Store, int64, int64, vector.GenerationID, context.Context) {
	t.Helper()
	_ = testDBURL(t)
	st := testutil.NewTestStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	// Turn classification on so a room without a known roster starts cold.
	_, err := st.ConfigureConversationPolicy(ctx, conversationpolicy.RecommendedSettings(), time.Now())
	require.NoError(t, err)
	src, err := st.GetOrCreateSource("beeper", "native-policy")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "Room")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "message", MessageType: "beeper", Subject: sql.NullString{String: "policyneedle", Valid: true}})
	require.NoError(t, err)
	require.NoError(t, st.UpsertFTS(id, "policyneedle", "", "", "", ""))
	b, err := Open(ctx, Options{DB: st.DB(), PolicyStore: st, Dimension: 4})
	require.NoError(t, err)
	gen, err := b.CreateGeneration(ctx, "policy", 4, "")
	require.NoError(t, err)
	return b, st, src.ID, id, gen, ctx
}

func policyChunk(t *testing.T, st *store.Store, messageID int64, values []float32) vector.Chunk {
	t.Helper()
	var revision int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT embedding_revision FROM messages WHERE id=?`), messageID).Scan(&revision))
	return vector.Chunk{MessageID: messageID, Vector: values, EmbeddingRevision: revision}
}

func TestPostgresColdPolicyPublicationWithOneConnection(t *testing.T) {
	b, st, sourceID, id, gen, ctx := newPolicyBackend(t)
	st.DB().SetMaxOpenConns(1)
	chunks := []vector.Chunk{{MessageID: id, Vector: []float32{1, 0, 0, 0}}}
	require.ErrorIs(t, b.Upsert(ctx, gen, chunks), store.ErrConversationPolicyStale)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
	chunks = []vector.Chunk{policyChunk(t, st, id, []float32{1, 0, 0, 0})}
	admitted, err := st.CaptureConversationPolicyWork(ctx)
	require.NoError(t, err)
	require.NoError(t, b.Upsert(admitted, gen, chunks))
	scored, err := b.ScoreMessageChunks(ctx, gen, id, chunks[0].Vector)
	require.NoError(t, err)
	require.Len(t, scored, 1)
	scopes := []vector.DocumentScopePublication{{ScopeKey: "policy-scope", SourceSequence: 1, Documents: []vector.DocumentPublication{{Key: "policy-doc", Kind: "message", Revision: "one", SourceSequence: 1, Members: []int64{id}}}, Chunks: chunks}}
	require.NoError(t, b.PublishScopes(admitted, gen, scopes))
	fused, _, err := b.FusedSearch(ctx, vector.FusedRequest{Generation: gen, FTSTerms: []string{"policyneedle"}, KPerSignal: 10, Limit: 10, RRFK: 60})
	require.NoError(t, err)
	require.Len(t, fused, 1)

	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Cold))
	hits, err := b.Search(ctx, gen, []float32{1, 0, 0, 0}, 10, vector.Filter{})
	require.NoError(t, err)
	assert.Empty(t, hits)
	scored, err = b.ScoreMessageChunks(ctx, gen, id, chunks[0].Vector)
	require.NoError(t, err)
	assert.Empty(t, scored)
	fused, _, err = b.FusedSearch(ctx, vector.FusedRequest{Generation: gen, FTSTerms: []string{"policyneedle"}, KPerSignal: 10, Limit: 10, RRFK: 60})
	require.NoError(t, err)
	assert.Empty(t, fused)

	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
	require.ErrorIs(t, b.Upsert(admitted, gen, chunks), store.ErrConversationPolicyStale)
	require.ErrorIs(t, b.PublishScopes(admitted, gen, scopes), store.ErrConversationPolicyStale)
	fresh, err := st.CaptureConversationPolicyWork(ctx)
	require.NoError(t, err)
	chunks = []vector.Chunk{policyChunk(t, st, id, []float32{1, 0, 0, 0})}
	require.NoError(t, b.Upsert(fresh, gen, chunks))
	n, err := b.PruneIneligibleEmbeddings(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "promotion preserves freshly published vectors")
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Cold))
	n, err = b.PruneIneligibleEmbeddings(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	record, err := b.GetDocument(ctx, gen, "policy-doc")
	require.NoError(t, err)
	assert.Equal(t, vector.DocumentTombstoned, record.State)
	stats, err := b.Stats(ctx, gen)
	require.NoError(t, err)
	assert.Zero(t, stats.EmbeddingCount)
}

func TestPostgresLoadVectorRejectsColdConversationSeed(t *testing.T) {
	b, st, sourceID, id, gen, ctx := newPolicyBackend(t)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
	chunks := []vector.Chunk{policyChunk(t, st, id, []float32{1, 0, 0, 0})}
	require.NoError(t, b.Upsert(ctx, gen, chunks))
	require.NoError(t, b.ActivateGeneration(ctx, gen, true))
	got, err := b.LoadVector(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, chunks[0].Vector, got)

	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Cold))
	_, err = b.LoadVector(ctx, id)
	require.ErrorIs(t, err, store.ErrConversationPolicyStale)
}

func TestPostgresContextualVectorConsumersHideUnstampedEmbeddings(t *testing.T) {
	b, st, sourceID, id, gen, ctx := newPolicyBackend(t)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
	chunks := []vector.Chunk{policyChunk(t, st, id, []float32{1, 0, 0, 0})}
	require.NoError(t, b.Upsert(ctx, gen, chunks))
	require.NoError(t, st.SetEmbedGen(ctx, []int64{id}, int64(gen)))
	require.NoError(t, b.ActivateGeneration(ctx, gen, true))

	loaded, err := b.LoadVector(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, chunks[0].Vector, loaded)
	hits, err := b.Search(ctx, gen, chunks[0].Vector, 10, vector.Filter{})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	chunksScored, err := b.ScoreMessageChunks(ctx, gen, id, chunks[0].Vector)
	require.NoError(t, err)
	assert.Len(t, chunksScored, 1)

	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET embed_gen=NULL, embedding_revision=embedding_revision+1 WHERE id=$1`, id)
	require.NoError(t, err)
	_, err = b.LoadVector(ctx, id)
	require.Error(t, err, "a stale embedding cannot seed a contextual query")
	hits, err = b.Search(ctx, gen, chunks[0].Vector, 10, vector.Filter{})
	require.NoError(t, err)
	assert.Empty(t, hits, "an unstamped embedding cannot appear in vector search")
	chunksScored, err = b.ScoreMessageChunks(ctx, gen, id, chunks[0].Vector)
	require.NoError(t, err)
	assert.Empty(t, chunksScored)

	fused, _, err := b.FusedSearch(ctx, vector.FusedRequest{
		Generation: gen, QueryVec: chunks[0].Vector, FTSTerms: []string{"policyneedle"},
		KPerSignal: 10, Limit: 10, RRFK: 60,
	})
	require.NoError(t, err)
	require.Len(t, fused, 1)
	assert.True(t, math.IsNaN(fused[0].VectorScore), "the lexical leg remains available without a current vector")
	fused, _, err = b.FusedSearch(ctx, vector.FusedRequest{
		Generation: gen, QueryVec: chunks[0].Vector, KPerSignal: 10, Limit: 10, RRFK: 60,
	})
	require.NoError(t, err)
	assert.Empty(t, fused, "a vector-only fused query excludes stale embeddings")
}

func TestPostgresActiveGenerationVectorsSurvivePartialSameModelRebuild(t *testing.T) {
	b, st, sourceID, firstID, active, ctx := newPolicyBackend(t)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
	room, err := st.EnsureConversation(t.Context(), sourceID, "room", "Room")
	require.NoError(t, err)
	secondID, err := st.UpsertMessage(&store.Message{SourceID: sourceID, ConversationID: room, SourceMessageID: "second", MessageType: "beeper", Subject: sql.NullString{String: "second policy message", Valid: true}})
	require.NoError(t, err)
	firstChunks := []vector.Chunk{policyChunk(t, st, firstID, []float32{1, 0, 0, 0})}
	secondChunks := []vector.Chunk{policyChunk(t, st, secondID, []float32{0, 1, 0, 0})}
	require.NoError(t, b.Upsert(ctx, active, firstChunks))
	require.NoError(t, b.Upsert(ctx, active, secondChunks))
	require.NoError(t, st.SetEmbedGen(ctx, []int64{firstID, secondID}, int64(active)))
	require.NoError(t, b.ActivateGeneration(ctx, active, true))

	building, err := b.CreateGeneration(ctx, "policy", 4, "")
	require.NoError(t, err)
	require.NoError(t, b.Upsert(ctx, building, firstChunks))
	require.NoError(t, st.SetEmbedGen(ctx, []int64{firstID}, int64(building)))

	loaded, err := b.LoadVector(ctx, firstID)
	require.NoError(t, err)
	assert.Equal(t, firstChunks[0].Vector, loaded)
	hits, err := b.Search(ctx, active, []float32{1, 0, 0, 0}, 10, vector.Filter{})
	require.NoError(t, err)
	require.Len(t, hits, 2)
	assert.ElementsMatch(t, []int64{firstID, secondID}, []int64{hits[0].MessageID, hits[1].MessageID})
}

func TestPostgresColdPolicyTransitionSerializesNativePublication(t *testing.T) {
	rawURL := testDBURL(t)
	st := testutil.NewTestStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var database, schema string
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT current_database(), current_schema()`).Scan(&database, &schema))
	parsed, err := url.Parse(rawURL)
	require.NoError(t, err)
	parsed.Path = "/" + database
	query := parsed.Query()
	query.Set("search_path", schema+",public")
	parsed.RawQuery = query.Encode()
	other, err := store.OpenPostgresContext(ctx, parsed.String())
	require.NoError(t, err)
	defer func() { require.NoError(t, other.Close()) }()
	src, err := st.GetOrCreateSource("beeper", "transition-policy")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "Room")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "message", MessageType: "beeper"})
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "room", conversationpolicy.Full))
	admitted, err := st.CaptureConversationPolicyWork(ctx)
	require.NoError(t, err)
	b, err := Open(ctx, Options{DB: st.DB(), PolicyStore: st, Dimension: 4})
	require.NoError(t, err)
	gen, err := b.CreateGeneration(ctx, "transition", 4, "")
	require.NoError(t, err)
	// Hold the generation row so actual Upsert pauses after acquiring policy R.
	blocker, err := st.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	_, err = blocker.ExecContext(ctx, `SELECT id FROM index_generations WHERE id=$1 FOR UPDATE`, int64(gen))
	require.NoError(t, err)
	published := make(chan error, 1)
	chunks := []vector.Chunk{policyChunk(t, st, id, []float32{1, 0, 0, 0})}
	go func() { published <- b.Upsert(admitted, gen, chunks) }()
	waitPolicyLock := func(granted bool, mode string) {
		t.Helper()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			var found bool
			require.NoError(t, blocker.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND granted=$1 AND mode=$2)`, granted, mode).Scan(&found))
			if found {
				return
			}
			select {
			case <-ctx.Done():
				require.NoError(t, ctx.Err())
				return
			case <-ticker.C:
			}
		}
	}
	waitPolicyLock(true, "ShareLock")
	transitioned := make(chan error, 1)
	go func() {
		transitioned <- other.SetConversationPolicyOverride(ctx, src.ID, "room", conversationpolicy.Cold)
	}()
	waitPolicyLock(false, "ExclusiveLock")
	require.NoError(t, blocker.Commit())
	require.NoError(t, <-published)
	require.NoError(t, <-transitioned)
	n, err := b.PruneIneligibleEmbeddings(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	require.ErrorIs(t, b.Upsert(admitted, gen, chunks), store.ErrConversationPolicyStale)
}

func TestColdPolicyStaleProgressCannotUndoReset(t *testing.T) {
	b, st, sourceID, _, gen, ctx := newPolicyBackend(t)
	st.DB().SetMaxOpenConns(1)
	wm := embed.NewWatermark(b.db, st.Rebind)
	old, err := st.CaptureConversationPolicyWork(ctx)
	require.NoError(t, err)
	require.NoError(t, b.SetDocumentReconcileCursor(old, gen, "source:99"))
	require.NoError(t, wm.SetWatermark(old, gen, 99))
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
	_, err = b.PruneIneligibleEmbeddings(ctx)
	require.NoError(t, err)
	require.ErrorIs(t, wm.SetWatermark(old, gen, 100), store.ErrConversationPolicyStale)
	watermark, err := wm.GetWatermark(ctx, gen)
	require.NoError(t, err)
	assert.Zero(t, watermark)
	require.ErrorIs(t, b.SetDocumentReconcileCursor(old, gen, "done:99"), store.ErrConversationPolicyStale)
	require.ErrorIs(t, b.SetDocumentJournalCursor(old, gen, "99|scope"), store.ErrConversationPolicyStale)
	require.ErrorIs(t, b.AdvanceDocumentChangeWatermark(old, gen, 99), store.ErrConversationPolicyStale)
	progress, err := b.GetDocumentProgress(ctx, gen)
	require.NoError(t, err)
	assert.Empty(t, progress.ReconcileCursor)
	assert.Empty(t, progress.JournalCursor)
	assert.Zero(t, progress.ChangeSequence)
	fresh, err := st.CaptureConversationPolicyWork(ctx)
	require.NoError(t, err)
	require.NoError(t, b.SetDocumentReconcileCursor(fresh, gen, "source:1"))
	require.NoError(t, b.SetDocumentJournalCursor(fresh, gen, "1|scope"))
	require.NoError(t, b.AdvanceDocumentChangeWatermark(fresh, gen, 1))
}

func TestColdPolicyLedgerBatchReleasesForPromotion(t *testing.T) {
	b, st, sourceID, id, gen, ctx := newPolicyBackend(t)
	st.DB().SetMaxOpenConns(1)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
	docs := make([]vector.DocumentPublication, 1001)
	tx, err := st.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	for i := range docs {
		var member int64
		require.NoError(t, tx.QueryRowContext(ctx, st.Rebind(`INSERT INTO messages(source_id,conversation_id,source_message_id,message_type) SELECT source_id,conversation_id,?,'email' FROM messages WHERE id=? RETURNING id`), fmt.Sprintf("member-%04d", i), id).Scan(&member))
		docs[i] = vector.DocumentPublication{Key: fmt.Sprintf("doc-%04d", i), Kind: "message", Revision: "one", SourceSequence: 1, Members: []int64{member}}
	}
	require.NoError(t, tx.Commit())
	var chunks []vector.Chunk
	var ids []int64
	for _, doc := range docs {
		ids = append(ids, doc.Members[0])
		chunks = append(chunks, vector.Chunk{MessageID: doc.Members[0], Vector: []float32{1, 0, 0, 0}})
	}
	require.NoError(t, b.PublishScopes(ctx, gen, []vector.DocumentScopePublication{{ScopeKey: "zero-chunks", SourceSequence: 1, Documents: docs, Chunks: chunks}}))
	require.NoError(t, b.Delete(ctx, gen, ids))
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Cold))
	_, _, err = b.pruneIneligibleBatch(ctx, true)
	require.NoError(t, err)
	var current, members int
	require.NoError(t, b.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM embedding_documents WHERE state='current'`).Scan(&current))
	require.NoError(t, b.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM embedding_document_members`).Scan(&members))
	assert.Equal(t, 501, current, "one native batch must bound ledger mutation even with zero chunks")
	assert.Equal(t, 501, members)
	// Promotion must obtain W after the actual batch returns, before the next.
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
	_, err = b.PruneIneligibleEmbeddings(ctx)
	require.NoError(t, err)
	require.NoError(t, b.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM embedding_documents WHERE state='current'`).Scan(&current))
	assert.Equal(t, 501, current, "later batch must preserve promoted remaining documents")
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Cold))
	_, err = b.PruneIneligibleEmbeddings(ctx)
	require.NoError(t, err)
	require.NoError(t, b.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM embedding_document_members`).Scan(&members))
	assert.Zero(t, members, "public pruner must continue through ledger-only batches")
}

func TestPostgresColdPolicyCleanupRemovesContextualSiblingVectors(t *testing.T) {
	b, st, sourceID, moved, gen, ctx := newPolicyBackend(t)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
	var room int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT conversation_id FROM messages WHERE id=?`), moved).Scan(&room))
	sibling, err := st.UpsertMessage(&store.Message{SourceID: sourceID, ConversationID: room, SourceMessageID: "sibling", MessageType: "beeper"})
	require.NoError(t, err)
	coldRoom, err := st.EnsureConversation(t.Context(), sourceID, "cold-room", "Cold room")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "cold-room", conversationpolicy.Cold))
	chunks := []vector.Chunk{policyChunk(t, st, moved, []float32{1, 0, 0, 0}), policyChunk(t, st, sibling, []float32{0, 1, 0, 0})}
	window := vector.DocumentPublication{Key: "window", Kind: "chat", Revision: "one", SourceSequence: 1, Members: []int64{moved, sibling}}
	require.NoError(t, b.PublishScopes(ctx, gen, []vector.DocumentScopePublication{{ScopeKey: "window-scope", SourceSequence: 1, Documents: []vector.DocumentPublication{window}, Chunks: chunks}}))

	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET conversation_id=? WHERE id=?`), coldRoom, moved)
	require.NoError(t, err)
	_, err = b.PruneIneligibleEmbeddings(ctx)
	require.NoError(t, err)
	record, err := b.GetDocument(ctx, gen, "window")
	require.NoError(t, err)
	assert.Equal(t, vector.DocumentTombstoned, record.State)
	stats, err := b.Stats(ctx, gen)
	require.NoError(t, err)
	assert.Zero(t, stats.EmbeddingCount, "the full sibling's vector embeds the moved message's context")
}

// A worker can start after a transition but before cleanup, capturing the new
// revision together with the old watermark. Cleanup's reset must still win.
func TestColdPolicyWorkerStartedBeforeCleanupCannotUndoReset(t *testing.T) {
	b, st, sourceID, _, gen, ctx := newPolicyBackend(t)
	wm := embed.NewWatermark(b.db, st.Rebind)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
	between, err := st.CaptureConversationPolicyWork(ctx)
	require.NoError(t, err)
	require.NoError(t, wm.SetWatermark(between, gen, 99))
	_, err = b.PruneIneligibleEmbeddings(ctx)
	require.NoError(t, err)
	require.ErrorIs(t, wm.SetWatermark(between, gen, 100), store.ErrConversationPolicyStale)
	watermark, err := wm.GetWatermark(ctx, gen)
	require.NoError(t, err)
	assert.Zero(t, watermark, "discovery restarts from the reset watermark")
}

func TestPostgresPolicyCleanupHistoricalVectorSchemas(t *testing.T) {
	for _, tc := range []struct {
		name string
		drop string
	}{
		{"no optional lanes", `DROP TABLE embedding_document_members, embedding_documents, embedding_document_progress, embed_watermark CASCADE`},
		{"old document progress", `ALTER TABLE embedding_document_progress DROP COLUMN journal_cursor`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, st, sourceID, coldID, gen, ctx := newPolicyBackend(t)
			require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
			room, err := st.EnsureConversation(ctx, sourceID, "full-room", "Full")
			require.NoError(t, err)
			fullID, err := st.UpsertMessage(&store.Message{SourceID: sourceID, ConversationID: room, SourceMessageID: "full-message", MessageType: "beeper"})
			require.NoError(t, err)
			require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "full-room", conversationpolicy.Full))
			require.NoError(t, b.Upsert(ctx, gen, []vector.Chunk{policyChunk(t, st, coldID, []float32{1, 0, 0, 0}), policyChunk(t, st, fullID, []float32{0, 1, 0, 0})}))
			_, err = st.DB().ExecContext(ctx, tc.drop)
			require.NoError(t, err)
			require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Cold))
			target, pending, err := st.ConversationPolicyCleanupPending(ctx)
			require.NoError(t, err)
			require.True(t, pending)
			n, err := b.PruneIneligibleEmbeddings(ctx)
			require.NoError(t, err)
			assert.Equal(t, int64(1), n)
			var cold, full int
			require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE message_id=$1), count(*) FILTER (WHERE message_id=$2) FROM embeddings`, coldID, fullID).Scan(&cold, &full))
			assert.Zero(t, cold)
			assert.Equal(t, 1, full)
			ack, err := st.AcknowledgeConversationPolicyCleanup(ctx, target)
			require.NoError(t, err)
			assert.True(t, ack)
			_, pending, err = st.ConversationPolicyCleanupPending(ctx)
			require.NoError(t, err)
			assert.False(t, pending)
			if tc.name == "no optional lanes" {
				for _, table := range []string{"embedding_document_members", "embedding_documents", "embedding_document_progress", "embed_watermark"} {
					assert.False(t, pgRegclassExists(t, st.DB(), table))
				}
			}
		})
	}
}
