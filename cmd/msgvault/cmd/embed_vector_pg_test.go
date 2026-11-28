//go:build sqlite_vec && pgvector

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/pgvector"
)

// TestRunEmbed_PG_OpenAndZeroPending exercises the command-level PG wiring
// in the runEmbed path: opening the pgvector backend, creating a
// generation, and confirming that coverage reports 0 missing on an empty
// messages table (clean exit path). Skips when MSGVAULT_TEST_DB is unset
// or not a postgres DSN.
func TestRunEmbed_PG_OpenAndZeroPending(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)

	_, dsn := openServePGSchema(t)
	ctx := t.Context()

	// Open the store through the same helper the real code uses.
	st, err := store.Open(dsn)
	require.NoError(
		err, "store.Open")

	t.Cleanup(func() { _ = st.Close() })
	require.True(st.IsPostgreSQL(), "expected PG-backed store")

	// Open the pgvector backend — this runs the schema migration so that
	// index_generations and the embedding tables exist.
	pgb, err := pgvector.Open(ctx, pgvector.Options{
		DB:        st.DB(),
		Dimension: 4,
	})
	require.NoError(
		err, "pgvector.Open must succeed and migrate the schema")

	t.Cleanup(func() { _ = pgb.Close() })

	// A fresh isolated schema has no messages table yet. Create a minimal
	// one (with embed_gen) so the coverage gate query succeeds. Empty, so
	// coverage reports 0 missing.
	_, err = st.DB().ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS messages (
			id BIGINT PRIMARY KEY,
			deleted_at TIMESTAMPTZ,
			deleted_from_source_at TIMESTAMPTZ,
			embed_gen BIGINT
		)`)
	require.NoError(
		err, "create messages scaffold")

	// Exercise pickEmbedGeneration via its PG backend — same code path
	// runEmbed takes. With no messages, full-rebuild seeds 0 rows.
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.Vector.Enabled = true
	cfg.Vector.Embeddings.Model = "test-model"
	cfg.Vector.Embeddings.Dimension = 4
	cfg.Data.DatabaseURL = dsn

	gen, rebuildInProgress, err := pickEmbedGeneration(ctx, pgb, embedGenerationOpts{
		FullRebuild: true,
		Model:       cfg.Vector.Embeddings.Model,
		Dimension:   cfg.Vector.Embeddings.Dimension,
		Fingerprint: cfg.Vector.GenerationFingerprint(),
		Confirm:     func() bool { return true }, // auto-confirm
		Stderr:      openStderrSink(t),
	})
	require.NoError(
		err, "pickEmbedGeneration (full-rebuild) must succeed on PG")

	assert.NotZero(gen, "generation ID must be non-zero")
	assert.True(rebuildInProgress, "full-rebuild path must report rebuildInProgress=true")

	// MissingCount is what runEmbed uses to decide whether to activate
	// the generation. With an empty messages table missing must be 0.
	missing, err := st.MissingCount(ctx, int64(gen))
	require.NoError(
		err, "MissingCount on PG must succeed")

	assert.Equal(int64(0), missing, "empty messages table → 0 missing")

	// Confirm the generation state: still building (no activation yet).
	building, err := pgb.BuildingGeneration(ctx)
	require.NoError(
		err, "BuildingGeneration")

	require.NotNil(building, "expected a building generation")
	assert.Equal(vector.GenerationBuilding, building.State)
	assert.Equal(gen, building.ID)
}

func TestSetupGenerationReplacesInterruptedBuildPG(t *testing.T) {
	ctx := t.Context()
	_, dsn := openServePGSchema(t)
	st, err := store.OpenContext(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	backend, err := pgvector.Open(ctx, pgvector.Options{DB: st.DB(), Dimension: 4})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	_, err = st.DB().ExecContext(ctx, `CREATE TABLE IF NOT EXISTS messages (id BIGINT PRIMARY KEY, deleted_at TIMESTAMPTZ, deleted_from_source_at TIMESTAMPTZ, embed_gen BIGINT)`)
	require.NoError(t, err)
	active, err := backend.CreateGeneration(ctx, "active", 4, "active:4")
	require.NoError(t, err)
	require.NoError(t, backend.ActivateGeneration(ctx, active, true))
	_, err = backend.CreateGeneration(ctx, "old", 4, "old:4")
	require.NoError(t, err)
	opts := embedGenerationOpts{SetupIfNeeded: true, Model: "new", Dimension: 4, Fingerprint: "new:4", Stderr: openStderrSink(t)}
	first, building, err := pickEmbedGeneration(ctx, backend, opts)
	require.NoError(t, err)
	assert.True(t, building)
	current, err := backend.ActiveGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, active, current.ID)
	opts.Model, opts.Fingerprint = "corrected", "corrected:4"
	second, building, err := pickEmbedGeneration(ctx, backend, opts)
	require.NoError(t, err)
	assert.True(t, building)
	assert.NotEqual(t, first, second)
	current, err = backend.ActiveGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, active, current.ID)
}
