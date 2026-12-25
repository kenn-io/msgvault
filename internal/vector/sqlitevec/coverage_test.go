//go:build fts5 && sqlite_vec

package sqlitevec

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
)

// TestCoverageSplit_EmbeddedBlankMissing proves the full coverage readout —
// live / embedded / blank / missing — is computed from real state, not
// stubbed. It builds a generation where:
//
//   - two messages are EMBEDDED: they have an actual vector row (Upsert) and
//     are stamped embed_gen=gen (the worker's DONE mark).
//   - two messages are BLANK: stamped embed_gen=gen (terminal DONE) but with
//     NO vector — the empty/unembeddable case the blank count exists to
//     surface (body-extraction-regression detector).
//   - one message is MISSING: never stamped (embed_gen NULL).
//
// It then asserts each leg is the exact expected number, computing the split
// exactly as the CLI does:
//
//	stamped  = CoverageCounts(gen) 2nd value (embed_gen=gen, incl. blanks)
//	embedded = backend.EmbeddedMessageCount(gen)  (COUNT(DISTINCT message_id))
//	blank    = stamped - embedded
//	missing  = CoverageCounts(gen) 4th value
//
// and verifies the load-bearing invariant live == embedded + blank + missing.
func TestCoverageSplit_EmbeddedBlankMissing(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	// A sqlitevec test must use a SQLite main store regardless of
	// MSGVAULT_TEST_DB: the backend's Open-time probes run SQLite-dialect SQL
	// (sqlite_master) against this handle, and in production sqlitevec is only
	// ever paired with a SQLite main store.
	st := testutil.NewSQLiteTestStore(t)

	// Open a sqlitevec backend over the SAME main DB handle. MainPath is
	// only needed for FusedSearch (ATTACH); EmbeddedMessageCount/Upsert work
	// off MainDB + vectors.db alone.
	b, err := openFixtureBackend(ctx, Options{
		Path:      filepath.Join(t.TempDir(), "vectors.db"),
		Dimension: 8,
		MainDB:    st.DB(),
	})
	require.NoError(err, "Open backend")
	t.Cleanup(func() { _ = b.Close() })

	source, err := st.GetOrCreateSource("gmail", "me@example.com")
	require.NoError(err, "GetOrCreateSource")
	convID, err := st.EnsureConversationWithType(source.ID, "conv-1", "email_thread", "Subject")
	require.NoError(err, "EnsureConversationWithType")

	// Create 5 live messages.
	makeMsg := func(srcMsgID string) int64 {
		m := &store.Message{
			SourceID:        source.ID,
			SourceMessageID: srcMsgID,
			ConversationID:  convID,
			MessageType:     "email",
			Subject:         sql.NullString{String: "s-" + srcMsgID, Valid: true},
		}
		id, err := st.UpsertMessage(m)
		require.NoErrorf(err, "UpsertMessage %s", srcMsgID)
		return id
	}
	embeddedA := makeMsg("emb-a")
	embeddedB := makeMsg("emb-b")
	blankA := makeMsg("blank-a")
	blankB := makeMsg("blank-b")
	missing := makeMsg("missing") // never stamped

	gen, err := b.CreateGeneration(ctx, "test-model", 8, "fp")
	require.NoError(err, "CreateGeneration")

	// Embedded messages: real vector rows + stamp.
	vec := func(seed float32) []float32 {
		v := make([]float32, 8)
		v[0] = seed
		return v
	}
	require.NoError(b.Upsert(ctx, gen, []vector.Chunk{
		{MessageID: embeddedA, Vector: vec(1)},
		{MessageID: embeddedB, Vector: vec(2)},
	}), "Upsert embedded vectors")
	require.NoError(st.SetEmbedGen(ctx, []int64{embeddedA, embeddedB}, int64(gen)), "stamp embedded")

	// Blank messages: stamped terminal DONE but NO vector row.
	require.NoError(st.SetEmbedGen(ctx, []int64{blankA, blankB}, int64(gen)), "stamp blank")

	// missing: left with embed_gen NULL — nothing to do.
	_ = missing

	// --- Compute the split exactly as the CLI does. ---
	live, stamped, blankFromStore, missingCount, err := st.CoverageCounts(ctx, int64(gen))
	require.NoError(err, "CoverageCounts")
	embedded, err := b.EmbeddedMessageCount(ctx, gen)
	require.NoError(err, "EmbeddedMessageCount")
	blank := max(stamped-embedded, 0)

	// CoverageCounts' 3rd return is the legacy always-0 stub; the real blank
	// is the display-layer computation. Pin both facts.
	assert.Equal(int64(0), blankFromStore, "CoverageCounts blank stays the 0 stub")

	assert.Equal(int64(5), live, "live = all 5 messages")
	assert.Equal(int64(4), stamped, "stamped = 4 (2 embedded + 2 blank)")
	assert.Equal(int64(2), embedded, "embedded = 2 (distinct message_ids with a vector)")
	assert.Equal(int64(2), blank, "blank = stamped - embedded = 2")
	assert.Equal(int64(1), missingCount, "missing = 1 (never stamped)")

	// The load-bearing invariant.
	assert.Equal(live, embedded+blank+missingCount,
		"invariant: live == embedded + blank + missing")
}

// TestCoverageSplit_NonLiveEmbeddedHoldsInvariant proves the coverage
// invariant survives a message that was EMBEDDED for the generation and
// then went non-live (soft-deleted). Backend.Delete has no production
// callers, so the embedding row survives the soft-delete; an unfiltered
// EmbeddedMessageCount would then count the dead message, making
// embedded > stamped (stamped is live-only), driving blank negative
// (clamped to 0) and breaking live == embedded + blank + missing — with
// EMBEDDED able to exceed LIVE.
//
// With the live-intersected count the dead message drops out of embedded,
// so embedded <= stamped <= live, blank >= 0, and the invariant holds.
func TestCoverageSplit_NonLiveEmbeddedHoldsInvariant(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	// See TestCoverageSplit_EmbeddedBlankMissing: a sqlitevec test must use a
	// SQLite main store regardless of MSGVAULT_TEST_DB.
	st := testutil.NewSQLiteTestStore(t)
	b, err := openFixtureBackend(ctx, Options{
		Path:      filepath.Join(t.TempDir(), "vectors.db"),
		Dimension: 8,
		MainDB:    st.DB(),
	})
	require.NoError(err, "Open backend")
	t.Cleanup(func() { _ = b.Close() })

	source, err := st.GetOrCreateSource("gmail", "me@example.com")
	require.NoError(err, "GetOrCreateSource")
	convID, err := st.EnsureConversationWithType(source.ID, "conv-1", "email_thread", "Subject")
	require.NoError(err, "EnsureConversationWithType")

	makeMsg := func(srcMsgID string) int64 {
		m := &store.Message{
			SourceID:        source.ID,
			SourceMessageID: srcMsgID,
			ConversationID:  convID,
			MessageType:     "email",
			Subject:         sql.NullString{String: "s-" + srcMsgID, Valid: true},
		}
		id, err := st.UpsertMessage(m)
		require.NoErrorf(err, "UpsertMessage %s", srcMsgID)
		return id
	}
	embeddedA := makeMsg("emb-a")
	embeddedB := makeMsg("emb-b")
	missing := makeMsg("missing")

	gen, err := b.CreateGeneration(ctx, "test-model", 8, "fp")
	require.NoError(err, "CreateGeneration")

	vec := func(seed float32) []float32 {
		v := make([]float32, 8)
		v[0] = seed
		return v
	}
	require.NoError(b.Upsert(ctx, gen, []vector.Chunk{
		{MessageID: embeddedA, Vector: vec(1)},
		{MessageID: embeddedB, Vector: vec(2)},
	}), "Upsert embedded vectors")
	require.NoError(st.SetEmbedGen(ctx, []int64{embeddedA, embeddedB}, int64(gen)), "stamp embedded")
	_ = missing

	// Sanity before the soft-delete: both embedded messages are live.
	embeddedBefore, err := b.EmbeddedMessageCount(ctx, gen)
	require.NoError(err, "EmbeddedMessageCount before")
	assert.Equal(int64(2), embeddedBefore, "two live embedded before soft-delete")

	// Soft-delete one EMBEDDED message (deleted_from_source_at) — its
	// embedding row stays behind, but it is no longer a live message.
	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind("UPDATE messages SET deleted_from_source_at = CURRENT_TIMESTAMP WHERE id = ?"),
		embeddedA)
	require.NoError(err, "soft-delete embeddedA")

	// Compute the split exactly as the CLI does.
	live, stamped, _, missingCount, err := st.CoverageCounts(ctx, int64(gen))
	require.NoError(err, "CoverageCounts")
	embedded, err := b.EmbeddedMessageCount(ctx, gen)
	require.NoError(err, "EmbeddedMessageCount after")
	blank := max(stamped-embedded, 0)

	// The dead message must NOT be counted as embedded.
	assert.Equal(int64(1), embedded, "non-live embedded message excluded")
	assert.LessOrEqual(embedded, live, "embedded <= live")
	assert.LessOrEqual(embedded, stamped, "embedded <= stamped")
	assert.GreaterOrEqual(blank, int64(0), "blank >= 0")
	// live = 2 (embeddedB live-embedded + missing live-unstamped).
	assert.Equal(int64(2), live, "live excludes the soft-deleted message")
	// The load-bearing invariant survives the non-live embedded row.
	assert.Equal(live, embedded+blank+missingCount,
		"invariant: live == embedded + blank + missing")
}

func TestCoverageSplit_ScopedEmbeddedHoldsInvariant(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	st := testutil.NewSQLiteTestStore(t)
	b, err := openFixtureBackend(ctx, Options{
		Path:       filepath.Join(t.TempDir(), "vectors.db"),
		Dimension:  8,
		MainDB:     st.DB(),
		BuildScope: vector.NewBuildScope([]string{"sms"}, nil),
	})
	require.NoError(err, "Open backend")
	t.Cleanup(func() { _ = b.Close() })

	source, err := st.GetOrCreateSource("gmail", "me@example.com")
	require.NoError(err, "GetOrCreateSource")
	emailConvID, err := st.EnsureConversationWithType(source.ID, "conv-email", "email_thread", "Email")
	require.NoError(err, "EnsureConversationWithType email")
	smsConvID, err := st.EnsureConversationWithType(source.ID, "conv-sms", "sms_thread", "SMS")
	require.NoError(err, "EnsureConversationWithType sms")

	makeMsg := func(srcMsgID, typ string, convID int64) int64 {
		m := &store.Message{
			SourceID:        source.ID,
			SourceMessageID: srcMsgID,
			ConversationID:  convID,
			MessageType:     typ,
			Subject:         sql.NullString{String: "s-" + srcMsgID, Valid: true},
		}
		id, err := st.UpsertMessage(m)
		require.NoErrorf(err, "UpsertMessage %s", srcMsgID)
		return id
	}
	outOfScopeEmail := makeMsg("email-stamped", "email", emailConvID)
	inScopeSMS := makeMsg("sms-stamped", "sms", smsConvID)

	gen, err := b.CreateGeneration(ctx, "test-model", 8, "fp")
	require.NoError(err, "CreateGeneration")
	require.NoError(b.Upsert(ctx, gen, []vector.Chunk{
		{MessageID: outOfScopeEmail, Vector: []float32{1, 0, 0, 0, 0, 0, 0, 0}},
		{MessageID: inScopeSMS, Vector: []float32{0, 1, 0, 0, 0, 0, 0, 0}},
	}), "Upsert embedded vectors")
	require.NoError(st.SetEmbedGen(ctx, []int64{outOfScopeEmail, inScopeSMS}, int64(gen)), "stamp embedded")

	live, stamped, _, missingCount, err := st.CoverageCountsScoped(ctx, int64(gen), []string{"sms"}, nil)
	require.NoError(err, "CoverageCountsScoped")
	embedded, err := b.EmbeddedMessageCount(ctx, gen)
	require.NoError(err, "EmbeddedMessageCount")
	blank := max(stamped-embedded, 0)

	assert.Equal(int64(1), live, "only sms is in scope")
	assert.Equal(int64(1), stamped, "only scoped stamped messages count")
	assert.Equal(int64(1), embedded, "out-of-scope email vector excluded")
	assert.Equal(int64(0), blank)
	assert.Equal(int64(0), missingCount)
	assert.Equal(live, embedded+blank+missingCount,
		"invariant: live == embedded + blank + missing")
}

func TestFilteredCoverageRequiresLiveGenerationStampAndVector(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	st := testutil.NewSQLiteTestStore(t)
	b, err := openFixtureBackend(ctx, Options{
		Path: filepath.Join(t.TempDir(), "vectors.db"), Dimension: 8, MainDB: st.DB(),
	})
	require.NoError(err)
	t.Cleanup(func() { _ = b.Close() })

	source, err := st.GetOrCreateSource("gmail", "me@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "coverage", "email_thread", "Coverage")
	require.NoError(err)
	makeMessage := func(sourceMessageID string) int64 {
		id, err := st.UpsertMessage(&store.Message{
			SourceID: source.ID, SourceMessageID: sourceMessageID,
			ConversationID: conversationID, MessageType: "email",
		})
		require.NoError(err)
		return id
	}
	valid := makeMessage("valid")
	clearedStamp := makeMessage("cleared-stamp")
	dedupLoser := makeMessage("dedup-loser")
	sourceDeleted := makeMessage("source-deleted")
	wrongGeneration := makeMessage("wrong-generation")
	noVector := makeMessage("no-vector")

	gen, err := b.CreateGeneration(ctx, "test-model", 8, "fp")
	require.NoError(err)
	chunks := make([]vector.Chunk, 0, 5)
	for i, id := range []int64{valid, clearedStamp, dedupLoser, sourceDeleted, wrongGeneration} {
		v := make([]float32, 8)
		v[i] = 1
		chunks = append(chunks, vector.Chunk{MessageID: id, Vector: v})
	}
	require.NoError(b.Upsert(ctx, gen, chunks))
	require.NoError(st.SetEmbedGen(ctx, []int64{valid, dedupLoser, sourceDeleted, noVector}, int64(gen)))
	require.NoError(st.SetEmbedGen(ctx, []int64{wrongGeneration}, int64(gen)+99))
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET deleted_at = CURRENT_TIMESTAMP WHERE id = ?`, dedupLoser)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET deleted_from_source_at = CURRENT_TIMESTAMP WHERE id = ?`, sourceDeleted)
	require.NoError(err)

	count, err := b.EmbeddedMessageCountForIDs(ctx, gen,
		[]int64{valid, clearedStamp, dedupLoser, sourceDeleted, wrongGeneration, noVector})
	require.NoError(err)
	assert.Equal(int64(1), count)

	_, err = b.EmbeddedMessageCountForIDs(ctx, gen, make([]int64, vector.FilteredCoverageBatchSize+1))
	assert.ErrorIs(err, vector.ErrCoverageBatchTooLarge)
}

// TestCoverageSplit_SourceScopedEmbeddedHoldsInvariant mirrors the
// message-type scoped invariant for the account dimension: coverage and the
// embedded split count only the scoped sources, and the activation gate
// ignores out-of-scope messages entirely — a generation covering one account
// activates even while another account's messages are unstamped.
func TestCoverageSplit_SourceScopedEmbeddedHoldsInvariant(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	st := testutil.NewSQLiteTestStore(t)
	srcA, err := st.GetOrCreateSource("gmail", "a@example.com")
	require.NoError(err, "GetOrCreateSource a")
	srcB, err := st.GetOrCreateSource("gmail", "b@example.com")
	require.NoError(err, "GetOrCreateSource b")

	b, err := openFixtureBackend(ctx, Options{
		Path:       filepath.Join(t.TempDir(), "vectors.db"),
		Dimension:  8,
		MainDB:     st.DB(),
		BuildScope: vector.NewBuildScope(nil, []int64{srcB.ID}),
	})
	require.NoError(err, "Open backend")
	t.Cleanup(func() { _ = b.Close() })

	makeMsg := func(src *store.Source, srcMsgID string) int64 {
		convID, err := st.EnsureConversationWithType(src.ID, "conv-"+srcMsgID, "email_thread", "S")
		require.NoError(err, "EnsureConversationWithType")
		id, err := st.UpsertMessage(&store.Message{
			SourceID:        src.ID,
			SourceMessageID: srcMsgID,
			ConversationID:  convID,
			MessageType:     "email",
			Subject:         sql.NullString{String: "s-" + srcMsgID, Valid: true},
		})
		require.NoErrorf(err, "UpsertMessage %s", srcMsgID)
		return id
	}
	outOfScopeA := makeMsg(srcA, "a-unstamped")
	inScopeB := makeMsg(srcB, "b-embedded")

	gen, err := b.CreateGeneration(ctx, "test-model", 8, "fp")
	require.NoError(err, "CreateGeneration")
	require.NoError(b.Upsert(ctx, gen, []vector.Chunk{
		{MessageID: outOfScopeA, Vector: []float32{1, 0, 0, 0, 0, 0, 0, 0}},
		{MessageID: inScopeB, Vector: []float32{0, 1, 0, 0, 0, 0, 0, 0}},
	}), "Upsert embedded vectors")
	require.NoError(st.SetEmbedGen(ctx, []int64{inScopeB}, int64(gen)), "stamp only the in-scope message")

	live, stamped, _, missingCount, err := st.CoverageCountsScoped(ctx, int64(gen), nil, []int64{srcB.ID})
	require.NoError(err, "CoverageCountsScoped")
	embedded, err := b.EmbeddedMessageCount(ctx, gen)
	require.NoError(err, "EmbeddedMessageCount")
	blank := max(stamped-embedded, 0)

	assert.Equal(int64(1), live, "only source B is in scope")
	assert.Equal(int64(1), stamped)
	assert.Equal(int64(1), embedded, "out-of-scope source A vector excluded")
	assert.Equal(int64(0), blank)
	assert.Equal(int64(0), missingCount)
	assert.Equal(live, embedded+blank+missingCount,
		"invariant: live == embedded + blank + missing")

	// The activation gate is source-scoped too: source A's unstamped message
	// must not block activation of the scoped generation.
	require.NoError(b.ActivateGeneration(ctx, gen, false),
		"scoped generation activates with out-of-scope messages unstamped")
}

// TestActivateGeneration_RefusesEmptySourceScope pins the empty-scope
// activation guard: a source scope matching no live messages trivially
// satisfies the no-missing gate, so without the guard every non-forced
// activation path (CLI drain, daemon scheduler, `embeddings activate`)
// would swap in an empty index and retire the serving generation. force
// remains the operator override.
func TestActivateGeneration_RefusesEmptySourceScope(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	st := testutil.NewSQLiteTestStore(t)
	srcA, err := st.GetOrCreateSource("gmail", "a@example.com")
	require.NoError(err, "GetOrCreateSource a")
	srcB, err := st.GetOrCreateSource("gmail", "b@example.com")
	require.NoError(err, "GetOrCreateSource b")

	// Source A holds the archive's only live message; source B — the scoped
	// account — has none (added but never synced).
	convID, err := st.EnsureConversationWithType(srcA.ID, "conv-a", "email_thread", "S")
	require.NoError(err, "EnsureConversationWithType")
	_, err = st.UpsertMessage(&store.Message{
		SourceID:        srcA.ID,
		SourceMessageID: "a-1",
		ConversationID:  convID,
		MessageType:     "email",
		Subject:         sql.NullString{String: "s", Valid: true},
	})
	require.NoError(err, "UpsertMessage")

	b, err := openFixtureBackend(ctx, Options{
		Path:       filepath.Join(t.TempDir(), "vectors.db"),
		Dimension:  8,
		MainDB:     st.DB(),
		BuildScope: vector.NewBuildScope(nil, []int64{srcB.ID}),
	})
	require.NoError(err, "Open backend")
	t.Cleanup(func() { _ = b.Close() })

	serving, err := b.CreateGeneration(ctx, "test-model", 8, "fp-serving")
	require.NoError(err, "CreateGeneration serving")
	require.NoError(b.ActivateGeneration(ctx, serving, true), "force-activate serving generation")

	empty, err := b.CreateGeneration(ctx, "test-model", 8, "fp-empty")
	require.NoError(err, "CreateGeneration empty-scope build")

	err = b.ActivateGeneration(ctx, empty, false)
	require.ErrorIs(err, vector.ErrRefuseActivateEmptyScope,
		"an empty source scope must be refused, not activated as an empty index")

	active, err := b.ActiveGeneration(ctx)
	require.NoError(err, "ActiveGeneration")
	assert.Equal(serving, active.ID, "the serving generation must remain active")

	require.NoError(b.ActivateGeneration(ctx, empty, true), "force overrides the guard")
}

func TestSnapshotCoverageCountsSuppliedIDsWithinBatchLimit(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	mainDB := openMainDBWithOneMessage(t)
	// Message 2 exists and is stamped like the others but is not supplied, so
	// only the supplied-ID filter keeps its vector out of the count.
	_, err := mainDB.ExecContext(t.Context(), `INSERT INTO messages (id) VALUES (2), (3)`)
	require.NoError(err)
	b, err := openFixtureBackend(ctx, Options{Path: filepath.Join(t.TempDir(), "vectors.db"), Dimension: 4, MainDB: mainDB})
	require.NoError(err)
	t.Cleanup(func() { _ = b.Close() })
	gen, err := b.CreateGeneration(ctx, "test-model", 4, "fp")
	require.NoError(err)
	require.NoError(b.Upsert(ctx, gen, []vector.Chunk{
		{MessageID: 1, ChunkIndex: 0, Vector: []float32{1, 0, 0, 0}},
		{MessageID: 1, ChunkIndex: 1, Vector: []float32{0, 1, 0, 0}},
		{MessageID: 2, Vector: []float32{0, 0, 1, 0}},
	}))
	_, err = mainDB.ExecContext(t.Context(), `UPDATE messages SET embed_gen = ? WHERE id IN (1, 2, 3)`, int64(gen))
	require.NoError(err)

	count, err := b.EmbeddedMessageCountForSnapshot(ctx, gen, map[int64]int64{1: 0, 3: 0})
	require.NoError(err)
	assert.Equal(int64(1), count, "a multi-chunk message counts once; unsupplied vectors are ignored")
	count, err = b.EmbeddedMessageCountForSnapshot(ctx, gen, map[int64]int64{1: 0, 2: 0, 3: 0})
	require.NoError(err)
	assert.Equal(int64(2), count, "message 2 counts once it is supplied")

	tooMany := make(map[int64]int64, vector.FilteredCoverageBatchSize+1)
	for id := range int64(vector.FilteredCoverageBatchSize + 1) {
		tooMany[id+1] = 0
	}
	_, err = b.EmbeddedMessageCountForSnapshot(ctx, gen, tooMany)
	assert.ErrorIs(err, vector.ErrCoverageBatchTooLarge)
}

// A coverage batch must probe only its current messages, rather than scanning
// every generation vector and decoding the batch JSON for each one.
func TestFilteredCoverageMaterializesRevisionBatch(t *testing.T) {
	b, st, sourceID, messageID, gen := newPolicyBackend(t)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sourceID, "room", "full"))
	require.NoError(t, b.Upsert(t.Context(), gen, []vector.Chunk{policyChunk(t, st, messageID, unitVec(4, 0))}))
	rows, err := b.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+filteredEmbeddedMessageCountSQL, "[[1,0]]", int64(gen))
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	plan := strings.Join(details, "\n")
	assert.Contains(t, plan, "MATERIALIZE current_revisions")
	assert.Contains(t, plan, "SEARCH e USING INDEX idx_embeddings_gen_msg (generation_id=? AND message_id=?)")
	assert.NotContains(t, plan, "CORRELATED SCALAR SUBQUERY")
}

func TestFilteredCoverageRejectsStaleEmbeddingRevisions(t *testing.T) {
	b, st, sourceID, id, gen := newPolicyBackend(t)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sourceID, "room", "full"))
	chunk := policyChunk(t, st, id, unitVec(4, 0))
	second := chunk
	second.ChunkIndex = 1
	require.NoError(t, b.Upsert(t.Context(), gen, []vector.Chunk{chunk, second}))
	require.NoError(t, st.SetEmbedGen(t.Context(), []int64{id}, int64(gen)))
	snapshotRevision := func() map[int64]int64 {
		var revision int64
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT embedding_revision FROM messages WHERE id=?`), id).Scan(&revision))
		return map[int64]int64{id: revision}
	}
	got, err := b.EmbeddedMessageCountForIDs(t.Context(), gen, []int64{id, id})
	require.NoError(t, err)
	assert.Equal(t, int64(1), got, "chunks and repeated IDs count once")
	got, err = b.EmbeddedMessageCountForSnapshot(t.Context(), gen, snapshotRevision())
	require.NoError(t, err)
	assert.Equal(t, int64(1), got, "chunks count once")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET embedding_revision=embedding_revision+1 WHERE id=?`), id)
	require.NoError(t, err)
	got, err = b.EmbeddedMessageCountForIDs(t.Context(), gen, []int64{id})
	require.NoError(t, err)
	assert.Zero(t, got, "a generation stamp cannot admit vectors from an old revision")
	got, err = b.EmbeddedMessageCountForSnapshot(t.Context(), gen, snapshotRevision())
	require.NoError(t, err)
	assert.Zero(t, got, "a snapshot at a newer revision cannot admit vectors from an old revision")
}
