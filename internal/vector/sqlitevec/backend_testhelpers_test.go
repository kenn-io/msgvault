//go:build sqlite_vec

package sqlitevec

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
)

// Keep the plain filename for ATTACH, which treats a DSN suffix as part of the filename.
func openFixtureBackend(ctx context.Context, opts Options) (*Backend, error) {
	path := opts.Path
	opts.Path += "?_synchronous=OFF"
	b, err := Open(ctx, opts)
	if err != nil {
		return nil, err
	}
	b.path = path
	return b, nil
}

// openMainDBWithOneMessage creates an in-memory *sql.DB that looks enough
// like msgvault's main database for this test: a messages table with
// one non-deleted row (id=1).
func openMainDBWithOneMessage(t *testing.T) *sql.DB {
	t.Helper()
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	db, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err, "open main")
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), `CREATE TABLE messages (
		id INTEGER PRIMARY KEY,
		deleted_at DATETIME,
		deleted_from_source_at DATETIME,
		embed_gen INTEGER,
		embedding_revision INTEGER NOT NULL DEFAULT 0
	)`)
	require.NoError(t, err, "create messages")
	_, err = db.ExecContext(t.Context(), `INSERT INTO messages (id) VALUES (1)`)
	require.NoError(t, err, "insert message")
	return db
}

// openBackendWithOneDeletedMessage is a variant where the only message
// is soft-deleted (deleted_from_source_at is set) — the seed query
// must skip it.
func openBackendWithOneDeletedMessage(t *testing.T) *Backend {
	t.Helper()
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	db, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err, "open main")
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), `CREATE TABLE messages (
		id INTEGER PRIMARY KEY,
		deleted_at DATETIME,
		deleted_from_source_at DATETIME,
		embed_gen INTEGER
	)`)
	require.NoError(t, err, "create messages")
	_, err = db.ExecContext(t.Context(), `INSERT INTO messages (id, deleted_from_source_at) VALUES (1, CURRENT_TIMESTAMP)`)
	require.NoError(t, err, "insert deleted message")

	ctx := t.Context()
	b, err := openFixtureBackend(ctx, Options{
		Path:      filepath.Join(t.TempDir(), "vectors.db"),
		Dimension: 768,
		MainDB:    db,
	})
	require.NoError(t, err, "Open backend")
	return b
}

// unitVec returns a unit vector of the given dimension with 1.0 at
// position axis and 0.0 elsewhere.
func unitVec(dim, axis int) []float32 {
	v := make([]float32, dim)
	v[axis] = 1
	return v
}

// openFusedMainDB creates a main DB with the minimum schema FusedSearch
// needs: messages columns, messages_fts virtual table, and message_labels.
// It populates 3 non-deleted messages with searchable FTS content and
// returns the DB plus its temp file path (needed for ATTACH).
func openFusedMainDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	dir := t.TempDir()
	path := filepath.Join(dir, "main.db")
	db, err := sql.Open(sqliteutil.DriverName(), path+"?_synchronous=OFF")
	require.NoError(t, err, "open main")
	t.Cleanup(func() { _ = db.Close() })

	// Text DATETIME values match the production schema and expose date comparison bugs.
	schema := `
CREATE TABLE messages (
    id INTEGER PRIMARY KEY,
    subject TEXT,
	list_id TEXT,
    message_type TEXT NOT NULL DEFAULT 'email',
    source_id INTEGER,
    conversation_id INTEGER,
    sender_id INTEGER,
    has_attachments INTEGER DEFAULT 0,
    size_estimate INTEGER,
    sent_at DATETIME,
    deleted_at DATETIME,
    deleted_from_source_at DATETIME,
    embed_gen INTEGER
);
CREATE VIRTUAL TABLE messages_fts USING fts5(subject, body, content='', contentless_delete=1);
CREATE TABLE message_labels (
    message_id INTEGER NOT NULL,
    label_id INTEGER NOT NULL,
    PRIMARY KEY (message_id, label_id)
);
CREATE TABLE message_recipients (
    id INTEGER PRIMARY KEY,
    message_id INTEGER NOT NULL,
    recipient_type TEXT NOT NULL,
    participant_id INTEGER NOT NULL,
    is_relayed BOOLEAN NOT NULL DEFAULT FALSE
);`
	_, err = db.ExecContext(t.Context(), schema)
	require.NoError(t, err, "schema")

	rows := []struct {
		id      int64
		subject string
		body    string
	}{
		{1, "lunch plans", "want to grab lunch tomorrow"},
		{2, "meeting notes", "quarterly meeting agenda"},
		{3, "travel itinerary", "flight confirmation"},
	}
	for _, r := range rows {
		_, err := db.ExecContext(t.Context(), `INSERT INTO messages (id) VALUES (?)`, r.id)
		require.NoError(t, err, "insert msg")
		_, err = db.ExecContext(
			t.Context(),
			`INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`,
			r.id, r.subject, r.body)
		require.NoError(t, err, "insert fts")
	}
	return db, path
}

// newFusedBackendForTest opens a backend pointing at a main DB seeded
// with FTS content and the minimum schema FusedSearch needs.
func newFusedBackendForTest(t *testing.T) (*Backend, context.Context) {
	t.Helper()
	ctx := t.Context()
	main, mainPath := openFusedMainDB(t)
	vecPath := filepath.Join(t.TempDir(), "vectors.db")
	b, err := openFixtureBackend(ctx, Options{
		Path:      vecPath,
		MainPath:  mainPath,
		Dimension: 768,
		MainDB:    main,
	})
	require.NoError(t, err, "Open")
	t.Cleanup(func() { _ = b.Close() })
	return b, ctx
}

// seedAndEmbed inserts any missing message rows into the main DB,
// creates a fresh generation sized to the first vector, and upserts all
// supplied vectors as chunks. Returns the generation ID.
func seedAndEmbed(t *testing.T, b *Backend, vecs map[int64][]float32) vector.GenerationID {
	t.Helper()
	require.NotEmpty(t, vecs, "seedAndEmbed: no vectors supplied")
	ctx := t.Context()

	ids := make([]int64, 0, len(vecs))
	for id := range vecs {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	expectedDim := len(vecs[ids[0]])
	for _, id := range ids {
		require.Lenf(t, vecs[id], expectedDim, "seedAndEmbed: vector for msg %d", id)
	}

	for _, id := range ids {
		_, err := b.mainDB.ExecContext(ctx,
			`INSERT OR IGNORE INTO messages (id) VALUES (?)`, id)
		require.NoErrorf(t, err, "seed message %d", id)
	}

	gid, err := b.CreateGeneration(ctx, "m", expectedDim, "")
	require.NoError(t, err, "CreateGeneration")

	chunks := make([]vector.Chunk, 0, len(ids))
	for _, id := range ids {
		chunks = append(chunks, vector.Chunk{MessageID: id, Vector: vecs[id]})
	}
	require.NoError(t, b.Upsert(ctx, gid, chunks), "Upsert")
	// Upsert intentionally does not stamp messages.embed_gen — that is the
	// worker's job (it stamps after a successful upsert). For helper
	// scenarios that want the "fully embedded" end state (coverage
	// complete), stamp the seeded messages directly so a later
	// ActivateGeneration's coverage gate would pass.
	for _, id := range ids {
		_, err = b.mainDB.ExecContext(ctx,
			`UPDATE messages SET embed_gen = ? WHERE id = ?`, int64(gid), id)
		require.NoErrorf(t, err, "stamp embed_gen for msg %d", id)
	}
	return gid
}
