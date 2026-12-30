package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/deletion"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/mcp/searchapi"
)

func TestMCPToolSummaryFlagsExist(t *testing.T) {
	for _, summary := range mcpserver.ToolSummaries() {
		if summary.Flag != "" {
			assert.NotNil(t, mcpCmd.Flags().Lookup(strings.TrimPrefix(summary.Flag, "--")), "%s", summary.Name)
		}
	}
}

func TestMCPCommandUsesDaemonInsteadOfOpeningLocalDatabase(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	testCtx := withStoreResolverConfig(t, &config.Config{
		HomeDir: t.TempDir(),
		Data: config.DataConfig{
			DataDir: filepath.Join(t.TempDir(), "missing-parent", "data"),
		},
		Remote: config.RemoteConfig{
			URL:           "http://daemonclient.example:8080",
			AllowInsecure: true,
		},
	})

	savedHTTPAddr := mcpHTTPAddr
	savedAllowInsecure := mcpHTTPAllowInsecure
	mcpHTTPAddr = "127.0.0.1:0"
	mcpHTTPAllowInsecure = false
	t.Cleanup(func() {
		mcpHTTPAddr = savedHTTPAddr
		mcpHTTPAllowInsecure = savedAllowInsecure
	})

	ctx, cancel := context.WithCancel(testCtx)
	cancel()

	cmd := mcpCmd
	cmd.SetContext(testCtx)
	cmd.SetContext(ctx)
	err := cmd.RunE(cmd, nil)

	require.Error(err, "canceled MCP serve should return")
	require.ErrorIs(err, context.Canceled, "error should preserve context cancellation: %v", err)
	assert.NotContains(err.Error(), "open database", "MCP command must not open SQLite directly")
}

func TestMCPCommandForwardsHTTPPolicy(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			assert.NoError(json.NewEncoder(w).Encode(map[string]any{
				"status": "ok", "api_schema_version": api.APISchemaVersion,
			}))
			return
		}
		if r.URL.Path == "/api/v1/multimodal/status" {
			http.Error(w, `{"error":"visual_search_not_ready"}`, http.StatusServiceUnavailable)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(daemon.Close)

	home := t.TempDir()
	testCtx := withStoreResolverConfig(t, &config.Config{
		HomeDir: home,
		Data:    config.DataConfig{DataDir: t.TempDir()},
		Server:  config.ServerConfig{APIKey: "mcp-http-key"},
		Remote: config.RemoteConfig{
			URL:           daemon.URL,
			APIKey:        "daemon-key",
			AllowInsecure: true,
		},
	})

	savedHTTPAddr := mcpHTTPAddr
	savedAllowInsecure := mcpHTTPAllowInsecure
	savedAllowProfileWrites := mcpAllowProfileWrites
	savedAllowIdentityDecisions := mcpAllowIdentityDecisions
	savedAllowIdentityScoring := mcpAllowIdentityScoring
	savedAllowPersonMerges := mcpAllowPersonMerges
	savedAllowCardDAVWrites := mcpAllowCardDAVWrites
	savedAllowCalendarWrites := mcpAllowCalendarWrites
	savedAllowLoops, savedAllowSources, savedAllowImports, savedAllowCurated := mcpAllowLoopWrites, mcpAllowSourceWrites, mcpAllowImportWrites, mcpAllowCuratedWrites
	savedAllowBriefs := mcpAllowBriefWrites
	savedAllowEnrichment := mcpAllowEnrichmentSettingsWrites
	savedAllowSweep := mcpAllowSweepWrites
	savedAllowPersonFactWrites := mcpAllowPersonFactWrites
	savedConfirmSensitiveDrafts := mcpConfirmSensitiveDrafts
	savedServeHTTP := serveMCPHTTPWithOptions
	allowWritesFlag := mcpCmd.Flags().Lookup("http-allow-writes")
	require.NotNil(allowWritesFlag, "mcp command must define --http-allow-writes")
	require.NoError(allowWritesFlag.Value.Set("true"))
	allowCalendarWritesFlag := mcpCmd.Flags().Lookup("allow-calendar-writes")
	require.NotNil(allowCalendarWritesFlag, "mcp command must define --allow-calendar-writes")
	require.NoError(allowCalendarWritesFlag.Value.Set("true"))
	require.NoError(mcpCmd.Flags().Set("confirm-sensitive-drafts", "true"))
	mcpHTTPAddr = "0.0.0.0:8081"
	mcpHTTPAllowInsecure = true
	loopWritesFlag := mcpCmd.Flags().Lookup("allow-loop-writes")
	require.NotNil(loopWritesFlag)
	require.NoError(loopWritesFlag.Value.Set("true"))
	require.NoError(mcpCmd.Flags().Set("allow-sweep-writes", "true"))
	importWritesFlag := mcpCmd.Flags().Lookup("allow-import-writes")
	require.NotNil(importWritesFlag)
	require.NoError(importWritesFlag.Value.Set("true"))
	curatedWritesFlag := mcpCmd.Flags().Lookup("allow-curated-writes")
	require.NotNil(curatedWritesFlag)
	require.NoError(curatedWritesFlag.Value.Set("true"))
	require.NoError(mcpCmd.Flags().Set("allow-brief-writes", "true"))
	enrichmentWritesFlag := mcpCmd.Flags().Lookup("allow-enrichment-settings-writes")
	require.NotNil(enrichmentWritesFlag)
	require.NoError(enrichmentWritesFlag.Value.Set("true"))
	personFactWritesFlag := mcpCmd.Flags().Lookup("allow-person-fact-writes")
	require.NotNil(personFactWritesFlag)
	require.NoError(personFactWritesFlag.Value.Set("true"))
	mcpAllowSourceWrites = false
	mcpAllowProfileWrites = true
	mcpAllowIdentityDecisions = true
	mcpAllowIdentityScoring = true
	mcpAllowPersonMerges = true
	mcpAllowCardDAVWrites = true
	t.Cleanup(func() {
		assert.NoError(allowWritesFlag.Value.Set("false"))
		assert.NoError(allowCalendarWritesFlag.Value.Set("false"))
		mcpHTTPAddr = savedHTTPAddr
		mcpHTTPAllowInsecure = savedAllowInsecure
		mcpAllowProfileWrites = savedAllowProfileWrites
		mcpAllowIdentityDecisions = savedAllowIdentityDecisions
		mcpAllowIdentityScoring = savedAllowIdentityScoring
		mcpAllowPersonMerges = savedAllowPersonMerges
		mcpAllowCardDAVWrites = savedAllowCardDAVWrites
		mcpAllowCalendarWrites = savedAllowCalendarWrites
		mcpAllowLoopWrites, mcpAllowSourceWrites, mcpAllowImportWrites = savedAllowLoops, savedAllowSources, savedAllowImports
		mcpAllowCuratedWrites = savedAllowCurated
		mcpAllowBriefWrites = savedAllowBriefs
		mcpAllowEnrichmentSettingsWrites = savedAllowEnrichment
		mcpAllowSweepWrites = savedAllowSweep
		mcpAllowPersonFactWrites = savedAllowPersonFactWrites
		mcpConfirmSensitiveDrafts = savedConfirmSensitiveDrafts
		serveMCPHTTPWithOptions = savedServeHTTP
	})

	wantErr := errors.New("stop after capture")
	var gotServeOpts mcpserver.ServeOptions
	var gotHTTPOpts mcpserver.HTTPOptions
	serveMCPHTTPWithOptions = func(_ context.Context, serveOpts mcpserver.ServeOptions, httpOpts mcpserver.HTTPOptions) error {
		gotServeOpts = serveOpts
		gotHTTPOpts = httpOpts
		return wantErr
	}

	mcpCmd.SetContext(testCtx)
	err := mcpCmd.RunE(mcpCmd, nil)

	require.ErrorIs(err, wantErr)
	assert.ElementsMatch([]mcpserver.OperationFamily{
		mcpserver.OperationFamilyCardDAV,
		mcpserver.OperationFamilyRecords,
		mcpserver.OperationFamilyLoops,
		mcpserver.OperationFamilyImports,
		mcpserver.OperationFamilyCurated,
		mcpserver.OperationFamilyBriefs,
		mcpserver.OperationFamilyEnrichmentSettings,
		mcpserver.OperationFamilySweep,
		mcpserver.OperationFamilyPersonMerges,
		mcpserver.OperationFamilyPersonFacts,
	}, gotServeOpts.OperationWriteFamilies)
	assert.True(gotServeOpts.AllowProfileWrites)
	assert.True(gotServeOpts.AllowIdentityDecisions)
	assert.True(gotServeOpts.AllowIdentityScoring)
	assert.True(gotServeOpts.AllowPersonMerges)
	assert.True(gotServeOpts.AllowCardDAVWrites)
	assert.True(gotServeOpts.AllowCalendarWrites)
	assert.True(gotServeOpts.ConfirmSensitiveDrafts)
	assert.Equal(mcpserver.HTTPOptions{
		Addr:               "0.0.0.0:8081",
		DiscoveryDirectory: filepath.Join(home, "mcp"),
		BackendURL:         daemon.URL,
		APIKey:             "mcp-http-key",
		AllowWrites:        true,
	}, gotHTTPOpts)
}

func TestDaemonMCPHybridSearcherForwardsCollectionAndPhaseTimings(t *testing.T) {
	assert := assert.New(t)
	client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/api/v1/search", r.URL.Path)
		assert.Equal("work", r.URL.Query().Get("collection"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"query":"semantic terms",
			"mode":"hybrid",
			"returned":0,
			"pool_saturated":false,
			"accelerator":"vec1_ivf_opq",
			"has_more":false,
			"generation":{"id":7,"model":"fake","dimension":4,"fingerprint":"fake:4","state":"active"},
			"took_ms":12,
			"timings":{"query_embedding_ms":2,"retrieval_ms":7,"hydration_ms":3},
			"results":[]
		}`))
	})

	result, err := (daemonMCPHybridSearcher{client: client}).SearchHybrid(t.Context(), searchapi.HybridSearchRequest{
		Query: "semantic terms", Mode: "hybrid", Limit: 10, Collection: "work",
	})
	require.NoError(t, err)
	assert.Equal(int64(12), result.TookMS)
	assert.Equal("vec1_ivf_opq", result.Accelerator)
	assert.Equal(searchapi.HybridSearchTimings{
		QueryEmbeddingMS: 2,
		RetrievalMS:      7,
		HydrationMS:      3,
	}, result.Timings)
}

func TestDaemonMCPServeOptionsUsesHealthForVectorTools(t *testing.T) {
	testCtx := withStoreResolverConfig(t, &config.Config{
		Data: config.DataConfig{DataDir: t.TempDir()},
	})
	_ = testCtx
	tests := []struct {
		name                string
		health              string
		wantText            bool
		wantVisual          bool
		wantEmbeddingStatus bool
	}{
		{name: "both disabled", health: `{"status":"ok","vector":{"status":"disabled","text_enabled":false,"visual_enabled":false}}`, wantEmbeddingStatus: true},
		{name: "text only", health: `{"status":"ok","vector":{"status":"ready","text_enabled":true,"visual_enabled":false}}`, wantText: true, wantEmbeddingStatus: true},
		{name: "visual only", health: `{"status":"ok","vector":{"status":"ready","text_enabled":false,"visual_enabled":true}}`, wantVisual: true, wantEmbeddingStatus: true},
		{name: "both enabled", health: `{"status":"ok","vector":{"status":"ready","text_enabled":true,"visual_enabled":true}}`, wantText: true, wantVisual: true, wantEmbeddingStatus: true},
		{name: "initializing lanes stay registered", health: `{"status":"ok","vector":{"status":"initializing","text_enabled":true,"visual_enabled":true}}`, wantText: true, wantVisual: true, wantEmbeddingStatus: true},
		{name: "failed lanes stay registered", health: `{"status":"ok","vector":{"status":"error","text_enabled":true,"visual_enabled":true}}`, wantText: true, wantVisual: true, wantEmbeddingStatus: true},
		{name: "stale lanes stay registered", health: `{"status":"ok","vector":{"status":"stale","text_enabled":true,"visual_enabled":true}}`, wantText: true, wantVisual: true, wantEmbeddingStatus: true},
		{name: "health without lane fields", health: `{"status":"ok","vector":{"status":"ready"}}`, wantEmbeddingStatus: true},
		{name: "without vector", health: `{"status":"ok"}`},
		{name: "health unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			var healthRequests atomic.Int32
			var discoveryRequests atomic.Int32
			client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/mcp/capabilities" {
					discoveryRequests.Add(1)
					http.NotFound(w, r)
					return
				}
				if r.URL.Path == "/api/v1/media/search/status" {
					http.NotFound(w, r)
					return
				}
				assert.Equal("/api/v1/health", r.URL.Path, "startup must not request archive statistics")
				healthRequests.Add(1)
				if tt.health == "" {
					http.Error(w, `{"error":"temporarily_unavailable"}`, http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.health))
			})

			opts := daemonMCPServeOptions(t.Context(), client, invocationFromContext(t.Context()))
			assert.Equal(tt.wantText, opts.HybridSearcher != nil, "semantic search")
			assert.Equal(tt.wantText, opts.SimilarSearcher != nil, "similar messages")
			assert.Equal(tt.wantVisual, opts.VisualSearcher != nil, "visual search")
			assert.Equal(tt.wantEmbeddingStatus, opts.EmbeddingStatus != nil, "embedding status")
			assert.Equal(int32(1), healthRequests.Load(), "reuse the schema probe")
			assert.Equal(int32(1), discoveryRequests.Load(), "probe optional operations once")
		})
	}
}

func TestDaemonMCPVectorReadinessIsCheckedAtRequestTime(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	testCtx := withStoreResolverConfig(t, &config.Config{
		Data: config.DataConfig{DataDir: t.TempDir()},
	})

	requests := make(chan string, 8)
	client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path
		if r.URL.Path == "/api/v1/media/search/status" {
			assert.NoError(json.NewEncoder(w).Encode(map[string]any{"configured": false}))
			return
		}
		if r.URL.Path == "/api/v1/health" {
			assert.NoError(json.NewEncoder(w).Encode(map[string]any{
				"status": "ok", "api_schema_version": api.APISchemaVersion,
				"vector": map[string]any{
					"status":         "initializing",
					"text_enabled":   true,
					"visual_enabled": false,
				},
			}))
			return
		}
		http.Error(w, `{"error":"vector_initializing","message":"Vector search is initializing"}`, http.StatusServiceUnavailable)
	})

	opts := daemonMCPServeOptions(testCtx, client, invocationFromContext(testCtx))
	_, err := opts.HybridSearcher.SearchHybrid(testCtx, searchapi.HybridSearchRequest{
		Query: "term",
		Mode:  "hybrid",
	})
	var coded interface{ APIErrorCode() string }
	require.ErrorAs(err, &coded)
	assert.Equal("vector_initializing", coded.APIErrorCode())
	path := <-requests
	assert.Equal("/api/v1/mcp/capabilities", path, "startup probes optional operations")
	path = <-requests
	assert.Equal("/api/v1/health", path, "startup reads the daemon schema")
	path = <-requests
	assert.Equal("/api/v1/media/search/status", path, "capability detection checks Docbank separately")
	path = <-requests
	assert.Equal("/api/v1/search", path, "vector readiness belongs to the request")
}

func TestDaemonMCPServeOptionsOffersDaemonTools(t *testing.T) {
	testCtx := withStoreResolverConfig(t, &config.Config{
		Data: config.DataConfig{DataDir: t.TempDir()},
	})
	_ = testCtx
	for _, tc := range []struct {
		name, analytics string
		wantArchiveSQL  bool
	}{
		{name: "DuckDB analytics", wantArchiveSQL: true},
		{name: "PostgreSQL analytics", analytics: api.AnalyticsModePostgres},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/health":
					body := map[string]any{"status": "ok", "api_schema_version": api.APISchemaVersion}
					if tc.analytics != "" {
						body["analytics_engine"] = tc.analytics
					}
					assert.NoError(json.NewEncoder(w).Encode(body))
				default:
					http.NotFound(w, r)
				}
			})

			opts := daemonMCPServeOptions(t.Context(), client, invocationFromContext(t.Context()))
			assert.NotNil(opts.PeopleBackend)
			assert.NotNil(opts.DirectoryBackend)
			assert.NotNil(opts.SemanticPeopleBackend)
			assert.NotNil(opts.OrganizationBackend)
			assert.NotNil(opts.PersonCreator)
			assert.True(opts.PersonCreateIfExists)
			assert.NotNil(opts.ChatDiscoveryBackend)
			assert.NotNil(opts.SavedViews)
			assert.NotNil(opts.Meetings)
			assert.True(opts.MeetingRecords)
			assert.True(opts.MeetingDecisions)
			assert.True(opts.MeetingSuggestions)
			assert.NotNil(opts.PersonAgendaBackend)
			assert.NotNil(opts.ContactRoutesBackend)
			assert.Equal(tc.wantArchiveSQL, opts.ArchiveSQLQuerier != nil)
			assert.NotNil(opts.IdentityReview)
			assert.NotNil(opts.PersonCardDAV)
			assert.NotNil(opts.IdentityScoring)
			assert.NotNil(opts.MessageTags)
			assert.NotNil(opts.MessageArchive)
		})
	}
}

func TestDaemonMCPServeOptionsWarnsWhenPeopleCapabilityProbeFails(t *testing.T) {
	logger := testLoggerValue()

	assert := assert.New(t)
	testCtx := withStoreResolverConfig(t, &config.Config{
		Data: config.DataConfig{DataDir: t.TempDir()},
	})
	var logs bytes.Buffer
	previousLogger := logger
	logger = slog.New(slog.NewTextHandler(&logs, nil))
	inv := invocationFromContext(testCtx)
	previousInvocationLogger := inv.logger
	inv.logger = logger
	t.Cleanup(func() { logger = previousLogger })
	t.Cleanup(func() { inv.logger = previousInvocationLogger })

	client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			http.Error(w, `{"error":"temporarily_unavailable"}`, http.StatusServiceUnavailable)
			return
		}
		http.NotFound(w, r)
	})

	opts := daemonMCPServeOptions(testCtx, client, invocationFromContext(testCtx))
	assert.Nil(opts.PeopleBackend)
	assert.Nil(opts.DirectoryBackend)
	assert.Nil(opts.ChatDiscoveryBackend)
	assert.Nil(opts.ArchiveSQLQuerier)
	assert.Contains(logs.String(), "daemon-backed MCP tools disabled")
}

func TestDaemonMCPServeOptionsUsesOneCapabilityProbe(t *testing.T) {
	logger := testLoggerValue()

	assert := assert.New(t)
	testCtx := withStoreResolverConfig(t, &config.Config{
		Data: config.DataConfig{DataDir: t.TempDir()},
	})
	var logs bytes.Buffer
	previousLogger := logger
	logger = slog.New(slog.NewTextHandler(&logs, nil))
	t.Cleanup(func() { logger = previousLogger })
	var healthRequests atomic.Int32
	client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			if healthRequests.Add(1) == 1 {
				assert.NoError(json.NewEncoder(w).Encode(map[string]any{
					"status": "ok", "api_schema_version": "2.28.0",
					"vector": map[string]any{
						"status":         "ready",
						"text_enabled":   true,
						"visual_enabled": true,
					},
				}))
				return
			}
			http.Error(w, `{"error":"temporarily_unavailable"}`, http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	})

	opts := daemonMCPServeOptions(testCtx, client, invocationFromContext(testCtx))
	assert.NotNil(opts.PeopleBackend)
	assert.NotNil(opts.DirectoryBackend)
	assert.NotNil(opts.SavedViews)
	assert.NotNil(opts.HybridSearcher)
	assert.NotNil(opts.SimilarSearcher)
	assert.NotNil(opts.VisualSearcher)
	assert.Equal(int32(1), healthRequests.Load())
	assert.Empty(logs.String())
}

func TestDaemonMCPServeOptionsSavesDeletionManifestsThroughDaemon(t *testing.T) {
	require := require.New(t)

	testCtx := withStoreResolverConfig(t, &config.Config{
		Data: config.DataConfig{DataDir: t.TempDir()},
	})

	var manifestRequests atomic.Int32
	client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"status": "ok", "api_schema_version": api.APISchemaVersion,
			}))
		case "/api/v1/cli/deletion-manifests":
			manifestRequests.Add(1)
			assert.Equal(t, http.MethodPost, r.Method, "method")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"batch-1","message_count":1}`))
		default:
			http.NotFound(w, r)
		}
	})

	opts := daemonMCPServeOptions(testCtx, client, invocationFromContext(testCtx))
	require.NotNil(opts.ManifestSaver, "manifest saver")

	manifest := deletion.NewManifest("mcp test", []string{"gmail-001"})
	err := opts.ManifestSaver.SaveManifest(testCtx, manifest)
	require.NoError(err)
	assert.Equal(t, int32(1), manifestRequests.Load(), "manifest requests")
}

func newMCPDaemonClient(t *testing.T, handler http.HandlerFunc) *daemonclient.Client {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "key", r.Header.Get("X-Api-Key"), "api key")
		handler(w, r)
	}))
	t.Cleanup(srv.Close)

	client, err := daemonclient.New(daemonclient.Config{
		URL:           srv.URL,
		APIKey:        "key",
		AllowInsecure: true,
		HTTPClient:    srv.Client(),
	})
	require.NoError(t, err)
	return client
}

func TestNormalizeMCPHTTPAddr(t *testing.T) {
	t.Run("bare_port_defaults_to_loopback", func(t *testing.T) {
		got, err := normalizeMCPHTTPAddr("8080", false, false)
		require.NoError(t, err)
		require.Equal(t, "127.0.0.1:8080", got)
	})

	t.Run("colon_port_defaults_to_loopback", func(t *testing.T) {
		got, err := normalizeMCPHTTPAddr(":8080", false, false)
		require.NoError(t, err)
		require.Equal(t, "127.0.0.1:8080", got)
	})

	t.Run("explicit_loopback_passes", func(t *testing.T) {
		cases := []string{"127.0.0.1:8080", "localhost:8080", "[::1]:8080"}
		for _, c := range cases {
			got, err := normalizeMCPHTTPAddr(c, false, false)
			require.NoError(t, err, "%s", c)
			assert.Equal(t, c, got, "%s: should be unchanged", c)
		}
	})

	t.Run("non_loopback_rejected_without_optin", func(t *testing.T) {
		cases := []string{
			"0.0.0.0:8080",
			"192.168.1.5:8080",
			"vault.local:8080",
			// Regression: empty-bracket host parses cleanly via
			// net.SplitHostPort but binds to all interfaces. Must
			// be rejected, not silently treated as loopback.
			"[]:8080",
		}
		for _, c := range cases {
			_, err := normalizeMCPHTTPAddr(c, false, false)
			require.Error(t, err, "%s: expected refusal", c)
			assert.ErrorContains(t, err, "--http-allow-insecure", "%s: expected hint", c)
		}
	})

	t.Run("non_loopback_allowed_with_optin", func(t *testing.T) {
		got, err := normalizeMCPHTTPAddr("0.0.0.0:8080", true, false)
		require.NoError(t, err)
		require.Equal(t, "0.0.0.0:8080", got)
	})

	t.Run("non_loopback_allowed_with_api_key", func(t *testing.T) {
		got, err := normalizeMCPHTTPAddr("0.0.0.0:8080", false, true)
		require.NoError(t, err)
		require.Equal(t, "0.0.0.0:8080", got)
	})

	t.Run("empty_rejected", func(t *testing.T) {
		_, err := normalizeMCPHTTPAddr("", false, false)
		require.Error(t, err, "expected error for empty addr")
	})

	t.Run("garbage_rejected", func(t *testing.T) {
		_, err := normalizeMCPHTTPAddr("not-a-port", false, false)
		require.Error(t, err, "expected error for non-port, non-host:port")
	})
}

func TestDaemonMCPDocbankCapability(t *testing.T) {
	for _, tc := range []struct {
		configured, want bool
	}{
		{false, false}, {true, true},
	} {
		t.Run(strconv.FormatBool(tc.configured), func(t *testing.T) {
			assert := assert.New(t)
			ctx := withStoreResolverConfig(t, &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}})
			var probes atomic.Int32
			client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/health":
					assert.NoError(json.NewEncoder(w).Encode(map[string]any{"status": "ok", "api_schema_version": api.APISchemaVersion}))
				case "/api/v1/media/search/status":
					probes.Add(1)
					assert.NoError(json.NewEncoder(w).Encode(map[string]any{"configured": tc.configured}))
				default:
					http.NotFound(w, r)
				}
			})
			opts := daemonMCPServeOptions(ctx, client, invocationFromContext(ctx))
			assert.True(opts.KataLookup)
			assert.Equal(tc.want, opts.KataDocbank)
			assert.Equal(int32(1), probes.Load())
		})
	}
}

func TestDaemonMCPDocbankProbeFailureIsLogged(t *testing.T) {
	assert := assert.New(t)
	ctx := withStoreResolverConfig(t, &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}})
	client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			assert.NoError(json.NewEncoder(w).Encode(map[string]any{"status": "ok", "api_schema_version": "3.13.0"}))
		case "/api/v1/media/search/status":
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	})
	var logs bytes.Buffer
	state := *invocationFromContext(ctx)
	state.logger = slog.New(slog.NewTextHandler(&logs, nil))
	opts := daemonMCPServeOptions(ctx, client, &state)
	assert.False(opts.KataDocbank)
	assert.Contains(logs.String(), "Kata transcript citations hidden because the Docbank status probe failed")
	assert.Contains(logs.String(), "503")
}

func TestDelegatedMCPArchiveCapability(t *testing.T) {
	assertionsForTest := assert.New(t)
	requirementsForTest := require.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"status": "ok", "api_schema_version": api.APISchemaVersion}))
		case "/api/v1/agent-tokens/self":
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"id": "fixture", "label": "agent", "permissions": []string{"message.archive"}, "sources": []any{map[string]any{"id": 1, "type": "gmail", "identifier": "owner@example.test"}}, "created_at": time.Now().UTC()}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AgentToken: "fixture", AllowInsecure: true})
	requirementsForTest.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	opts, err := delegatedMCPServeOptions(t.Context(), client)
	requirementsForTest.NoError(err)
	assertionsForTest.NotNil(opts.MessageArchive)
}
