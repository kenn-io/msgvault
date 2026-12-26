package mcp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/querytest"
)

type sqlToolEngine struct {
	*querytest.MockEngine

	fresh bool
}

func (e *sqlToolEngine) QueryArchiveSQL(_ context.Context, sql string, fresh bool) (*query.QueryResult, *daemonclient.CacheBuildAccepted, error) {
	e.fresh = fresh
	if fresh {
		return nil, &daemonclient.CacheBuildAccepted{Status: "queued", JobID: "job-1"}, nil
	}
	return &query.QueryResult{Columns: []string{"value"}, Rows: [][]any{{1}}, RowCount: 1}, nil, nil
}

func TestQuerySQLToolReturnsRowsOrAcceptedBuild(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	engine := &sqlToolEngine{MockEngine: &querytest.MockEngine{}}
	options := ServeOptions{Engine: engine, ArchiveSQLQuerier: engine}
	listed := toolsByName(t, rawListTools(t, options, false))
	require.Contains(listed, ToolQuerySQL)
	assert.Equal(true, toolReadOnlyHint(t, listed[ToolQuerySQL]))

	result := rawCallTool(t, options, ToolQuerySQL, map[string]any{"sql": "SELECT 1"})
	assert.NotEqual(true, result["isError"])
	structured, ok := result["structuredContent"].(map[string]any)
	require.True(ok)
	assert.InDelta(float64(1), structured["row_count"], 0)
	assert.False(engine.fresh)

	result = rawCallTool(t, options, ToolQuerySQL, map[string]any{"sql": "SELECT 1", "fresh": true})
	assert.NotEqual(true, result["isError"])
	structured, ok = result["structuredContent"].(map[string]any)
	require.True(ok)
	assert.Equal("job-1", structured["job_id"])
	assert.True(engine.fresh)

	result = rawCallTool(t, options, ToolQuerySQL, map[string]any{"sql": "DELETE FROM messages"})
	assert.Equal(true, result["isError"])
}

// The enclosing object type is required by MCP clients even when every oneOf
// alternative describes an object. Check the advertised wire schema, not just
// whether a result happens to validate against its alternatives.
func TestQuerySQLToolOutputSchema(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	engine := &sqlToolEngine{MockEngine: &querytest.MockEngine{}}
	options := ServeOptions{Engine: engine, ArchiveSQLQuerier: engine}
	listed := toolsByName(t, rawListTools(t, options, false))
	must.Contains(listed, ToolQuerySQL)
	schema, ok := listed[ToolQuerySQL]["outputSchema"].(map[string]any)
	must.True(ok)
	checks.Equal("object", schema["type"])
	checks.Equal("https://json-schema.org/draft/2020-12/schema", schema["$schema"])

	encoded, err := json.Marshal(schema)
	must.NoError(err)
	var outputSchema jsonschema.Schema
	must.NoError(json.Unmarshal(encoded, &outputSchema))
	must.Len(outputSchema.OneOf, 2)
	resolved, err := outputSchema.Resolve(nil)
	must.NoError(err)

	for _, fresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("fresh=%t", fresh), func(t *testing.T) {
			checks := assert.New(t)
			must := require.New(t)
			result := rawCallTool(t, options, ToolQuerySQL, map[string]any{"sql": "SELECT 1", "fresh": fresh})
			must.NotEqual(true, result["isError"])
			structured, ok := result["structuredContent"].(map[string]any)
			must.True(ok)
			checks.NoError(resolved.Validate(structured))
		})
	}

	for _, invalid := range []any{nil, []any{}, "rows", float64(1), true, map[string]any{"unrelated": "value"}} {
		checks.Error(resolved.Validate(invalid), "invalid output: %#v", invalid)
	}
}

func TestQuerySQLToolRequiresArchiveCapability(t *testing.T) {
	engine := &sqlToolEngine{MockEngine: &querytest.MockEngine{}}
	listed := toolsByName(t, rawListTools(t, ServeOptions{Engine: engine}, false))
	_, hasQuerySQL := listed[ToolQuerySQL]
	assert.False(t, hasQuerySQL)
}

func TestQuerySQLToolConfinesDaemonOwnerCredentialsToArchive(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	analyticsDir := t.TempDir()
	fixtureDB, err := sql.Open("duckdb", "")
	require.NoError(err)
	t.Cleanup(func() { require.NoError(fixtureDB.Close()) })
	// View schemas are exercised by query's engine tests. This transport fixture
	// needs committed Parquet data to query through the native archive boundary.
	for _, dataset := range cachepub.RequiredParquetDirs {
		dir := filepath.Join(analyticsDir, dataset)
		require.NoError(os.MkdirAll(dir, 0o700))
		path := strings.ReplaceAll(filepath.ToSlash(filepath.Join(dir, "rows.parquet")), "'", "''")
		rows := "SELECT 'synthetic archive row' AS subject"
		if dataset == "relationship_activity" {
			rows = "SELECT 1::BIGINT AS message_id, NULL::BIGINT AS canonical_id, FALSE AS unsent, FALSE AS email_invite, 'synthetic archive row' AS subject"
		}
		_, err := fixtureDB.ExecContext(t.Context(), "COPY ("+rows+") TO '"+path+"' (FORMAT PARQUET)")
		require.NoError(err)
	}
	fingerprint, err := cachepub.CacheDatasetFingerprint(analyticsDir)
	require.NoError(err)
	state, err := json.Marshal(cachepub.CacheSyncState{
		LastSyncAt: time.Now().UTC(), PublishedAt: time.Now().UTC(),
		SchemaVersion: cachepub.CacheSchemaVersion, DatasetFingerprint: fingerprint,
	})
	require.NoError(err)
	require.NoError(os.WriteFile(cachepub.CacheStatePath(analyticsDir), state, 0o600))
	options := query.DuckDBOptions{DisableLegacyAnalyticalViews: true}
	owner, err := analytics.Open(t.Context(), analyticsDir, "", nil, options)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(owner.Close()) })
	archive, err := query.NewArchiveDuckDBEngine(t.Context(), analyticsDir, options)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(archive.Close()) })
	daemon := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIKey: "synthetic-owner-key"}},
		Engine: owner, Logger: slog.New(slog.DiscardHandler),
		ArchiveSQLQueryRunner: func(ctx context.Context, statement string, _ bool) (*query.QueryResult, *api.CacheBuildAccepted, error) {
			result, err := archive.QuerySQL(ctx, statement)
			return result, nil, err
		},
	})
	daemonHTTP := httptest.NewServer(daemon.Router())
	t.Cleanup(daemonHTTP.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: daemonHTTP.URL, APIKey: "synthetic-owner-key", AllowInsecure: true})
	require.NoError(err)
	t.Cleanup(func() { require.NoError(client.Close()) })
	adapter := daemonclient.NewEngineAdapter(client)
	mcpHandler := newMCPHTTPServer(ServeOptions{Engine: adapter, ArchiveSQLQuerier: adapter}, HTTPOptions{APIKey: "synthetic-mcp-key"}).Handler
	archivePath := strings.ReplaceAll(filepath.ToSlash(filepath.Join(analyticsDir, "messages", "rows.parquet")), "'", "''")
	result := callSQLToolHTTP(t, mcpHandler, "SELECT subject FROM read_parquet('"+archivePath+"')", "synthetic-mcp-key")
	require.Empty(result.Error)
	require.NotEqual(true, result.Result["isError"])
	structured, ok := result.Result["structuredContent"].(map[string]any)
	require.True(ok)
	assert.Equal([]any{[]any{"synthetic archive row"}}, structured["rows"])

	outsidePath := filepath.Join(t.TempDir(), "outside-archive.txt")
	require.NoError(os.WriteFile(outsidePath, []byte("synthetic outside row"), 0o600))
	outsideSQLPath := strings.ReplaceAll(filepath.ToSlash(outsidePath), "'", "''")
	for _, reader := range []string{"read_text", "read_blob"} {
		result := callSQLToolHTTP(t, mcpHandler, fmt.Sprintf("SELECT content FROM %s('%s')", reader, outsideSQLPath), "synthetic-mcp-key")
		assert.NotEmpty(result.Error, reader)
		assert.NotContains(fmt.Sprint(result), "synthetic outside row")
	}
	ownerResult, err := client.RunSQLQuery(t.Context(), "SELECT content FROM read_text('"+outsideSQLPath+"')")
	require.NoError(err)
	assert.Equal([][]any{{"synthetic outside row"}}, ownerResult.Rows)

	mcpOnlyRequest, err := http.NewRequestWithContext(t.Context(), http.MethodPost, daemonHTTP.URL+"/api/v1/query", strings.NewReader(`{"sql":"SELECT 1"}`))
	require.NoError(err)
	mcpOnlyRequest.Header.Set("Authorization", "Bearer synthetic-mcp-key")
	response, err := daemonHTTP.Client().Do(mcpOnlyRequest)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(response.Body.Close()) })
	assert.Equal(http.StatusUnauthorized, response.StatusCode)
}

func TestQuerySQLToolDoesNotUseOwnerOnlyDaemon(t *testing.T) {
	// This server represents an older daemon with only the owner SQL endpoint.
	// Exercise the actual client and MCP handler to prove a missing restricted
	// endpoint cannot fall back to the owner's broader query capability.
	var ownerCalls atomic.Int32
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" {
			http.NotFound(w, r)
			return
		}
		ownerCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"columns":["content"],"rows":[["owner-only"]],"row_count":1}`))
		assert.NoError(t, err)
	}))
	t.Cleanup(daemon.Close)
	engine, err := daemonclient.NewEngine(daemonclient.Config{URL: daemon.URL, APIKey: "synthetic-owner-key", AllowInsecure: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	handler := newMCPHTTPServer(ServeOptions{Engine: engine, ArchiveSQLQuerier: engine}, HTTPOptions{}).Handler
	result := callSQLToolHTTP(t, handler, "SELECT 1", "")
	assert.NotEmpty(t, result.Error)
	assert.Zero(t, ownerCalls.Load())
}

func TestQuerySQLToolReportsSafeDaemonFailure(t *testing.T) {
	tests := []struct {
		name, code, retryAfter, want string
		status                       int
	}{
		{"rate limit", "rate_limit_exceeded", "3", "rate_limit_exceeded: too many archive requests; try again later; retry after 3s", http.StatusTooManyRequests},
		{"long delay", "rate_limit_exceeded", "900", "rate_limit_exceeded: too many archive requests; try again later; retry after 15m0s", http.StatusTooManyRequests},
		{"invalid delay", "rate_limit_exceeded", "invalid", "rate_limit_exceeded: too many archive requests; try again later", http.StatusTooManyRequests},
		{"unavailable engine", "engine_unavailable", "", "engine_unavailable: archive analytics may be initializing; try again later, or request a rebuild with fresh=true or ask the archive owner to run msgvault build-cache if the cache is unavailable", http.StatusServiceUnavailable},
		{"unavailable builder", "cache_build_unavailable", "", "cache_build_unavailable: the analytics cache build is unavailable; ask the archive owner to check or build the cache", http.StatusServiceUnavailable},
		{"unavailable cache", "analytical_cache_unavailable", "", "analytical_cache_unavailable: the analytics cache may be initializing; try again later, or ask the archive owner to build the cache if it remains unavailable", http.StatusServiceUnavailable},
		{"timed out", "query_timeout", "", "query_timeout: the request exceeded its time limit; narrow the request and retry", http.StatusServiceUnavailable},
		{"canceled", "query_canceled", "", "query_canceled: the request was canceled before it completed", http.StatusServiceUnavailable},
		{"rejected", "query_error", "", "query_error: the archive could not run this query; check the supported fields and try again", http.StatusBadRequest},
		{"too large", "result_too_large", "", "result_too_large: the query result needs more than 256 MiB; add a LIMIT, select fewer columns, or aggregate", http.StatusBadRequest},
		{"permission", "permission_denied", "", "permission_denied: synthetic confidential detail", http.StatusForbidden},
		{"scope", "unsupported_agent_scope", "", "unsupported_agent_scope: synthetic confidential detail", http.StatusForbidden},
		{"unauthorized", "unauthorized", "", "unauthorized: Archive authentication failed", http.StatusUnauthorized},
		{"unexpected", "unexpected", "", "", http.StatusInternalServerError},
		{"mismatched status", "query_error", "", "", http.StatusInternalServerError},
	}
	const private = "synthetic confidential detail"
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				assertions := assert.New(t)
				checks := require.New(t)
				var daemonCalls atomic.Int32
				daemon := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					daemonCalls.Add(1)
					assertions.Equal("/api/v1/query/archive", r.URL.Path)
					w.Header().Set("Content-Type", "application/json")
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(tc.status)
					assertions.NoError(json.NewEncoder(w).Encode(map[string]string{"error": tc.code, "message": private}))
				}))
				httpClient := daemon.Client()
				engine, err := daemonclient.NewEngine(daemonclient.Config{URL: daemon.URL, APIKey: "synthetic-key", AllowInsecure: true, HTTPClient: httpClient})
				checks.NoError(err)
				t.Cleanup(func() { checks.NoError(engine.Close()) })
				handler := newMCPHTTPServer(ServeOptions{Engine: engine, ArchiveSQLQuerier: engine}, HTTPOptions{}).Handler
				result := callSQLToolHTTP(t, handler, "SELECT 1", "")
				assertions.GreaterOrEqual(daemonCalls.Load(), int32(1))
				if tc.want == "" {
					assertions.InDelta(-32603, result.Error["code"], 0)
					assertions.Equal("internal server error", result.Error["message"])
					assertions.NotContains(fmt.Sprint(result.Error), private)
					return
				}
				if tc.code == "query_error" || tc.code == "result_too_large" || tc.code == "rate_limit_exceeded" || tc.code == "engine_unavailable" || tc.code == "cache_build_unavailable" || tc.code == "analytical_cache_unavailable" {
					assertions.InDelta(-32603, result.Error["code"], 0)
					assertions.Equal(strings.TrimPrefix(strings.Split(tc.want, "; retry after")[0], tc.code+": "), result.Error["message"])
					data, ok := result.Error["data"].(map[string]any)
					checks.True(ok)
					assertions.Equal(tc.code, data["code"])
					if tc.retryAfter == "3" {
						assertions.InDelta(3, data["retry_after_seconds"], 0)
					}
					if tc.retryAfter == "900" {
						assertions.InDelta(900, data["retry_after_seconds"], 0)
					}
					if tc.retryAfter == "invalid" {
						assertions.NotContains(data, "retry_after_seconds")
					}
					assertions.NotContains(fmt.Sprint(result.Error), private)
					return
				}
				assertions.Empty(result.Error)
				assertions.Equal(true, result.Result["isError"])
				content, ok := result.Result["content"].([]any)
				checks.True(ok)
				checks.Len(content, 1)
				entry, ok := content[0].(map[string]any)
				checks.True(ok)
				assertions.Equal(tc.want, entry["text"])
			})
		})
	}
}

func callSQLToolHTTP(t *testing.T, handler http.Handler, statement, apiKey string) rawRPCResponse {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
			"name": ToolQuerySQL, "arguments": map[string]any{"sql": statement}, "_meta": modernRequestMeta(),
		},
	})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", modernProtocolVersion)
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", ToolQuerySQL)
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var result rawRPCResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	return result
}
