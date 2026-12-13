//go:build sqlite_vec && pgvector

package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/pgvector"
)

func TestGraniteMigrationPostgres(t *testing.T) {
	_, dsn := openServePGSchema(t)
	f := newLocalActivationFixture(t, setupOllamaTextModel)
	require.NoError(t, f.server.Shutdown(context.WithoutCancel(t.Context())))
	require.NoError(t, f.store.Close())
	snapshot, err := config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	_, err = config.EditConfigTables(f.cfg.ConfigFilePath(), snapshot.ETag, []config.TableEdit{
		{Path: []string{"data"}, Values: map[string]any{"database_url": dsn}},
		{Path: []string{"vector", "embeddings"}, Values: map[string]any{
			"local_only": true, "endpoint": "", "document_prefix": setupOllamaDocPrefix,
			"query_prefix": setupOllamaQueryPrefix, "max_input_chars": setupOllamaMaxInput,
		}},
	})
	require.NoError(t, err)
	snapshot, err = config.ReadConfigFile(f.cfg.ConfigFilePath())
	require.NoError(t, err)
	f.cfg, err = f.cfg.ReloadConfigFile(snapshot)
	require.NoError(t, err)
	f.state.cfg = f.cfg
	f.store, err = store.Open(dsn)
	require.NoError(t, err)
	require.NoError(t, f.store.InitSchema())
	_, _, err = testutil.CreateIndexedSourceMessage(t.Context(), f.store, "archive@example.test", "first", "Orchard", "The orchard has apples.")
	require.NoError(t, err)
	f.controller.store = f.store
	f.controller.dbPath = dsn
	f.server = api.NewServerWithOptions(api.ServerOptions{OperationGate: f.controller.gate, Config: f.cfg, Store: &storeAPIAdapter{store: f.store, config: f.cfg}, Logger: f.state.logger, VectorCfg: f.cfg.Vector})
	f.controller.server = f.server
	f.start(t)
	f.controller.runner = &storeAPIAdapter{config: f.cfg, store: f.store, operationGate: f.controller.gate}
	require.NoError(t, f.controller.Start(f.ctx, func(api.LocalEmbeddingsStatus) {}))
	assert.Equal(t, embedlocal.Granite30MModel, f.handle.vf.Cfg.Embeddings.Model)
	active, err := f.handle.vf.Backend.ActiveGeneration(f.ctx)
	require.NoError(t, err)
	assert.Equal(t, embedlocal.Granite30MModel, active.Model)
	results, _, err := f.handle.vf.HybridEngine.Search(f.ctx, hybrid.SearchRequest{Mode: hybrid.ModeVector, FreeText: "orchard", Limit: 5})
	require.NoError(t, err)
	assert.NotEmpty(t, results)
}

func TestReviewSwitchRejectsNewerActiveGenerationPostgres(t *testing.T) {
	_, dsn := openServePGSchema(t)
	st, err := store.Open(dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.InitSchemaContext(t.Context()))
	backend, err := pgvector.Open(t.Context(), pgvector.Options{DB: st.DB(), Dimension: 4})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	testSwitchRejectsNewerActiveGeneration(t, backend)
}

func TestRunServePostgreSQLSkipsSQLiteMaintenance(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	_, dsn := openServePGSchema(t)
	clearServerKeyEnvironment(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Data.DatabaseURL = dsn
	cfg.Server.APIPort = freeTCPPort(t)
	cfg.Analytics.Engine = config.AnalyticsEngineSQL
	cfg.Analytics.AutoBuildCache = false

	var logs bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	state := testInvocationWithConfig(cfg)
	state.logger = slog.New(slog.NewTextHandler(&logs, nil))
	command := &cobra.Command{Use: "serve"}
	command.SetContext(withInvocation(ctx, state))
	done := make(chan error, 1)
	go func() { done <- runServe(command, nil) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(err)
		case <-time.After(serveLifecycleTestTimeout):
			require.FailNow("daemon did not stop")
		}
		assert.NotContains(logs.String(), "failed to start SQLite maintenance")
	})
	waitForServeHealthBounded(t, cfg.Server.APIPort, done)
}

// openServePGSchema creates an isolated per-test schema on
// MSGVAULT_TEST_DB and returns a pgx *sql.DB scoped to it plus the
// schema-scoped DSN string. setupVectorFeatures detects PG from the DSN
// (mainPath) and migrates the pgvector tables into the schema via
// pgvector.Open. The schema is dropped on cleanup. Skips when
// MSGVAULT_TEST_DB is unset or not a postgres DSN.
func openServePGSchema(t *testing.T) (*sql.DB, string) {
	t.Helper()
	url := os.Getenv("MSGVAULT_TEST_DB")
	if !strings.HasPrefix(url, "postgres://") && !strings.HasPrefix(url, "postgresql://") {
		t.Skip("serve pgvector tests require MSGVAULT_TEST_DB to point at a PostgreSQL DSN")
	}

	buf := make([]byte, 8)
	_, err := rand.Read(buf)
	require.NoError(t, err, "random schema name")
	schemaName := "serve_vec_test_" + hex.EncodeToString(buf)

	setup, err := sql.Open("pgx", url)
	require.NoError(t, err, "open setup")
	defer func() { _ = setup.Close() }()
	_, err = setup.ExecContext(t.Context(), "CREATE SCHEMA "+schemaName)
	require.NoError(t, err, "create schema")

	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	testURL := url + sep + "search_path=" + schemaName + ",public"

	db, err := sql.Open("pgx", testURL)
	require.NoError(t, err, "open")
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() {
		_ = db.Close()
		cleanup, err := sql.Open("pgx", url)
		if err != nil {
			return
		}
		defer func() { _ = cleanup.Close() }()
		_, _ = cleanup.ExecContext(context.WithoutCancel(t.Context()), "DROP SCHEMA "+schemaName+" CASCADE")
	})
	return db, testURL
}

// TestSetupVectorFeatures_SucceedsOnPostgres is the inverse of the old
// refusal test: with the pgvector backend compiled in, setupVectorFeatures
// must succeed against a postgres:// DSN and wire up the backend, hybrid
// engine, and worker. Runs only with a live PG (MSGVAULT_TEST_DB).
func TestSetupVectorFeatures_SucceedsOnPostgres(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)

	savedCfg := cfg
	defer func() { cfg = savedCfg }()

	_, dsn := openServePGSchema(t)

	// setupVectorFeatures now takes a *store.Store; open one over the
	// schema-scoped DSN (which also runs the main-schema init).
	st, err := store.Open(dsn)
	require.NoError(
		err, "store.Open")

	t.Cleanup(func() { _ = st.Close() })
	require.NoError(
		st.InitSchema(), "InitSchema")

	db := st.DB()

	cfg = &config.Config{}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.Vector.Enabled = true
	cfg.Vector.Backend = "sqlite-vec" // Validate's backend gate; PG is selected from the DSN
	cfg.Vector.Embeddings.Endpoint = "http://localhost:11434/v1/embeddings"
	cfg.Vector.Embeddings.Model = "test-model"
	cfg.Vector.Embeddings.Dimension = 768
	cfg.Vector.Embeddings.BatchSize = 32

	vf, err := setupVectorFeatures(testCtx, st, dsn, false)
	require.NoError(
		err, "setupVectorFeatures on postgres DSN must succeed with pgvector built in")

	require.NotNil(vf, "vectorFeatures")
	t.Cleanup(func() {
		if vf.Close != nil {
			_ = vf.Close()
		}
	})
	assert.NotNil(vf.Backend, "Backend wired")
	assert.NotNil(vf.HybridEngine, "HybridEngine wired")
	assert.NotNil(vf.Runner, "Runner wired")

	// The pgvector schema was migrated into the isolated schema. Smoke-test
	// that the embedding tables exist.
	var n int
	require.NoError(
		db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM index_generations`).Scan(&n),
		"index_generations must exist after setupVectorFeatures migrated the pgvector schema")

	require.NoError(
		db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embed_watermark`).Scan(&n),
		"embed_watermark must exist after setupVectorFeatures migrated the pgvector schema")
}
