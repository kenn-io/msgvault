//go:build sqlite_vec

package sqlitevec

import (
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/vector/visual"
)

func TestVisualBackendPublishesOnlyCurrentLiveTokens(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "test@example.com")
	require.NoError(t, err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "visual-backend", "Visual backend")
	require.NoError(t, err)
	f := &storetest.Fixture{T: t, Store: st, Source: source, ConvID: conversationID}
	generation, owner, token := publishVisualVectorOwner(t, f)
	backend, err := openFixtureBackend(t.Context(), Options{
		Path: filepath.Join(t.TempDir(), "vectors.db"), Dimension: 768,
		MainDB: f.Store.DB(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	visualBackend := backend.Visual()

	query := unitVec(visualDimension, 0)
	require.NoError(t, visualBackend.PutUnpublished(t.Context(), visual.VectorToken(token), query))
	require.NoError(t, f.Store.ConsentVisualGeneration(t.Context(), generation.ID, "synthetic-policy-fingerprint"))
	highWater, err := f.Store.AttachmentChangeHighWater(t.Context())
	require.NoError(t, err)
	require.NoError(t, f.Store.AdvanceVisualGenerationSourceFence(t.Context(), generation.ID, highWater))
	_, activateErr := f.Store.ActivateVisualGeneration(t.Context(), generation.ID, highWater)
	require.NoError(t, activateErr)
	hits, err := visualBackend.Search(t.Context(), visual.SearchRequest{
		GenerationID: visual.GenerationID(generation.ID), Vector: query, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, visual.VectorToken(token), hits[0].Token)
	assert.Equal(t, 1, hits[0].Rank)
	matchingParticipant := f.EnsureParticipant("matching-visual@example.test", "Matching", "example.test")
	otherParticipant := f.EnsureParticipant("other-visual@example.test", "Other", "example.test")
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET sender_id = ? WHERE id = ?`), matchingParticipant, owner.MessageID)
	require.NoError(t, err)
	personRequest := visual.SearchRequest{
		GenerationID: visual.GenerationID(generation.ID), Vector: query, Limit: 10,
		Person: &personscope.Scope{
			ParticipantIDs: []int64{matchingParticipant},
			Directions:     []personscope.Direction{personscope.FromPerson},
		},
	}
	personRequest.MIMEPrefix = "video/"
	hits, err = visualBackend.Search(t.Context(), personRequest)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	personRequest.MIMEPrefix = "image/"
	hits, err = visualBackend.Search(t.Context(), personRequest)
	require.NoError(t, err)
	assert.Empty(t, hits)
	personRequest.MIMEPrefix = ""
	personRequest.Person.ParticipantIDs = []int64{otherParticipant}
	hits, err = visualBackend.Search(t.Context(), personRequest)
	require.NoError(t, err)
	assert.Empty(t, hits, "person scope must filter before the nearest-neighbor result window")

	loaded, err := visualBackend.LoadOwnerVector(t.Context(), visual.GenerationID(generation.ID), visual.Owner{
		MessageID: owner.MessageID, BlobHash: owner.BlobHash, MediaInputKey: owner.MediaInputKey,
	})
	require.NoError(t, err)
	assert.Equal(t, query, loaded)

	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET deleted_at = CURRENT_TIMESTAMP WHERE id = ?`), owner.MessageID)
	require.NoError(t, err)
	hits, err = visualBackend.Search(t.Context(), visual.SearchRequest{
		GenerationID: visual.GenerationID(generation.ID), Vector: query, Limit: 10,
	})
	require.NoError(t, err)
	assert.Empty(t, hits)
}

func TestVisualBackendRejectsWrongDimension(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	backend, err := openFixtureBackend(t.Context(), Options{Path: filepath.Join(t.TempDir(), "vectors.db"), Dimension: 768})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	assert.Error(t, backend.Visual().PutUnpublished(t.Context(), "token", []float32{1}))
}

func publishVisualVectorOwner(t *testing.T, f *storetest.Fixture) (store.VisualGeneration, store.VisualOwner, string) {
	t.Helper()
	return publishNamedVisualVectorOwner(t, f, "clip.mp4")
}

func publishNamedVisualVectorOwner(
	t *testing.T, f *storetest.Fixture, filename string,
) (store.VisualGeneration, store.VisualOwner, string) {
	t.Helper()
	consumer, _, err := f.Store.RegisterAttachmentChangeConsumer(t.Context(), "visual-backend-test")
	require.NoError(t, err)
	require.NoError(t, f.Store.CompleteAttachmentChangeReconciliation(t.Context(), consumer.ConsumerKey, consumer.BaselineSequence))
	return publishVisualImage(t, f, filename, "visual-backend", strings.Repeat("b", 64))
}

func publishVisualImage(
	t *testing.T, f *storetest.Fixture, filename, sourceMessageID, hash string,
) (store.VisualGeneration, store.VisualOwner, string) {
	t.Helper()
	messageID := f.CreateMessage(sourceMessageID)
	require.NoError(t, f.Store.UpsertAttachmentRecord(t.Context(), messageID, store.AttachmentWrite{
		Filename: filename, MIMEType: "application/octet-stream", ContentHash: hash,
		StoragePath: hash[:2] + "/" + hash, Size: 10, SourcePartKey: "part:1",
		Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}))
	var attachmentID int64
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT id FROM attachments WHERE message_id = ?`), messageID).Scan(&attachmentID))
	highWater, err := f.Store.AttachmentChangeHighWater(t.Context())
	require.NoError(t, err)
	generation, err := f.Store.EnsureVisualGeneration(t.Context(), store.VisualGenerationSpec{
		Fingerprint: "visual-backend-v1", Model: "voyage-multimodal-3.5", Dimension: visualDimension,
	})
	require.NoError(t, err)
	owner := store.VisualOwner{MessageID: messageID, BlobHash: hash, MediaInputKey: store.VisualOriginalMediaInputKey}
	claim, acquired, err := f.Store.ClaimVisualWork(t.Context(), store.VisualClaimRequest{
		GenerationID: generation.ID, Owner: owner, ProposedRevision: "revision",
		LeaseOwner: "test", Now: time.Now().UTC(), LeaseDuration: time.Minute, SourceFence: highWater,
	})
	require.NoError(t, err)
	require.True(t, acquired)
	token, err := f.Store.PrepareVisualPublication(t.Context(), store.PreparedVisualPublication{
		Claim: claim, RepresentativeAttachmentID: attachmentID,
		Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics,
	})
	require.NoError(t, err)
	require.NoError(t, f.Store.CommitVisualPublication(t.Context(), claim, token))
	return generation, owner, token
}

func TestOpenWithoutTextDimensionSupportsMultimodalOnly(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "test@example.com")
	require.NoError(t, err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "visual-only", "Visual only")
	require.NoError(t, err)
	f := &storetest.Fixture{T: t, Store: st, Source: source, ConvID: conversationID}
	generation, _, token := publishNamedVisualVectorOwner(t, f, "ОТЧЁТ.mp4")

	// A multimodal-only configuration has no text embedding dimension:
	// Open must still migrate and serve the visual backend.
	backend, err := openFixtureBackend(t.Context(), Options{
		Path: filepath.Join(t.TempDir(), "vectors.db"), Dimension: 0,
		MainDB: f.Store.DB(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	visualBackend := backend.Visual()

	query := unitVec(visualDimension, 0)
	require.NoError(t, visualBackend.PutUnpublished(t.Context(), visual.VectorToken(token), query))
	require.NoError(t, f.Store.ConsentVisualGeneration(t.Context(), generation.ID, "synthetic-policy-fingerprint"))
	highWater, err := f.Store.AttachmentChangeHighWater(t.Context())
	require.NoError(t, err)
	require.NoError(t, f.Store.AdvanceVisualGenerationSourceFence(t.Context(), generation.ID, highWater))
	_, activateErr := f.Store.ActivateVisualGeneration(t.Context(), generation.ID, highWater)
	require.NoError(t, activateErr)
	hits, err := visualBackend.Search(t.Context(), visual.SearchRequest{
		GenerationID: visual.GenerationID(generation.ID), Vector: query, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, visual.VectorToken(token), hits[0].Token)

	hits, err = visualBackend.Search(t.Context(), visual.SearchRequest{
		GenerationID: visual.GenerationID(generation.ID), Vector: query, Limit: 10, Filename: "отчет",
	})
	require.NoError(t, err)
	assert.Len(t, hits, 1)
	for _, wildcard := range []string{"отч_т", "от%т"} {
		hits, err = visualBackend.Search(t.Context(), visual.SearchRequest{
			GenerationID: visual.GenerationID(generation.ID), Vector: query, Limit: 10, Filename: wildcard,
		})
		require.NoError(t, err)
		assert.Empty(t, hits, "LIKE wildcard %q must be literal", wildcard)
	}
}

func TestVisualSearchWidensPastDeadVectorClusters(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "test@example.com")
	require.NoError(t, err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "visual-widen", "Visual widen")
	require.NoError(t, err)
	f := &storetest.Fixture{T: t, Store: st, Source: source, ConvID: conversationID}
	generation, _, token := publishVisualVectorOwner(t, f)
	backend, err := openFixtureBackend(t.Context(), Options{
		Path: filepath.Join(t.TempDir(), "vectors.db"), Dimension: 0,
		MainDB: f.Store.DB(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	visualBackend := backend.Visual()

	// More unpublished (dead) vectors than sqlite-vec returns at once sit
	// exactly on the query point; the one live vector is farther away. The
	// search must keep reading past them.
	query := unitVec(visualDimension, 0)
	_, err = backend.db.ExecContext(t.Context(), `
		WITH RECURSIVE dead(id) AS (SELECT 1 UNION ALL SELECT id + 1 FROM dead WHERE id <= ?)
		INSERT INTO visual_vectors (vector_id, vector_token, dimension, created_at)
		SELECT id, 'dead-' || id, ?, 0 FROM dead`, maxVec0KNN, visualDimension)
	require.NoError(t, err)
	_, err = backend.db.ExecContext(t.Context(), `
		INSERT INTO visual_vectors_vec (rowid, embedding) SELECT vector_id, ? FROM visual_vectors`,
		float32SliceBlob(query))
	require.NoError(t, err)
	liveVector := make([]float32, visualDimension)
	liveVector[0], liveVector[1] = 0.8, 0.6
	require.NoError(t, visualBackend.PutUnpublished(t.Context(), visual.VectorToken(token), liveVector))
	require.NoError(t, f.Store.ConsentVisualGeneration(t.Context(), generation.ID, "synthetic-policy-fingerprint"))
	highWater, err := f.Store.AttachmentChangeHighWater(t.Context())
	require.NoError(t, err)
	require.NoError(t, f.Store.AdvanceVisualGenerationSourceFence(t.Context(), generation.ID, highWater))
	_, activateErr := f.Store.ActivateVisualGeneration(t.Context(), generation.ID, highWater)
	require.NoError(t, activateErr)

	hits, err := visualBackend.Search(t.Context(), visual.SearchRequest{
		GenerationID: visual.GenerationID(generation.ID), Vector: query, Limit: 1,
	})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, visual.VectorToken(token), hits[0].Token)
}

func TestVisualSearchReadsMoreThanSQLiteVecReturnsAtOnce(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "test@example.com")
	require.NoError(t, err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "visual-rounds", "Visual rounds")
	require.NoError(t, err)
	f := &storetest.Fixture{T: t, Store: st, Source: source, ConvID: conversationID}
	backend, err := openFixtureBackend(t.Context(), Options{
		Path: filepath.Join(t.TempDir(), "vectors.db"), Dimension: 0, MainDB: f.Store.DB(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	visualBackend := backend.Visual()
	put := func(token string, similarity float64) {
		t.Helper()
		vector := make([]float32, visualDimension)
		vector[0], vector[1] = float32(similarity), float32(math.Sqrt(1-similarity*similarity))
		require.NoError(t, visualBackend.PutUnpublished(t.Context(), visual.VectorToken(token), vector))
	}

	generation, _, first := publishVisualVectorOwner(t, f)
	tokens := []string{first}
	for i := range 6 {
		_, _, token := publishVisualImage(t, f, "clip.mp4", fmt.Sprintf("visual-round-%d", i), strings.Repeat(strconv.Itoa(i), 64))
		tokens = append(tokens, token)
	}
	// The same picture in several messages scores the same, and pages order
	// such ties by token. Enough dead vectors tie with them that a batch ends
	// inside the tie, whichever end of it sqlite-vec leaves out.
	tied := tokens[2:6]
	slices.Sort(tied)
	put(tokens[0], 0.9)
	put(tokens[1], 0.8)
	put(tied[2], 0.7)
	put(tied[0], 0.7)
	for i := range 60 {
		put(fmt.Sprintf("dead-%d", i), 0.7)
	}
	put(tied[3], 0.7)
	put(tied[1], 0.7)
	put(tokens[6], 0.5)
	require.NoError(t, f.Store.ConsentVisualGeneration(t.Context(), generation.ID, "synthetic-policy-fingerprint"))
	highWater, err := f.Store.AttachmentChangeHighWater(t.Context())
	require.NoError(t, err)
	require.NoError(t, f.Store.AdvanceVisualGenerationSourceFence(t.Context(), generation.ID, highWater))
	_, err = f.Store.ActivateVisualGeneration(t.Context(), generation.ID, highWater)
	require.NoError(t, err)

	for _, batch := range []int{2, 64} {
		backend.maxVec0KNN = batch
		for _, limit := range []int{1, 2, 3, 10} {
			request := visual.SearchRequest{
				GenerationID: visual.GenerationID(generation.ID), Vector: unitVec(visualDimension, 0), Limit: limit,
			}
			var got []string
			for len(got) <= len(tokens) {
				hits, err := visualBackend.Search(t.Context(), request)
				require.NoError(t, err)
				if len(hits) == 0 {
					break
				}
				require.LessOrEqual(t, len(hits), limit)
				for _, hit := range hits {
					got = append(got, string(hit.Token))
				}
				last := hits[len(hits)-1]
				request.AfterScore, request.AfterToken = &last.Score, last.Token
			}
			assert.Equal(t, tokens, got, "batches of %d, pages of %d", batch, limit)
		}
	}
}

func TestVisualPersonFilterCoversLegacyFromRecipientSenders(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "test@example.com")
	require.NoError(t, err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "visual-legacy-sender", "Legacy sender")
	require.NoError(t, err)
	f := &storetest.Fixture{T: t, Store: st, Source: source, ConvID: conversationID}
	generation, owner, token := publishVisualVectorOwner(t, f)

	// Legacy import shape: sender_id is NULL and the sender exists only as
	// a 'from' recipient row.
	participantID, err := st.EnsureParticipant("legacy-sender@example.com", "Legacy Sender", "example.com")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(participantID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sender_id = NULL WHERE id = ?`), owner.MessageID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO message_recipients (message_id, participant_id, recipient_type)
		VALUES (?, ?, 'from')`), owner.MessageID, participantID)
	require.NoError(t, err)

	backend, err := openFixtureBackend(t.Context(), Options{
		Path: filepath.Join(t.TempDir(), "vectors.db"), Dimension: 0,
		MainDB: st.DB(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	visualBackend := backend.Visual()
	query := unitVec(visualDimension, 0)
	require.NoError(t, visualBackend.PutUnpublished(t.Context(), visual.VectorToken(token), query))
	require.NoError(t, st.ConsentVisualGeneration(t.Context(), generation.ID, "synthetic-policy-fingerprint"))
	highWater, err := st.AttachmentChangeHighWater(t.Context())
	require.NoError(t, err)
	require.NoError(t, st.AdvanceVisualGenerationSourceFence(t.Context(), generation.ID, highWater))
	_, activateErr := st.ActivateVisualGeneration(t.Context(), generation.ID, highWater)
	require.NoError(t, activateErr)

	hits, err := visualBackend.Search(t.Context(), visual.SearchRequest{
		GenerationID: visual.GenerationID(generation.ID), Vector: query, Limit: 10,
		Person: &personscope.Scope{
			ParticipantIDs: person.ParticipantIDs,
			Directions:     []personscope.Direction{personscope.FromPerson},
		},
	})
	require.NoError(t, err)
	require.Len(t, hits, 1, "the from-recipient fallback must match legacy senders")
	assert.Equal(t, visual.VectorToken(token), hits[0].Token)
}
