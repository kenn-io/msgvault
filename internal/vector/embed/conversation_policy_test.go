//go:build sqlite_vec

package embed

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/operationlog"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

func TestWorkerColdPolicyFenceBeforeRequestAndPublication(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	_, policyErr := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	require.NoError(t, policyErr)
	src, err := st.GetOrCreateSource("beeper", "worker-policy")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "Room")
	require.NoError(t, err)
	_, err = st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "message", MessageType: "beeper", Subject: sql.NullString{String: "Policy message", Valid: true}})
	require.NoError(t, err)
	client := &fakeEmbeddingClient{dim: 4}
	backend, gen := embedBatchBackend(t, st)
	w := NewWorker(WorkerDeps{Store: st, MainDB: st.DB(), Backend: backend, Client: client, BatchSize: 1})
	ids, err := st.ScanForEmbedding(t.Context(), int64(1), 0, 10)
	require.NoError(t, err)
	assert.Empty(t, ids)
	// A batch scanned before demotion still cannot hydrate cold text.
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages LIMIT 1`).Scan(&id))
	result, err := w.embedBatch(t.Context(), gen, []int64{id})
	require.NoError(t, err)
	assert.Empty(t, result.chunks)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	ctx, err := st.CaptureConversationPolicyWork(t.Context())
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Cold))
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	_, err = w.embedBatch(ctx, gen, []int64{id})
	require.ErrorIs(t, err, store.ErrConversationPolicyStale)
}

func TestEmbedBatchDistinguishesPolicyFilteredMessagesFromMissing(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "filtered-policy")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "Room")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: room, SourceMessageID: "message",
		MessageType: "beeper", Subject: sql.NullString{String: "Synthetic body", Valid: true},
	})
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	work, err := st.CaptureConversationPolicyWork(t.Context())
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Cold))

	backend, gen := embedBatchBackend(t, st)
	w := NewWorker(WorkerDeps{Store: st, MainDB: st.DB(), Backend: backend, Client: &fakeEmbeddingClient{dim: 4}})
	missingID := id + 1000
	result, err := w.embedBatch(work, gen, []int64{id, missingID})
	require.NoError(t, err)
	assert.Empty(t, result.chunks)
	assert.Equal(t, []int64{missingID}, result.missing, "only a physically absent message is missing")
}

func TestWorkerSkipStampRejectsStalePolicyAndPreservesVectors(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "skip-policy")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "Room")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: room, SourceMessageID: "empty-message",
		MessageType: "beeper", Subject: sql.NullString{String: "", Valid: true},
	})
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	b, err := sqlitevec.Open(t.Context(), sqlitevec.Options{
		Path: filepath.Join(t.TempDir(), "vectors.db"), MainDB: st.DB(), PolicyStore: st, Dimension: 4,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	gen, err := b.CreateGeneration(t.Context(), "skip-policy", 4, "")
	require.NoError(t, err)
	require.NoError(t, b.Upsert(t.Context(), gen, []vector.Chunk{{
		MessageID: id, Vector: []float32{1, 0, 0, 0},
	}}))

	changedPolicy := false
	w := NewWorker(WorkerDeps{
		Store: st, MainDB: st.DB(), Backend: b, VectorsDB: b.DB(),
		Client: &fakeEmbeddingClient{dim: 4}, BatchSize: 1, MaxConsecutiveFailures: 1,
		Recorder: newTestOperationRecorder(),
		beforeSkipStamp: func(ctx context.Context, _ []int64) {
			if changedPolicy {
				return
			}
			changedPolicy = true
			require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "room", conversationpolicy.Cold))
			require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "room", conversationpolicy.Full))
		},
	})
	_, err = w.RunOnce(t.Context(), gen, testEmbeddingPassScope())
	require.ErrorIs(t, err, store.ErrConversationPolicyStale)

	var embedGen sql.NullInt64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT embed_gen FROM messages WHERE id=?`), id).Scan(&embedGen))
	assert.False(t, embedGen.Valid, "stale skip authority leaves the message pending")
	var vectorCount int
	require.NoError(t, b.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embeddings WHERE generation_id=? AND message_id=?`, int64(gen), id).Scan(&vectorCount))
	assert.Equal(t, 1, vectorCount, "stale skip authority cannot delete the existing vector")
}

func TestWorkerRechecksMessageEligibilityBetweenSubBatches(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "subbatch-policy")
	require.NoError(t, err)
	fullRoom, err := st.EnsureConversation(t.Context(), src.ID, "full-room", "Full room")
	require.NoError(t, err)
	coldRoom, err := st.EnsureConversation(t.Context(), src.ID, "cold-room", "Cold room")
	require.NoError(t, err)
	firstID, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: fullRoom, SourceMessageID: "first", MessageType: "beeper", Subject: sql.NullString{String: strings.Repeat("first synthetic input ", 4), Valid: true}})
	require.NoError(t, err)
	secondID, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: fullRoom, SourceMessageID: "second", MessageType: "beeper", Subject: sql.NullString{String: "second synthetic input", Valid: true}})
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "full-room", conversationpolicy.Full))
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "cold-room", conversationpolicy.Cold))
	beforeRevision, err := st.ConversationPolicyRevision(t.Context())
	require.NoError(t, err)

	b, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: filepath.Join(t.TempDir(), "vectors.db"), MainDB: st.DB(), PolicyStore: st, Dimension: 4})
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close()) }()
	gen, err := b.CreateGeneration(t.Context(), "subbatch", 4, "")
	require.NoError(t, err)
	var client *fakeEmbeddingClient
	client = &fakeEmbeddingClient{dim: 4, preReturn: func() {
		if client.calls != 1 {
			return
		}
		require.Len(t, client.LastInputs, 2)
		require.Contains(t, client.LastInputs[0], "first synthetic input")
		require.Contains(t, client.LastInputs[1], "first synthetic input")
		conversationID := coldRoom
		_, moveErr := st.UpsertMessage(&store.Message{
			SourceID: src.ID, ConversationID: conversationID, SourceMessageID: "second",
			MessageType: "beeper", Subject: sql.NullString{String: "second synthetic input", Valid: true},
		})
		require.NoError(t, moveErr)
	}}
	w := NewWorker(WorkerDeps{Store: st, MainDB: st.DB(), Backend: b, VectorsDB: b.DB(), Client: client, MaxInputChars: 40, BatchSize: 2, Recorder: newTestOperationRecorder()})
	_, err = w.RunOnce(t.Context(), gen, testEmbeddingPassScope())
	require.ErrorIs(t, err, store.ErrConversationPolicyStale)
	assert.Equal(t, 1, client.calls, "moved message is rejected before its provider request")
	afterRevision, err := st.ConversationPolicyRevision(t.Context())
	require.NoError(t, err)
	assert.Greater(t, afterRevision, beforeRevision, "leaving a full room fences in-flight progress with a new policy revision")
	stats, err := b.Stats(t.Context(), gen)
	require.NoError(t, err)
	assert.Zero(t, stats.EmbeddingCount)
	var firstRoom, secondRoom int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT conversation_id FROM messages WHERE id=?`), firstID).Scan(&firstRoom))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT conversation_id FROM messages WHERE id=?`), secondID).Scan(&secondRoom))
	assert.True(t, firstRoom == coldRoom || secondRoom == coldRoom)
}

func TestContextWorkerColdPolicyWholeScopeAndPromotion(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	_, policyErr := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	require.NoError(t, policyErr)
	src, err := st.GetOrCreateSource("beeper", "context-policy")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "Room")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "message", MessageType: "beeper", Subject: sql.NullString{String: "Context message", Valid: true}})
	require.NoError(t, err)
	snapshot, err := BeginSourceSnapshot(t.Context(), st)
	require.NoError(t, err)
	_, found, err := snapshot.Message(t.Context(), id)
	require.NoError(t, err)
	assert.False(t, found)
	scopes, _, _, scanned, err := snapshot.sourceScopesAfter(t.Context(), 0, 100, vector.BuildScope{})
	require.NoError(t, err)
	assert.Empty(t, scopes)
	assert.Zero(t, scanned)
	require.NoError(t, snapshot.Close())
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	snapshot, err = BeginSourceSnapshot(t.Context(), st)
	require.NoError(t, err)
	defer func() { require.NoError(t, snapshot.Close()) }()
	_, found, err = snapshot.Message(t.Context(), id)
	require.NoError(t, err)
	assert.True(t, found)
}

func TestWorkerColdPolicyDelayedResponseAfterPromotion(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "delayed-policy")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "Room")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "message", MessageType: "beeper", Subject: sql.NullString{String: "Delayed response", Valid: true}})
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	b, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: filepath.Join(t.TempDir(), "vectors.db"), MainDB: st.DB(), PolicyStore: st, Dimension: 4})
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close()) }()
	gen, err := b.CreateGeneration(t.Context(), "delayed", 4, "")
	require.NoError(t, err)
	client := &fakeEmbeddingClient{dim: 4, preReturn: func() {
		require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Cold))
		require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	}}
	w := NewWorker(WorkerDeps{Store: st, MainDB: st.DB(), Backend: b, VectorsDB: b.DB(), Client: client, BatchSize: 1, Recorder: newTestOperationRecorder()})
	_, err = w.RunOnce(t.Context(), gen, testEmbeddingPassScope())
	require.ErrorIs(t, err, store.ErrConversationPolicyStale)
	assert.Equal(t, 1, client.calls)
	stats, err := b.Stats(t.Context(), gen)
	require.NoError(t, err)
	assert.Zero(t, stats.EmbeddingCount)
	var stamp any
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT embed_gen FROM messages WHERE id=?`, id).Scan(&stamp))
	assert.Nil(t, stamp)
}

func TestWorkerColdPolicyRejectsHTTPRetry(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "retry-policy")
	require.NoError(t, err)
	fullRoom, err := st.EnsureConversation(t.Context(), src.ID, "full-room", "Full room")
	require.NoError(t, err)
	coldRoom, err := st.EnsureConversation(t.Context(), src.ID, "cold-room", "Cold room")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: fullRoom, SourceMessageID: "retry-message", MessageType: "beeper", Subject: sql.NullString{String: "retry policy input", Valid: true}})
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "full-room", conversationpolicy.Full))
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "cold-room", conversationpolicy.Cold))
	beforeRevision, err := st.ConversationPolicyRevision(t.Context())
	require.NoError(t, err)
	b, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: filepath.Join(t.TempDir(), "vectors.db"), MainDB: st.DB(), PolicyStore: st, Dimension: 4})
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close()) }()
	gen, err := b.CreateGeneration(t.Context(), "retry-policy", 4, "")
	require.NoError(t, err)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: coldRoom, SourceMessageID: "retry-message", MessageType: "beeper", Subject: sql.NullString{String: "retry policy input", Valid: true}})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Retry-After", "0")
		http.Error(w, "retry", http.StatusTooManyRequests)
	}))
	defer server.Close()
	client := NewClient(Config{Endpoint: server.URL, Model: "policy", Dimension: 4, MaxRetries: 3})
	worker := NewWorker(WorkerDeps{Store: st, MainDB: st.DB(), Backend: b, VectorsDB: b.DB(), Client: client, BatchSize: 1, Recorder: newTestOperationRecorder()})
	_, err = worker.RunOnce(t.Context(), gen, testEmbeddingPassScope())
	require.ErrorIs(t, err, store.ErrConversationPolicyStale)
	assert.Equal(t, int32(1), calls.Load())
	afterRevision, err := st.ConversationPolicyRevision(t.Context())
	require.NoError(t, err)
	assert.Greater(t, afterRevision, beforeRevision, "leaving a full room fences in-flight progress with a new policy revision")
	stats, err := b.Stats(t.Context(), gen)
	require.NoError(t, err)
	assert.Zero(t, stats.EmbeddingCount)
	var stamp any
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT embed_gen FROM messages WHERE id=?`), id).Scan(&stamp))
	assert.Nil(t, stamp)
}

func TestContextWorkerColdPolicyDelayedResponseAfterPromotion(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "delayed-context-policy")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "Room")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "message", MessageType: "email", Subject: sql.NullString{String: "Delayed context response", Valid: true}})
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: "Synthetic contextual input", Valid: true}, sql.NullString{}))
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	var mainPath string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&mainPath))
	b, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: filepath.Join(t.TempDir(), "vectors.db"), MainPath: mainPath, MainDB: st.DB(), PolicyStore: st, Dimension: 4})
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close()) }()
	gen, err := b.CreateGeneration(t.Context(), "delayed-context", 4, "")
	require.NoError(t, err)
	client := &contextSemanticFake{dim: 4, before: func() {
		require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Cold))
		require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	}}
	w := NewContextWorker(ContextWorkerDeps{Store: st, Backend: b, Publisher: b, Client: client, Assembler: CompositeAssembler{Policy: AssemblyPolicy{MaxChunkRunes: 200}}, Recorder: newTestOperationRecorder()})
	_, err = w.RunOnce(t.Context(), gen, testEmbeddingPassScope())
	require.ErrorIs(t, err, store.ErrConversationPolicyStale)
	assert.Equal(t, 1, client.Calls())
	stats, err := b.Stats(t.Context(), gen)
	require.NoError(t, err)
	assert.Zero(t, stats.EmbeddingCount)
	var stamp any
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT embed_gen FROM messages WHERE id=?`, id).Scan(&stamp))
	assert.Nil(t, stamp)
}

func TestContextWorkerColdPolicyRejectsHTTPRetry(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "context-request-policy")
	require.NoError(t, err)
	fullRoom, err := st.EnsureConversation(t.Context(), src.ID, "full-room", "Full room")
	require.NoError(t, err)
	coldRoom, err := st.EnsureConversation(t.Context(), src.ID, "cold-room", "Cold room")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: fullRoom, SourceMessageID: "message",
		MessageType: "beeper", Subject: sql.NullString{String: "Synthetic request input", Valid: true},
	})
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: "Synthetic contextual body", Valid: true}, sql.NullString{}))
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "full-room", conversationpolicy.Full))
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "cold-room", conversationpolicy.Cold))
	beforeRevision, err := st.ConversationPolicyRevision(t.Context())
	require.NoError(t, err)

	var mainPath string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&mainPath))
	b, err := sqlitevec.Open(t.Context(), sqlitevec.Options{
		Path: filepath.Join(t.TempDir(), "vectors.db"), MainPath: mainPath,
		MainDB: st.DB(), PolicyStore: st, Dimension: 4,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close()) }()
	gen, err := b.CreateGeneration(t.Context(), "context-request-policy", 4, "")
	require.NoError(t, err)

	var providerRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if providerRequests.Add(1) == 1 {
			_, err := st.DB().ExecContext(r.Context(), st.Rebind(`UPDATE messages SET conversation_id=? WHERE id=?`), coldRoom, id)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		w.Header().Set("Retry-After", "0")
		http.Error(w, "retry contextual request", http.StatusTooManyRequests)
	}))
	defer server.Close()
	client := NewVoyageClient(VoyageConfig{
		Endpoint: server.URL, Model: "synthetic-context", Dimension: 4, MaxRetries: 3,
	})
	w := NewContextWorker(ContextWorkerDeps{
		Store: st, Backend: b, Publisher: b, Client: client,
		Assembler: CompositeAssembler{
			Policy: AssemblyPolicy{MaxChunkRunes: 200},
			Chat:   ChatWindowAssembler{Policy: AssemblyPolicy{MaxChunkRunes: 200}},
		},
		Recorder: newTestOperationRecorder(),
	})
	_, err = w.RunOnce(t.Context(), gen, testEmbeddingPassScope())
	require.ErrorIs(t, err, store.ErrConversationPolicyStale)
	assert.Equal(t, int32(1), providerRequests.Load(), "the retry must not send a message after it moves to a Cold room")
	var conversationID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT conversation_id FROM messages WHERE id=?`), id).Scan(&conversationID))
	assert.Equal(t, coldRoom, conversationID)
	afterRevision, err := st.ConversationPolicyRevision(t.Context())
	require.NoError(t, err)
	assert.Equal(t, beforeRevision, afterRevision, "moving a message does not change the global policy revision")
	stats, err := b.Stats(t.Context(), gen)
	require.NoError(t, err)
	assert.Zero(t, stats.EmbeddingCount)
	var stamp any
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT embed_gen FROM messages WHERE id=?`), id).Scan(&stamp))
	assert.Nil(t, stamp)
}

type pausedPolicyProgressPublisher struct {
	vector.DocumentPublisher

	beforeDone func()
}

func (p *pausedPolicyProgressPublisher) SetDocumentReconcileCursor(ctx context.Context, gen vector.GenerationID, cursor string) error {
	if strings.HasPrefix(cursor, "done:") && p.beforeDone != nil {
		pause := p.beforeDone
		p.beforeDone = nil
		pause()
	}
	return p.DocumentPublisher.SetDocumentReconcileCursor(ctx, gen, cursor)
}

func TestContextWorkerColdPolicyStaleProgressAfterPromotion(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	_, policyErr := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	require.NoError(t, policyErr)
	src, err := st.GetOrCreateSource("beeper", "progress-policy")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "Room")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "message", MessageType: "email", Subject: sql.NullString{String: "Progress input", Valid: true}})
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: "Synthetic progress input", Valid: true}, sql.NullString{}))
	var mainPath string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&mainPath))
	b, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: filepath.Join(t.TempDir(), "vectors.db"), MainPath: mainPath, MainDB: st.DB(), PolicyStore: st, Dimension: 4})
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close()) }()
	gen, err := b.CreateGeneration(t.Context(), "progress", 4, "")
	require.NoError(t, err)
	publisher := &pausedPolicyProgressPublisher{DocumentPublisher: b, beforeDone: func() {
		require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
		_, err := b.PruneIneligibleEmbeddings(t.Context())
		require.NoError(t, err)
	}}
	client := &contextSemanticFake{dim: 4}
	w := NewContextWorker(ContextWorkerDeps{Store: st, Backend: b, Publisher: publisher, Client: client, Assembler: CompositeAssembler{Policy: AssemblyPolicy{MaxChunkRunes: 200}}, Recorder: newTestOperationRecorder()})
	_, err = w.RunOnce(t.Context(), gen, testEmbeddingPassScope())
	require.ErrorIs(t, err, store.ErrConversationPolicyStale)
	assert.Zero(t, client.Calls())
	_, err = w.RunOnce(t.Context(), gen, testEmbeddingPassScope())
	require.NoError(t, err)
	assert.Positive(t, client.Calls(), "ordinary discovery must find promoted low-ID work")
	var stamp int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT embed_gen FROM messages WHERE id=?`, id).Scan(&stamp))
	assert.Equal(t, int64(gen), stamp)
}

type pausedPolicyStampStoreBackend interface {
	WorkStore
	skipStampPolicyStore
	CaptureConversationPolicyWork(ctx context.Context) (context.Context, error)
	ConversationPolicyCleanupPending(ctx context.Context) (int64, bool, error)
	ScanForEmbeddingScoped(ctx context.Context, target int64, afterID int64, limit int, messageTypes []string, sourceIDs []int64) ([]int64, error)
}

type pausedPolicyStampStore struct {
	pausedPolicyStampStoreBackend

	afterStamp func()
}

func (s *pausedPolicyStampStore) SetEmbedGenIfUnchanged(ctx context.Context, items []store.EmbedGenStamp, gen int64) ([]int64, int, error) {
	missed, covered, err := s.pausedPolicyStampStoreBackend.SetEmbedGenIfUnchanged(ctx, items, gen)
	if err == nil && s.afterStamp != nil {
		pause := s.afterStamp
		s.afterStamp = nil
		pause()
	}
	return missed, covered, err
}

func TestWorkerColdPolicyStaleWatermarkAfterPromotion(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "watermark-policy")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "Room")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "message", MessageType: "email", Subject: sql.NullString{String: "Watermark input", Valid: true}})
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	var mainPath string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&mainPath))
	b, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: filepath.Join(t.TempDir(), "vectors.db"), MainPath: mainPath, MainDB: st.DB(), PolicyStore: st, Dimension: 4})
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close()) }()
	gen, err := b.CreateGeneration(t.Context(), "watermark", 4, "")
	require.NoError(t, err)
	wrapped := &pausedPolicyStampStore{pausedPolicyStampStoreBackend: st, afterStamp: func() {
		require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Cold))
		_, err := b.PruneIneligibleEmbeddings(t.Context())
		require.NoError(t, err)
		require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
		_, err = b.PruneIneligibleEmbeddings(t.Context())
		require.NoError(t, err)
	}}
	client := &fakeEmbeddingClient{dim: 4}
	w := NewWorker(WorkerDeps{Store: wrapped, MainDB: st.DB(), Backend: b, VectorsDB: b.DB(), Client: client, BatchSize: 1, Recorder: newTestOperationRecorder()})
	_, err = w.RunOnce(t.Context(), gen, testEmbeddingPassScope())
	require.NoError(t, err)
	watermark, err := w.wm.GetWatermark(t.Context(), gen)
	require.NoError(t, err)
	assert.Zero(t, watermark, "stale advancement must not undo cleanup reset")
	_, err = w.RunOnce(t.Context(), gen, testEmbeddingPassScope())
	require.NoError(t, err)
	assert.Equal(t, 2, client.calls, "ordinary run rediscovers low-ID message")
	var stamp int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT embed_gen FROM messages WHERE id=?`, id).Scan(&stamp))
	assert.Equal(t, int64(gen), stamp)
}

// embedBatchBackend opens a vector backend over st, since embedBatch reads
// saved provider responses before it sends any request.
func embedBatchBackend(t *testing.T, st *store.Store) (*sqlitevec.Backend, vector.GenerationID) {
	t.Helper()
	backend, err := sqlitevec.Open(t.Context(), sqlitevec.Options{
		Path: filepath.Join(t.TempDir(), "vectors.db"), Dimension: 4, MainDB: st.DB(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	gen, err := backend.CreateGeneration(t.Context(), "m", 4, "")
	require.NoError(t, err)
	return backend, gen
}

// A room that changes tier during a request stops the pass on purpose. The
// pass history must record a cancellation, not a provider failure.
func TestWorkerColdPolicyInterruptionIsNotAProviderFailure(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "interrupted-policy")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "Room")
	require.NoError(t, err)
	_, err = st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "message", MessageType: "beeper", Subject: sql.NullString{String: "Interrupted request", Valid: true}})
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	b, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: filepath.Join(t.TempDir(), "vectors.db"), MainDB: st.DB(), PolicyStore: st, Dimension: 4})
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close()) }()
	gen, err := b.CreateGeneration(t.Context(), "interrupted", 4, "")
	require.NoError(t, err)
	client := &fakeEmbeddingClient{dim: 4, preReturn: func() {
		require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Cold))
	}}
	recorder := testutil.NewTestStore(t)
	w := NewWorker(WorkerDeps{Store: st, MainDB: st.DB(), Backend: b, VectorsDB: b.DB(), Client: client, BatchSize: 1, Recorder: operationlog.New(recorder)})
	_, err = w.RunOnce(t.Context(), gen, testEmbeddingPassScope())
	require.ErrorIs(t, err, store.ErrConversationPolicyStale)
	runs := messageEmbeddingOperationRuns(t, recorder)
	require.Len(t, runs, 1)
	assert.Equal(t, operations.StateCancelled, runs[0].State)
	require.NotNil(t, runs[0].Error)
	assert.Equal(t, operations.PublicErrorInvocationCancelled, runs[0].Error.Code)
}

// A downshift drain checkpoints its first singleton with both messages
// attempted. A policy interruption during the second singleton must still
// finish the pass as cancelled rather than leave it running.
func TestWorkerColdPolicyInterruptionAfterCheckpointFinishes(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "checkpointed-policy")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "Room")
	require.NoError(t, err)
	for _, id := range []string{"first", "second"} {
		_, err = st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: id, MessageType: "beeper", Subject: sql.NullString{String: "Checkpointed " + id, Valid: true}})
		require.NoError(t, err)
	}
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Full))
	b, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: filepath.Join(t.TempDir(), "vectors.db"), MainDB: st.DB(), PolicyStore: st, Dimension: 4})
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close()) }()
	gen, err := b.CreateGeneration(t.Context(), "checkpointed", 4, "")
	require.NoError(t, err)
	singletons := 0
	client := &fakeEmbeddingClient{dim: 4, OnEmbed: func(inputs []string) ([][]float32, error) {
		if len(inputs) > 1 {
			return nil, ErrPermanent4xx
		}
		singletons++
		if singletons == 2 {
			require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "room", conversationpolicy.Cold))
		}
		return [][]float32{{1, 0, 0, 0}}, nil
	}}
	recorder := testutil.NewTestStore(t)
	w := NewWorker(WorkerDeps{Store: st, MainDB: st.DB(), Backend: b, VectorsDB: b.DB(), Client: client, BatchSize: 2, Recorder: operationlog.New(recorder)})
	_, err = w.RunOnce(t.Context(), gen, testEmbeddingPassScope())
	require.ErrorIs(t, err, store.ErrConversationPolicyStale)
	runs := messageEmbeddingOperationRuns(t, recorder)
	require.Len(t, runs, 1)
	assert.Equal(t, operations.StateCancelled, runs[0].State, "the pass must finish, not stay running")
}

// Moving a Beeper message between two search-enabled rooms revokes only the
// moved message's former context group: unrelated historical groups stay
// searchable immediately, and an ordinary ContextWorker pass rebuilds the
// former group without the moved message.
func TestContextWorkerFullToFullMovePreservesUnrelatedHistoryAndRebuildsOldBlock(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "move-preserve-history")
	require.NoError(t, err)
	origin, err := st.EnsureConversation(ctx, src.ID, "origin", "Origin room")
	require.NoError(t, err)
	destination, err := st.EnsureConversation(ctx, src.ID, "destination", "Destination room")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "origin", conversationpolicy.Full))
	require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "destination", conversationpolicy.Full))

	day1 := time.Date(2026, 8, 7, 9, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 8, 8, 9, 0, 0, 0, time.UTC)
	seed := func(key string, at time.Time, body string) int64 {
		t.Helper()
		id, err := st.UpsertMessage(&store.Message{
			SourceID: src.ID, ConversationID: origin, SourceMessageID: key,
			MessageType: "beeper", SentAt: sql.NullTime{Time: at, Valid: true},
		})
		require.NoError(t, err)
		require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
		return id
	}
	earlierBlock := seed("earlier-block", day2, "historical earlier block message")
	for i := range chatScopeMaxMessages {
		seed(fmt.Sprintf("pad-%02d", i), day1.Add(time.Duration(i)*time.Minute), "padding history")
	}
	otherDaySameBlock := seed("other-day", day1.Add(2*time.Hour), "historical other day message")
	sibling := seed("sibling", day2, "same window sibling message")
	moved := seed("moved", day2.Add(time.Minute), "moved secret message")
	require.NotEqual(t, chatBlockStart(earlierBlock), chatBlockStart(moved))
	require.Equal(t, chatBlockStart(otherDaySameBlock), chatBlockStart(moved))
	require.Equal(t, chatBlockStart(sibling), chatBlockStart(moved))

	var mainPath string
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&mainPath))
	b, err := sqlitevec.Open(ctx, sqlitevec.Options{
		Path: filepath.Join(t.TempDir(), "vectors.db"), MainPath: mainPath, MainDB: st.DB(), PolicyStore: st, Dimension: 4,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close()) }()
	gen, err := b.CreateGeneration(ctx, "move-preserve", 4, "")
	require.NoError(t, err)
	require.NoError(t, b.ActivateGeneration(ctx, gen, true))

	client := &contextSemanticFake{dim: 4}
	w := NewContextWorker(ContextWorkerDeps{
		Store: st, Backend: b, Publisher: b, Client: client,
		Assembler: CompositeAssembler{
			Policy: AssemblyPolicy{MaxChunkRunes: 200, ChatGap: 30 * time.Minute},
			Chat:   ChatWindowAssembler{Policy: AssemblyPolicy{MaxChunkRunes: 200, ChatGap: 30 * time.Minute}},
		},
		Recorder: newTestOperationRecorder(),
	})
	_, err = w.RunOnce(ctx, gen, testEmbeddingPassScope())
	require.NoError(t, err)

	searchableIDs := func() map[int64]bool {
		t.Helper()
		hits, err := b.Search(ctx, gen, []float32{1, 0, 0, 0}, 200, vector.Filter{})
		require.NoError(t, err)
		got := make(map[int64]bool, len(hits))
		for _, hit := range hits {
			got[hit.MessageID] = true
		}
		return got
	}
	before := searchableIDs()
	require.True(t, before[earlierBlock], "earlier block must be searchable before move")
	require.True(t, before[otherDaySameBlock], "other-day same-block history must be searchable before move")
	require.True(t, before[sibling], "same-window sibling must be searchable before move")
	require.True(t, before[moved], "moved message must be searchable before move")

	// Move between two Full rooms.
	_, err = st.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: destination, SourceMessageID: "moved",
		MessageType: "beeper", SentAt: sql.NullTime{Time: day2.Add(time.Minute), Valid: true},
	})
	require.NoError(t, err)

	// Immediately after the move (before any worker pass), former window
	// neighbors stop matching while unrelated historical groups remain visible.
	afterMove := searchableIDs()
	assert.True(t, afterMove[earlierBlock], "unrelated earlier block stays searchable after move")
	assert.True(t, afterMove[otherDaySameBlock], "unrelated different-day group stays searchable after move")
	assert.False(t, afterMove[sibling], "former same-window sibling is hidden until rebuilt without moved text")

	// An ordinary ContextWorker pass rebuilds the moved message's old and new
	// groups without requiring a daily reconciliation scan.
	_, err = w.RunOnce(ctx, gen, testEmbeddingPassScope())
	require.NoError(t, err)

	afterRebuild := searchableIDs()
	assert.True(t, afterRebuild[earlierBlock], "unrelated earlier block stays searchable after rebuild")
	assert.True(t, afterRebuild[otherDaySameBlock], "unrelated different-day group stays searchable after rebuild")
	assert.True(t, afterRebuild[sibling], "former sibling is restored after ordinary worker pass")
	assert.True(t, afterRebuild[moved], "moved message is searchable in destination after ordinary worker pass")

	docKey := fmt.Sprintf("chat:%d:%s:%d", origin, chatDocumentPolicyVersion, sibling)
	record, err := b.GetDocument(ctx, gen, docKey)
	require.NoError(t, err)
	assert.Equal(t, []int64{sibling}, record.Members, "rebuilt origin window must no longer include moved message")
}

// A UTC-day timestamp correction followed by a move to a Cold room before
// rebuilding must not leave the former day's sibling matching in search, while
// unrelated groups stay searchable and ordinary worker passes restore the
// sibling without the Cold text.
func TestContextWorkerDayCorrectionThenColdMoveHidesFormerSiblingUntilRebuild(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "day-shift-cold-move")
	require.NoError(t, err)
	origin, err := st.EnsureConversation(ctx, src.ID, "origin", "Origin room")
	require.NoError(t, err)
	cold, err := st.EnsureConversation(ctx, src.ID, "cold", "Cold room")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "origin", conversationpolicy.Full))
	require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "cold", conversationpolicy.Cold))

	day1 := time.Date(2026, 8, 7, 23, 50, 0, 0, time.UTC)
	day2 := time.Date(2026, 8, 8, 0, 10, 0, 0, time.UTC)
	seed := func(key string, at time.Time, body string) int64 {
		t.Helper()
		id, err := st.UpsertMessage(&store.Message{
			SourceID: src.ID, ConversationID: origin, SourceMessageID: key,
			MessageType: "beeper", SentAt: sql.NullTime{Time: at, Valid: true},
		})
		require.NoError(t, err)
		require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
		return id
	}
	earlierBlock := seed("earlier-block", day1, "earlier block history")
	for i := range chatScopeMaxMessages {
		seed(fmt.Sprintf("pad-%02d", i), day1.Add(-time.Hour-time.Duration(i)*time.Minute), "padding history")
	}
	sibling := seed("sibling", day1, "day1 sibling")
	moved := seed("moved", day1.Add(time.Minute), "cold secret after move")
	require.NotEqual(t, chatBlockStart(earlierBlock), chatBlockStart(moved))
	require.Equal(t, chatBlockStart(sibling), chatBlockStart(moved))

	var mainPath string
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&mainPath))
	b, err := sqlitevec.Open(ctx, sqlitevec.Options{
		Path: filepath.Join(t.TempDir(), "vectors.db"), MainPath: mainPath, MainDB: st.DB(), PolicyStore: st, Dimension: 4,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close()) }()
	gen, err := b.CreateGeneration(ctx, "day-shift-cold", 4, "")
	require.NoError(t, err)
	require.NoError(t, b.ActivateGeneration(ctx, gen, true))

	w := NewContextWorker(ContextWorkerDeps{
		Store: st, Backend: b, Publisher: b, Client: &contextSemanticFake{dim: 4},
		Assembler: CompositeAssembler{
			Policy: AssemblyPolicy{MaxChunkRunes: 200, ChatGap: 30 * time.Minute},
			Chat:   ChatWindowAssembler{Policy: AssemblyPolicy{MaxChunkRunes: 200, ChatGap: 30 * time.Minute}},
		},
		Recorder: newTestOperationRecorder(),
	})
	_, err = w.RunOnce(ctx, gen, testEmbeddingPassScope())
	require.NoError(t, err)

	searchableIDs := func() map[int64]bool {
		t.Helper()
		hits, err := b.Search(ctx, gen, []float32{1, 0, 0, 0}, 200, vector.Filter{})
		require.NoError(t, err)
		got := make(map[int64]bool, len(hits))
		for _, hit := range hits {
			got[hit.MessageID] = true
		}
		return got
	}
	before := searchableIDs()
	require.True(t, before[earlierBlock])
	require.True(t, before[sibling])
	require.True(t, before[moved])

	// Timestamp correction crosses UTC days, then move to Cold before rebuild.
	_, err = st.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: origin, SourceMessageID: "moved",
		MessageType: "beeper", SentAt: sql.NullTime{Time: day2, Valid: true},
	})
	require.NoError(t, err)
	_, err = st.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: cold, SourceMessageID: "moved",
		MessageType: "beeper", SentAt: sql.NullTime{Time: day2, Valid: true},
	})
	require.NoError(t, err)

	afterMove := searchableIDs()
	assert.True(t, afterMove[earlierBlock], "unrelated earlier block stays searchable")
	assert.False(t, afterMove[sibling], "day1 sibling must not match Cold text before rebuild")
	assert.False(t, afterMove[moved], "Cold message must not match")

	_, err = w.RunOnce(ctx, gen, testEmbeddingPassScope())
	require.NoError(t, err)
	afterRebuild := searchableIDs()
	assert.True(t, afterRebuild[earlierBlock])
	assert.True(t, afterRebuild[sibling], "ordinary worker pass restores day1 sibling without Cold text")
	assert.False(t, afterRebuild[moved])
	docKey := fmt.Sprintf("chat:%d:%s:%d", origin, chatDocumentPolicyVersion, sibling)
	record, err := b.GetDocument(ctx, gen, docKey)
	require.NoError(t, err)
	assert.Equal(t, []int64{sibling}, record.Members)
}

// Scan-and-fill (OpenAI/Kit) workers advance embed_watermark past embedded IDs.
// When a Beeper message moves between two Full rooms or shifts across UTC days,
// its invalidated former siblings must be rediscovered on the very next
// ordinary Worker.RunOnce pass (and after PruneIneligibleEmbeddings resets
// watermarks) without waiting for RunBackstop.
func TestWorkerFullToFullMoveAndDayCorrectionRediscoverInvalidatedSiblings(t *testing.T) {
	cases := []struct {
		name     string
		dayShift bool
		runPrune bool
	}{
		{name: "full to full move before cleanup", dayShift: false, runPrune: false},
		{name: "full to full move after cleanup", dayShift: false, runPrune: true},
		{name: "same room UTC day correction before cleanup", dayShift: true, runPrune: false},
		{name: "same room UTC day correction after cleanup", dayShift: true, runPrune: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st := testutil.NewSQLiteTestStore(t)
			src, err := st.GetOrCreateSource("beeper", "worker-rediscover-"+tc.name)
			require.NoError(t, err)
			origin, err := st.EnsureConversation(ctx, src.ID, "origin", "Origin room")
			require.NoError(t, err)
			destination, err := st.EnsureConversation(ctx, src.ID, "destination", "Destination room")
			require.NoError(t, err)
			require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "origin", conversationpolicy.Full))
			require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "destination", conversationpolicy.Full))
			target, pending, err := st.ConversationPolicyCleanupPending(ctx)
			require.NoError(t, err)
			if pending {
				ack, err := st.AcknowledgeConversationPolicyCleanup(ctx, target)
				require.NoError(t, err)
				require.True(t, ack)
			}

			day1 := time.Date(2026, 8, 7, 23, 50, 0, 0, time.UTC)
			day2 := time.Date(2026, 8, 8, 0, 10, 0, 0, time.UTC)
			seed := func(key string, at time.Time, body string) int64 {
				t.Helper()
				id, err := st.UpsertMessage(&store.Message{
					SourceID: src.ID, ConversationID: origin, SourceMessageID: key,
					MessageType: "beeper", SentAt: sql.NullTime{Time: at, Valid: true},
				})
				require.NoError(t, err)
				require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
				return id
			}
			earlierBlock := seed("earlier-block", day1, "earlier block history")
			for i := range chatScopeMaxMessages {
				seed(fmt.Sprintf("pad-%02d", i), day1.Add(-time.Hour-time.Duration(i)*time.Minute), "padding")
			}
			sibling := seed("sibling", day1, "former neighbor text")
			moved := seed("moved", day1.Add(time.Minute), "moved message text")

			var mainPath string
			require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&mainPath))
			b, err := sqlitevec.Open(ctx, sqlitevec.Options{
				Path: filepath.Join(t.TempDir(), "vectors.db"), MainPath: mainPath, MainDB: st.DB(), PolicyStore: st, Dimension: 4,
			})
			require.NoError(t, err)
			defer func() { require.NoError(t, b.Close()) }()
			gen, err := b.CreateGeneration(ctx, "worker-rediscover", 4, "")
			require.NoError(t, err)
			require.NoError(t, b.ActivateGeneration(ctx, gen, true))

			w := NewWorker(WorkerDeps{
				Store: st, MainDB: st.DB(), Backend: b, VectorsDB: b.DB(),
				Client: &fakeEmbeddingClient{dim: 4}, BatchSize: 64, Recorder: newTestOperationRecorder(),
			})
			_, err = w.RunOnce(ctx, gen, testEmbeddingPassScope())
			require.NoError(t, err)

			wm, err := w.wm.GetWatermark(ctx, gen)
			require.NoError(t, err)
			require.GreaterOrEqual(t, wm, moved, "watermark must advance past sibling and moved")

			searchableIDs := func() map[int64]bool {
				t.Helper()
				hits, err := b.Search(ctx, gen, []float32{1, 0, 0, 0}, 200, vector.Filter{})
				require.NoError(t, err)
				got := make(map[int64]bool, len(hits))
				for _, hit := range hits {
					got[hit.MessageID] = true
				}
				return got
			}
			before := searchableIDs()
			require.True(t, before[earlierBlock])
			require.True(t, before[sibling])
			require.True(t, before[moved])

			if tc.dayShift {
				_, err = st.UpsertMessage(&store.Message{
					SourceID: src.ID, ConversationID: origin, SourceMessageID: "moved",
					MessageType: "beeper", SentAt: sql.NullTime{Time: day2, Valid: true},
				})
			} else {
				_, err = st.UpsertMessage(&store.Message{
					SourceID: src.ID, ConversationID: destination, SourceMessageID: "moved",
					MessageType: "beeper", SentAt: sql.NullTime{Time: day1.Add(time.Minute), Valid: true},
				})
			}
			require.NoError(t, err)

			afterChange := searchableIDs()
			assert.True(t, afterChange[earlierBlock], "unrelated earlier block stays searchable")
			assert.False(t, afterChange[sibling], "invalidated sibling stops matching before re-embedding")

			if tc.runPrune {
				target, pending, err := st.ConversationPolicyCleanupPending(ctx)
				require.NoError(t, err)
				require.True(t, pending)
				_, err = b.PruneIneligibleEmbeddings(ctx)
				require.NoError(t, err)
				ack, err := st.AcknowledgeConversationPolicyCleanup(ctx, target)
				require.NoError(t, err)
				require.True(t, ack)
				wmAfterPrune, err := w.wm.GetWatermark(ctx, gen)
				require.NoError(t, err)
				assert.Zero(t, wmAfterPrune, "cleanup must reset embed_watermark")
			}

			_, err = w.RunOnce(ctx, gen, testEmbeddingPassScope())
			require.NoError(t, err)

			afterRebuild := searchableIDs()
			assert.True(t, afterRebuild[earlierBlock], "unrelated earlier block stays searchable")
			assert.True(t, afterRebuild[sibling], "ordinary Worker.RunOnce pass must rediscover sub-watermark sibling")
			assert.True(t, afterRebuild[moved], "ordinary Worker.RunOnce pass must rediscover moved message")
		})
	}
}
