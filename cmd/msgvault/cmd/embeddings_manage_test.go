//go:build sqlite_vec

package cmd

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/tui/termtext"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

func TestRunEmbeddingsPruneRemovesOrphansWithoutEmbeddingCalls(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "msgvault.db")
	vectorPath := filepath.Join(dir, "vectors.db")
	c := config.NewDefaultConfig()
	c.HomeDir = dir
	c.Data.DataDir = dir
	c.Vector.Enabled = true
	c.Vector.DBPath = vectorPath
	c.Vector.Embeddings.Model = "test-model"
	c.Vector.Embeddings.Dimension = 4
	testCtx := withTestConfig(t, c)
	_ = testCtx

	mainStore := testutil.NewSQLiteTestStoreAt(t, mainPath)
	backend, err := sqlitevec.Open(testCtx, sqlitevec.Options{
		Path: vectorPath, MainPath: mainPath, Dimension: 4, MainDB: mainStore.DB(),
	})
	require.NoError(t, err)
	generation, err := backend.CreateGeneration(testCtx, "test-model", 4, "test:4")
	require.NoError(t, err)
	require.NoError(t, backend.Upsert(testCtx, generation, []vector.Chunk{
		{MessageID: 9001, Vector: []float32{1, 0, 0, 0}},
	}))
	require.NoError(t, backend.Close())
	require.NoError(t, mainStore.Close())

	var output bytes.Buffer
	command := &cobra.Command{Use: "prune"}
	command.SetContext(testCtx)
	command.SetContext(testCtx)
	command.SetOut(&output)
	require.NoError(t, runEmbeddingsPrune(command, nil))
	assert.Equal(t, "Pruned 1 orphan message embedding(s).\n", output.String())

	reopened, err := sqlitevec.Open(testCtx, sqlitevec.Options{
		Path: vectorPath, MainPath: mainPath, Dimension: 4,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	stats, err := reopened.Stats(testCtx, generation)
	require.NoError(t, err)
	assert.Zero(t, stats.EmbeddingCount)
}

func TestRunEmbeddingsOptimizeBuildsFromStoredVectorsWithoutProvider(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "msgvault.db")
	vectorPath := filepath.Join(dir, "vectors.db")
	c := config.NewDefaultConfig()
	c.HomeDir = dir
	c.Data.DataDir = dir
	c.Vector.Enabled = true
	c.Vector.DBPath = vectorPath
	c.Vector.Embeddings.Model = "test-model"
	c.Vector.Embeddings.Dimension = 4
	c.Vector.Search.ANNThreads = 1
	testCtx := withTestConfig(t, c)
	_ = testCtx

	mainStore := testutil.NewSQLiteTestStoreAt(t, mainPath)
	backend, err := sqlitevec.Open(testCtx, sqlitevec.Options{
		Path: vectorPath, MainPath: mainPath, Dimension: 4, MainDB: mainStore.DB(),
	})
	require.NoError(t, err)
	generation, err := backend.CreateGeneration(testCtx, "test-model", 4, "test:4")
	require.NoError(t, err)
	chunks := make([]vector.Chunk, 512)
	for i := range chunks {
		chunks[i] = vector.Chunk{MessageID: int64(i + 1), Vector: []float32{float32(i % 17), 1, 2, 3}}
	}
	require.NoError(t, backend.Upsert(testCtx, generation, chunks))
	require.NoError(t, backend.Close())
	require.NoError(t, mainStore.Close())

	originalWorker := runAcceleratorWorkerSubprocess
	runAcceleratorWorkerSubprocess = func(
		ctx context.Context, _ string, databasePath string, generationID vector.GenerationID, threads int, _ io.Writer,
	) error {
		return sqlitevec.RunAcceleratorWorker(context.WithoutCancel(ctx), databasePath, generationID, threads)
	}
	t.Cleanup(func() { runAcceleratorWorkerSubprocess = originalWorker })

	var stdout, stderr bytes.Buffer
	command := &cobra.Command{Use: "optimize"}
	command.SetContext(testCtx)
	command.Flags().Bool("drop", false, "")
	command.SetContext(testCtx)
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	require.NoError(t, runEmbeddingsOptimize(command, []string{strconv.FormatInt(int64(generation), 10)}))
	assert.Contains(t, stdout.String(), "accelerator ready (512 vectors)")
	assert.Contains(t, stderr.String(), "Training accelerator")

	reopened, err := sqlitevec.Open(testCtx, sqlitevec.Options{Path: vectorPath, Dimension: 4})
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	status, err := reopened.Accelerator(testCtx, generation)
	require.NoError(t, err)
	require.NotNil(t, status)
	assert.Equal(t, sqlitevec.AcceleratorReady, status.State)
	assert.Equal(t, int64(512), status.IndexedCount)
	assert.NotNil(t, status.CompletedAt)

	require.NoError(t, reopened.RetireGeneration(testCtx, generation, false))
	require.NoError(t, command.Flags().Set("drop", "true"))
	stdout.Reset()
	require.NoError(t, runEmbeddingsOptimize(command, []string{strconv.FormatInt(int64(generation), 10)}))
	assert.Contains(t, stdout.String(), "accelerator dropped")
	status, err = reopened.Accelerator(testCtx, generation)
	require.NoError(t, err)
	assert.Nil(t, status)
	stats, err := reopened.Stats(testCtx, generation)
	require.NoError(t, err)
	assert.Equal(t, int64(512), stats.EmbeddingCount)
}

type convergenceProgressPublisher struct {
	vector.DocumentPublisher

	progress vector.DocumentProgress
}

func (p *convergenceProgressPublisher) GetDocumentProgress(context.Context, vector.GenerationID) (vector.DocumentProgress, error) {
	return p.progress, nil
}

func TestContextualConvergenceCheckerRequiresExactJournalAndCompletedReconciliation(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	mainStore := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "msgvault.db"))
	_, err := mainStore.DB().ExecContext(t.Context(), `UPDATE embedding_change_clock SET sequence = 12 WHERE singleton = 1`)
	require.NoError(err)

	publisher := &convergenceProgressPublisher{progress: vector.DocumentProgress{
		ChangeSequence: 12, ReconcileCursor: "done:12",
	}}
	checker := &contextualConvergenceChecker{
		legacy: &legacyConvergenceChecker{
			store: mainStore,
			personGate: vector.SemanticPersonEmbeddingGateFunc(func(context.Context) error {
				return nil
			}),
		},
		publisher: publisher,
	}
	state, err := checker.CheckConvergence(t.Context(), 3)
	require.NoError(err)
	assert.True(state.Complete())

	publisher.progress.ChangeSequence = 11
	state, err = checker.CheckConvergence(t.Context(), 3)
	require.NoError(err)
	assert.False(state.Complete(), "unconsumed journal must block activation")

	publisher.progress = vector.DocumentProgress{ChangeSequence: 12, ReconcileCursor: ""}
	state, err = checker.CheckConvergence(t.Context(), 3)
	require.NoError(err)
	assert.False(state.Complete(), "unfinished reconciliation must block activation")

	publisher.progress.ReconcileCursor = "done:11"
	state, err = checker.CheckConvergence(t.Context(), 3)
	require.NoError(err)
	assert.True(state.Complete(), "a completed full pass remains valid while later journal entries converge")
}

func TestConvergenceResultRefusesEachIncompleteDimension(t *testing.T) {
	assert := assert.New(t)
	complete := scheduler.ConvergenceResult{
		MessageCoverageComplete: true,
		PersonCoverageComplete:  true,
		LatestJournalSequence:   4,
		ConsumedJournalSequence: 4,
		ReconciliationComplete:  true,
	}
	assert.True(complete.Complete())

	missing := complete
	missing.MessageCoverageComplete = false
	assert.False(missing.Complete())
	unconsumed := complete
	unconsumed.ConsumedJournalSequence = 3
	assert.False(unconsumed.Complete())
	unreconciled := complete
	unreconciled.ReconciliationComplete = false
	assert.False(unreconciled.Complete())
	peopleMissing := complete
	peopleMissing.PersonCoverageComplete = false
	assert.False(peopleMissing.Complete())
	peopleRejected := complete
	peopleRejected.PersonCoverageRejected = 1
	assert.False(peopleRejected.Complete())
}

func TestRunEmbeddingsActivate_ContextualRequiresConvergenceUnlessForced(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "msgvault.db")
	vectorPath := filepath.Join(dir, "vectors.db")
	c := config.NewDefaultConfig()
	c.Data.DataDir = dir
	c.Vector.Enabled = true
	c.Vector.DBPath = vectorPath
	c.Vector.Embeddings.APIFormat = vector.APIFormatVoyageContextual
	c.Vector.Embeddings.Endpoint = "https://example.invalid/v1"
	c.Vector.Embeddings.Model = "voyage-context-4"
	c.Vector.Embeddings.Dimension = 4
	testCtx := withTestConfig(t, c)
	_ = testCtx

	mainStore := testutil.NewSQLiteTestStoreAt(t, mainPath)
	_, err := mainStore.DB().ExecContext(t.Context(), `UPDATE embedding_change_clock SET sequence = 2 WHERE singleton = 1`)
	require.NoError(err)
	require.NoError(sqlitevec.RegisterExtension())
	backend, err := sqlitevec.Open(testCtx, sqlitevec.Options{
		Path: vectorPath, MainPath: mainPath, Dimension: 4, MainDB: mainStore.DB(),
	})
	require.NoError(err)
	gen, err := backend.CreateGeneration(testCtx, c.Vector.Embeddings.Model, 4, c.Vector.GenerationFingerprint())
	require.NoError(err)
	require.NoError(backend.AdvanceDocumentChangeWatermark(testCtx, gen, 1))
	require.NoError(backend.SetDocumentReconcileCursor(testCtx, gen, "done:2"))
	require.NoError(backend.Close())
	require.NoError(mainStore.Close())

	oldYes, oldForce := embeddingsActivateYes, embeddingsActivateForce
	t.Cleanup(func() { embeddingsActivateYes, embeddingsActivateForce = oldYes, oldForce })
	embeddingsActivateYes = true
	embeddingsActivateForce = false
	cmd := embeddingsActivateCmd
	previousContext := cmd.Context()
	cmd.SetContext(testCtx)
	t.Cleanup(func() { cmd.SetContext(previousContext) })
	var output bytes.Buffer
	cmd.SetOut(&output)
	t.Cleanup(func() { cmd.SetOut(nil) })
	genArg := strconv.FormatInt(int64(gen), 10)

	err = runEmbeddingsActivate(cmd, []string{genArg})
	require.Error(err)
	assert.Contains(err.Error(), "journal=1/2")

	embeddingsActivateForce = true
	require.NoError(runEmbeddingsActivate(cmd, []string{genArg}))
	assert.Contains(output.String(), "Generation "+genArg+" activated")
}

// TestRunEmbeddingsActivateOpenAIBlocksMissingPersonCoverage catches the
// standalone activation command bypassing exact curated-person convergence
// for an otherwise message-complete OpenAI-format generation.
func TestRunEmbeddingsActivateOpenAIBlocksMissingPersonCoverage(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "msgvault.db")
	vectorPath := filepath.Join(dir, "vectors.db")
	c := config.NewDefaultConfig()
	c.HomeDir = dir
	c.Data.DataDir = dir
	c.Vector.Enabled = true
	c.Vector.DBPath = vectorPath
	c.Vector.Embeddings.Endpoint = "https://example.invalid/v1"
	c.Vector.Embeddings.Model = "text-embedding-test"
	c.Vector.Embeddings.Dimension = 4
	c.Vector.People = vector.PeopleConfig{
		Enabled: true, RetentionPosture: "zero_data_retention", TrainingPosture: "no_training",
	}
	testCtx := withTestConfig(t, c)
	_ = testCtx
	require.NoError(c.Save())

	mainStore := testutil.NewSQLiteTestStoreAt(t, mainPath)
	semanticProfile, err := c.Vector.SemanticPersonEmbeddingProfile()
	require.NoError(err)
	_, err = mainStore.EnsurePersonSemanticEmbeddingProfile(testCtx, semanticProfile)
	require.NoError(err)
	_, _, err = mainStore.GrantPersonSemanticEmbeddingConsent(
		testCtx, semanticProfile.Fingerprint, "test",
	)
	require.NoError(err)
	_, err = mainStore.DB().ExecContext(t.Context(), `INSERT INTO persons (vcard_uid, display_name) VALUES (?, ?)`,
		"urn:uuid:00000000-0000-0000-0000-000000000002", "Synthetic Missing Person")
	require.NoError(err)
	require.NoError(sqlitevec.RegisterExtension())
	backend, err := sqlitevec.Open(testCtx, sqlitevec.Options{
		Path: vectorPath, MainPath: mainPath, Dimension: 4, MainDB: mainStore.DB(),
	})
	require.NoError(err)
	gen, err := backend.CreateGeneration(testCtx, c.Vector.Embeddings.Model, 4, c.Vector.GenerationFingerprint())
	require.NoError(err)
	require.NoError(backend.Close())
	require.NoError(mainStore.Close())

	oldYes, oldForce := embeddingsActivateYes, embeddingsActivateForce
	t.Cleanup(func() { embeddingsActivateYes, embeddingsActivateForce = oldYes, oldForce })
	embeddingsActivateYes = true
	embeddingsActivateForce = false
	previousContext := embeddingsActivateCmd.Context()
	embeddingsActivateCmd.SetContext(testCtx)
	t.Cleanup(func() { embeddingsActivateCmd.SetContext(previousContext) })

	err = runEmbeddingsActivate(embeddingsActivateCmd,
		[]string{strconv.FormatInt(int64(gen), 10)})
	require.Error(err)
	assert.Contains(err.Error(), "person_coverage_complete=false")
	assert.NotContains(err.Error(), "needing embedding",
		"person-only incompleteness must not suggest message recovery")
	assert.Contains(err.Error(), "msgvault embeddings resume --backstop")
	assert.Contains(err.Error(), "--force")
	assert.NotContains(err.Error(), "activate automatically")
	assertManualGenerationState(t, gen, vector.GenerationBuilding)
}

func setupManualContextualGeneration(t *testing.T, fingerprint string, retire bool) vector.GenerationID {
	t.Helper()
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "msgvault.db")
	vectorPath := filepath.Join(dir, "vectors.db")
	c := config.NewDefaultConfig()
	c.Data.DataDir = dir
	c.Vector.Enabled = true
	c.Vector.DBPath = vectorPath
	c.Vector.Embeddings.APIFormat = vector.APIFormatVoyageContextual
	c.Vector.Embeddings.Endpoint = "https://example.invalid/v1"
	c.Vector.Embeddings.Model = "voyage-context-4"
	c.Vector.Embeddings.Dimension = 4
	testCtx := withTestConfig(t, c)
	_ = testCtx
	if fingerprint == "" {
		fingerprint = c.Vector.GenerationFingerprint()
	}

	mainStore := testutil.NewSQLiteTestStoreAt(t, mainPath)
	require.NoError(t, sqlitevec.RegisterExtension())
	backend, err := sqlitevec.Open(testCtx, sqlitevec.Options{
		Path: vectorPath, MainPath: mainPath, Dimension: 4, MainDB: mainStore.DB(),
	})
	require.NoError(t, err)
	gen, err := backend.CreateGeneration(testCtx, c.Vector.Embeddings.Model, 4, fingerprint)
	require.NoError(t, err)
	if retire {
		require.NoError(t, backend.RetireGeneration(testCtx, gen, false))
	}
	require.NoError(t, backend.Close())
	require.NoError(t, mainStore.Close())

	oldYes, oldForce := embeddingsActivateYes, embeddingsActivateForce
	t.Cleanup(func() { embeddingsActivateYes, embeddingsActivateForce = oldYes, oldForce })
	embeddingsActivateYes = true
	embeddingsActivateForce = false
	previousContext := embeddingsActivateCmd.Context()
	embeddingsActivateCmd.SetContext(testCtx)
	t.Cleanup(func() { embeddingsActivateCmd.SetContext(previousContext) })
	return gen
}

func assertManualGenerationState(t *testing.T, gen vector.GenerationID, want vector.GenerationState) {
	t.Helper()
	ctx := embeddingsActivateCmd.Context()
	db, rebind, closeDB, err := openEmbeddingsMetadataDB(ctx)
	require.NoError(t, err)
	defer closeDB()
	row, err := getEmbeddingGeneration(ctx, db, rebind, gen)
	require.NoError(t, err)
	assert.Equal(t, want, row.State)
}

func TestRunEmbeddingsActivate_ContextualLifecycleRefusalsStayNonActivating(t *testing.T) {
	t.Run("wrong generation fingerprint", func(t *testing.T) {
		gen := setupManualContextualGeneration(t,
			"voyage-context-4:4:p1-111111:c32768:e1:avoyage-contextual:v0", false)
		err := runEmbeddingsActivate(embeddingsActivateCmd,
			[]string{strconv.FormatInt(int64(gen), 10)})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not match config")
		assertManualGenerationState(t, gen, vector.GenerationBuilding)
	})
	t.Run("retired generation", func(t *testing.T) {
		gen := setupManualContextualGeneration(t, "", true)
		err := runEmbeddingsActivate(embeddingsActivateCmd,
			[]string{strconv.FormatInt(int64(gen), 10)})
		require.Error(t, err)
		assert.Contains(t, err.Error(), `is "retired", not "building"`)
		assertManualGenerationState(t, gen, vector.GenerationRetired)
	})
}

func TestRunEmbeddingsListDoesNotWriteDuringEmbeddingJob(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = dir
	cfg.Data.DataDir = dir
	cfg.Vector.DBPath = filepath.Join(dir, "vectors.db")
	cfg.Vector.Embeddings.Dimension = 4
	cfg.Vector.Embed.Scope.Accounts = []string{"catalogue@example.test"}
	ctx := withTestConfig(t, cfg)
	main := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	_, err := main.GetOrCreateSource("gmail", "catalogue@example.test")
	require.NoError(err)
	backend, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: cfg.Vector.DBPath, MainDB: main.DB(), Dimension: 4})
	require.NoError(err)
	defer func() { require.NoError(backend.Close()) }()
	_, err = backend.CreateGeneration(ctx, "example-model", 4, "example-fingerprint")
	require.NoError(err)
	writer, err := backend.DB().Conn(ctx)
	require.NoError(err)
	defer func() { require.NoError(writer.Close()) }()
	_, err = writer.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(err)
	defer func() {
		_, err := writer.ExecContext(ctx, "ROLLBACK")
		require.NoError(err)
	}()
	mainWriter, err := main.DB().Conn(ctx)
	require.NoError(err)
	defer func() { require.NoError(mainWriter.Close()) }()
	_, err = mainWriter.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(err)
	defer func() {
		_, err := mainWriter.ExecContext(ctx, "ROLLBACK")
		require.NoError(err)
	}()
	var output bytes.Buffer
	cmd := &cobra.Command{Use: "list"}
	cmd.SetContext(ctx)
	cmd.SetOut(&output)
	require.NoError(runEmbeddingsList(cmd, nil))
	assert.Contains(output.String(), "example-model")
}

func TestRunEmbeddingsListAlignsColumnsAfterWideModelName(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = dir
	cfg.Data.DataDir = dir
	cfg.Vector.DBPath = filepath.Join(dir, "vectors.db")
	cfg.Vector.Embeddings.Dimension = 4
	ctx := withTestConfig(t, cfg)
	main := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	backend, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: cfg.Vector.DBPath, MainDB: main.DB(), Dimension: 4})
	require.NoError(err)
	defer func() { require.NoError(backend.Close()) }()
	_, err = backend.CreateGeneration(ctx, "日本語の埋め込みモデル", 4, "example-fingerprint")
	require.NoError(err)

	var output bytes.Buffer
	cmd := &cobra.Command{Use: "list"}
	cmd.SetContext(ctx)
	cmd.SetOut(&output)
	require.NoError(runEmbeddingsList(cmd, nil))

	header, row, _ := strings.Cut(output.String(), "\n")
	beforeDim, _, found := strings.Cut(header, "DIM")
	require.True(found, header)
	beforeValue, _, found := strings.Cut(row, "4  ")
	require.True(found, row)
	assert.Equal(termtext.DisplayWidth(beforeDim), termtext.DisplayWidth(beforeValue))
}

func TestEmbeddingsListRequiresUpgradeWithoutWritingOldMetadata(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = dir
	cfg.Data.DataDir = dir
	cfg.Vector.DBPath = filepath.Join(dir, "vectors.db")
	cfg.Vector.Embeddings.Dimension = 4
	ctx := withTestConfig(t, cfg)
	main := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	backend, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: cfg.Vector.DBPath, MainDB: main.DB(), Dimension: 4})
	require.NoError(err)
	defer func() { require.NoError(backend.Close()) }()
	_, err = backend.CreateGeneration(ctx, "example-model", 4, "example")
	require.NoError(err)
	_, err = main.DB().ExecContext(t.Context(), "DELETE FROM applied_migrations WHERE name='embed_gen_backfill_active_v1'")
	require.NoError(err)
	cmd := &cobra.Command{Use: "list"}
	cmd.SetContext(ctx)
	err = runEmbeddingsList(cmd, nil)
	require.ErrorContains(err, "requires an upgrade")
	require.ErrorContains(err, "enable [vector]", "a restart alone skips vector upgrades while vector search is off")
	var marked bool
	require.NoError(main.DB().QueryRowContext(t.Context(), "SELECT EXISTS (SELECT 1 FROM applied_migrations WHERE name='embed_gen_backfill_active_v1')").Scan(&marked))
	assert.False(marked)
}

func TestEmbeddingsListReportsOldSchemaWithoutMigrating(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = dir
	cfg.Data.DataDir = dir
	cfg.Vector.DBPath = filepath.Join(dir, "vectors.db")
	cfg.Vector.Embeddings.Dimension = 4
	cfg.Vector.Enabled = true
	ctx := withTestConfig(t, cfg)
	backend, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: cfg.Vector.DBPath, Dimension: 4})
	require.NoError(err)
	defer func() { require.NoError(backend.Close()) }()
	_, err = backend.CreateGeneration(ctx, "example-model", 4, "example")
	require.NoError(err)
	_, err = backend.DB().ExecContext(t.Context(), "ALTER TABLE index_generations DROP COLUMN seeded_at")
	require.NoError(err)
	cmd := &cobra.Command{Use: "list"}
	cmd.SetContext(ctx)
	err = runEmbeddingsList(cmd, nil)
	require.ErrorContains(err, "requires an upgrade")
	require.NotContains(err.Error(), "enable [vector]")
	require.ErrorContains(err, "msgvault daemon restart")
	_, err = backend.DB().ExecContext(t.Context(), "SELECT seeded_at FROM index_generations")
	require.ErrorContains(err, "no such column", "listing must leave the old schema unchanged")
}
