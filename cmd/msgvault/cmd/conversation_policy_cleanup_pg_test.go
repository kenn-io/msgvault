//go:build pgvector

package cmd

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/pgvector"
)

func TestConversationPolicyCleanupPostgresUsesActualArchiveTransaction(t *testing.T) {
	f, ctx := policyCleanupCommandFixture(t)
	if !f.Store.IsPostgreSQL() {
		t.Skip("requires scratch PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cfg := invocationFromContext(ctx).cfg
	cfg.Vector.Enabled = false
	f.Store.DB().SetMaxOpenConns(1)
	require.NoError(t, f.Store.SetConversationPolicyOverride(ctx, f.Source.ID, "default-thread", conversationpolicy.Cold))
	lanes, closeLanes, err := openConversationPolicyCleanupLanes(ctx, f.Store)
	require.NoError(t, err)
	require.True(t, lanes.nativeMissing)
	require.NoError(t, reconcileConversationPolicyCleanup(ctx, f.Store, lanes))
	require.NoError(t, closeLanes())
	present, err := f.Store.ConversationPolicyNativeVectorsPresent(ctx)
	require.NoError(t, err)
	assert.False(t, present, "missing-schema cleanup creates no native tables")
	native, err := pgvector.Open(ctx, pgvector.Options{DB: f.Store.DB(), PolicyStore: f.Store, Dimension: 3})
	require.NoError(t, err)
	require.NoError(t, f.Store.SetConversationPolicyOverride(ctx, f.Source.ID, "default-thread", conversationpolicy.Full))
	message := f.CreateMessage("pg-cleanup")
	generation, err := native.CreateGeneration(ctx, "synthetic", 3, "")
	require.NoError(t, err)
	require.NoError(t, native.Upsert(ctx, generation, []vector.Chunk{{MessageID: message, Vector: []float32{1, 0, 0}}}))
	require.NoError(t, f.Store.SetConversationPolicyOverride(ctx, f.Source.ID, "default-thread", conversationpolicy.Cold))
	lanes, closeLanes, err = openConversationPolicyCleanupLanes(ctx, f.Store)
	require.NoError(t, err)
	require.False(t, lanes.nativeMissing)
	require.NoError(t, reconcileConversationPolicyCleanup(ctx, f.Store, lanes))
	require.NoError(t, closeLanes())
	var count int
	require.NoError(t, f.Store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM embeddings`).Scan(&count))
	assert.Zero(t, count)
	_, pending, err := f.Store.ConversationPolicyCleanupPending(ctx)
	require.NoError(t, err)
	assert.False(t, pending)
}

func TestConversationPolicyCleanupPostgresOlderVectorSchema(t *testing.T) {
	f, ctx := policyCleanupCommandFixture(t)
	if !f.Store.IsPostgreSQL() {
		t.Skip("requires scratch PostgreSQL")
	}
	invocationFromContext(ctx).cfg.Vector.Enabled = false
	cold := f.CreateMessage("cold")
	room, err := f.Store.EnsureConversation(ctx, f.Source.ID, "full-thread", "Full Thread")
	require.NoError(t, err)
	full, err := f.Store.UpsertMessage(&store.Message{SourceID: f.Source.ID, ConversationID: room, SourceMessageID: "full", MessageType: "email"})
	require.NoError(t, err)
	require.NoError(t, f.Store.SetConversationPolicyOverride(ctx, f.Source.ID, "full-thread", conversationpolicy.Full))
	native, err := pgvector.Open(ctx, pgvector.Options{DB: f.Store.DB(), PolicyStore: f.Store, Dimension: 3})
	require.NoError(t, err)
	t.Cleanup(func() { _ = native.Close() })
	generation, err := native.CreateGeneration(ctx, "synthetic", 3, "")
	require.NoError(t, err)
	require.NoError(t, native.Upsert(ctx, generation, []vector.Chunk{{MessageID: cold, Vector: []float32{1, 0, 0}}, {MessageID: full, Vector: []float32{0, 1, 0}}}))
	visualGen, err := f.Store.EnsureVisualGeneration(ctx, store.VisualGenerationSpec{Fingerprint: "legacy-visual", Model: "synthetic", Dimension: 1024})
	require.NoError(t, err)
	consumer, _, err := f.Store.RegisterAttachmentChangeConsumer(ctx, "visual/legacy")
	require.NoError(t, err)
	require.NoError(t, f.Store.CompleteAttachmentChangeReconciliation(ctx, consumer.ConsumerKey, consumer.BaselineSequence))
	hash := strings.Repeat("c", 64)
	require.NoError(t, f.Store.UpsertAttachmentRecord(ctx, full, store.AttachmentWrite{Filename: "image.png", MIMEType: "image/png", ContentHash: hash, StoragePath: hash[:2] + "/" + hash, Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics, SourcePartKey: "image"}))
	var attachment int64
	require.NoError(t, f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(`SELECT id FROM attachments WHERE message_id=?`), full).Scan(&attachment))
	changes, err := f.Store.ListAttachmentChanges(ctx, consumer.ConsumerKey, 10)
	require.NoError(t, err)
	require.NotEmpty(t, changes)
	owner := store.VisualOwner{MessageID: full, BlobHash: hash, MediaInputKey: "original"}
	claim, acquired, err := f.Store.ClaimVisualWork(ctx, store.VisualClaimRequest{GenerationID: visualGen.ID, Owner: owner, ProposedRevision: "original", LeaseOwner: "worker", Now: time.Now().UTC(), LeaseDuration: time.Minute, SourceFence: changes[len(changes)-1].Sequence})
	require.NoError(t, err)
	require.True(t, acquired)
	token, err := f.Store.PrepareVisualPublication(ctx, store.PreparedVisualPublication{Claim: claim, RepresentativeAttachmentID: attachment, Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics})
	require.NoError(t, err)
	require.NoError(t, f.Store.CommitVisualPublication(ctx, claim, token))
	require.NoError(t, f.Store.SetConversationPolicyOverride(ctx, f.Source.ID, "default-thread", conversationpolicy.Cold))
	_, err = f.Store.DB().ExecContext(ctx, `DROP TABLE person_embeddings, visual_vectors, embedding_checkpoints`)
	require.NoError(t, err)
	lanes, closeLanes, err := openConversationPolicyCleanupLanes(ctx, f.Store)
	require.NoError(t, err)
	defer func() { _ = closeLanes() }()
	require.NoError(t, reconcileConversationPolicyCleanup(ctx, f.Store, lanes))
	publication, err := f.Store.GetVisualPublication(ctx, visualGen.ID, owner)
	require.NoError(t, err)
	assert.Empty(t, publication.CurrentVectorToken)
	var coldCount, fullCount, generationCount, tables int
	require.NoError(t, f.Store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE message_id = $1), COUNT(*) FILTER (WHERE message_id = $2) FROM embeddings`, cold, full).Scan(&coldCount, &fullCount))
	assert.Zero(t, coldCount)
	assert.Equal(t, 1, fullCount)
	require.NoError(t, f.Store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM index_generations`).Scan(&generationCount))
	assert.Equal(t, 1, generationCount)
	require.NoError(t, f.Store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM (VALUES (to_regclass('person_embeddings')), (to_regclass('visual_vectors')), (to_regclass('embedding_checkpoints'))) AS native(name) WHERE name IS NOT NULL`).Scan(&tables))
	assert.Zero(t, tables)
	_, pending, err := f.Store.ConversationPolicyCleanupPending(ctx)
	require.NoError(t, err)
	assert.False(t, pending)
}

func TestConversationPolicyCleanupPostgresWithConcurrentVectorRead(t *testing.T) {
	f, ctx := policyCleanupCommandFixture(t)
	if !f.Store.IsPostgreSQL() {
		t.Skip("requires scratch PostgreSQL")
	}
	native, err := pgvector.Open(ctx, pgvector.Options{DB: f.Store.DB(), PolicyStore: f.Store, Dimension: 3})
	require.NoError(t, err)
	t.Cleanup(func() { _ = native.Close() })
	message := f.CreateMessage("cold")
	gen, err := native.CreateGeneration(ctx, "synthetic", 3, "")
	require.NoError(t, err)
	require.NoError(t, native.Upsert(ctx, gen, []vector.Chunk{{MessageID: message, Vector: []float32{1, 0, 0}}}))
	require.NoError(t, f.Store.SetConversationPolicyOverride(ctx, f.Source.ID, "default-thread", conversationpolicy.Cold))
	_, err = f.Store.DB().ExecContext(ctx, `DROP TABLE person_embeddings, visual_vectors, embedding_checkpoints`)
	require.NoError(t, err)
	tx, err := f.Store.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	var count int
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM embeddings`).Scan(&count))
	require.Equal(t, 1, count)
	cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	lanes, closeLanes, err := openConversationPolicyCleanupLanes(cleanupCtx, f.Store)
	require.NoError(t, err)
	defer func() { _ = closeLanes() }()
	require.NoError(t, reconcileConversationPolicyCleanup(cleanupCtx, f.Store, lanes))
	require.NoError(t, tx.Commit())
	require.NoError(t, f.Store.DB().QueryRowContext(ctx, `SELECT count(*) FROM embeddings`).Scan(&count))
	assert.Zero(t, count)
	var peopleExist bool
	require.NoError(t, f.Store.DB().QueryRowContext(ctx, `SELECT to_regclass('person_embeddings') IS NOT NULL`).Scan(&peopleExist))
	assert.False(t, peopleExist)
}

func TestConversationPolicyRuntimePostgresCleanupWithoutVectorClient(t *testing.T) {
	st, cfg, ctx, room := policyRuntimeFixture(t)
	if !st.IsPostgreSQL() {
		t.Skip("requires scratch PostgreSQL with pgvector")
	}
	now := time.Now().UTC()
	st.DB().SetMaxOpenConns(1)
	message, err := st.UpsertMessage(&store.Message{SourceID: 1, ConversationID: room, SourceMessageID: "native-own", MessageType: "beeper", IsFromMe: true, SentAt: sql.NullTime{Time: now, Valid: true}})
	require.NoError(t, err)
	require.NoError(t, initializeConversationPolicy(ctx, st, cfg, now))
	native, err := pgvector.Open(ctx, pgvector.Options{DB: st.DB(), PolicyStore: st, Dimension: 3})
	require.NoError(t, err)
	defer func() { _ = native.Close() }()
	generation, err := native.CreateGeneration(ctx, "synthetic", 3, "")
	require.NoError(t, err)
	require.NoError(t, native.Upsert(ctx, generation, []vector.Chunk{{MessageID: message, Vector: []float32{1, 0, 0}}}))
	ticks := make(chan time.Time)
	observed := make(chan error, 1)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runConversationPolicyRuntime(ctx, st, nil, currentConversationPolicySettingsSource(invocationFromContext(ctx)), ticks, nil, func(err error) { observed <- err })
	}()
	ticks <- now.Add(24*time.Hour + time.Minute)
	select {
	case err := <-observed:
		require.NoError(t, err)
	case <-time.After(120 * time.Second):
		require.FailNow(t, "policy pass did not finish")
	}
	cancel()
	<-done
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embeddings`).Scan(&count))
	assert.Zero(t, count)
	_, pending, err := st.ConversationPolicyCleanupPending(t.Context())
	require.NoError(t, err)
	assert.False(t, pending)
}
