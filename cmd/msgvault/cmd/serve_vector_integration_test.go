//go:build sqlite_vec || pgvector

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqliteplanner"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
	"go.kenn.io/msgvault/internal/vector"
)

// TestRunServeServesHealthWhileVectorInitBlocked verifies the daemon starts
// serving the HTTP API — with /health reporting vector status "initializing"
// — before the expensive vector backend setup completes. The vector init
// seam is overridden to block until the health checks finish, so a passing test
// proves the API listener comes up independently of vector maintenance.
func TestRunServeServesHealthWhileVectorInitBlocked(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)
	oldCfg := cfg
	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	c.Server.APIPort = 0
	c.Analytics.AutoBuildCache = false
	c.Vector = semanticPersonProviderTestConfig()
	c.Vector.Embeddings = vector.EmbeddingsConfig{LocalOnly: true, Model: "nomic-embed-text", Dimension: 768}
	c.Vector.ApplyDefaults()
	legacy, err := c.Vector.ExactSemanticPersonEmbeddingProfile()
	require.NoError(err)
	shared, err := c.Vector.SemanticPersonEmbeddingProfile()
	require.NoError(err)
	cfg = c
	t.Cleanup(func() { cfg = oldCfg })

	// An existing archive starts with sampled statistics. Startup maintenance
	// must repair them after vector initialization releases the operation gate. The
	// fixture holds more rows than the sample limit, so only a full ANALYZE
	// can replace the sampled statistics.
	t.Cleanup(sqliteplanner.OverrideSampledAnalysisLimitForTest(10))
	s := testutil.NewSQLiteTestStoreAt(t, c.DatabaseDSN())
	_, err = s.EnsurePersonSemanticEmbeddingProfile(t.Context(), legacy)
	require.NoError(err)
	_, _, err = s.GrantPersonSemanticEmbeddingConsent(t.Context(), legacy.Fingerprint, "test")
	require.NoError(err)
	fixture := &dbtest.TestDB{DB: s.DB(), T: t}
	source := fixture.AddSource(dbtest.SourceOpts{Identifier: "account@example.com"})
	conversation := fixture.AddConversation(dbtest.ConversationOpts{SourceID: source})
	for range 40 {
		fixture.AddMessage(dbtest.MessageOpts{SourceID: source, ConversationID: conversation})
	}
	_, err = s.DB().ExecContext(t.Context(), "PRAGMA analysis_limit=10; ANALYZE messages")
	require.NoError(err)
	var stat string
	require.NoError(s.DB().QueryRowContext(t.Context(), "SELECT stat FROM sqlite_stat1 WHERE idx='idx_messages_source'").Scan(&stat))
	require.NotEqual("40 40", stat)
	sampled := stat

	vectorStarted := make(chan struct{})
	releaseVector := make(chan struct{})
	// Hold the operation gate until health has answered. If initialization
	// acquires it first, maintenance must wait for this simulated work to end.
	overrideSetupVectorFeatures(t, func(ctx context.Context, _ *store.Store, _ string, _ bool) (*vectorFeatures, error) {
		close(vectorStarted)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-releaseVector:
			// This test needs no backend to publish after the health checks.
			return nil, errors.New("vector initialization released by test")
		}
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := &cobra.Command{Use: "serve"}
	cmd.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServe(cmd, nil)
	}()
	stopped := false
	t.Cleanup(func() {
		cancel()
		if stopped {
			return
		}
		select {
		case err := <-errCh:
			require.NoError(err, "runServe")
		case <-time.After(10 * time.Second):
			require.FailNow("runServe did not stop after context cancellation")
		}
	})

	select {
	case <-vectorStarted:
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("vector initialization did not start")
	}
	// Health must answer 200 while the vector init seam is still blocked.
	port := waitForServeHealth(t, cfg.Data.DataDir, errCh)

	healthURL := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	var health struct {
		Status string `json:"status"`
		Vector *struct {
			Status string `json:"status"`
		} `json:"vector"`
	}
	require.Eventually(func() bool {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, healthURL, nil)
		if err != nil {
			return false
		}
		resp, err := http.DefaultClient.Do(request)
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		return json.NewDecoder(resp.Body).Decode(&health) == nil
	}, 10*time.Second, 25*time.Millisecond, "health must answer while vector init is blocked")
	require.NotNil(health.Vector)
	assert.Equal("initializing", health.Vector.Status)

	close(releaseVector)
	require.Eventually(func() bool {
		return s.DB().QueryRowContext(t.Context(), "SELECT stat FROM sqlite_stat1 WHERE idx='idx_messages_source'").Scan(&stat) == nil && stat != sampled
	}, serveLifecycleTestTimeout, 25*time.Millisecond, "daemon startup must replace sampled message statistics")
	cancel()
	select {
	case err := <-errCh:
		stopped = true
		require.NoError(err, "runServe")
	case <-time.After(10 * time.Second):
		require.FailNow("runServe did not stop after context cancellation")
	}
	active, err := s.HasActivePersonSemanticEmbeddingConsent(t.Context(), shared.Fingerprint)
	require.NoError(err)
	assert.True(active)
}

func TestRunServeStartsVectorWhileAnalyticsInitializationBlocked(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	oldCfg := cfg
	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	testutil.WriteSQLiteTestArchive(t, c.DatabaseDSN())
	c.Server.APIPort = 0
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	c.Vector.ApplyDefaults()
	c.Vector.Enabled = true
	c.Vector.Embeddings.Endpoint = "http://localhost:11434/v1/embeddings"
	c.Vector.Embeddings.Model = "test-model"
	c.Vector.Embeddings.Dimension = 768
	cfg = c
	t.Cleanup(func() { cfg = oldCfg })

	analyticsStarted := make(chan struct{})
	releaseAnalytics := make(chan struct{})
	stubBuildCacheSubprocess(t, func(context.Context, bool) error {
		close(analyticsStarted)
		<-releaseAnalytics
		return nil
	})
	vectorStarted := make(chan struct{})
	overrideSetupVectorFeatures(t, func(ctx context.Context, _ *store.Store, _ string, _ bool) (*vectorFeatures, error) {
		close(vectorStarted)
		<-ctx.Done()
		return nil, ctx.Err()
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := &cobra.Command{Use: "serve"}
	cmd.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	errCh := make(chan error, 1)
	go func() { errCh <- runServe(cmd, nil) }()

	select {
	case <-analyticsStarted:
	case err := <-errCh:
		require.NoError(err, "runServe exited before analytics initialization")
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("analytics initialization did not start")
	}
	waitForServeHealth(t, c.Data.DataDir, errCh)
	select {
	case <-vectorStarted:
	case err := <-errCh:
		require.NoError(err, "runServe exited before vector initialization")
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("vector initialization did not start while analytics initialization was blocked")
	}

	close(releaseAnalytics)
	cancel()
	select {
	case err := <-errCh:
		require.NoError(err, "runServe")
	case <-time.After(10 * time.Second):
		require.FailNow("runServe did not stop after context cancellation")
	}
}
