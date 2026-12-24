package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/visual"
)

// minimalVectorBackend is a minimal vector.Backend for status tests. Embed the
// interface so only the methods a test touches need implementations; the
// status tests never call any of them.
type minimalVectorBackend struct {
	vector.Backend
}

func testServerOptions(t *testing.T, backend vector.Backend) ServerOptions {
	t.Helper()
	return ServerOptions{
		Config:  &config.Config{},
		Logger:  slog.New(slog.DiscardHandler),
		Backend: backend,
	}
}

func TestVectorStatusDerivedFromOptions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		opts ServerOptions
		want VectorStatus
	}{
		{"no backend defaults to disabled", testServerOptions(t, nil), VectorStatusDisabled},
		{"backend defaults to ready", testServerOptions(t, &minimalVectorBackend{}), VectorStatusReady},
		{
			"explicit initializing wins",
			func() ServerOptions {
				o := testServerOptions(t, nil)
				o.VectorStatus = VectorStatusInitializing
				return o
			}(),
			VectorStatusInitializing,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewServerWithOptions(tt.opts)
			status, errMsg := srv.VectorStatus()
			assert.Equal(t, tt.want, status)
			assert.Empty(t, errMsg)
		})
	}
}

func TestSetVectorFeaturesTransitionsToReady(t *testing.T) {
	t.Parallel()
	opts := testServerOptions(t, nil)
	opts.VectorStatus = VectorStatusInitializing
	srv := NewServerWithOptions(opts)

	backend := &minimalVectorBackend{}
	srv.SetVectorFeatures(nil, nil, backend, vector.Config{})

	status, errMsg := srv.VectorStatus()
	assert.Equal(t, VectorStatusReady, status)
	assert.Empty(t, errMsg)
	_, gotBackend, _ := srv.vectorComponents()
	require.NotNil(t, gotBackend)
}

func TestSetVectorInitErrorNilIsNoOp(t *testing.T) {
	t.Parallel()
	opts := testServerOptions(t, nil)
	opts.VectorStatus = VectorStatusInitializing
	srv := NewServerWithOptions(opts)

	srv.SetVectorInitError(nil)

	status, errMsg := srv.VectorStatus()
	assert.Equal(t, VectorStatusInitializing, status)
	assert.Empty(t, errMsg)
}

func TestSetVectorStaleEmptyIsNoOp(t *testing.T) {
	t.Parallel()
	opts := testServerOptions(t, &minimalVectorBackend{})
	srv := NewServerWithOptions(opts)

	srv.SetVectorStale("")

	status, errMsg := srv.VectorStatus()
	assert.Equal(t, VectorStatusReady, status)
	assert.Empty(t, errMsg)
}

func TestSimilarSearchStale503(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	opts := testServerOptions(t, nil)
	opts.VectorStatus = VectorStatusInitializing
	srv := NewServerWithOptions(opts)
	srv.SetVectorStale("active=\"old:1\" configured=\"new:2\"; run `msgvault embeddings build --full-rebuild`")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/similar?message_id=1", nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	require.Equal(http.StatusServiceUnavailable, rec.Code)
	var body struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal("index_stale", body.Error)
	assert.Contains(body.Message, "old:1")
}

func TestHealthReportsStaleVectorStatus(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	opts := testServerOptions(t, nil)
	opts.VectorStatus = VectorStatusInitializing
	srv := NewServerWithOptions(opts)
	srv.SetVectorStale("active=\"old:1\" configured=\"new:2\"")

	// The unauthenticated /health carries the status but hides the detail
	// (it can name configured account identifiers); the authenticated
	// /api/v1/health carries the full detail.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	require.Equal(http.StatusOK, rec.Code)
	var body HealthResponse
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotNil(body.Vector)
	assert.Equal("stale", body.Vector.Status)
	assert.NotContains(body.Vector.Error, "old:1", "public health must not expose the stale detail")
	assert.Contains(body.Vector.Error, "authenticated health")

	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil))
	require.Equal(http.StatusOK, rec.Code)
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotNil(body.Vector)
	assert.Equal("stale", body.Vector.Status)
	assert.Contains(body.Vector.Error, "old:1", "authenticated health carries the detail")
}

// resolvingVectorBackend reports a single active generation with a fixed
// fingerprint, so refreshVectorStatusIfStale can re-run the same generation
// check the query path uses and clear a stale status once the index matches.
type resolvingVectorBackend struct {
	vector.Backend

	fingerprint      string
	activeGeneration func(context.Context) (vector.Generation, error)
}

func (b *resolvingVectorBackend) BuildingGeneration(context.Context) (*vector.Generation, error) {
	return nil, nil //nolint:nilnil // "no building generation" is a valid result here
}

func (b *resolvingVectorBackend) ActiveGeneration(ctx context.Context) (vector.Generation, error) {
	if b.activeGeneration != nil {
		return b.activeGeneration(ctx)
	}
	return vector.Generation{ID: 1, Fingerprint: b.fingerprint}, nil
}

func TestMarkVectorIndexStaleDiagnosisLifetime(t *testing.T) {
	t.Parallel()
	t.Run("timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			var calls atomic.Int32
			backend := &resolvingVectorBackend{
				activeGeneration: func(ctx context.Context) (vector.Generation, error) {
					if calls.Add(1) == 1 {
						close(started)
					}
					<-ctx.Done()
					return vector.Generation{}, ctx.Err()
				},
			}
			srv := NewServerWithOptions(testServerOptions(t, backend))
			defer func() { require.NoError(t, srv.Shutdown(t.Context())) }()
			srv.SetVectorRestartFingerprint(func(context.Context) (string, error) { return "model-b", nil })
			done := make(chan string, 1)
			go func() {
				done <- srv.MarkVectorIndexStale(t.Context(), vector.ErrIndexStale)
			}()
			<-started
			synctest.Wait()
			assert.Empty(t, done, "diagnosis must wait for the backend before the timeout")
			time.Sleep(vectorStaleDiagnosisTimeout)
			synctest.Wait()
			select {
			case advice := <-done:
				assert.Equal(t, vectorUncheckedAdvice, advice)
			default:
				require.FailNow(t, "MarkVectorIndexStale must return after the diagnosis timeout without shutdown")
			}
			status, detail := srv.VectorStatus()
			assert.Equal(t, VectorStatusStale, status)
			assert.Contains(t, detail, vector.ErrIndexStale.Error())
			assert.NotContains(t, detail, vectorRebuildAdvice)
			assert.Equal(t, vectorUncheckedAdvice, srv.MarkVectorIndexStale(t.Context(), vector.ErrIndexStale))
			assert.Equal(t, int32(1), calls.Load(), "cached advice must avoid another backend call")
			time.Sleep(vectorUncheckedRetryDelay)
			backend.activeGeneration = nil
			backend.fingerprint = "model-b"
			assert.Equal(t, vectorRestartAdvice, srv.MarkVectorIndexStale(t.Context(), vector.ErrIndexStale))
			_, detail = srv.VectorStatus()
			assert.True(t, strings.HasSuffix(detail, vectorRestartAdvice), "detail must end with restart advice")
		})
	})
	t.Run("shutdown unblocks diagnosis", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			backend := &resolvingVectorBackend{
				activeGeneration: func(ctx context.Context) (vector.Generation, error) {
					close(started)
					<-ctx.Done()
					return vector.Generation{}, ctx.Err()
				},
			}
			srv := NewServerWithOptions(testServerOptions(t, backend))
			srv.SetVectorRestartFingerprint(func(context.Context) (string, error) { return "model-b", nil })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			go func() {
				srv.MarkVectorIndexStale(ctx, vector.ErrIndexStale)
				close(done)
			}()
			<-started
			require.NoError(t, srv.Shutdown(t.Context()))
			synctest.Wait()
			select {
			case <-done:
			default:
				assert.Fail(t, "MarkVectorIndexStale must return after server shutdown")
				cancel()
				<-done
			}
			_, detail := srv.VectorStatus()
			assert.NotContains(t, detail, vectorRebuildAdvice)
		})
	})
	t.Run("cancelled caller gets restart advice", func(t *testing.T) {
		backend := &resolvingVectorBackend{
			activeGeneration: func(ctx context.Context) (vector.Generation, error) {
				if err := ctx.Err(); err != nil {
					return vector.Generation{}, err
				}
				return vector.Generation{ID: 1, Fingerprint: "model-b"}, nil
			},
		}
		srv := NewServerWithOptions(testServerOptions(t, backend))
		defer func() { require.NoError(t, srv.Shutdown(t.Context())) }()
		srv.SetVectorRestartFingerprint(func(context.Context) (string, error) { return "model-b", nil })
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		assert.Equal(t, vectorRestartAdvice, srv.MarkVectorIndexStale(ctx, vector.ErrIndexStale))
	})
}

func TestMarkVectorIndexStaleCoalescesConcurrentDiagnosis(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		backend := &resolvingVectorBackend{fingerprint: "model-b"}
		srv := NewServerWithOptions(testServerOptions(t, backend))
		defer func() { require.NoError(t, srv.Shutdown(t.Context())) }()
		var checks atomic.Int32
		release := make(chan struct{})
		srv.SetVectorRestartFingerprint(func(context.Context) (string, error) {
			checks.Add(1)
			<-release
			return "model-b", nil
		})
		const callers = 10
		results := make(chan string, callers)
		for range callers {
			go func() {
				results <- srv.MarkVectorIndexStale(t.Context(), vector.ErrIndexStale)
			}()
		}
		synctest.Wait()
		assert.Empty(results, "callers must wait for the shared diagnosis")
		close(release)
		for range callers {
			assert.Equal(vectorRestartAdvice, <-results)
		}
		assert.Equal(int32(1), checks.Load(), "concurrent mismatches must share one diagnosis")
	})
}

func TestVectorStaleFirstDiagnosisInsideThrottle(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"hybrid search", "explore"} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			cfg := vector.Config{Enabled: true, Embeddings: vector.EmbeddingsConfig{Model: "model-a", Dimension: 2}}
			backend := &resolvingVectorBackend{fingerprint: cfg.GenerationFingerprint()}
			opts := testServerOptions(t, backend)
			opts.Store = &mockStore{}
			srv := NewServerWithOptions(opts)
			engine := hybrid.NewEngine(backend, nil, nil, hybrid.Config{ExpectedFingerprint: cfg.GenerationFingerprint()})
			srv.SetVectorFeatures(engine, nil, backend, cfg)
			cfg.Embeddings.Model = "model-b"
			rebuilt := cfg.GenerationFingerprint()
			srv.SetVectorRestartFingerprint(func(context.Context) (string, error) { return rebuilt, nil })

			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil))
			require.Equal(http.StatusOK, rec.Code)
			backend.fingerprint = rebuilt
			rec = httptest.NewRecorder()
			if name == "explore" {
				srv.writeExploreVectorError(t.Context(), rec, vector.ErrIndexStale)
			} else {
				srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=budget&mode=vector", nil))
			}
			require.Equal(http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			assert.Contains(rec.Body.String(), "index_stale")
			assert.Contains(rec.Body.String(), "msgvault daemon restart")
			status, _ := srv.VectorStatus()
			assert.Equal(VectorStatusStale, status)
		})
	}
}

func TestVectorStaleAdviceRefresh(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		resolve    func(context.Context) (string, error)
		restart    bool
		wantLogged bool
	}{
		{"unset", nil, false, false},
		{"edited again", func(context.Context) (string, error) { return "model-c", nil }, false, false},
		{"read error", func(context.Context) (string, error) { return "", errors.New("read failed") }, false, true},
		{"rebuilt", func(context.Context) (string, error) { return "model-b:4", nil }, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				backend := &filteredCoverageBackend{active: vector.Generation{ID: 1, Model: "model-old", Dimension: 4, Fingerprint: "model-old:4"}}
				srv := NewServerWithOptions(testServerOptions(t, backend))
				defer func() { require.NoError(srv.Shutdown(t.Context())) }()
				var logs bytes.Buffer
				srv.logger = slog.New(slog.NewTextHandler(&logs, nil))
				srv.MarkVectorIndexStale(t.Context(), vector.ErrIndexStale)
				_, detail := srv.VectorStatus()
				assert.Contains(detail, "--full-rebuild")
				backend.active = vector.Generation{ID: 2, Model: "model-b", Dimension: 4, Fingerprint: "model-b:4"}
				checks := 0
				if test.resolve != nil {
					srv.SetVectorRestartFingerprint(func(ctx context.Context) (string, error) {
						checks++
						return test.resolve(ctx)
					})
				}
				time.Sleep(time.Minute)
				for range 2 {
					rec := httptest.NewRecorder()
					srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil))
					require.Equal(http.StatusOK, rec.Code)
					var health HealthResponse
					require.NoError(json.Unmarshal(rec.Body.Bytes(), &health))
					require.NotNil(health.Vector)
					assert.Equal("stale", health.Vector.Status)
					if test.restart {
						assert.Contains(health.Vector.Error, "msgvault daemon restart")
						assert.NotContains(health.Vector.Error, "--full-rebuild")
					} else {
						assert.Contains(health.Vector.Error, "--full-rebuild")
						assert.NotContains(health.Vector.Error, "msgvault daemon restart")
					}
				}
				if test.resolve != nil {
					assert.Equal(1, checks, "stale advice resolves accounts at most once per interval")
				}
				if test.wantLogged {
					assert.Equal(1, strings.Count(logs.String(), "read failed"))
				}
			})
		})
	}
}

// TestHealthClearsStaleAfterReactivation verifies the latched stale status is
// re-validated when reporting health: once the active generation's fingerprint
// matches the configured one again (e.g. after a --full-rebuild), /health flips
// back to ready without a daemon restart.
func TestHealthClearsStaleAfterReactivation(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg := vector.Config{}
	backend := &resolvingVectorBackend{fingerprint: cfg.GenerationFingerprint()}
	opts := testServerOptions(t, backend)
	opts.VectorStatus = VectorStatusInitializing
	srv := NewServerWithOptions(opts)
	srv.SetVectorFeatures(nil, nil, backend, cfg)
	srv.SetVectorStale("active=\"old:1\" configured=\"new:2\"")

	// Sanity: status is stale before the health check re-validates.
	status, _ := srv.VectorStatus()
	require.Equal(VectorStatusStale, status, "precondition: latched stale")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	require.Equal(http.StatusOK, rec.Code)
	var body HealthResponse
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotNil(body.Vector)
	assert.Equal("ready", body.Vector.Status, "stale must clear once the index matches again")
}

// TestScopeDriftStaleSurvivesRefresh pins the scope-drift latch: after
// SetVectorScopeDrift, the active generation still matches the STARTUP
// fingerprint, so the ordinary stale refresh would clear the status on the
// next request while searches keep serving the wrongly-scoped index. The
// latch must hold through health checks and clear only on reinit
// (SetVectorFeatures).
func TestScopeDriftStaleSurvivesRefresh(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg := vector.Config{}
	backend := &resolvingVectorBackend{fingerprint: cfg.GenerationFingerprint()}
	opts := testServerOptions(t, backend)
	opts.VectorStatus = VectorStatusInitializing
	srv := NewServerWithOptions(opts)
	srv.SetVectorFeatures(nil, nil, backend, cfg)
	srv.SetVectorScopeDrift("configured embedding scope now resolves to \"src-9\" but vector search was initialized with \"src-7\"")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	require.Equal(http.StatusOK, rec.Code)
	var body HealthResponse
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotNil(body.Vector)
	assert.Equal("stale", body.Vector.Status,
		"a matching startup fingerprint must not clear scope-drift stale")
	assert.Contains(body.Vector.Error, "src-9")

	srv.SetVectorStale("index changed; rebuild the index")
	status, detail := srv.VectorStatus()
	assert.Equal(VectorStatusStale, status)
	assert.Equal(body.Vector.Error, detail)

	srv.SetVectorFeatures(nil, nil, backend, cfg)
	status, errMsg := srv.VectorStatus()
	assert.Equal(VectorStatusReady, status, "reinit clears the latch")
	assert.Empty(errMsg)
}

// TestVectorSearchEndpointsGateOnScopeDrift pins the preflight gate: the
// installed engine/backend validate only the STARTUP fingerprint at query
// time, which still matches after embedding-scope drift, so every vector
// search entry point must consult the stale status itself and 503 with
// index_stale instead of serving the wrongly-scoped index.
func TestVectorSearchEndpointsGateOnScopeDrift(t *testing.T) {
	t.Parallel()
	newDriftedServer := func(t *testing.T) *Server {
		t.Helper()
		cfg := vector.Config{}
		backend := &resolvingVectorBackend{fingerprint: cfg.GenerationFingerprint()}
		opts := testServerOptions(t, backend)
		opts.VectorStatus = VectorStatusInitializing
		opts.Store = &mockStore{}
		srv := NewServerWithOptions(opts)
		srv.SetVectorFeatures(hybrid.NewEngine(backend, nil, nil, hybrid.Config{}), nil, backend, cfg)
		srv.SetVectorScopeDrift("configured embedding scope now resolves to \"src-9\" but vector search was initialized with \"src-7\"")
		return srv
	}
	assertIndexStale := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		var body struct {
			Error string `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, "index_stale", body.Error)
	}

	t.Run("hybrid search", func(t *testing.T) {
		srv := newDriftedServer(t)
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=hello&mode=hybrid", nil))
		assertIndexStale(t, rec)
	})

	t.Run("similar search", func(t *testing.T) {
		srv := newDriftedServer(t)
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/similar?message_id=1", nil))
		assertIndexStale(t, rec)
	})

	t.Run("explore semantic including cached snapshot", func(t *testing.T) {
		srv := newDriftedServer(t)
		rec := httptest.NewRecorder()
		_, _, ok := srv.resolveExploreVectorSearch(t.Context(), rec, ExploreHTTPRequest{
			Query: "hello", SearchMode: exploreSearchModeSemantic, CandidateSnapshotID: "cached-snapshot",
		}, false)
		assert.False(t, ok, "a drifted scope must not resolve a semantic search spec")
		assertIndexStale(t, rec)
	})
}

// TestVectorSearchPreflightDetectsScopeDrift pins the search-path drift
// detection: with an empty embed cron and run_after_sync=false the embed
// job never runs, so a search request must be able to be the event that
// re-resolves the scope and latches the stale status. The check is
// throttled to at most once per interval.
func TestVectorSearchPreflightDetectsScopeDrift(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg := vector.Config{}
	backend := &resolvingVectorBackend{fingerprint: cfg.GenerationFingerprint()}
	opts := testServerOptions(t, backend)
	opts.VectorStatus = VectorStatusInitializing
	opts.Store = &mockStore{}
	srv := NewServerWithOptions(opts)
	srv.SetVectorFeatures(hybrid.NewEngine(backend, nil, nil, hybrid.Config{}), nil, backend, cfg)

	checks := 0
	srv.SetVectorScopeCheck(func(context.Context) (string, error) {
		checks++
		return "configured embedding scope now resolves to \"src-9\" but vector search was initialized with \"src-7\"", nil
	})

	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/similar?message_id=1", nil))
	require.Equal(http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal("index_stale", body.Error)
	assert.Equal(1, checks, "the first search runs the drift check")

	status, errMsg := srv.VectorStatus()
	assert.Equal(VectorStatusStale, status, "drift found by the preflight latches stale")
	assert.Contains(errMsg, "src-9")

	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/similar?message_id=1", nil))
	require.Equal(http.StatusServiceUnavailable, rec.Code)
	assert.Equal(1, checks, "a latched stale must not re-run the check")
}

// TestVectorSearchPreflightThrottlesScopeCheck pins the throttle for the
// no-drift case: consecutive searches within the interval run the (main-DB)
// resolution once, and a resolution error neither blocks the search nor
// changes the status.
func TestVectorSearchPreflightThrottlesScopeCheck(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	cfg := vector.Config{}
	backend := &resolvingVectorBackend{fingerprint: cfg.GenerationFingerprint()}
	opts := testServerOptions(t, backend)
	opts.VectorStatus = VectorStatusInitializing
	opts.Store = &mockStore{}
	srv := NewServerWithOptions(opts)
	srv.SetVectorFeatures(hybrid.NewEngine(backend, nil, nil, hybrid.Config{}), nil, backend, cfg)

	checks := 0
	srv.SetVectorScopeCheck(func(context.Context) (string, error) {
		checks++
		return "", errors.New("database is locked")
	})

	for range 3 {
		rec := httptest.NewRecorder()
		srv.vectorSearchPreflight(t.Context(), rec)
	}
	assert.Equal(1, checks, "the scope check runs at most once per interval")
	status, _ := srv.VectorStatus()
	assert.Equal(VectorStatusReady, status, "a resolution error must not change the status")
}

// TestHealthFlipsReadyToStaleAfterForeignActivation pins the ready→stale
// revalidation: a daemon-proxied one-off scoped build activates a generation
// whose fingerprint no longer matches the installed configuration without
// changing the configured scope, so nothing latches drift — searches 503
// with index_stale from the query-time check while health kept reporting
// ready. Health (and the search preflight) must re-run the freshness check
// and flip the status. The check is throttled, and only a fingerprint
// mismatch flips it — a matching index stays ready.
func TestHealthFlipsReadyToStaleAfterForeignActivation(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg := vector.Config{
		Enabled:    true,
		Embeddings: vector.EmbeddingsConfig{Model: "test", Dimension: 2},
	}
	backend := &resolvingVectorBackend{fingerprint: cfg.GenerationFingerprint()}
	opts := testServerOptions(t, backend)
	opts.VectorStatus = VectorStatusInitializing
	srv := NewServerWithOptions(opts)
	srv.SetVectorFeatures(nil, nil, backend, cfg)

	health := func() string {
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil))
		require.Equal(http.StatusOK, rec.Code)
		var body HealthResponse
		require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
		require.NotNil(body.Vector)
		return body.Vector.Status
	}

	assert.Equal("ready", health(), "matching active generation stays ready")

	// A one-off scoped build activates a differently-fingerprinted
	// generation behind the daemon's back.
	backend.fingerprint = cfg.GenerationFingerprint() + ":ssrc-3"
	assert.Equal("ready", health(), "throttled: the flip waits for the next check window")

	srv.vectorMu.Lock()
	srv.vectorFreshNextCheck = time.Time{}
	srv.vectorMu.Unlock()
	assert.Equal("stale", health(), "a mismatched active generation must flip health to stale")

	status, detail := srv.VectorStatus()
	assert.Equal(VectorStatusStale, status)
	assert.Contains(detail, "one-off account-scoped generation", "detail explains the recovery")

	// The plain stale clears through the ordinary refresh once a matching
	// generation activates again.
	backend.fingerprint = cfg.GenerationFingerprint()
	assert.Equal("ready", health(), "reactivating a matching generation clears the stale")
}

// TestHealthDetectsScopeDrift pins that the status-reporting endpoints run
// the scope-drift check themselves: with embed scheduling disabled, a
// removed or remapped configured account must flip health to stale on the
// next poll rather than waiting for a vector search or coverage request to
// fire the preflight.
func TestHealthDetectsScopeDrift(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg := vector.Config{}
	backend := &resolvingVectorBackend{fingerprint: cfg.GenerationFingerprint()}
	opts := testServerOptions(t, backend)
	opts.VectorStatus = VectorStatusInitializing
	srv := NewServerWithOptions(opts)
	srv.SetVectorFeatures(nil, nil, backend, cfg)
	checks := 0
	srv.SetVectorScopeCheck(func(context.Context) (string, error) {
		checks++
		return "configured embedding scope now resolves to \"src-9\" but vector search was initialized with \"src-7\"", nil
	})

	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil))
	require.Equal(http.StatusOK, rec.Code)
	var body HealthResponse
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotNil(body.Vector)
	assert.Equal("stale", body.Vector.Status, "a health poll must detect scope drift itself")
	assert.Equal(1, checks)

	status, detail := srv.VectorStatus()
	assert.Equal(VectorStatusStale, status)
	assert.Contains(detail, "src-9")
}

// TestHealthKeepsStaleWhenStillMismatched verifies the refresh leaves the stale
// status in place while the active generation's fingerprint still mismatches.
func TestHealthKeepsStaleWhenStillMismatched(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg := vector.Config{}
	backend := &resolvingVectorBackend{fingerprint: "still-old:1"}
	opts := testServerOptions(t, backend)
	opts.VectorStatus = VectorStatusInitializing
	srv := NewServerWithOptions(opts)
	srv.SetVectorFeatures(nil, nil, backend, cfg)
	srv.SetVectorStale("active=\"still-old:1\" configured=\"new:2\"")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	require.Equal(http.StatusOK, rec.Code)
	var body HealthResponse
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotNil(body.Vector)
	assert.Equal("stale", body.Vector.Status, "still-mismatched index stays stale")
}

func TestSetVectorFeaturesConcurrentReads(t *testing.T) {
	t.Parallel()
	opts := testServerOptions(t, nil)
	opts.VectorStatus = VectorStatusInitializing
	srv := NewServerWithOptions(opts)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			_, _, _ = srv.vectorComponents()
			_, _ = srv.VectorStatus()
		}
	}()
	srv.SetVectorFeatures(nil, nil, &fakeVectorBackend{}, vector.Config{})
	<-done

	status, _ := srv.VectorStatus()
	assert.Equal(t, VectorStatusReady, status)
}

func TestSimilarSearchStatusAware503(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		status      VectorStatus
		initErr     error
		wantCode    string
		wantMessage string
	}{
		{"initializing", VectorStatusInitializing, nil, "vector_initializing", "initializing"},
		{"error", VectorStatusError, errors.New("migration exploded"), "vector_init_failed", "migration exploded"},
		{"disabled", VectorStatusDisabled, nil, "vector_not_enabled", "not configured"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			opts := testServerOptions(t, nil)
			opts.VectorStatus = tt.status
			srv := NewServerWithOptions(opts)
			if tt.initErr != nil {
				srv.SetVectorInitError(tt.initErr)
			}

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/similar?message_id=1", nil)
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)

			require.Equal(http.StatusServiceUnavailable, rec.Code)
			var body struct {
				Error   string `json:"error"`
				Message string `json:"message"`
			}
			require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(tt.wantCode, body.Error)
			assert.Contains(body.Message, tt.wantMessage)
		})
	}
}

func TestHybridSearchInitializing503(t *testing.T) {
	t.Parallel()
	opts := testServerOptions(t, nil)
	opts.VectorStatus = VectorStatusInitializing
	opts.Store = &mockStore{}
	srv := NewServerWithOptions(opts)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=hello&mode=hybrid", nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "vector_initializing", body.Error)
}

func TestHealthReportsVectorStatus(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		status     VectorStatus
		initErr    error
		wantVector *VectorHealth
	}{
		{"disabled omits vector", VectorStatusDisabled, nil, nil},
		{"initializing", VectorStatusInitializing, nil, &VectorHealth{Status: "initializing"}},
		// The public endpoint reports the error STATUS but not the detail:
		// init errors can name configured account identifiers.
		{"error carries generic message", VectorStatusError, errors.New("no account found for wes@example.com"),
			&VectorHealth{Status: "error", Error: "vector search is unavailable; see the authenticated health endpoint or daemon logs for details"}},
		{"ready", VectorStatusReady, nil, &VectorHealth{Status: "ready"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			opts := testServerOptions(t, nil)
			opts.VectorStatus = tt.status
			srv := NewServerWithOptions(opts)
			if tt.initErr != nil {
				srv.SetVectorInitError(tt.initErr)
			}

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil)
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)

			require.Equal(http.StatusOK, rec.Code)
			var body HealthResponse
			require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal("ok", body.Status)
			assert.Equal(tt.wantVector, body.Vector)
		})
	}
}

func TestAuthenticatedHealthReportsVectorLanes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		cfg        vector.Config
		status     VectorStatus
		wantText   bool
		wantVisual bool
		wantVector bool
	}{
		{
			name:       "text only",
			cfg:        vector.Config{Enabled: true},
			status:     VectorStatusReady,
			wantText:   true,
			wantVisual: false,
			wantVector: true,
		},
		{
			name: "visual only",
			cfg: vector.Config{Multimodal: vector.MultimodalConfig{
				Enabled: true,
			}},
			status:     VectorStatusReady,
			wantText:   false,
			wantVisual: true,
			wantVector: true,
		},
		{
			name:       "both disabled",
			cfg:        vector.Config{},
			status:     VectorStatusDisabled,
			wantVector: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			opts := testServerOptions(t, nil)
			opts.Config.Server.APIKey = "secret-key"
			opts.VectorCfg = tt.cfg
			opts.VectorStatus = tt.status
			srv := NewServerWithOptions(opts)

			publicRec := httptest.NewRecorder()
			srv.Router().ServeHTTP(publicRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil))
			require.Equal(http.StatusOK, publicRec.Code)
			var public map[string]any
			require.NoError(json.Unmarshal(publicRec.Body.Bytes(), &public))
			publicVector, ok := public["vector"].(map[string]any)
			if tt.wantVector {
				require.True(ok, "public health should include vector status")
				assert.NotContains(publicVector, "text_enabled")
				assert.NotContains(publicVector, "visual_enabled")
			} else {
				assert.False(ok, "disabled health should omit vector status")
			}

			authReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
			authReq.Header.Set("X-Api-Key", "secret-key")
			authRec := httptest.NewRecorder()
			srv.Router().ServeHTTP(authRec, authReq)
			require.Equal(http.StatusOK, authRec.Code)
			var authenticated HealthResponse
			require.NoError(json.Unmarshal(authRec.Body.Bytes(), &authenticated))
			if !tt.wantVector {
				assert.Nil(authenticated.Vector, "disabled authenticated health should omit vector status")
				return
			}
			require.NotNil(authenticated.Vector)
			require.NotNil(authenticated.Vector.TextEnabled)
			require.NotNil(authenticated.Vector.VisualEnabled)
			assert.Equal(tt.wantText, *authenticated.Vector.TextEnabled)
			assert.Equal(tt.wantVisual, *authenticated.Vector.VisualEnabled)
		})
	}
}

func TestStatsReportsVectorStatus(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status VectorStatus
	}{
		{"initializing", VectorStatusInitializing},
		{"ready", VectorStatusReady},
		{"stale", VectorStatusStale},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			srv, _ := newTestServerWithMockStore(t)
			srv.vectorMu.Lock()
			srv.vectorStatus = tt.status
			srv.vectorMu.Unlock()

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stats", nil)
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)

			require.Equal(http.StatusOK, rec.Code)
			var body StatsResponse
			require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(string(tt.status), body.VectorStatus)
		})
	}
}

func TestStatsReportsTextVectorMessageScope(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServerWithMockStore(t)
	vectorCfg := vector.Config{Enabled: true}
	vectorCfg.Embed.Scope.MessageTypes = []string{"sms", "mms"}
	srv.SetVectorFeatures(nil, nil, &fakeVectorBackend{}, vectorCfg)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stats", nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var body StatsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, []string{"mms", "sms"}, body.VectorTextMessageTypes)
}

// TestHealthReportsAnalyticsMode pins that /health carries the analytics
// engine mode the daemon selected at startup, and omits the field when the
// server was built without one, so clients can distinguish live-SQL
// fallback from cache-backed aggregates.
func TestHealthReportsAnalyticsMode(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	opts := testServerOptions(t, nil)
	opts.AnalyticsMode = AnalyticsModeSQLFallback
	srv := NewServerWithOptions(opts)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)

	require.Equal(http.StatusOK, rec.Code)
	var body HealthResponse
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(AnalyticsModeSQLFallback, body.AnalyticsEngine)

	bare := NewServerWithOptions(testServerOptions(t, nil))
	rec = httptest.NewRecorder()
	bare.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil))
	require.Equal(http.StatusOK, rec.Code)
	assert.NotContains(rec.Body.String(), "analytics_engine",
		"field must be omitted when no mode was configured")
}

func TestSetVectorInitializingAndDisabledTransitions(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	srv := NewServerWithOptions(testServerOptions(t, nil))
	status, detail := srv.VectorStatus()
	require.Equal(VectorStatusDisabled, status)
	require.Empty(detail)

	// Disabled -> Initializing -> Disabled in place on the same server.
	srv.SetVectorInitializing()
	status, detail = srv.VectorStatus()
	assert.Equal(VectorStatusInitializing, status)
	assert.Empty(detail)

	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil))
	require.Equal(http.StatusOK, rec.Code)
	var health HealthResponse
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &health))
	require.NotNil(health.Vector)
	assert.Equal("initializing", health.Vector.Status)

	srv.SetVectorDisabled()
	status, detail = srv.VectorStatus()
	assert.Equal(VectorStatusDisabled, status)
	assert.Empty(detail)

	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil))
	require.Equal(http.StatusOK, rec.Code)
	health = HealthResponse{}
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &health))
	assert.Nil(health.Vector)

	// Error -> Initializing and Error -> Disabled clear vectorErr.
	srv.SetVectorInitError(errors.New("temporary failure"))
	srv.SetVectorInitializing()
	status, detail = srv.VectorStatus()
	assert.Equal(VectorStatusInitializing, status)
	assert.Empty(detail)

	srv.SetVectorInitError(errors.New("permanent failure"))
	srv.SetVectorDisabled()
	status, detail = srv.VectorStatus()
	assert.Equal(VectorStatusDisabled, status)
	assert.Empty(detail)

	// Once SetVectorFeatures installs a hybridEngine, both methods are no-ops.
	backend := &minimalVectorBackend{}
	engine := hybrid.NewEngine(backend, nil, nil, hybrid.Config{})
	srv.SetVectorFeatures(engine, nil, backend, vector.Config{Enabled: true})

	srv.SetVectorInitializing()
	status, detail = srv.VectorStatus()
	assert.Equal(VectorStatusReady, status, "ready server must not be demoted to initializing")
	assert.Empty(detail)

	srv.SetVectorDisabled()
	status, detail = srv.VectorStatus()
	assert.Equal(VectorStatusReady, status, "ready server must not be demoted to disabled")
	assert.Empty(detail)

	// Stale with an installed engine is also protected from demotion.
	srv.SetVectorStale("active=\"old:1\" configured=\"new:2\"")
	srv.SetVectorInitializing()
	srv.SetVectorDisabled()
	status, detail = srv.VectorStatus()
	assert.Equal(VectorStatusStale, status)
	assert.Equal("active=\"old:1\" configured=\"new:2\"", detail)

	// Visual-only ready server is protected from demotion.
	visualSrv := NewServerWithOptions(testServerOptions(t, nil))
	visualSrv.SetVisualSearch(&visual.SearchService{})
	visualSrv.SetVectorInitializing()
	visualSrv.SetVectorDisabled()
	status, detail = visualSrv.VectorStatus()
	assert.Equal(VectorStatusReady, status, "visual-only ready server must not be demoted")
	assert.Empty(detail)

	// Backend-only ready server is protected from demotion.
	backendSrv := NewServerWithOptions(testServerOptions(t, &minimalVectorBackend{}))
	backendSrv.SetVectorInitializing()
	backendSrv.SetVectorDisabled()
	status, detail = backendSrv.VectorStatus()
	assert.Equal(VectorStatusReady, status, "backend-only ready server must not be demoted")
	assert.Empty(detail)

	// Latched scope drift without a hybrid engine is protected from demotion.
	driftSrv := NewServerWithOptions(testServerOptions(t, nil))
	driftSrv.SetVectorScopeDrift("scope drifted")
	driftSrv.SetVectorInitializing()
	driftSrv.SetVectorDisabled()
	status, detail = driftSrv.VectorStatus()
	assert.Equal(VectorStatusStale, status, "latched scope drift must not be cleared by setters")
	assert.Equal("scope drifted", detail)
}

func TestExploreSnapshotFromIncompleteIndexCannotSelectDeletions(t *testing.T) {
	t.Parallel()
	cfg := vector.Config{}
	backend := &resolvingVectorBackend{fingerprint: cfg.GenerationFingerprint()}
	opts := testServerOptions(t, backend)
	opts.VectorStatus = VectorStatusInitializing
	opts.Store = &mockStore{}
	srv := NewServerWithOptions(opts)
	srv.SetVectorFeatures(hybrid.NewEngine(backend, nil, nil, hybrid.Config{}), nil, backend, cfg)
	request := ExploreHTTPRequest{Query: "receipt -invoice", SearchMode: exploreSearchModeSemantic}

	for _, tc := range []struct {
		name                        string
		indexComplete, requireIndex bool
		want                        bool
	}{
		{"browsing reuses any snapshot", false, false, true},
		{"deleting needs a complete index", false, true, false},
		{"deleting after a complete search", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved := request
			resolved.CandidateSnapshotID = srv.exploreState.issueSnapshot(exploreCandidateSnapshot{
				RequestHash: exploreSnapshotRequestHash(request), IDs: []int64{1}, Generation: 1, IndexComplete: tc.indexComplete,
			})
			rec := httptest.NewRecorder()
			_, _, ok := srv.resolveExploreVectorSearch(t.Context(), rec, resolved, tc.requireIndex)
			assert.Equal(t, tc.want, ok, rec.Body.String())
			if !tc.want {
				assert.Contains(t, rec.Body.String(), "run the search again")
			}
		})
	}
}

func TestNewerActiveIndexAdvice(t *testing.T) {
	backend := &resolvingVectorBackend{fingerprint: "model:4:p1-111111:c100:e99"}
	srv := NewServerWithOptions(testServerOptions(t, backend))
	defer func() { require.NoError(t, srv.Shutdown(t.Context())) }()
	srv.SetVectorRestartFingerprint(func(context.Context) (string, error) { return "model:4", nil })
	for range 2 {
		advice := srv.MarkVectorIndexStale(t.Context(), vector.ErrIndexStale)
		assert.Contains(t, advice, "update msgvault to use the current search index")
		assert.NotContains(t, advice, "--full-rebuild")
	}
}

func TestNewerBuildingIndexAdvice(t *testing.T) {
	backend := &filteredCoverageBackend{
		active:   vector.Generation{ID: 1, Model: "old", Dimension: 4, Fingerprint: "old:4"},
		building: &vector.Generation{ID: 2, Fingerprint: "model:4:p1-111111:c100:e99"},
	}
	srv := NewServerWithOptions(testServerOptions(t, backend))
	defer func() { require.NoError(t, srv.Shutdown(t.Context())) }()

	advice := srv.MarkVectorIndexStale(t.Context(), vector.ErrIndexStale)
	assert.Equal(t, vectorUpdateAdvice, advice)
}
