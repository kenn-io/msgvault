//go:build sqlite_vec

package sqlitevec

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
)

func TestBackend_PruneOrphanEmbeddingsRemovesOnlyHardDeletedMessages(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	mainDB, err := sql.Open("sqlite3", mainPath+"?_synchronous=OFF")
	require.NoError(t, err)
	t.Cleanup(func() { _ = mainDB.Close() })
	_, err = mainDB.ExecContext(t.Context(), `
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY,
			deleted_at DATETIME,
			deleted_from_source_at DATETIME,
			embed_gen INTEGER
		);
		INSERT INTO messages (id) VALUES (1), (2), (3);`)
	require.NoError(t, err)

	backend, err := openFixtureBackend(t.Context(), Options{
		Path: filepath.Join(dir, "vectors.db"), MainPath: mainPath,
		Dimension: 4, MainDB: mainDB,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })

	active, err := backend.CreateGeneration(t.Context(), "active-model", 4, "active:4")
	require.NoError(t, err)
	require.NoError(t, backend.Upsert(t.Context(), active, []vector.Chunk{
		{MessageID: 1, ChunkIndex: 0, Vector: unitVec(4, 0)},
		{MessageID: 1, ChunkIndex: 1, Vector: unitVec(4, 1)},
		{MessageID: 3, ChunkIndex: 0, Vector: unitVec(4, 2)},
		{MessageID: 3, ChunkIndex: 1, Vector: unitVec(4, 3)},
	}))
	require.NoError(t, backend.ActivateGeneration(t.Context(), active, true))

	building, err := backend.CreateGeneration(t.Context(), "building-model", 5, "building:5")
	require.NoError(t, err)
	require.NoError(t, backend.Upsert(t.Context(), building, []vector.Chunk{
		{MessageID: 2, ChunkIndex: 0, Vector: unitVec(5, 0)},
		{MessageID: 3, ChunkIndex: 0, Vector: unitVec(5, 1)},
	}))
	activeAccelerator := installReadyFlatAccelerator(t, backend, active, 4)
	buildingAccelerator := installReadyFlatAccelerator(t, backend, building, 5)

	_, err = mainDB.ExecContext(t.Context(), `
		UPDATE messages SET deleted_at = CURRENT_TIMESTAMP WHERE id = 2;
		DELETE FROM messages WHERE id = 3;`)
	require.NoError(t, err)

	pruner, ok := any(backend).(vector.OrphanEmbeddingPruner)
	require.True(t, ok, "sqlite vector backend must support orphan pruning")
	pruned, err := pruner.PruneOrphanEmbeddings(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(2), pruned, "generation/message pairs pruned")

	var embeddings, vectors4, vectors5 int64
	require.NoError(t, backend.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embeddings`).Scan(&embeddings))
	require.NoError(t, backend.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM vectors_vec_d4`).Scan(&vectors4))
	require.NoError(t, backend.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM vectors_vec_d5`).Scan(&vectors5))
	assert.Equal(t, int64(3), embeddings, "live and soft-deleted chunks remain")
	assert.Equal(t, int64(2), vectors4, "active generation vec0 rows")
	assert.Equal(t, int64(1), vectors5, "building generation vec0 rows")
	assert.Equal(t, embeddings, vectors4+vectors5, "metadata and vec0 rows stay aligned")
	for tableName, want := range map[string]int64{activeAccelerator: 2, buildingAccelerator: 1} {
		var acceleratorRows int64
		require.NoError(t, backend.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+tableName).Scan(&acceleratorRows))
		assert.Equal(t, want, acceleratorRows, "accelerator rows in %s", tableName)
	}

	for _, generation := range []vector.GenerationID{active, building} {
		var messageCount int64
		require.NoError(t, backend.db.QueryRowContext(
			t.Context(),
			`SELECT message_count FROM index_generations WHERE id = ?`, generation,
		).Scan(&messageCount))
		assert.Equal(t, int64(1), messageCount, "generation %d message_count", generation)
		_, ready, readyErr := backend.readyAccelerator(t.Context(), generation, map[vector.GenerationID]int{
			active: 4, building: 5,
		}[generation])
		require.NoError(t, readyErr)
		assert.True(t, ready, "generation %d accelerator remains ready", generation)
	}

	pruned, err = pruner.PruneOrphanEmbeddings(t.Context())
	require.NoError(t, err)
	assert.Zero(t, pruned, "second prune is idempotent")
}

func TestBackend_PruneOrphanEmbeddingsClearsCheckpointsDocumentsAndWatermark(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	mainDB, err := sql.Open("sqlite3", mainPath+"?_synchronous=OFF")
	require.NoError(t, err)
	t.Cleanup(func() { _ = mainDB.Close() })
	_, err = mainDB.ExecContext(t.Context(), `
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY,
			deleted_at DATETIME,
			deleted_from_source_at DATETIME,
			embed_gen INTEGER
		);
		INSERT INTO messages (id) VALUES (1), (2), (3);`)
	require.NoError(t, err)

	backend, err := openFixtureBackend(t.Context(), Options{
		Path: filepath.Join(dir, "vectors.db"), MainPath: mainPath,
		Dimension: 4, MainDB: mainDB,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })

	gen, err := backend.CreateGeneration(t.Context(), "test-model", 4, "test:4")
	require.NoError(t, err)
	require.NoError(t, backend.Upsert(t.Context(), gen, []vector.Chunk{
		{MessageID: 1, ChunkIndex: 0, Vector: unitVec(4, 0)},
		{MessageID: 2, ChunkIndex: 0, Vector: unitVec(4, 1)},
		{MessageID: 3, ChunkIndex: 0, Vector: unitVec(4, 2)},
	}))
	require.NoError(t, backend.ActivateGeneration(t.Context(), gen, true))

	_, err = backend.db.ExecContext(t.Context(), `
		INSERT INTO embedding_checkpoints (generation_id, owner, revision, input_key, vectors)
		VALUES (?, 'message:1', 'r1', 'k1', '[]'), (?, 'message:2', 'r2', 'k2', '[]'), (?, 'context:doc:1', 'r3', 'k3', '[]');
		INSERT INTO embedding_documents (generation_id, document_key, kind, scope_key, state, published_revision, source_sequence, updated_at)
		VALUES (?, 'doc:1', 'thread', 'scope:1', 'current', 'r1', 1, 100);
		INSERT INTO embedding_document_members (generation_id, message_id, document_key, member_ordinal)
		VALUES (?, 2, 'doc:1', 0), (?, 3, 'doc:1', 1);
		INSERT INTO embed_watermark (generation_id, watermark_id) VALUES (?, 3);`,
		int64(gen), int64(gen), int64(gen), int64(gen), int64(gen), int64(gen), int64(gen))
	require.NoError(t, err)

	_, err = mainDB.ExecContext(t.Context(), `DELETE FROM messages WHERE id = 2`)
	require.NoError(t, err)

	pruned, err := backend.PruneOrphanEmbeddings(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(2), pruned, "orphan message and its tombstoned contextual sibling are pruned")

	rows, err := backend.db.QueryContext(t.Context(), `SELECT message_id FROM embeddings WHERE generation_id = ? ORDER BY message_id`, int64(gen))
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var remainingIDs []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		remainingIDs = append(remainingIDs, id)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []int64{1}, remainingIDs, "only live non-grouped message embedding remains")

	var checkpoints int
	require.NoError(t, backend.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_checkpoints WHERE owner = 'message:2'`).Scan(&checkpoints))
	assert.Zero(t, checkpoints, "orphan checkpoint removed")
	require.NoError(t, backend.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_checkpoints WHERE owner = 'context:doc:1'`).Scan(&checkpoints))
	assert.Zero(t, checkpoints, "tombstoned contextual document checkpoint removed")
	require.NoError(t, backend.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_checkpoints WHERE owner = 'message:1'`).Scan(&checkpoints))
	assert.Equal(t, 1, checkpoints, "live checkpoint preserved")

	var docState string
	require.NoError(t, backend.db.QueryRowContext(t.Context(), `SELECT state FROM embedding_documents WHERE generation_id = ? AND document_key = 'doc:1'`, int64(gen)).Scan(&docState))
	assert.Equal(t, "tombstoned", docState)

	var members int
	require.NoError(t, backend.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_document_members`).Scan(&members))
	assert.Zero(t, members, "tombstoned document members cleared")

	var watermark int64
	require.NoError(t, backend.db.QueryRowContext(t.Context(), `SELECT watermark_id FROM embed_watermark WHERE generation_id = ?`, int64(gen)).Scan(&watermark))
	assert.Zero(t, watermark, "embed watermark reset so reused message IDs are rescanned")
}
