//go:build sqlite_vec

package sqlitevec

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
)

// embedGenOf reads embed_gen for a message, reporting the value and whether
// it is NULL.
func embedGenOf(t *testing.T, db *sql.DB, id int64) (val int64, isNull bool) {
	t.Helper()
	var v sql.NullInt64
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT embed_gen FROM messages WHERE id = ?`, id).Scan(&v))
	return v.Int64, !v.Valid
}

// seedEmbeddedMain builds a real main DB with one live message, opens a
// writable backend, creates+activates a generation with an embedding for
// message 1, then simulates the pre-upgrade state: embed_gen NULL and the
// backfill ledger cleared. It returns the closed paths and the (still open)
// rw store so the caller can drive a fresh Open. The rw store/backend are
// closed before returning so a subsequent Open holds the only handles.
func seedEmbeddedMain(ctx context.Context, t *testing.T) (mainPath, vecPath string) {
	t.Helper()
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	dir := t.TempDir()
	mainPath = filepath.Join(dir, "msgvault.db")
	vecPath = filepath.Join(dir, "vectors.db")

	s, err := store.OpenContext(ctx, mainPath)
	require.NoError(t, err, "store.Open (rw)")
	require.NoError(t, s.InitSchemaContext(ctx), "InitSchema")
	_, err = s.DB().ExecContext(ctx, `
INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'me@example.com');
INSERT INTO conversations (id, source_id, conversation_type) VALUES (1, 1, 'email_thread');
INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type)
VALUES (1, 1, 1, 'm1', 'email');
`)
	require.NoError(t, err, "seed message")

	rw, err := openFixtureBackend(ctx, Options{
		Path: vecPath, MainPath: mainPath, Dimension: 4, MainDB: s.DB(),
	})
	require.NoError(t, err, "rw backend Open")
	gen, err := rw.CreateGeneration(ctx, "model", 4, "model:4")
	require.NoError(t, err, "CreateGeneration")
	require.NoError(t, rw.Upsert(ctx, gen, vectorChunkOne()), "Upsert")
	require.NoError(t, rw.ActivateGeneration(ctx, gen, true), "Activate")
	require.NoError(t, rw.Close(), "close rw backend")

	// Simulate the pre-upgrade state: embed_gen NULL, ledger cleared. A
	// write-path Open would now stamp embed_gen=active and mark the ledger.
	_, err = s.DB().ExecContext(ctx, `UPDATE messages SET embed_gen = NULL`)
	require.NoError(t, err, "reset embed_gen")
	_, err = s.DB().ExecContext(ctx, `DELETE FROM applied_migrations WHERE name = ?`, embedGenBackfillMigration)
	require.NoError(t, err, "clear ledger")
	require.NoError(t, s.Close(), "close rw store")

	return mainPath, vecPath
}

// TestBackfillEmbedGen_StampAndMarkAtomic_RollbackOnMarkFailure is the
// regression guard for Codex 129d #2/#3: the embed_gen stamp UPDATE and the
// applied_migrations ledger mark must be ONE atomic transaction.
//
// Fault injection: a BEFORE INSERT trigger on applied_migrations RAISE(ABORT)s
// when the backfill ledger row is inserted. RAISE(ABORT) errors even under
// INSERT OR IGNORE, so the ledger-mark step fails AFTER the embed_gen UPDATE
// has run inside the same tx. If the two are atomic, the UPDATE must be ROLLED
// BACK (embed_gen stays NULL) and the ledger must stay UNMARKED — leaving the
// DB exactly pre-backfill so a later clean Open re-runs and completes.
func TestBackfillEmbedGen_StampAndMarkAtomic_RollbackOnMarkFailure(t *testing.T) {
	assert := assert.New(
		t,
	)
	require := require.New(t)
	require.NoError(
		RegisterExtension(), "RegisterExtension")

	ctx := t.Context()
	mainPath, vecPath := seedEmbeddedMain(ctx, t)

	// Reopen the main DB read-write and install a fault that makes ONLY the
	// ledger mark fail. The embed_gen UPDATE on messages still succeeds, so a
	// non-atomic implementation would leave embed_gen stamped while the ledger
	// stays unmarked.
	s, err := store.Open(mainPath)
	require.NoError(
		err, "reopen main rw")

	defer func() { _ = s.Close() }()
	_, err = s.DB().ExecContext(t.Context(), `UPDATE messages SET embedding_revision = 1, embed_gen = NULL WHERE id = 1`)
	require.NoError(err, "simulate the pre-backfill revision baseline")
	_, err = s.DB().ExecContext(t.Context(), `CREATE TRIGGER zz_fail_backfill_mark
		BEFORE INSERT ON applied_migrations
		WHEN NEW.name = '`+embedGenBackfillMigration+`'
		BEGIN SELECT RAISE(ABORT, 'injected backfill mark failure'); END;`)
	require.NoError(
		err, "install fault trigger")

	b, err := openFixtureBackend(ctx, Options{
		Path: vecPath, MainPath: mainPath, Dimension: 4, MainDB: s.DB(),
	})
	// Open runs the backfill; the injected mark failure must surface as an
	// error from Open (the tx rolls back).
	if b != nil {
		t.Cleanup(func() { _ = b.Close() })
	}
	require.Error(err, "Open must surface the injected ledger-mark failure")
	assert.Contains(err.Error(), "injected backfill mark failure")

	// Atomicity: the embed_gen stamp must have been ROLLED BACK with the
	// failed mark — stamp NOT applied, ledger NOT marked.
	_, isNull := embedGenOf(t, s.DB(), 1)
	assert.True(isNull,
		"embed_gen must be rolled back to NULL when the ledger mark fails (atomic)")
	var revision int64
	require.NoError(s.DB().QueryRowContext(t.Context(), `SELECT embedding_revision FROM messages WHERE id = 1`).Scan(&revision))
	assert.Equal(int64(1), revision,
		"revision baseline restoration must roll back with the failed backfill")
	assert.False(backfillLedgerMarked(t, s.DB()),
		"ledger must stay unmarked when the backfill tx rolls back")

	// Recovery: remove the fault and re-Open. The migration was never marked,
	// so the one-time backfill re-runs cleanly and now completes — both the
	// stamp and the mark land.
	_, err = s.DB().ExecContext(t.Context(), `DROP TRIGGER zz_fail_backfill_mark`)
	require.NoError(
		err, "drop fault trigger")

	b2, err := openFixtureBackend(ctx, Options{
		Path: vecPath, MainPath: mainPath, Dimension: 4, MainDB: s.DB(),
	})
	require.NoError(
		err, "clean re-Open must succeed (backfill re-runs)")

	t.Cleanup(func() { _ = b2.Close() })

	_, isNull = embedGenOf(t, s.DB(), 1)
	assert.False(isNull, "embed_gen stamped after clean re-Open")
	require.NoError(s.DB().QueryRowContext(t.Context(), `SELECT embedding_revision FROM messages WHERE id = 1`).Scan(&revision))
	assert.Zero(revision, "revision baseline restored when the clean backfill commits")
	assert.True(backfillLedgerMarked(t, s.DB()),
		"ledger marked after clean re-Open")
}

// TestBackfillEmbedGen_StampAndMarkAtomic_BothPresentOnSuccess is the positive
// companion: a successful backfill leaves BOTH the embed_gen stamp and the
// ledger mark present (the all-or-nothing tx committed both).
func TestBackfillEmbedGen_StampAndMarkAtomic_BothPresentOnSuccess(t *testing.T) {
	assert := assert.New(
		t,
	)
	require := require.New(t)
	require.NoError(
		RegisterExtension(), "RegisterExtension")

	ctx := t.Context()
	mainPath, vecPath := seedEmbeddedMain(ctx, t)

	s, err := store.Open(mainPath)
	require.NoError(
		err, "reopen main rw")

	defer func() { _ = s.Close() }()

	b, err := openFixtureBackend(ctx, Options{
		Path: vecPath, MainPath: mainPath, Dimension: 4, MainDB: s.DB(),
	})
	require.NoError(
		err, "Open (runs backfill)")

	t.Cleanup(func() { _ = b.Close() })

	// Both committed together.
	v, isNull := embedGenOf(t, s.DB(), 1)
	require.False(isNull, "embed_gen stamped after successful backfill")
	assert.Positive(v, "embed_gen references the active generation")
	assert.True(backfillLedgerMarked(t, s.DB()),
		"ledger marked after successful backfill")
}

func TestBackfillEmbedGenPreservesLegacyCurrentVector(t *testing.T) {
	require := require.New(t)
	assertions := assert.New(t)
	require.NoError(RegisterExtension())
	ctx := t.Context()
	mainPath, vecPath := seedEmbeddedMain(ctx, t)

	s, err := store.Open(mainPath)
	require.NoError(err)
	t.Cleanup(func() { _ = s.Close() })
	// Simulate the store's upgrade baseline: legacy messages with no embed_gen
	// stamp are advanced to revision 1 even though their current active vectors
	// still carry revision 0.
	_, err = s.DB().ExecContext(t.Context(), `UPDATE messages SET embedding_revision = 1, embed_gen = NULL WHERE id = 1`)
	require.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), `DELETE FROM applied_migrations WHERE name = ?`, embedGenBackfillMigration)
	require.NoError(err)

	b, err := openFixtureBackend(ctx, Options{
		PolicyStore: s, Path: vecPath, MainPath: mainPath, Dimension: 4, MainDB: s.DB(),
	})
	require.NoError(err)
	t.Cleanup(func() { _ = b.Close() })

	var messageRevision int64
	require.NoError(s.DB().QueryRowContext(t.Context(), `SELECT embedding_revision FROM messages WHERE id = 1`).Scan(&messageRevision))
	assertions.Zero(messageRevision, "a current legacy vector restores the artificial baseline revision")
	gen, isNull := embedGenOf(t, s.DB(), 1)
	assertions.False(isNull, "the current legacy vector must be marked covered")
	active, err := b.ActiveGeneration(ctx)
	require.NoError(err)
	assertions.Equal(int64(active.ID), gen)
	hits, err := b.Search(ctx, active.ID, []float32{0, 0, 0, 1}, 10, vector.Filter{})
	require.NoError(err)
	require.Len(hits, 1, "the legacy vector remains searchable")
	assertions.Equal(int64(1), hits[0].MessageID)

	// A real post-upgrade input change advances past the artificial baseline.
	// Its old revision-zero vector must remain hidden and eligible for rebuild.
	_, err = s.DB().ExecContext(t.Context(), `UPDATE messages SET embedding_revision = 2, embed_gen = NULL WHERE id = 1`)
	require.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), `DELETE FROM applied_migrations WHERE name = ?`, embedGenBackfillMigration)
	require.NoError(err)
	require.NoError(b.BackfillEmbedGenForUpgrade(ctx))
	_, isNull = embedGenOf(t, s.DB(), 1)
	assertions.True(isNull, "a vector older than a real input revision stays uncovered")
	hits, err = b.Search(ctx, active.ID, []float32{0, 0, 0, 1}, 10, vector.Filter{})
	require.NoError(err)
	assertions.Empty(hits, "a vector older than a real input revision stays hidden from search")
	stats, err := b.Stats(ctx, active.ID)
	require.NoError(err)
	assertions.Equal(int64(1), stats.PendingCount, "the mismatched vector remains eligible for a backstop rebuild")
}

// TestBackfillEmbedGen_PreservesActiveGenPendingReembedSignal is the SQLite
// regression guard for the pending-signal preservation case: the one-time
// upgrade backfill must NOT stamp embed_gen=active on a message that carried an
// active-gen pending_embeddings row (the OLD re-embed flag), even though it has
// an active-gen embedding. Such a message had a STALE embedding queued for
// re-embed (old repair-encoding re-enqueued it); stamping it "covered" would
// leave it permanently stale. It must end embed_gen=NULL so scan-and-fill
// re-embeds it, while a normal embedded message with no pending row ends
// embed_gen=active. pending_embeddings (in vectors.db) is dropped by Open after.
func TestBackfillEmbedGen_PreservesActiveGenPendingReembedSignal(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	assert := assert.New(
		t,
	)
	require := require.New(t)
	require.NoError(
		RegisterExtension(), "RegisterExtension")

	ctx := t.Context()

	dir := t.TempDir()
	mainPath := filepath.Join(dir, "msgvault.db")
	vecPath := filepath.Join(dir, "vectors.db")

	// Real main DB with two live messages. Close the store via t.Cleanup
	// (registered before the backend's, so LIFO closes the store LAST, after
	// the backend that borrows s.DB()) — otherwise the open msgvault.db handle
	// blocks t.TempDir() cleanup on Windows.
	s, err := store.Open(mainPath)
	require.NoError(
		err, "store.Open (rw)")

	t.Cleanup(func() { _ = s.Close() })
	require.NoError(
		s.InitSchema(), "InitSchema")

	_, err = s.DB().ExecContext(t.Context(), `
INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'me@example.com');
INSERT INTO conversations (id, source_id, conversation_type) VALUES (1, 1, 'email_thread');
INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type)
VALUES (1, 1, 1, 'm1', 'email'), (2, 1, 1, 'm2', 'email');
`)
	require.NoError(
		err, "seed messages")

	rw, err := openFixtureBackend(ctx, Options{
		Path: vecPath, MainPath: mainPath, Dimension: 4, MainDB: s.DB(),
	})
	require.NoError(
		err, "rw backend Open")

	gen, err := rw.CreateGeneration(ctx, "model", 4, "model:4")
	require.NoError(
		err, "CreateGeneration")

	require.NoError(

		rw.Upsert(ctx, gen, []vector.Chunk{
			{MessageID: 1, ChunkIndex: 0, Vector: []float32{0, 0, 0, 1}},
			{MessageID: 2, ChunkIndex: 0, Vector: []float32{0, 0, 1, 0}},
		}), "Upsert")

	require.NoError(
		rw.ActivateGeneration(ctx, gen, true), "Activate")

	// Reconstruct the OLD-state precondition inside vectors.db: pending_embeddings
	// exists with an active-gen row for msg 1 ONLY (msg 1 was re-enqueued for
	// re-embed while still holding its stale active-gen embedding).
	_, err = rw.DB().ExecContext(ctx, `CREATE TABLE pending_embeddings (
		generation_id INTEGER NOT NULL,
		message_id    INTEGER NOT NULL
	)`)
	require.NoError(
		err, "create legacy pending_embeddings")

	_, err = rw.DB().ExecContext(ctx,
		`INSERT INTO pending_embeddings (generation_id, message_id) VALUES (?, 1)`, int64(gen))
	require.NoError(
		err, "seed active-gen pending row for msg 1")

	require.NoError(
		rw.Close(), "close rw backend")

	// Simulate the store baseline: legacy messages have a NULL embed_gen and
	// revision 1 before vector backfill reconciles current vectors. The pending
	// row for msg 1 must keep that revision so its stale vector stays hidden.
	_, err = s.DB().ExecContext(t.Context(), `UPDATE messages SET embed_gen = NULL, embedding_revision = 1`)
	require.NoError(
		err, "reset embed_gen")

	_, err = s.DB().ExecContext(t.Context(), `DELETE FROM applied_migrations WHERE name = ?`, embedGenBackfillMigration)
	require.NoError(
		err, "clear ledger")

	// Writable Open runs the backfill (which consults pending) then drops the
	// table.
	b, err := openFixtureBackend(ctx, Options{
		PolicyStore: s, Path: vecPath, MainPath: mainPath, Dimension: 4, MainDB: s.DB(),
	})
	require.NoError(
		err, "writable Open (runs backfill)")

	t.Cleanup(func() { _ = b.Close() })

	// msg 1 (had an active-gen pending re-embed row) must stay NULL → re-embed.
	_, isNull1 := embedGenOf(t, s.DB(), 1)
	assert.True(isNull1,
		"msg 1 (active-gen pending re-embed) must stay embed_gen=NULL so it re-embeds")
	// msg 2 (normal embedded, no pending) must be stamped → not re-embedded.
	v2, isNull2 := embedGenOf(t, s.DB(), 2)
	assert.False(isNull2, "msg 2 (no pending row) must be stamped")
	assert.Equal(int64(gen), v2, "msg 2 embed_gen = active")
	var revision1, revision2 int64
	require.NoError(s.DB().QueryRowContext(t.Context(), `SELECT embedding_revision FROM messages WHERE id = 1`).Scan(&revision1))
	require.NoError(s.DB().QueryRowContext(t.Context(), `SELECT embedding_revision FROM messages WHERE id = 2`).Scan(&revision2))
	assert.Equal(int64(1), revision1, "a pending re-embed retains the baseline revision to hide its stale vector")
	assert.Zero(revision2, "a current legacy vector restores the artificial baseline revision")
	hits, err := b.Search(ctx, gen, []float32{0, 0, 0, 1}, 10, vector.Filter{})
	require.NoError(err)
	require.Len(hits, 1)
	assert.Equal(int64(2), hits[0].MessageID,
		"the pending stale vector stays hidden while the other current legacy vector remains searchable")

	// The dead pending_embeddings table is dropped after the backfill consumed
	// its signal.
	exists, err := tableExists(ctx, b.DB(), "pending_embeddings")
	require.NoError(
		err, "probe pending_embeddings")

	assert.False(exists, "writable Open must drop pending_embeddings after the backfill consults it")
}

// TestOpen_DropsDeadPendingEmbeddings pins that a normal writable Open drops
// the dead pending_embeddings table from vectors.db AFTER the backfill has had
// a chance to consult it. The drop moved out of Migrate into
// the Open writable path.
func TestOpen_DropsDeadPendingEmbeddings(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	require := require.New(t)
	require.NoError(
		RegisterExtension(), "RegisterExtension")

	ctx := t.Context()

	dir := t.TempDir()
	mainPath := filepath.Join(dir, "msgvault.db")
	vecPath := filepath.Join(dir, "vectors.db")

	s, err := store.Open(mainPath)
	require.NoError(
		err, "store.Open (rw)")

	require.NoError(
		s.InitSchema(), "InitSchema")

	defer func() { _ = s.Close() }()

	// First Open creates vectors.db; then stand up a legacy pending_embeddings
	// table and reopen writably so the Open drop path runs against it.
	b0, err := Open(ctx, Options{
		Path: vecPath, MainPath: mainPath, Dimension: 4, MainDB: s.DB(),
	})
	require.NoError(
		err, "first Open")

	_, err = b0.DB().ExecContext(ctx, `CREATE TABLE pending_embeddings (
		generation_id INTEGER NOT NULL,
		message_id    INTEGER NOT NULL
	)`)
	require.NoError(
		err, "create legacy pending_embeddings")

	require.NoError(
		b0.Close(), "close first Open")

	b, err := Open(ctx, Options{
		Path: vecPath, MainPath: mainPath, Dimension: 4, MainDB: s.DB(),
	})
	require.NoError(
		err, "writable reopen")

	t.Cleanup(func() { _ = b.Close() })

	exists, err := tableExists(ctx, b.DB(), "pending_embeddings")
	require.NoError(
		err, "probe pending_embeddings")

	assert.False(t, exists, "writable Open must drop pending_embeddings")
}
