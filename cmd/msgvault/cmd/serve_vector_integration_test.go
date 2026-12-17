//go:build sqlite_vec || pgvector

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
	"go.kenn.io/msgvault/internal/vector"
)

func TestRunServeCarriesLegacyLocalPersonConsent(t *testing.T) {
	c := lifecycleTestConfig(t.TempDir())
	c.Server.APIPort = freeTCPPort(t)
	c.Analytics.AutoBuildCache = false
	c.Vector = semanticPersonProviderTestConfig()
	c.Vector.Enabled, c.Vector.People.Enabled = true, true
	c.Vector.Embeddings = vector.EmbeddingsConfig{LocalOnly: true, Model: "nomic-embed-text", Dimension: 768}
	c.Vector.ApplyDefaults()
	legacy, err := c.Vector.ExactSemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	shared, err := c.Vector.SemanticPersonEmbeddingProfile()
	require.NoError(t, err)
	s := testutil.NewSQLiteTestStoreAt(t, c.DatabaseDSN())
	_, err = s.EnsurePersonSemanticEmbeddingProfile(t.Context(), legacy)
	require.NoError(t, err)
	_, _, err = s.GrantPersonSemanticEmbeddingConsent(t.Context(), legacy.Fingerprint, "test")
	require.NoError(t, err)
	require.NoError(t, s.Close())
	overrideSetupVectorFeatures(t, func(ctx context.Context, _ *store.Store, _ string, _ bool) (*vectorFeatures, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	cmd := &cobra.Command{Use: "serve"}
	cmd.SetContext(testInvocationContext(ctx, c, invocationOptions{}))
	done := make(chan error, 1)
	go func() {
		done <- runServe(cmd, nil)
		close(done)
	}()
	stopped := false
	t.Cleanup(func() {
		cancel()
		if stopped {
			return
		}
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			require.FailNow(t, "runServe did not stop")
		}
	})
	waitForServeHealth(t, c.Server.APIPort, done)
	cancel()
	select {
	case err := <-done:
		stopped = true
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "runServe did not stop")
	}
	s, err = store.Open(c.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	active, err := s.HasActivePersonSemanticEmbeddingConsent(t.Context(), shared.Fingerprint)
	require.NoError(t, err)
	assert.True(t, active)
}

// TestRunServeServesHealthWhileVectorInitBlocked verifies the daemon starts
// serving the HTTP API — with /health reporting vector status "initializing"
// — before the expensive vector backend setup completes. The vector init
// seam is overridden to block until daemon shutdown, so a passing test
// proves the API listener comes up independently of vector maintenance.
func TestRunServeServesHealthWhileVectorInitBlocked(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)
	oldCfg := cfg
	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	c.Server.APIPort = freeTCPPort(t)
	c.Analytics.AutoBuildCache = false
	c.Vector.ApplyDefaults()
	c.Vector.Enabled = true
	c.Vector.Embeddings.Endpoint = "http://localhost:11434/v1/embeddings"
	c.Vector.Embeddings.Model = "test-model"
	c.Vector.Embeddings.Dimension = 768
	cfg = c
	t.Cleanup(func() { cfg = oldCfg })

	// An existing archive starts with sampled statistics. Startup maintenance
	// must repair them even while vector initialization remains blocked. The
	// fixture holds more rows than the sample limit, so only a full ANALYZE
	// can replace the sampled statistics.
	t.Cleanup(store.OverrideSampledAnalysisLimitForTest(100))
	s := testutil.NewSQLiteTestStoreAt(t, c.DatabaseDSN())
	fixture := &dbtest.TestDB{DB: s.DB(), T: t}
	source := fixture.AddSource(dbtest.SourceOpts{Identifier: "account@example.com"})
	conversation := fixture.AddConversation(dbtest.ConversationOpts{SourceID: source})
	for range 400 {
		fixture.AddMessage(dbtest.MessageOpts{SourceID: source, ConversationID: conversation})
	}
	_, err := s.DB().ExecContext(t.Context(), "PRAGMA analysis_limit=100; ANALYZE messages")
	require.NoError(err)
	var stat string
	require.NoError(s.DB().QueryRowContext(t.Context(), "SELECT stat FROM sqlite_stat1 WHERE idx='idx_messages_source'").Scan(&stat))
	require.NotEqual("400 400", stat)
	sampled := stat

	// The seam blocks until the daemon shuts down (ctx cancelled), so
	// health is polled while vector init is guaranteed still pending. It
	// only returns once ctx is done, so ctx.Err() is always non-nil and
	// the seam never yields (nil, nil).
	overrideSetupVectorFeatures(t, func(ctx context.Context, _ *store.Store, _ string, _ bool) (*vectorFeatures, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := &cobra.Command{Use: "serve"}
	cmd.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServe(cmd, nil)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			require.NoError(err, "runServe")
		case <-time.After(10 * time.Second):
			require.FailNow("runServe did not stop after context cancellation")
		}
	})

	// Health must answer 200 while the vector init seam is still blocked.
	waitForServeHealth(t, cfg.Server.APIPort, errCh)

	healthURL := fmt.Sprintf("http://127.0.0.1:%d/health", cfg.Server.APIPort)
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

	require.Eventually(func() bool {
		return s.DB().QueryRowContext(t.Context(), "SELECT stat FROM sqlite_stat1 WHERE idx='idx_messages_source'").Scan(&stat) == nil && stat != sampled
	}, serveLifecycleTestTimeout, 25*time.Millisecond, "daemon startup must replace sampled message statistics")
}

func TestRunServeStartsVectorWhileAnalyticsInitializationBlocked(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	oldCfg := cfg
	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	c.Server.APIPort = freeTCPPort(t)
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
	waitForServeHealth(t, c.Server.APIPort, errCh)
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
