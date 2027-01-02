//go:build sqlite_vec

package sqlitevec

import (
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/embed"
)

func newPolicyBackend(t *testing.T) (*Backend, *store.Store, int64, int64, vector.GenerationID) {
	t.Helper()
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	st, err := store.OpenForTest(t.Context(), mainPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.InitSchema())
	_, err = st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	require.NoError(t, err)
	src, err := st.GetOrCreateSource("beeper", "native-policy")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "Room")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "message", MessageType: "beeper", Subject: sql.NullString{String: "policyneedle", Valid: true}})
	require.NoError(t, err)
	require.NoError(t, st.UpsertFTS(id, "policyneedle", "", "", "", ""))
	b, err := openFixtureBackend(t.Context(), Options{PolicyStore: st, Path: filepath.Join(dir, "vectors.db"), MainPath: mainPath, MainDB: st.DB(), Dimension: 4})
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	gen, err := b.CreateGeneration(t.Context(), "policy-test", 4, "")
	require.NoError(t, err)
	return b, st, src.ID, id, gen
}

func policyChunk(t *testing.T, st *store.Store, messageID int64, values []float32) vector.Chunk {
	t.Helper()
	var revision int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT embedding_revision FROM messages WHERE id=?`), messageID).Scan(&revision))
	return vector.Chunk{MessageID: messageID, Vector: values, EmbeddingRevision: revision}
}

func TestBackendColdPolicySearchUpsertAndPrune(t *testing.T) {
	b, st, sourceID, id, gen := newPolicyBackend(t)
	require.ErrorIs(t, b.Upsert(t.Context(), gen, []vector.Chunk{{MessageID: id, Vector: []float32{1, 0, 0, 0}}}), store.ErrConversationPolicyStale)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sourceID, "room", conversationpolicy.Full))
	admitted, err := st.CaptureConversationPolicyWork(t.Context())
	require.NoError(t, err)
	chunks := []vector.Chunk{policyChunk(t, st, id, []float32{1, 0, 0, 0})}
	require.NoError(t, b.Upsert(admitted, gen, chunks))
	scopes := []vector.DocumentScopePublication{{ScopeKey: "policy-scope", SourceSequence: 1, Documents: []vector.DocumentPublication{{Key: "policy-doc", Kind: "message", Revision: "one", SourceSequence: 1, Members: []int64{id}}}, Chunks: chunks}}
	require.NoError(t, b.PublishScopes(admitted, gen, scopes))
	fused, _, err := b.FusedSearch(t.Context(), vector.FusedRequest{Generation: gen, FTSTerms: []string{"policyneedle"}, KPerSignal: 10, Limit: 10, RRFK: 60})
	require.NoError(t, err)
	require.Len(t, fused, 1)

	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sourceID, "room", conversationpolicy.Cold))
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sourceID, "room", conversationpolicy.Full))
	require.ErrorIs(t, b.Upsert(admitted, gen, chunks), store.ErrConversationPolicyStale)
	require.ErrorIs(t, b.PublishScopes(admitted, gen, scopes), store.ErrConversationPolicyStale)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sourceID, "room", conversationpolicy.Cold))
	hits, err := b.Search(t.Context(), gen, []float32{1, 0, 0, 0}, 10, vector.Filter{})
	require.NoError(t, err)
	assert.Empty(t, hits, "cold vectors are hidden before physical cleanup")
	fused, _, err = b.FusedSearch(t.Context(), vector.FusedRequest{Generation: gen, FTSTerms: []string{"policyneedle"}, KPerSignal: 10, Limit: 10, RRFK: 60})
	require.NoError(t, err)
	assert.Empty(t, fused)

	n, err := b.PruneIneligibleEmbeddings(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	record, err := b.GetDocument(t.Context(), gen, "policy-doc")
	require.NoError(t, err)
	assert.Equal(t, vector.DocumentTombstoned, record.State)
	assert.Empty(t, record.Members)
	stats, err := b.Stats(t.Context(), gen)
	require.NoError(t, err)
	assert.Zero(t, stats.EmbeddingCount)
}

func TestLoadVectorRejectsColdConversationSeed(t *testing.T) {
	b, st, sourceID, id, gen := newPolicyBackend(t)
	ctx := t.Context()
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

func TestExactSearchDropsDeletedRevisionZeroVector(t *testing.T) {
	b, st, sourceID, id, gen := newPolicyBackend(t)
	ctx := t.Context()
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
	require.NoError(t, b.Upsert(ctx, gen, []vector.Chunk{{MessageID: id, Vector: []float32{1, 0, 0, 0}}}))
	var vectorRevision int64
	require.NoError(t, b.db.QueryRowContext(ctx, `SELECT embedding_revision FROM embeddings WHERE generation_id=? AND message_id=?`, int64(gen), id).Scan(&vectorRevision))
	require.Zero(t, vectorRevision, "the legacy vector fixture must use revision zero")
	liveID, err := st.UpsertMessage(&store.Message{
		SourceID: sourceID, ConversationID: 1, SourceMessageID: "live-message", MessageType: "beeper",
		Subject: sql.NullString{String: "live policy needle", Valid: true},
	})
	require.NoError(t, err)
	var liveRevision int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT embedding_revision FROM messages WHERE id=?`), liveID).Scan(&liveRevision))
	require.NoError(t, b.Upsert(ctx, gen, []vector.Chunk{{
		MessageID: liveID, Vector: []float32{0, 1, 0, 0}, EmbeddingRevision: liveRevision,
	}}))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET deleted_at=CURRENT_TIMESTAMP WHERE id=?`), id)
	require.NoError(t, err)

	hits, err := b.searchExact(ctx, gen, []float32{1, 0, 0, 0}, 2, vector.Filter{})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, liveID, hits[0].MessageID, "a live revision-zero vector remains searchable")
}

func TestContextualVectorConsumersHideUnstampedEmbeddings(t *testing.T) {
	b, st, sourceID, id, gen := newPolicyBackend(t)
	ctx := t.Context()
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

	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET embed_gen=NULL, embedding_revision=embedding_revision+1 WHERE id=?`), id)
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

func TestActiveGenerationVectorsSurvivePartialSameModelRebuild(t *testing.T) {
	b, st, sourceID, firstID, active := newPolicyBackend(t)
	ctx := t.Context()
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

	building, err := b.CreateGeneration(ctx, "policy-test", 4, "")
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

func TestColdPolicyCleanupRetainsRepublishedPromotion(t *testing.T) {
	b, st, sourceID, id, gen := newPolicyBackend(t)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sourceID, "room", conversationpolicy.Full))
	chunks := []vector.Chunk{policyChunk(t, st, id, []float32{1, 0, 0, 0})}
	require.NoError(t, b.Upsert(t.Context(), gen, chunks))
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sourceID, "room", conversationpolicy.Cold))
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sourceID, "room", conversationpolicy.Full))
	chunks = []vector.Chunk{policyChunk(t, st, id, []float32{1, 0, 0, 0})}
	require.NoError(t, b.Upsert(t.Context(), gen, chunks))
	n, err := b.PruneIneligibleEmbeddings(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n, "cleanup retains the republished vector while the room is Full")
	stats, err := b.Stats(t.Context(), gen)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.EmbeddingCount)
}

func TestBackendColdPolicyAcceleratorPrune(t *testing.T) {
	b, st, sourceID, id, gen := newPolicyBackend(t)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sourceID, "room", conversationpolicy.Full))
	chunks := []vector.Chunk{policyChunk(t, st, id, []float32{1, 0, 0, 0})}
	require.NoError(t, b.Upsert(t.Context(), gen, chunks))
	installReadyFlatAccelerator(t, b, gen, 4)
	require.NoError(t, b.ActivateGeneration(t.Context(), gen, true))
	second, err := b.CreateGeneration(t.Context(), "second", 4, "")
	require.NoError(t, err)
	require.NoError(t, b.Upsert(t.Context(), second, chunks))
	require.NoError(t, b.ActivateGeneration(t.Context(), second, true))
	third, err := b.CreateGeneration(t.Context(), "third", 4, "")
	require.NoError(t, err)
	require.NoError(t, b.Upsert(t.Context(), third, chunks))
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sourceID, "room", conversationpolicy.Cold))
	n, err := b.PruneIneligibleEmbeddings(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(3), n)
	for _, generation := range []vector.GenerationID{gen, second, third} {
		var count int64
		require.NoError(t, b.db.QueryRowContext(t.Context(), `SELECT message_count FROM index_generations WHERE id=?`, int64(generation)).Scan(&count))
		assert.Zero(t, count)
	}
	var count int64
	require.NoError(t, b.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+acceleratorTableName(gen)).Scan(&count))
	assert.Zero(t, count)
	require.NoError(t, b.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM vectors_vec_d4`).Scan(&count))
	assert.Zero(t, count)
}

func TestColdPolicyStaleProgressCannotUndoReset(t *testing.T) {
	b, st, sourceID, _, gen := newPolicyBackend(t)
	ctx := t.Context()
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
	b, st, sourceID, id, gen := newPolicyBackend(t)
	ctx := t.Context()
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
		chunks = append(chunks, policyChunk(t, st, doc.Members[0], []float32{1, 0, 0, 0}))
	}
	require.NoError(t, b.PublishScopes(ctx, gen, []vector.DocumentScopePublication{{ScopeKey: "zero-chunks", SourceSequence: 1, Documents: docs, Chunks: chunks}}))
	require.NoError(t, b.Delete(ctx, gen, ids))
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Cold))
	_, _, err = b.pruneEmbeddingBatch(ctx, true, true)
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

func TestColdPolicyCleanupRemovesContextualSiblingVectors(t *testing.T) {
	b, st, sourceID, moved, gen := newPolicyBackend(t)
	ctx := t.Context()
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
	var room int64
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT conversation_id FROM messages WHERE id=?`, moved).Scan(&room))
	sibling, err := st.UpsertMessage(&store.Message{SourceID: sourceID, ConversationID: room, SourceMessageID: "sibling", MessageType: "beeper"})
	require.NoError(t, err)
	coldRoom, err := st.EnsureConversation(t.Context(), sourceID, "cold-room", "Cold room")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "cold-room", conversationpolicy.Cold))
	chunks := []vector.Chunk{policyChunk(t, st, moved, []float32{1, 0, 0, 0}), policyChunk(t, st, sibling, []float32{0, 1, 0, 0})}
	window := vector.DocumentPublication{Key: "window", Kind: "chat", Revision: "one", SourceSequence: 1, Members: []int64{moved, sibling}}
	require.NoError(t, b.PublishScopes(ctx, gen, []vector.DocumentScopePublication{{ScopeKey: "window-scope", SourceSequence: 1, Documents: []vector.DocumentPublication{window}, Chunks: chunks}}))

	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET conversation_id=? WHERE id=?`, coldRoom, moved)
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
	b, st, sourceID, _, gen := newPolicyBackend(t)
	ctx := t.Context()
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

// Exact sender addresses and domains reach the backend unresolved, so its own
// SQL must admit only values with Full-room or independent support.
func TestBackendSenderFiltersRequireFullValueSupport(t *testing.T) {
	b, st, sourceID, _, gen := newPolicyBackend(t)
	ctx := t.Context()
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
	support, err := st.EnsureConversation(ctx, sourceID, "support", "Support")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "support", conversationpolicy.Full))
	var room int64
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT id FROM conversations WHERE source_conversation_id='room'`).Scan(&room))
	sender, err := st.ResolveConversationParticipantContext(ctx, support, store.ConversationParticipantIdentity{
		IdentifierType: "beeper", IdentifierValue: "synthetic:sender", Email: "cold-only@hidden.test", DisplayName: "Cold Only"})
	require.NoError(t, err)
	message, err := st.UpsertMessage(&store.Message{SourceID: sourceID, ConversationID: room, SourceMessageID: "from-sender",
		MessageType: "beeper", SenderID: sql.NullInt64{Int64: sender.ParticipantID, Valid: true}})
	require.NoError(t, err)
	require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, message, "from", []int64{sender.ParticipantID}, []string{""}))
	admitted, err := st.CaptureConversationPolicyWork(ctx)
	require.NoError(t, err)
	require.NoError(t, b.Upsert(admitted, gen, []vector.Chunk{policyChunk(t, st, message, []float32{1, 0, 0, 0})}))
	search := func(filter vector.Filter) []int64 {
		hits, err := b.Search(ctx, gen, []float32{1, 0, 0, 0}, 10, filter)
		require.NoError(t, err)
		var ids []int64
		for _, hit := range hits {
			ids = append(ids, hit.MessageID)
		}
		return ids
	}
	filters := []vector.Filter{{SenderTerms: []string{"cold-only@hidden.test"}}, {SenderTerms: []string{"hidden.test"}}, {SenderDomain: "hidden.test"}}
	for _, filter := range filters {
		assert.Equal(t, []int64{message}, search(filter), "%+v", filter)
	}
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "support", conversationpolicy.Cold))
	// Re-embed under the new policy, so only value eligibility can hide the hit.
	admitted, err = st.CaptureConversationPolicyWork(ctx)
	require.NoError(t, err)
	require.NoError(t, b.Upsert(admitted, gen, []vector.Chunk{policyChunk(t, st, message, []float32{1, 0, 0, 0})}))
	assert.Equal(t, []int64{message}, search(vector.Filter{}), "the message itself stays in a Full room")
	for _, filter := range filters {
		assert.Empty(t, search(filter), "a Cold room cannot support the sender value: %+v", filter)
	}
}

// The policy store adds eligibility checks to every sender lookup, so these
// filters need the real archive schema rather than the reduced fused fixture.
func TestFusedSearchSenderFiltersWithPolicyStore(t *testing.T) {
	b, st, _, _, gen := newPolicyBackend(t)
	ctx := t.Context()
	src, err := st.GetOrCreateSource("gmail", "me@example.com")
	require.NoError(t, err)
	thread, err := st.EnsureConversation(ctx, src.ID, "thread", "Boiler")
	require.NoError(t, err)
	kim, err := st.EnsureParticipant("kim@example.org", "Kim", "example.org")
	require.NoError(t, err)

	var chunks []vector.Chunk
	addMessage := func(sender, name string, recipients []int64) int64 {
		from, err := st.EnsureParticipant(sender, name, "example.net")
		require.NoError(t, err)
		id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: thread, SourceMessageID: sender,
			MessageType: "email", SenderID: sql.NullInt64{Int64: from, Valid: true}})
		require.NoError(t, err)
		require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, id, "from", []int64{from}, []string{name}))
		require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, id, "to", recipients, make([]string, len(recipients))))
		require.NoError(t, st.UpsertFTS(id, "boiler report", "", sender, "", ""))
		chunks = append(chunks, policyChunk(t, st, id, []float32{1, 0, 0, 0}))
		return id
	}
	zoe := addMessage("zoe@example.net", "Zoe Heating", []int64{kim})
	raj := addMessage("raj@example.net", "Raj Plumbing", nil)
	admitted, err := st.CaptureConversationPolicyWork(ctx)
	require.NoError(t, err)
	require.NoError(t, b.Upsert(admitted, gen, chunks))

	// More terms than SQLite accepts as separate subqueries in the fused query.
	const manyTerms = 65
	manyUnknown := make([]string, manyTerms)
	manyDomain := make([]string, manyTerms)
	for i := range manyTerms {
		manyUnknown[i] = fmt.Sprintf("nobody%d@example.net", i)
		manyDomain[i] = "@example.net"
	}

	for _, tc := range []struct {
		name   string
		filter vector.Filter
		want   []int64
	}{
		{"address", vector.Filter{SenderTerms: []string{"zoe@example.net"}}, []int64{zoe}},
		{"domain", vector.Filter{SenderTerms: []string{"@example.net"}}, []int64{zoe, raj}},
		{"name", vector.Filter{SenderTerms: []string{"plumbing"}}, []int64{raj}},
		{"unknown sender", vector.Filter{SenderTerms: []string{"nobody@example.net"}}, nil},
		{"every term must match", vector.Filter{SenderTerms: []string{"zoe", "raj"}}, nil},
		{"with matching recipient", vector.Filter{SenderTerms: []string{"zoe@example.net"}, ToGroups: [][]int64{{kim}}}, []int64{zoe}},
		{"with other recipient", vector.Filter{SenderTerms: []string{"raj@example.net"}, ToGroups: [][]int64{{kim}}}, nil},
		{"excluded", vector.Filter{Exclude: vector.FilterExclusions{SenderTerms: []string{"zoe@example.net"}}}, []int64{raj}},
		{"excluded unknown sender", vector.Filter{Exclude: vector.FilterExclusions{SenderTerms: []string{"nobody@example.net"}}}, []int64{zoe, raj}},
		{"every matching term narrows", vector.Filter{SenderTerms: []string{"@example.net", "raj", "plumbing"}}, []int64{raj}},
		{"unknown sender among matching terms", vector.Filter{SenderTerms: []string{"zoe", "nobody@example.net", "@example.net"}}, nil},
		{"every exclusion applies", vector.Filter{Exclude: vector.FilterExclusions{SenderTerms: []string{"zoe", "raj"}}}, nil},
		{"included and excluded", vector.Filter{SenderTerms: []string{"@example.net", "example"}, Exclude: vector.FilterExclusions{SenderTerms: []string{"zoe"}}}, []int64{raj}},
		{"many exclusions", vector.Filter{Exclude: vector.FilterExclusions{SenderTerms: append([]string{"zoe@example.net"}, manyUnknown[1:]...)}}, []int64{raj}},
		{"many terms with many exclusions", vector.Filter{SenderTerms: append([]string{"raj"}, manyDomain[1:]...), Exclude: vector.FilterExclusions{SenderTerms: manyUnknown}}, []int64{raj}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, queryVec := range [][]float32{nil, {1, 0, 0, 0}} {
				hits, _, err := b.FusedSearch(ctx, vector.FusedRequest{FTSTerms: []string{"boiler"}, QueryVec: queryVec,
					Generation: gen, KPerSignal: 10, Limit: 10, RRFK: 60, Filter: tc.filter})
				require.NoError(t, err)
				var ids []int64
				for _, hit := range hits {
					ids = append(ids, hit.MessageID)
				}
				assert.ElementsMatch(t, tc.want, ids, "query vector %v", queryVec)
			}
		})
	}
}

func TestMarkingOneBeeperGroupColdKeepsDirectChatSearchableInPlainMode(t *testing.T) {
	b, st, sourceID, _, gen := newPolicyBackend(t)
	ctx := t.Context()

	group, err := st.EnsureConversation(ctx, sourceID, "group-chat", "Group Chat")
	require.NoError(t, err)
	dm, err := st.EnsureConversation(ctx, sourceID, "direct-chat", "Direct Chat")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "group-chat", conversationpolicy.Full))
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "direct-chat", conversationpolicy.Full))

	owner, err := st.EnsureParticipantByIdentifier("beeper", "synthetic:owner", "Account Owner")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipantContext(ctx, group, owner, "member"))
	require.NoError(t, st.EnsureConversationParticipantContext(ctx, dm, owner, "member"))

	groupMsg, err := st.UpsertMessage(&store.Message{
		SourceID: sourceID, ConversationID: group, SourceMessageID: "group-msg",
		MessageType: "beeper", SenderID: sql.NullInt64{Int64: owner, Valid: true}, IsFromMe: true,
	})
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBodyContext(ctx, groupMsg, sql.NullString{String: "group update", Valid: true}, sql.NullString{}))

	dmMsg, err := st.UpsertMessage(&store.Message{
		SourceID: sourceID, ConversationID: dm, SourceMessageID: "dm-msg",
		MessageType: "beeper", SenderID: sql.NullInt64{Int64: owner, Valid: true}, IsFromMe: true,
	})
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBodyContext(ctx, dmMsg, sql.NullString{String: "direct chat message", Valid: true}, sql.NullString{}))

	admitted, err := st.CaptureConversationPolicyWork(ctx)
	require.NoError(t, err)
	require.NoError(t, b.Upsert(admitted, gen, []vector.Chunk{
		policyChunk(t, st, groupMsg, []float32{1, 0, 0, 0}),
		policyChunk(t, st, dmMsg, []float32{1, 0, 0, 0}),
	}))
	require.NoError(t, st.SetEmbedGen(admitted, []int64{groupMsg, dmMsg}, int64(gen)))

	// Demote the group chat; the direct chat must remain searchable immediately.
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "group-chat", conversationpolicy.Cold))

	hits, err := b.Search(ctx, gen, []float32{1, 0, 0, 0}, 10, vector.Filter{})
	require.NoError(t, err)
	var ids []int64
	for _, hit := range hits {
		ids = append(ids, hit.MessageID)
	}
	assert.Equal(t, []int64{dmMsg}, ids, "direct chat must remain searchable after marking an unrelated group cold")
}
