//go:build fts5 && sqlite_vec

package cmd

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/evalcmd/evaltest"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

// seedTwoGenerations writes an index that has been rebuilt once: an older
// generation carrying three vectors, retired but retained (sqlitevec keeps a
// retired generation's rows — vec0 partition-key isolation means retiring does
// not delete them), and the active generation carrying one. Returns the total
// row count and the active generation's.
func seedTwoGenerations(
	t *testing.T, dataDir, mainPath string, mainDB *sql.DB, vecCfg vector.Config,
) (total, active int64) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, sqlitevec.RegisterExtension(), "RegisterExtension")
	b, err := sqlitevec.Open(ctx, sqlitevec.Options{
		Path:      filepath.Join(dataDir, "vectors.db"),
		MainPath:  mainPath,
		Dimension: vecCfg.Embeddings.Dimension,
		MainDB:    mainDB,
	})
	require.NoError(t, err, "open vectors.db")
	defer func() { require.NoError(t, b.Close(), "close vectors.db") }()

	dim := vecCfg.Embeddings.Dimension
	chunk := func(msgID int64) vector.Chunk {
		v := make([]float32, dim)
		for i := range v {
			v[i] = float32(msgID) / 10
		}
		return vector.Chunk{MessageID: msgID, Vector: v, SourceCharLen: 32}
	}
	newGen := func(msgIDs ...int64) {
		gen, err := b.CreateGeneration(ctx,
			vecCfg.Embeddings.Model, dim, vecCfg.GenerationFingerprint())
		require.NoError(t, err, "CreateGeneration")
		chunks := make([]vector.Chunk, 0, len(msgIDs))
		for _, id := range msgIDs {
			chunks = append(chunks, chunk(id))
		}
		require.NoError(t, b.Upsert(ctx, gen, chunks), "Upsert")
		// force: the coverage gate is about messages.embed_gen, which this
		// test never stamps; the generation lifecycle is what is under test.
		require.NoError(t, b.ActivateGeneration(ctx, gen, true), "ActivateGeneration")
	}
	newGen(1, 2, 3) // superseded by the next activation, rows retained
	newGen(1)       // active

	require.NoError(t, b.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM embeddings`).Scan(&total), "count all embeddings")
	require.NoError(t, b.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM embeddings WHERE generation_id =
			(SELECT id FROM index_generations WHERE state = 'active')`).Scan(&active),
		"count active embeddings")
	return total, active
}

// TestAttachVector_CountsOnlyTheActiveGenerationsVectors is the regression for
// the index-size half of the same problem. Search reads exactly one generation
// — the active one attachVector resolves — but the reported vector count was a
// COUNT(*) over the whole embeddings table, which also holds every retired
// generation's rows and any rebuild in progress. On a rebuilt archive that
// reports an index several times the size of the one the scores came from.
func TestAttachVector_CountsOnlyTheActiveGenerationsVectors(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()
	s := evaltest.RankingArchive(t, dataDir)

	c := evalVectorConfig(t, vector.APIFormatOpenAI, "test-model")
	c.Data.DataDir = dataDir
	c.Vector.Embeddings.Dimension = 3
	testCtx := withTestConfig(t, c)
	_ = testCtx
	ctx := testCtx

	total, active := seedTwoGenerations(t, dataDir, c.DatabaseDSN(), s.DB(), c.Vector)
	require.EqualValues(4, total, "the retired generation's rows are retained")
	require.EqualValues(1, active, "and the active generation is the smaller one")

	ev, err := openEvalVector(ctx, s)
	require.NoError(err, "attachVector")
	defer ev.Close()

	assert.Equal(active, ev.Provenance.IndexedVectors,
		"the run must report the index it searched, not every generation on disk")
	assert.Positive(ev.Provenance.IndexSizeBytes,
		"the whole-file measure stays available separately")
}
