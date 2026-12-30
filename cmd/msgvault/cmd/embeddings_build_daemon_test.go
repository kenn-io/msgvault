//go:build sqlite_vec

package cmd

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/daemonjobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

func TestManagedEmbeddingsCommandsDispatch(t *testing.T) {
	for _, args := range [][]string{
		{"embeddings", "build", "--full-rebuild", "--yes"},
		{"embeddings", "resume", "--backstop"},
		{"build-embeddings", "--yes"},
	} {
		t.Run(args[0]+"/"+args[len(args)-1], func(t *testing.T) {
			adapter := &storeAPIAdapter{config: &config.Config{}}
			err := adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: args}, nil)
			require.ErrorContains(t, err, "vector search not enabled")
		})
	}
}

func TestSetupTextBuildRecoversBelowWatermark(t *testing.T) {
	t.Run("setup", func(t *testing.T) { testBuildBelowWatermark(t, false) })
	t.Run("settings", func(t *testing.T) { testBuildBelowWatermark(t, true) })
}

func testBuildBelowWatermark(t *testing.T, settings bool) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = dir, dir
	cfg.Vector.Enabled = true
	cfg.Vector.DBPath = filepath.Join(dir, "vectors.db")
	cfg.Vector.Embeddings.Model = "test-model"
	cfg.Vector.Embeddings.Dimension = 4
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
			return
		}
		requests.Add(int32(len(body.Input)))
		assert.NoError(t, writeFakeEmbeddingResponse(w, len(body.Input), 4))
	}))
	t.Cleanup(provider.Close)
	cfg.Vector.Embeddings.Endpoint = provider.URL
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	_, messageID, err := testutil.CreateIndexedSourceMessage(ctx, st, "archive@example.test", "first", "First", "First message")
	require.NoError(t, err)
	backend, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: cfg.Vector.DBPath, MainPath: cfg.DatabaseDSN(), MainDB: st.DB(), Dimension: 4})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	gen, err := backend.CreateGeneration(ctx, cfg.Vector.Embeddings.Model, 4, cfg.Vector.GenerationFingerprint())
	require.NoError(t, err)
	_, err = backend.DB().ExecContext(ctx, `INSERT INTO embed_watermark (generation_id, watermark_id) VALUES (?, ?)`, gen, messageID)
	require.NoError(t, err)
	adapter := &storeAPIAdapter{config: cfg, store: st, operationGate: api.NewSerialOperationGate()}
	server := httptest.NewServer(api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: adapter, Logger: testDiscardLogger()}).Router())
	t.Cleanup(server.Close)
	cmd := &cobra.Command{}
	cmd.SetContext(configureRemoteSyncTest(t, server.URL))
	settingsRequest := api.CLIRunRequest{Args: []string{"embeddings", "build", "--yes", "--setup-if-needed", "--backstop"}}
	if settings {
		require.NoError(t, adapter.RunCLICommand(ctx, settingsRequest, nil))
	} else {
		require.NoError(t, defaultSetupProvidersDeps().textBuild(cmd))
	}
	active, err := backend.ActiveGeneration(ctx)
	require.NoError(t, err)
	require.NotNil(t, active)
	assert.Equal(t, gen, active.ID)
	missing, err := st.MissingCount(ctx, int64(gen))
	require.NoError(t, err)
	assert.Zero(t, missing)
	assert.Equal(t, int32(1), requests.Load())
	if settings {
		require.NoError(t, adapter.RunCLICommand(ctx, settingsRequest, nil))
		again, err := backend.ActiveGeneration(ctx)
		require.NoError(t, err)
		require.NotNil(t, again)
		assert.Equal(t, gen, again.ID)
		assert.Equal(t, int32(1), requests.Load())
		return
	}
	require.NoError(t, defaultSetupProvidersDeps().textBuild(cmd))
	rebuilt, err := backend.ActiveGeneration(ctx)
	require.NoError(t, err)
	assert.NotEqual(t, gen, rebuilt.ID)
	assert.Equal(t, int32(2), requests.Load())
}

func TestManagedEmbeddingsReportsGateWait(t *testing.T) {
	t.Run("request canceled", func(t *testing.T) { testManagedGateWait(t, false) })
	t.Run("search turned off", func(t *testing.T) { testManagedGateWait(t, true) })
}

func testManagedGateWait(t *testing.T, disable bool) {
	t.Helper()
	gate := api.NewSerialOperationGate()
	release, ok := gate.BeginWorkContext(t.Context())
	require.True(t, ok)
	defer release()
	cfg := config.NewDefaultConfig()
	cfg.Vector.Enabled = true
	cfg.Vector.Embeddings.Endpoint = "https://example.com/v1"
	cfg.Vector.Embeddings.Model = "test-model"
	cfg.HomeDir, cfg.Data.DataDir = t.TempDir(), t.TempDir()
	sched := scheduler.New(nil)
	defer func() { <-sched.Stop().Done() }()
	adapter := &storeAPIAdapter{config: cfg, operationGate: gate, embeddingsScheduler: sched}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan api.CLIRunEvent, 1)
	result := make(chan error, 1)
	go func() {
		result <- adapter.RunCLICommand(ctx, api.CLIRunRequest{Args: []string{"embeddings", "build", "--yes"}}, func(event api.CLIRunEvent) error {
			select {
			case events <- event:
			default:
			}
			return nil
		})
	}()
	select {
	case event := <-events:
		assert.Equal(t, cliStreamStderr, event.Type)
		assert.Contains(t, event.Data, "Waiting for archive operation gate")
	case <-time.After(5 * time.Second):
		require.FailNow(t, "gate wait message was not emitted")
	}
	if disable {
		require.NoError(t, sched.SetEmbedJob(nil, "", false))
		require.ErrorContains(t, <-result, "search by meaning is off")
		return
	}
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
}

func TestManagedEmbeddingsBuildWithoutConfirmationAborts(t *testing.T) {
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = dir, dir
	cfg.Vector.Enabled = true
	cfg.Vector.DBPath = filepath.Join(dir, "vectors.db")
	cfg.Vector.Embeddings.Endpoint = "https://example.com/v1"
	cfg.Vector.Embeddings.Model = "test-model"
	cfg.Vector.Embeddings.Dimension = 4
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	_, err := st.DB().ExecContext(t.Context(), `DROP INDEX idx_messages_source_sent_at`)
	require.NoError(t, err)
	input, writer, err := os.Pipe()
	require.NoError(t, err)
	oldStdin := os.Stdin
	os.Stdin = input
	defer func() { os.Stdin = oldStdin; _ = writer.Close(); _ = input.Close() }()
	adapter := &storeAPIAdapter{config: cfg, store: st, operationGate: api.NewSerialOperationGate()}
	result := make(chan error, 1)
	go func() {
		result <- adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"embeddings", "build", "--full-rebuild"}}, nil)
	}()
	select {
	case err := <-result:
		require.ErrorContains(t, err, "aborted")
		// The dropped index probes whether runEmbedWithOptions skips full DDL on the current-schema fast path.
		var count int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_messages_source_sent_at'`).Scan(&count))
		require.Zero(t, count)
	case <-time.After(20 * time.Second):
		require.FailNow(t, "build waited on daemon stdin")
	}
}

func TestManagedEmbeddingsSQLLoggingFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"resume slow equals", []string{"embeddings", "resume", "--log-sql-slow-ms=25"}, "configure daemon SQL logging with [log] sql_trace or sql_slow_ms instead of CLI flags"},
		{"false and zero", []string{"embeddings", "build", "--log-sql=false", "--log-sql-slow-ms=0"}, "shutting down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := api.NewSerialOperationGate()
			gate.StartDrain()
			cfg := config.NewDefaultConfig()
			cfg.Vector.Enabled = true
			cfg.Vector.Embeddings.Model = "test-model"
			cfg.Vector.Embeddings.Endpoint = "https://example.com/v1"
			adapter := &storeAPIAdapter{config: cfg, operationGate: gate}
			err := adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: tc.args}, nil)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestManagedEmbeddingsReconcilesMessageChangedDuringYield(t *testing.T) {
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = dir, dir
	cfg.Vector.Enabled = true
	cfg.Vector.DBPath = filepath.Join(dir, "vectors.db")
	cfg.Vector.Embeddings.Model = "test-model"
	cfg.Vector.Embeddings.Dimension = 4
	cfg.Vector.Embeddings.BatchSize = 1
	cfg.Vector.Embeddings.APIKeyEnv = "TEST_EMBEDDING_KEY"
	firstRequest, releaseFirst := make(chan struct{}), make(chan struct{})
	signals := make(chan (<-chan struct{}), 1)
	transport := http.DefaultTransport
	http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
		select {
		case signals <- jobctx.PreemptionSignal(r.Context()):
		default:
		}
		return transport.RoundTrip(r)
	})
	defer func() { http.DefaultTransport = transport }()
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer synthetic-key", r.Header.Get("Authorization"))
		var body struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
			return
		}
		if requests.Add(1) == 1 {
			close(firstRequest)
			select {
			case <-releaseFirst:
			case <-r.Context().Done():
				return
			}
		}
		assert.NoError(t, writeFakeEmbeddingResponse(w, len(body.Input), 4))
	}))
	t.Cleanup(provider.Close)
	cfg.Vector.Embeddings.Endpoint = provider.URL
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	_, firstID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "archive@example.test", "first", "One", "First message")
	require.NoError(t, err)
	_, _, err = testutil.CreateIndexedSourceMessage(t.Context(), st, "archive@example.test", "second", "Two", "Second message")
	require.NoError(t, err)
	gate := api.NewSerialOperationGate()
	sched := scheduler.New(nil).WithWorkTracker(daemonjobs.Label(gate, "sync")).WithYieldPollInterval(10 * time.Millisecond)
	t.Cleanup(func() { <-sched.Stop().Done() })
	adapter := &storeAPIAdapter{config: cfg, store: st, operationGate: gate, embeddingsScheduler: sched}
	result := make(chan error, 1)
	go func() {
		result <- adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"embeddings", "build", "--full-rebuild", "--yes"}, Env: map[string]string{"TEST_EMBEDDING_KEY": "synthetic-key"}}, nil)
	}()
	select {
	case <-firstRequest:
	case err := <-result:
		require.FailNowf(t, "build ended before provider", "%v", err)
	case <-time.After(20 * time.Second):
		require.FailNow(t, "provider did not start")
	}
	entered, update := make(chan struct{}), make(chan struct{})
	changed := make(chan error, 1)
	go func() {
		release, ok := gate.BeginRequestWorkContext(t.Context(), "sync")
		if !ok {
			changed <- t.Context().Err()
			return
		}
		defer release()
		close(entered)
		select {
		case <-update:
		case <-t.Context().Done():
			return
		}
		changed <- st.UpsertMessageBodyContext(t.Context(), firstID, sql.NullString{String: "Updated first message", Valid: true}, sql.NullString{})
	}()
	require.Eventually(t, gate.HasRequestWaiters, 10*time.Second, 10*time.Millisecond)
	signal := <-signals
	require.NotNil(t, signal)
	select {
	case <-signal:
	case <-time.After(20 * time.Second):
		require.FailNow(t, "build was not asked to yield")
	}
	close(releaseFirst)
	select {
	case <-entered:
	case err := <-result:
		require.FailNowf(t, "build ended before sync", "%v", err)
	case <-time.After(20 * time.Second):
		require.FailNow(t, "sync did not run")
	}
	err = adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"embeddings", "resume"}}, nil)
	assert.True(t, adapter.EmbeddingsBuildRunning())
	require.ErrorContains(t, err, "already running")
	backend, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: cfg.Vector.DBPath, MainPath: cfg.DatabaseDSN(), MainDB: st.DB(), Dimension: 4})
	require.NoError(t, err)
	defer func() { _ = backend.Close() }()
	srv := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: adapter, Backend: backend, VectorCfg: cfg.Vector, VectorStatus: api.VectorStatusInitializing, Logger: testDiscardLogger()})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/search/coverage", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var coverage api.SearchCoverageResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &coverage))
	assert.Equal(t, api.SearchCoverageInitializing, coverage.Status)
	assert.Empty(t, coverage.Actions)
	state := &invocation{cfg: cfg}
	personGate := vector.NewPinnedExactSemanticPersonEmbeddingGate(cfg.Vector, currentSemanticPersonVectorConfigSource(state), st)
	runtime, err := newEmbeddingRuntime(cfg.Vector, embeddingRuntimeDeps{Backend: backend, VectorsDB: backend.DB(), MainDB: st.DB(), Store: st, PersonGate: personGate, APIKey: "synthetic-key"})
	require.NoError(t, err)
	job := &scheduler.EmbedJob{Worker: runtime.Runner, Backend: backend, Store: st, Convergence: runtime.Convergence, Fingerprint: cfg.Vector.GenerationFingerprint(), BackstopInterval: -1}
	require.NoError(t, job.Run(t.Context()))
	scheduledActive, err := backend.ActiveGeneration(t.Context())
	require.NoError(t, err)
	assert.Equal(t, vector.GenerationID(1), scheduledActive.ID)
	close(update)
	require.NoError(t, <-changed)
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		require.FailNow(t, "build did not finish")
	}
	assert.False(t, adapter.EmbeddingsBuildRunning())
	active, err := backend.ActiveGeneration(t.Context())
	require.NoError(t, err)
	assert.Equal(t, vector.GenerationID(1), active.ID)
	missing, err := st.MissingCount(t.Context(), int64(active.ID))
	require.NoError(t, err)
	assert.Zero(t, missing)
	assert.Equal(t, int32(3), requests.Load())
}

func TestManagedEmbeddingsRejectsReplacedScopedSourceAfterYield(t *testing.T) {
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = dir, dir
	cfg.Vector.Enabled = true
	cfg.Vector.DBPath = filepath.Join(dir, "vectors.db")
	cfg.Vector.Embeddings.Model = "test-model"
	cfg.Vector.Embeddings.Dimension = 4
	cfg.Vector.Embeddings.BatchSize = 1
	cfg.Vector.Embeddings.APIKeyEnv = "TEST_EMBEDDING_KEY"
	started, release := make(chan struct{}), make(chan struct{})
	signals := make(chan (<-chan struct{}), 1)
	transport := http.DefaultTransport
	http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
		select {
		case signals <- jobctx.PreemptionSignal(r.Context()):
		default:
		}
		return transport.RoundTrip(r)
	})
	defer func() { http.DefaultTransport = transport }()
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
			return
		}
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		assert.NoError(t, writeFakeEmbeddingResponse(w, len(body.Input), 4))
	}))
	t.Cleanup(provider.Close)
	cfg.Vector.Embeddings.Endpoint = provider.URL
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	source, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "original@example.test", "first", "First", "First message")
	require.NoError(t, err)
	_, _, err = testutil.CreateIndexedSourceMessage(t.Context(), st, "original@example.test", "second", "Second", "Second message")
	require.NoError(t, err)
	gate := api.NewSerialOperationGate()
	sched := scheduler.New(nil).WithWorkTracker(daemonjobs.Label(gate, "sync")).WithYieldPollInterval(10 * time.Millisecond)
	t.Cleanup(func() { <-sched.Stop().Done() })
	adapter := &storeAPIAdapter{config: cfg, store: st, operationGate: gate, embeddingsScheduler: sched}
	result := make(chan error, 1)
	go func() {
		result <- adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"embeddings", "build", "--full-rebuild", "--yes", "--account", "original@example.test"}, Env: map[string]string{"TEST_EMBEDDING_KEY": "synthetic-key"}}, nil)
	}()
	select {
	case <-started:
	case <-time.After(20 * time.Second):
		require.FailNow(t, "provider did not start")
	}
	entered, finish := make(chan struct{}), make(chan struct{})
	go func() {
		done, ok := gate.BeginRequestWorkContext(t.Context(), "account replacement")
		if !ok {
			return
		}
		defer done()
		close(entered)
		select {
		case <-finish:
		case <-t.Context().Done():
		}
	}()
	require.Eventually(t, gate.HasRequestWaiters, 10*time.Second, 10*time.Millisecond)
	signal := <-signals
	require.NotNil(t, signal)
	select {
	case <-signal:
	case <-time.After(20 * time.Second):
		require.FailNow(t, "build was not asked to yield")
	}
	close(release)
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		require.FailNow(t, "replacement did not enter")
	}
	require.NoError(t, testutil.RemoveSource(st, source.ID))
	testutil.InsertSourceWithID(t, st, source.ID, source.SourceType, "replacement@example.test")
	replacement, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "replacement@example.test", "replacement", "Replacement", "Private replacement message")
	require.NoError(t, err)
	require.Equal(t, source.ID, replacement.ID)
	close(finish)
	select {
	case err := <-result:
		require.ErrorContains(t, err, "embedding scope changed")
	case <-time.After(20 * time.Second):
		require.FailNow(t, "build did not finish")
	}
	assert.Equal(t, int32(1), calls.Load(), "replacement message must not reach the provider")
}

func TestManagedEmbeddingsStreamsWorkerWarnings(t *testing.T) {
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = dir, dir
	cfg.Vector.Enabled = true
	cfg.Vector.DBPath = filepath.Join(dir, "vectors.db")
	cfg.Vector.Embeddings.Model = "test-model"
	cfg.Vector.Embeddings.Dimension = 4
	cfg.Vector.Embeddings.APIKeyEnv = "TEST_EMBEDDING_KEY"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "synthetic provider failure", http.StatusBadRequest)
	}))
	t.Cleanup(provider.Close)
	cfg.Vector.Embeddings.Endpoint = provider.URL
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	_, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "archive@example.test", "first", "First", "First message")
	require.NoError(t, err)
	adapter := &storeAPIAdapter{config: cfg, store: st, operationGate: api.NewSerialOperationGate()}
	var stderr strings.Builder
	err = adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"embeddings", "build", "--full-rebuild", "--yes"}, Env: map[string]string{"TEST_EMBEDDING_KEY": "synthetic-key"}}, func(event api.CLIRunEvent) error {
		if event.Type == cliStreamStderr {
			stderr.WriteString(event.Data)
		}
		return nil
	})
	assert.Contains(t, stderr.String(), "embed batch failed", "build error: %v", err)
}

func TestDaemonPersonConsentTracksSavedPolicy(t *testing.T) {
	ctx := t.Context()
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.NoError(t, writeFakeEmbeddingResponse(w, 1, 4))
	}))
	t.Cleanup(provider.Close)
	cfg := sourceTestConfig(t)
	cfg.Vector = semanticPersonProviderTestConfig()
	cfg.Vector.DBPath = filepath.Join(cfg.HomeDir, "vectors.db")
	cfg.Vector.Embeddings.Endpoint = provider.URL
	cfg.Vector.People.Enabled = false
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	adapter := &storeAPIAdapter{config: cfg, store: st}
	backend, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: cfg.Vector.DBPath, MainPath: cfg.DatabaseDSN(), MainDB: st.DB(), Dimension: 4})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backend.Close()) })
	gate := vector.NewPinnedExactSemanticPersonEmbeddingGate(cfg.Vector, currentSemanticPersonVectorConfigSource(&invocation{cfg: cfg}), st)
	runtime, err := newEmbeddingRuntime(cfg.Vector, embeddingRuntimeDeps{
		Backend: backend, VectorsDB: backend.DB(), MainDB: st.DB(), Store: st,
		PersonGate: gate, APIKey: "synthetic-key",
	})
	require.NoError(t, err)
	query := func() error {
		_, err := runtime.PersonQueryClient.EmbedQuery(ctx, "synthetic person")
		return err
	}
	saved := *cfg
	saved.Vector.People.Enabled = true
	saved.Vector.DBPath = filepath.Join(t.TempDir(), "other.db")
	require.NoError(t, saved.Save())
	grant := func() string {
		t.Helper()
		profile, err := saved.Vector.SemanticPersonEmbeddingProfile()
		require.NoError(t, err)
		out, err := maintenanceOutput(ctx, adapter, "person", "provider", "consent", "--semantic-embeddings", "--yes")
		require.NoError(t, err, out)
		assert.Contains(t, out, profile.Fingerprint)
		active, err := st.HasActivePersonSemanticEmbeddingConsent(ctx, profile.Fingerprint)
		require.NoError(t, err)
		require.True(t, active)
		return profile.Fingerprint
	}
	first := grant()
	require.NoError(t, query())
	saved.Vector.People.RetentionPosture = "limited_retention"
	require.NoError(t, saved.Save())
	require.ErrorIs(t, query(), vector.ErrSemanticPersonEmbeddingConsentRequired)
	second := grant()
	require.NotEqual(t, first, second)
	require.NoError(t, query())
	out, err := maintenanceOutput(ctx, adapter, "person", "provider", "revoke", "--semantic-embeddings")
	require.NoError(t, err, out)
	require.ErrorIs(t, query(), vector.ErrSemanticPersonEmbeddingConsentRequired)
	saved.Vector.Embeddings.Model = "replacement-model"
	require.NoError(t, saved.Save())
	third := grant()
	require.NotEqual(t, second, third)
	out, err = maintenanceOutput(ctx, adapter, "person", "provider", "status", "--semantic-embeddings")
	require.NoError(t, err, out)
	assert.Contains(t, out, third)
	require.ErrorIs(t, query(), vector.ErrSemanticPersonEmbeddingRuntimeStale)
	assert.Equal(t, int32(2), requests.Load())
	assert.NoFileExists(t, saved.Vector.DBPath)
}

func TestManagedEmbeddingsBuildUsesSavedRecipeAndRunningArchive(t *testing.T) {
	for _, scenario := range []string{"saved provider", "published builtin", "explicitly disabled", "explicitly disabled mixed case"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			cfg := config.NewDefaultConfig()
			cfg.HomeDir, cfg.Data.DataDir = dir, dir
			cfg.Vector.Enabled = true
			cfg.Vector.DBPath = filepath.Join(dir, "vectors.db")
			cfg.Vector.Embeddings.Model = "running-model"
			cfg.Vector.Embeddings.Dimension = 4
			cfg.Vector.Embeddings.APIKeyEnv = "TEST_EMBEDDING_KEY"
			var model string
			var inputs []string
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Model string   `json:"model"`
					Input []string `json:"input"`
				}
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
					return
				}
				model = body.Model
				inputs = body.Input
				assert.NoError(t, writeFakeEmbeddingResponse(w, len(body.Input), 4))
			}))
			t.Cleanup(provider.Close)
			cfg.Vector.Embeddings.Endpoint = provider.URL
			saved := *cfg
			saved.Vector.Embeddings.Model = "saved-model"
			stripQuotes := false
			saved.Vector.Preprocess.StripQuotes = &stripQuotes
			saved.Vector.DBPath = filepath.Join(dir, "other-vectors.db")
			switch scenario {
			case "published builtin":
				endpoint := localEmbeddingEndpoint
				oldDir := localEmbeddingsDir
				localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return provider.URL, nil }
				localEmbeddingsDir = func() (string, error) { return filepath.Join(dir, "embeddings"), nil }
				t.Cleanup(func() { localEmbeddingEndpoint, localEmbeddingsDir = endpoint, oldDir })
				// Omit [vector] enabled so the saved file leaves text search unset.
				require.NoError(t, os.WriteFile(cfg.ConfigFilePath(), []byte(fmt.Sprintf("[data]\ndata_dir = %q\n[vector.preprocess]\nstrip_quotes = false\n", dir)), 0o600))
			case "explicitly disabled", "explicitly disabled mixed case":
				key := "enabled"
				if scenario == "explicitly disabled mixed case" {
					key = "Enabled"
				}
				require.NoError(t, os.WriteFile(cfg.ConfigFilePath(), []byte(fmt.Sprintf("[data]\ndata_dir = %q\n[vector]\n%s = false\n", dir, key)), 0o600))
			default:
				require.NoError(t, saved.Save())
			}
			st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			_, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "archive@example.test", "first", "First", "First message\n> quoted text")
			require.NoError(t, err)
			adapter := &storeAPIAdapter{config: cfg, store: st, operationGate: api.NewSerialOperationGate()}
			published := cfg.Vector
			published.Embeddings.LocalOnly = true
			published.Embeddings.Model = "builtin-model"
			server := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Backend: &fakeCmdVectorBackend{}, VectorCfg: published, Logger: testDiscardLogger()})
			t.Cleanup(func() { _ = server.Shutdown(context.WithoutCancel(t.Context())) })
			ctx := server.WithPublishedVectorConfig(t.Context())
			err = adapter.RunCLICommand(ctx, api.CLIRunRequest{Args: []string{"embeddings", "build", "--full-rebuild", "--yes"}, Env: map[string]string{"TEST_EMBEDDING_KEY": "synthetic-key"}}, nil)
			if strings.HasPrefix(scenario, "explicitly disabled") {
				require.ErrorContains(t, err, "vector search not enabled")
				assert.Empty(t, inputs)
				return
			}
			require.NoError(t, err)
			if scenario == "saved provider" {
				assert.Equal(t, "saved-model", model)
				require.Len(t, inputs, 1)
				assert.Contains(t, inputs[0], "quoted text")
				backend, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: cfg.Vector.DBPath, MainPath: cfg.DatabaseDSN(), MainDB: st.DB(), Dimension: 4})
				require.NoError(t, err)
				defer func() { _ = backend.Close() }()
				active, err := backend.ActiveGeneration(t.Context())
				require.NoError(t, err)
				assert.Equal(t, "saved-model", active.Model)
				_, err = os.Stat(saved.Vector.DBPath)
				assert.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

func TestManagedEmbedCancelledBeforeStoreOpen(t *testing.T) {
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = dir, dir
	ctx, cancel := context.WithCancel(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	cancel()
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	err := runEmbedWithOptions(cmd, managedEmbedOptions{yield: func() error { return nil }})
	require.ErrorIs(t, err, context.Canceled)
	_, err = os.Stat(cfg.DatabaseDSN())
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestManagedEmbeddingsStartupPolicy(t *testing.T) {
	ctx := t.Context()
	cfg := sourceTestConfig(t)
	cfg.Vector.Enabled = true
	cfg.Vector.DBPath = filepath.Join(cfg.Data.DataDir, "vectors.db")
	cfg.Vector.Embeddings.Model = "test-model"
	cfg.Vector.Embeddings.Dimension = 4
	var sent atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
			return
		}
		for _, input := range body.Input {
			assert.NotContains(t, input, "excluded")
			assert.Contains(t, input, "eligible")
			sent.Add(1)
		}
		assert.NoError(t, writeFakeEmbeddingResponse(w, len(body.Input), 4))
	}))
	t.Cleanup(provider.Close)
	cfg.Vector.Embeddings.Endpoint = provider.URL
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	source, err := st.GetOrCreateSource("beeper", "quiet-account")
	require.NoError(t, err)
	room, err := st.EnsureConversation(ctx, source.ID, "quiet-room", "Quiet room")
	require.NoError(t, err)
	_, err = st.UpsertMessageContext(ctx, &store.Message{SourceID: source.ID, ConversationID: room, SourceMessageID: "quiet", MessageType: "beeper", Subject: sql.NullString{String: "excluded", Valid: true}})
	require.NoError(t, err)
	_, _, err = testutil.CreateIndexedSourceMessage(ctx, st, "archive@example.test", "other", "eligible", "eligible text")
	require.NoError(t, err)
	cfg.ConversationPolicy.Overrides = []conversationpolicy.Override{{SourceType: "beeper", SourceIdentifier: source.Identifier, ConversationID: "quiet-room", Tier: conversationpolicy.Full}}
	require.NoError(t, initializeConversationPolicy(ctx, st, cfg, time.Now()))
	cfg.ConversationPolicy.Overrides[0].Tier = conversationpolicy.Cold
	ready := make(chan struct{})
	a := &storeAPIAdapter{config: cfg, store: st, operationGate: api.NewSerialOperationGate(), policyReady: ready}
	req := api.CLIRunRequest{Args: []string{"embeddings", "build", "--full-rebuild", "--yes"}}
	require.ErrorContains(t, a.RunCLICommand(ctx, req, nil), "conversation policy")
	require.Zero(t, sent.Load())
	require.NoError(t, initializeConversationPolicy(ctx, st, cfg, time.Now()))
	close(ready)
	require.NoError(t, a.RunCLICommand(ctx, req, nil))
	assert.Equal(t, int32(1), sent.Load())
}

func TestDaemonArchiveEncodingOutputFailure(t *testing.T) {
	for _, report := range []string{"Repair Summary", "for re-embedding."} {
		t.Run(report, func(t *testing.T) {
			ctx := t.Context()
			cfg := sourceTestConfig(t)
			cfg.Vector.Enabled = true
			cfg.Vector.DBPath = filepath.Join(cfg.Data.DataDir, "vectors.db")
			cfg.Vector.Embeddings.Dimension = 4
			st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			_, id, err := testutil.CreateIndexedSourceMessage(ctx, st, "archive@example.test", "first", "First", "body")
			require.NoError(t, err)
			backend, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: cfg.Vector.DBPath, MainPath: cfg.DatabaseDSN(), MainDB: st.DB(), Dimension: 4})
			require.NoError(t, err)
			t.Cleanup(func() { _ = backend.Close() })
			gen, err := backend.CreateGeneration(ctx, "test-model", 4, cfg.Vector.GenerationFingerprint())
			require.NoError(t, err)
			_, err = backend.DB().ExecContext(ctx, "INSERT INTO embed_watermark (generation_id,watermark_id) VALUES (?,?)", gen, id+10)
			require.NoError(t, err)
			_, err = st.DB().ExecContext(ctx, "UPDATE messages SET subject=?, embed_gen=? WHERE id=?", "broken\x80", gen, id)
			require.NoError(t, err)
			a := &storeAPIAdapter{store: st, config: cfg}
			closed := errors.New("output closed")
			err = a.RunCLIRepairEncoding(ctx, func(e api.CLIRepairEncodingEvent) error {
				if strings.Contains(e.Data, report) {
					return closed
				}
				return nil
			})
			require.ErrorIs(t, err, closed)
			var cleared bool
			require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT embed_gen IS NULL FROM messages WHERE id=?", id).Scan(&cleared))
			assert.True(t, cleared)
			var watermark int64
			require.NoError(t, backend.DB().QueryRowContext(ctx, "SELECT watermark_id FROM embed_watermark WHERE generation_id=?", gen).Scan(&watermark))
			assert.Less(t, watermark, id)
		})
	}
}
