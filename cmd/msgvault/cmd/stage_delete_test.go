package cmd

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

//go:embed testdata/issue-769.json
var issue769Artifact []byte

func issue769CommandArgs(t *testing.T, dryRun bool) []string {
	t.Helper()
	var issue struct {
		Body string `json:"body"`
	}
	require.NoError(t, json.Unmarshal(issue769Artifact, &issue))
	for line := range strings.SplitSeq(issue.Body, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 4 || fields[0] != "msgvault" ||
			fields[1] != "stage-delete" || fields[2] != "--ids" {
			continue
		}
		lineIsDryRun := len(fields) == 5 && fields[4] == "--dry-run"
		if (dryRun && lineIsDryRun) || (!dryRun && len(fields) == 4) {
			return fields[1:]
		}
	}
	require.FailNow(t, "issue 769 reproduction command not found", dryRun)
	return nil
}

func newRegisteredStageDeleteTestRoot(t *testing.T, contexts ...context.Context) *cobra.Command {
	t.Helper()
	registered, _, err := rootCmd.Find([]string{"stage-delete"})
	require.NoError(t, err, "find registered stage-delete command")
	require.NotNil(t, registered, "registered stage-delete command")

	require.NoError(t, registered.Flags().Set("dry-run", "false"))
	require.NoError(t, registered.Flags().Set("source-id", "0"))
	registered.Flags().Lookup("source-id").Changed = false
	require.NoError(t, registered.Flags().Set("ids", ""))
	registered.Flags().Lookup("ids").Changed = false
	root := &cobra.Command{Use: "msgvault"}
	if len(contexts) > 0 {
		root.SetContext(contexts[0])
		registered.SetContext(contexts[0])
	}
	root.AddCommand(registered)
	return root
}

func TestStageDeleteCommand(t *testing.T) {
	tests := []struct {
		name       string
		query      []string
		flags      []string
		dryRun     bool
		status     int
		wantQuery  string
		wantSource int64
		usesIndex  bool
		wantOutput string
	}{
		{
			name:       "search_criteria",
			query:      []string{"from:alice@example.com", "older_than:1y"},
			status:     http.StatusCreated,
			wantQuery:  "from:alice@example.com older_than:1y",
			wantOutput: "Staged 3 message(s) for deletion in batch batch-191.\nReview with 'msgvault show-deletion batch-191', then execute with 'msgvault delete-staged batch-191'.\n",
		},
		{
			name:       "text_checks_the_index_first",
			query:      []string{"receipt"},
			status:     http.StatusCreated,
			wantQuery:  "receipt",
			usesIndex:  true,
			wantOutput: "Staged 3 message(s) for deletion in batch batch-191.\nReview with 'msgvault show-deletion batch-191', then execute with 'msgvault delete-staged batch-191'.\n",
		},
		{
			name:       "filter_only_criteria",
			query:      []string{"label:INBOX"},
			status:     http.StatusCreated,
			wantQuery:  "label:INBOX",
			wantOutput: "Staged 3 message(s) for deletion in batch batch-191.\nReview with 'msgvault show-deletion batch-191', then execute with 'msgvault delete-staged batch-191'.\n",
		},
		{
			name:       "dry_run",
			query:      []string{"subject:receipt"},
			dryRun:     true,
			status:     http.StatusOK,
			wantQuery:  "subject:receipt",
			wantOutput: "Dry run: 3 message(s) would be staged; no deletion batch was created.\n",
		},
		{
			name:       "source_id",
			query:      []string{"from:alice@example.com"},
			flags:      []string{"--source-id", "42"},
			status:     http.StatusCreated,
			wantQuery:  "from:alice@example.com",
			wantSource: 42,
			wantOutput: "Staged 3 message(s) for deletion in batch batch-191.\nReview with 'msgvault show-deletion batch-191', then execute with 'msgvault delete-staged batch-191'.\n",
		},
		{
			name:       "list_id",
			query:      []string{"list:announce.example.org"},
			status:     http.StatusCreated,
			wantQuery:  "list:announce.example.org",
			wantOutput: "Staged 3 message(s) for deletion in batch batch-191.\nReview with 'msgvault show-deletion batch-191', then execute with 'msgvault delete-staged batch-191'.\n",
		},
		{
			name:       "list_id_alias",
			query:      []string{"list-id:announce.example.org"},
			status:     http.StatusCreated,
			wantQuery:  "list-id:announce.example.org",
			wantOutput: "Staged 3 message(s) for deletion in batch batch-191.\nReview with 'msgvault show-deletion batch-191', then execute with 'msgvault delete-staged batch-191'.\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var wantSource []int64
			if tt.wantSource != 0 {
				wantSource = []int64{tt.wantSource}
			}
			server, routes := newStageDeleteTestServer(t, tt.wantQuery, tt.dryRun, tt.status, wantSource...)
			testCtx := withStoreResolverConfig(t, &config.Config{
				Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
			})

			var stdout bytes.Buffer
			root := newRegisteredStageDeleteTestRoot(t, testCtx)
			root.SetOut(&stdout)
			args := append([]string{"stage-delete"}, tt.query...)
			args = append(args, tt.flags...)
			args = append(args, boolFlag(tt.dryRun, "--dry-run")...)
			root.SetArgs(args)

			require.NoError(t, root.Execute(), tt.name)
			assert.Equal(t, tt.wantOutput, stdout.String())
			wantRoutes := []string{"/api/v1/explore", "/api/v1/explore/preflight", "/api/v1/deletions"}
			if tt.usesIndex {
				wantRoutes = append([]string{"/api/v1/cli/search"}, wantRoutes...)
			}
			assert.Equal(t, wantRoutes, *routes)
		})
	}

	t.Run("configured_remote_routing", func(t *testing.T) {
		server, routes := newStageDeleteTestServer(t, "from:bob@example.com", false, http.StatusCreated)
		testCtx := withStoreResolverConfig(t, &config.Config{
			Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
		})

		var stdout bytes.Buffer
		root := newRegisteredStageDeleteTestRoot(t, testCtx)
		root.SetOut(&stdout)
		root.SetArgs([]string{"stage-delete", "from:bob@example.com"})

		require.NoError(t, root.Execute())
		assert.Contains(t, stdout.String(), "batch-191")
		assert.Equal(t, []string{"/api/v1/explore", "/api/v1/explore/preflight", "/api/v1/deletions"}, *routes)
	})

	t.Run("invalid_and_empty", func(t *testing.T) {
		for _, tt := range []struct {
			name string
			args []string
			want string
		}{
			{name: "invalid", args: []string{"before:not-a-date"}, want: "invalid value"},
			{name: "empty", args: []string{"   "}, want: "empty search query"},
			{name: "empty_from", args: []string{"from:"}, want: "non-empty address filter"},
			{name: "empty_to", args: []string{"to:"}, want: "non-empty address filter"},
			{name: "empty_cc", args: []string{"cc:"}, want: "non-empty address filter"},
			{name: "empty_bcc", args: []string{"bcc:"}, want: "non-empty address filter"},
			{name: "zero_source_id", args: []string{"subject:test", "--source-id", "0"}, want: "source ID must be positive"},
			{name: "negative_source_id", args: []string{"subject:test", "--source-id", "-1"}, want: "source ID must be positive"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				requests := 0
				server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
					requests++
				}))
				defer server.Close()
				testCtx := withStoreResolverConfig(t, &config.Config{
					Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
				})

				root := newRegisteredStageDeleteTestRoot(t, testCtx)
				root.SetArgs(append([]string{"stage-delete"}, tt.args...))
				err := root.Execute()

				require.ErrorContains(t, err, tt.want)
				assert.Zero(t, requests, "invalid input must not make an HTTP request")
			})
		}
	})

	t.Run("cache_unavailable_reports_recovery", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/health", "/api/v1/health":
				writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{"status": "ok", "api_schema_version": "2.18.0"})
			case "/api/v1/cli/search":
				writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{"results": []any{}})
			case "/api/v1/explore":
				writeStageDeleteJSON(t, w, http.StatusServiceUnavailable, map[string]any{
					"error":     "analytical_cache_unavailable",
					"message":   "The analytical cache is being prepared",
					"readiness": "building",
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		testCtx := withStoreResolverConfig(t, &config.Config{
			Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
		})

		root := newRegisteredStageDeleteTestRoot(t, testCtx)
		root.SetArgs([]string{"stage-delete", "subject:receipt"})
		err := root.Execute()

		require.ErrorContains(t, err, "The analytical cache is being prepared")
		require.ErrorContains(t, err, "msgvault build-cache")
	})

	// Issue #768: a mixed search stages its deletable subset, and the command
	// names what it left out instead of reporting a quietly smaller number.
	t.Run("reports_skipped_non_deletable_matches", func(t *testing.T) {
		for _, tt := range []struct {
			name       string
			dryRun     bool
			status     int
			wantOutput string
		}{
			{
				name: "staged", status: http.StatusCreated,
				wantOutput: "Preflight: 3 matching item(s); 2 message(s) can be staged; 1 item(s) will be skipped.\n" +
					"Staged 2 message(s) for deletion in batch batch-191.\n" +
					"1 of 3 item(s) were skipped: not found, already deleted, or not deletable from their source (such as chats, meetings, or mail from other sources).\n" +
					"Review with 'msgvault show-deletion batch-191', then execute with 'msgvault delete-staged batch-191'.\n",
			},
			{
				name: "dry_run", dryRun: true, status: http.StatusOK,
				wantOutput: "Preflight: 3 matching item(s); 2 message(s) can be staged; 1 item(s) will be skipped.\n" +
					"Dry run: 2 message(s) would be staged; no deletion batch was created.\n" +
					"1 of 3 item(s) were skipped: not found, already deleted, or not deletable from their source (such as chats, meetings, or mail from other sources).\n",
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/health":
						writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{"status": "ok", "api_schema_version": "2.18.0"})
					case "/api/v1/cli/search":
						writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{"results": []any{}})
					case "/api/v1/explore":
						writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{
							"cache_revision":        "cache-191",
							"rows":                  []any{},
							"search_provenance":     map[string]any{"lexical_index_revision": "lex-191"},
							"candidate_snapshot_id": "snapshot-191",
						})
					case "/api/v1/explore/preflight":
						writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{
							"cache_revision":      "cache-191",
							"count":               3,
							"deletable_count":     2,
							"operation_token":     "operation-191",
							"expires_at":          "2099-01-01T00:00:00Z",
							"search_provenance":   map[string]any{"lexical_index_revision": "lex-191"},
							"action_targets":      []any{},
							"unavailable_actions": []any{},
						})
					case "/api/v1/deletions":
						response := map[string]any{
							"dry_run":       tt.dryRun,
							"message_count": 2,
							"matched_count": 3,
							"skipped_count": 1,
							"account":       "alice@example.com",
						}
						if !tt.dryRun {
							response["id"] = "batch-191"
							response["status"] = "pending"
						}
						writeStageDeleteJSON(t, w, tt.status, response)
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()
				testCtx := withStoreResolverConfig(t, &config.Config{
					Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
				})

				var stdout bytes.Buffer
				root := newRegisteredStageDeleteTestRoot(t, testCtx)
				root.SetOut(&stdout)
				root.SetArgs(append([]string{"stage-delete", "subject:receipt"}, boolFlag(tt.dryRun, "--dry-run")...))

				require.NoError(t, root.Execute())
				assert.Equal(t, tt.wantOutput, stdout.String())
			})
		}
	})

	t.Run("staging_rejections_guide_narrowing", func(t *testing.T) {
		for _, tt := range []struct {
			name string
			code string
			want string
		}{
			{name: "non_deletable", code: "selection_not_deletable", want: "nothing the search matched can be deleted"},
			{name: "multi_source", code: "multi_account_selection", want: "once per source with --source-id"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/health":
						writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{"status": "ok", "api_schema_version": "2.18.0"})
					case "/api/v1/cli/search":
						writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{"results": []any{}})
					case "/api/v1/explore":
						writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{
							"cache_revision":        "cache-191",
							"rows":                  []any{},
							"search_provenance":     map[string]any{"lexical_index_revision": "lex-191"},
							"candidate_snapshot_id": "snapshot-191",
						})
					case "/api/v1/explore/preflight":
						writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{
							"cache_revision":      "cache-191",
							"count":               3,
							"deletable_count":     3,
							"operation_token":     "operation-191",
							"expires_at":          "2099-01-01T00:00:00Z",
							"search_provenance":   map[string]any{"lexical_index_revision": "lex-191"},
							"action_targets":      []any{},
							"unavailable_actions": []any{},
						})
					case "/api/v1/deletions":
						writeStageDeleteJSON(t, w, http.StatusConflict, map[string]any{
							"error":   tt.code,
							"message": "the daemon rejected the reviewed selection",
						})
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()
				testCtx := withStoreResolverConfig(t, &config.Config{
					Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
				})

				root := newRegisteredStageDeleteTestRoot(t, testCtx)
				root.SetArgs([]string{"stage-delete", "from:alice@example.com"})
				err := root.Execute()

				require.ErrorContains(t, err, "the daemon rejected the reviewed selection")
				require.ErrorContains(t, err, tt.want)
			})
		}
	})

	for _, state := range []string{"building", "checking", "awaiting_owner", "unverified"} {
		t.Run("incomplete_search_index_blocks_staging/"+state, func(t *testing.T) {
			exploreRequests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/health":
					writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{"status": "ok", "api_schema_version": "2.18.0"})
				case "/api/v1/cli/search":
					writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{
						"results":     []any{},
						"index_state": state,
					})
				case "/api/v1/explore":
					exploreRequests++
					http.Error(w, "unexpected Explore request", http.StatusInternalServerError)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			testCtx := withStoreResolverConfig(t, &config.Config{
				Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
			})

			root := newRegisteredStageDeleteTestRoot(t, testCtx)
			root.SetArgs([]string{"stage-delete", "receipt"})
			err := root.Execute()

			require.ErrorContains(t, err, "staging from search criteria could")
			assert.Zero(t, exploreRequests, "an incomplete search index must block staging before Explore")
		})
	}

	t.Run("list_and_ordinary_query", func(t *testing.T) {
		t.Run("list_query", func(t *testing.T) {
			server, routes := newStageDeleteTestServer(t, "list:announce.example.org", false, http.StatusCreated)
			testCtx := withStoreResolverConfig(t, &config.Config{
				Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
			})

			root := newRegisteredStageDeleteTestRoot(t, testCtx)
			root.SetArgs([]string{"stage-delete", "list:announce.example.org"})
			require.NoError(t, root.Execute())
			assert.Equal(t, []string{"/api/v1/explore", "/api/v1/explore/preflight", "/api/v1/deletions"}, *routes)
		})

		t.Run("ordinary_query", func(t *testing.T) {
			server, routes := newStageDeleteTestServer(t, "subject:test", false, http.StatusCreated)
			testCtx := withStoreResolverConfig(t, &config.Config{
				Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
			})

			root := newRegisteredStageDeleteTestRoot(t, testCtx)
			root.SetArgs([]string{"stage-delete", "subject:test"})
			require.NoError(t, root.Execute())
			assert.Equal(t, []string{"/api/v1/explore", "/api/v1/explore/preflight", "/api/v1/deletions"}, *routes)
		})
	})
}

func boolFlag(enabled bool, flag string) []string {
	if enabled {
		return []string{flag}
	}
	return nil
}

func newStageDeleteTestServer(t *testing.T, wantQuery string, dryRun bool, stageStatus int, wantSourceID ...int64) (*httptest.Server, *[]string) {
	t.Helper()
	routes := make([]string, 0, 3)
	var expectedSourceID *int64
	if len(wantSourceID) > 0 {
		expectedSourceID = &wantSourceID[0]
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/cli/search", func(w http.ResponseWriter, r *http.Request) {
		routes = append(routes, r.URL.Path)
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, wantQuery, r.URL.Query().Get("q"))
		writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{"results": []any{}})
	})
	mux.HandleFunc("/api/v1/explore", func(w http.ResponseWriter, r *http.Request) {
		routes = append(routes, r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)
		var request generated.ExploreHTTPRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
			http.Error(w, "malformed explore request", http.StatusBadRequest)
			return
		}
		if !assert.NotNil(t, request.Query) || !assert.NotNil(t, request.SearchMode) || !assert.NotNil(t, request.Limit) {
			http.Error(w, "missing explore request fields", http.StatusBadRequest)
			return
		}
		assert.Equal(t, wantQuery, *request.Query)
		assert.Equal(t, generated.ExploreHTTPRequestSearchModeFullText, *request.SearchMode)
		assert.Equal(t, int64(1), *request.Limit)
		assertStageDeleteFilters(t, request.Filters, expectedSourceID)
		writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{
			"cache_revision":        "cache-191",
			"rows":                  []any{},
			"search_provenance":     map[string]any{"lexical_index_revision": "lex-191"},
			"candidate_snapshot_id": "snapshot-191",
		})
	})
	mux.HandleFunc("/api/v1/explore/preflight", func(w http.ResponseWriter, r *http.Request) {
		routes = append(routes, r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)
		var request generated.ExplorePreflightRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
			http.Error(w, "malformed preflight request", http.StatusBadRequest)
			return
		}
		assert.Equal(t, generated.ExploreSelectionModeAllMatching, request.Selection.Mode)
		assert.Equal(t, "cache-191", request.Selection.CacheRevision)
		if !assert.NotNil(t, request.Selection.Predicate.Query) || !assert.NotNil(t, request.Selection.Predicate.SearchMode) {
			http.Error(w, "missing preflight request fields", http.StatusBadRequest)
			return
		}
		assert.Equal(t, wantQuery, *request.Selection.Predicate.Query)
		assert.Equal(t, generated.ExploreHTTPRequestSearchModeFullText, *request.Selection.Predicate.SearchMode)
		assertStageDeleteFilters(t, request.Selection.Predicate.Filters, expectedSourceID)
		if assert.NotNil(t, request.Selection.SearchProvenance.LexicalIndexRevision) {
			assert.Equal(t, "lex-191", *request.Selection.SearchProvenance.LexicalIndexRevision)
		}
		writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{
			"cache_revision":      "cache-191",
			"count":               3,
			"deletable_count":     3,
			"operation_token":     "operation-191",
			"expires_at":          "2099-01-01T00:00:00Z",
			"search_provenance":   map[string]any{"lexical_index_revision": "lex-191"},
			"action_targets":      []any{},
			"unavailable_actions": []any{},
		})
	})
	mux.HandleFunc("/api/v1/deletions", func(w http.ResponseWriter, r *http.Request) {
		routes = append(routes, r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)
		var request generated.StageDeletionRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
			http.Error(w, "malformed stage deletion request", http.StatusBadRequest)
			return
		}
		if !assert.NotNil(t, request.Selection) || !assert.NotNil(t, request.OperationToken) ||
			!assert.NotNil(t, request.Description) || !assert.NotNil(t, request.DryRun) {
			http.Error(w, "missing stage deletion request fields", http.StatusBadRequest)
			return
		}
		assert.Equal(t, "operation-191", *request.OperationToken)
		assert.Equal(t, "staged from CLI search", *request.Description)
		assert.Equal(t, dryRun, *request.DryRun)
		assert.Equal(t, generated.ExploreSelectionModeAllMatching, request.Selection.Mode)
		assertStageDeleteFilters(t, request.Selection.Predicate.Filters, expectedSourceID)
		response := map[string]any{
			"dry_run":       dryRun,
			"message_count": 3,
			"account":       "alice@example.com",
		}
		if !dryRun {
			response["id"] = "batch-191"
			response["status"] = "pending"
		}
		writeStageDeleteJSON(t, w, stageStatus, response)
	})
	mux.HandleFunc("/api/v1/cli/run", func(w http.ResponseWriter, r *http.Request) {
		assert.Fail(t, "stage-delete must not use the daemon CLI runner", r.URL.Path)
		http.Error(w, "unexpected CLI runner request", http.StatusInternalServerError)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		assert.Fail(t, "unexpected stage-delete route", r.URL.Path)
		http.NotFound(w, r)
	})
	return httptest.NewServer(mux), &routes
}

func assertStageDeleteFilters(t *testing.T, filters []generated.ExploreFilter, wantSourceID *int64) {
	t.Helper()
	expected := []generated.ExploreFilter{{
		Dimension: generated.ExploreFilterDimensionDeletion,
		Values:    []string{"active"},
	}}
	if wantSourceID != nil {
		expected = append(expected, generated.ExploreFilter{
			Dimension: generated.ExploreFilterDimensionSource,
			Values:    []string{strconv.FormatInt(*wantSourceID, 10)},
		})
	}
	assert.Equal(t, expected, filters)
}

func writeStageDeleteJSON(t *testing.T, w http.ResponseWriter, status int, value map[string]any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	assert.NoError(t, json.NewEncoder(w).Encode(value))
}

func TestStageDeleteCommandByIDs(t *testing.T) {
	t.Run("reproduction_create", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		var routes []string
		var request generated.StageDeletionRequest
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			routes = append(routes, r.URL.Path)
			assert.Equal(http.MethodPost, r.Method)
			if !assert.NoError(json.NewDecoder(r.Body).Decode(&request)) {
				http.Error(w, "malformed stage deletion request", http.StatusBadRequest)
				return
			}
			writeStageDeleteJSON(t, w, http.StatusCreated, map[string]any{
				"dry_run":       false,
				"message_count": 3,
				"id":            "batch-769",
				"status":        "pending",
			})
		}))
		defer server.Close()
		testCtx := withStoreResolverConfig(t, &config.Config{
			Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
		})

		var stdout bytes.Buffer
		root := newRegisteredStageDeleteTestRoot(t, testCtx)
		root.SetOut(&stdout)
		root.SetArgs(issue769CommandArgs(t, false))

		require.NoError(root.Execute())
		assert.Equal([]int64{123, 456, 789}, request.MessageIds)
		assert.Equal("staged from CLI message IDs", *request.Description)
		assert.False(*request.DryRun)
		assert.Nil(request.Filter)
		assert.Nil(request.OperationToken)
		assert.Nil(request.Selection)
		assert.Equal([]string{"/api/v1/deletions"}, routes)
		assert.Equal("Staged 3 message(s) for deletion in batch batch-769.\nReview with 'msgvault show-deletion batch-769', then execute with 'msgvault delete-staged batch-769'.\n", stdout.String())
	})

	t.Run("reproduction_dry_run", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		var routes []string
		var request generated.StageDeletionRequest
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			routes = append(routes, r.URL.Path)
			assert.Equal(http.MethodPost, r.Method)
			if !assert.NoError(json.NewDecoder(r.Body).Decode(&request)) {
				http.Error(w, "malformed stage deletion request", http.StatusBadRequest)
				return
			}
			writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{
				"dry_run":       true,
				"message_count": 3,
			})
		}))
		defer server.Close()
		testCtx := withStoreResolverConfig(t, &config.Config{
			Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
		})

		var stdout bytes.Buffer
		root := newRegisteredStageDeleteTestRoot(t, testCtx)
		root.SetOut(&stdout)
		root.SetArgs(issue769CommandArgs(t, true))

		require.NoError(root.Execute())
		assert.Equal([]int64{123, 456, 789}, request.MessageIds)
		assert.Equal("staged from CLI message IDs", *request.Description)
		assert.True(*request.DryRun)
		assert.Nil(request.Filter)
		assert.Nil(request.OperationToken)
		assert.Nil(request.Selection)
		assert.Equal([]string{"/api/v1/deletions"}, routes)
		assert.Equal("Dry run: 3 message(s) would be staged; no deletion batch was created.\n", stdout.String())
	})

	t.Run("multi_source", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		var routes []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			routes = append(routes, r.URL.Path)
			writeStageDeleteJSON(t, w, http.StatusConflict, map[string]any{
				"error":   "multi_account_selection",
				"message": "the requested IDs span multiple sources",
			})
		}))
		defer server.Close()
		testCtx := withStoreResolverConfig(t, &config.Config{
			Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
		})

		root := newRegisteredStageDeleteTestRoot(t, testCtx)
		root.SetArgs([]string{"stage-delete", "--ids", "123,456"})
		err := root.Execute()

		require.ErrorContains(err, "the requested IDs span multiple sources")
		require.ErrorContains(err, "stage IDs from one source per invocation")
		assert.NotContains(err.Error(), "--source-id")
		assert.Equal([]string{"/api/v1/deletions"}, routes)
	})

	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{name: "empty", args: []string{"--ids", ""}, want: "--ids must not contain empty message IDs"},
		{name: "malformed", args: []string{"--ids", "abc"}, want: `message ID "abc" must be a positive integer`},
		{name: "overflowed", args: []string{"--ids", "9223372036854775808"}, want: `message ID "9223372036854775808" must be a positive integer`},
		{name: "decimal", args: []string{"--ids", "0.0"}, want: `message ID "0.0" must be a positive integer`},
		{name: "zero", args: []string{"--ids", "0"}, want: `message ID "0" must be a positive integer`},
		{name: "negative", args: []string{"--ids", "-5"}, want: `message ID "-5" must be a positive integer`},
		{name: "empty_entry", args: []string{"--ids", "123,,456"}, want: "--ids must not contain empty message IDs"},
		{name: "duplicate", args: []string{"--ids", "7,7"}, want: "duplicate message ID 7"},
		{name: "query_plus_ids", args: []string{"subject:test", "--ids", "7"}, want: "--ids cannot be combined with a search query"},
		{name: "ids_plus_source_id", args: []string{"--ids", "7", "--source-id", "42"}, want: "if any flags in the group [ids source-id] are set"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				requests++
			}))
			defer server.Close()
			testCtx := withStoreResolverConfig(t, &config.Config{
				Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
			})

			root := newRegisteredStageDeleteTestRoot(t, testCtx)
			root.SetArgs(append([]string{"stage-delete"}, tt.args...))
			err := root.Execute()

			require.ErrorContains(err, tt.want)
			assert.Zero(requests, "invalid input must not make an HTTP request")
		})
	}
}

func TestStageDeleteLiveSearchFallbackPolicy(t *testing.T) {
	t.Run("sql_fallback_mode_still_reports_cache_recovery", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/health", "/api/v1/health":
				writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{
					"status":             "ok",
					"api_schema_version": api.APISchemaVersion,
					"analytics_engine":   api.AnalyticsModeSQLFallback,
				})
			case "/api/v1/explore":
				writeStageDeleteJSON(t, w, http.StatusServiceUnavailable, map[string]any{
					"error":     "analytical_cache_unavailable",
					"message":   "The committed analytical cache is unavailable",
					"readiness": "absent",
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		testCtx := withStoreResolverConfig(t, &config.Config{
			Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
		})

		root := newRegisteredStageDeleteTestRoot(t, testCtx)
		root.SetArgs([]string{"stage-delete", "from:news@shop.example.com", "--dry-run"})
		err := root.Execute()

		require.ErrorContains(t, err, "The committed analytical cache is unavailable")
		require.ErrorContains(t, err, "msgvault build-cache")
	})

	t.Run("postgres_and_sql_engine_modes_fall_back_to_live_search", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			exploreCode     string
			analyticsEngine string
		}{
			{
				name:            "postgres_analytical_cache_unsupported",
				exploreCode:     "analytical_cache_unsupported",
				analyticsEngine: api.AnalyticsModePostgres,
			},
			{
				name:            "sqlite_engine_sql_analytical_cache_unavailable",
				exploreCode:     "analytical_cache_unavailable",
				analyticsEngine: api.AnalyticsModeSQL,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var routes []string
				var gotGmailSourceID string
				var gotDeepSourceID string
				var gotStageReq generated.StageDeletionRequest
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/health" && r.URL.Path != "/api/v1/health" {
						routes = append(routes, r.URL.Path)
					}
					switch r.URL.Path {
					case "/health", "/api/v1/health":
						writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{
							"status":             "ok",
							"api_schema_version": api.APISchemaVersion,
							"analytics_engine":   tc.analyticsEngine,
						})
					case "/api/v1/explore":
						writeStageDeleteJSON(t, w, http.StatusServiceUnavailable, map[string]any{
							"error":   tc.exploreCode,
							"message": "analytical cache not used",
						})
					case "/api/v1/messages/gmail-ids":
						assert.Equal(t, "from:news@shop.example.com", r.URL.Query().Get("q"))
						assert.Equal(t, "deep", r.URL.Query().Get("search_mode"))
						gotGmailSourceID = r.URL.Query().Get("source_id")
						writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{
							"gmail_ids": []string{"gm-1", "gm-2"},
							"targets": []map[string]any{
								{
									"message_id":        101,
									"source_id":         7,
									"source_type":       "gmail",
									"source_identifier": "alice@example.com",
									"source_message_id": "gm-1",
								},
								{
									"message_id":        102,
									"source_id":         7,
									"source_type":       "gmail",
									"source_identifier": "alice@example.com",
									"source_message_id": "gm-2",
								},
							},
						})
					case "/api/v1/search/deep":
						assert.Equal(t, "from:news@shop.example.com", r.URL.Query().Get("q"))
						assert.Equal(t, "true", r.URL.Query().Get("hide_deleted"))
						gotDeepSourceID = r.URL.Query().Get("source_id")
						writeStageDeleteJSON(t, w, http.StatusOK, map[string]any{
							"query":       "from:news@shop.example.com",
							"messages":    []any{},
							"count":       0,
							"total_count": 3,
							"limit":       1,
							"offset":      0,
							"has_more":    true,
						})
					case "/api/v1/deletions":
						require.NoError(t, json.NewDecoder(r.Body).Decode(&gotStageReq))
						writeStageDeleteJSON(t, w, http.StatusCreated, map[string]any{
							"id":            "batch-live-1",
							"status":        "pending",
							"dry_run":       false,
							"message_count": 2,
							"matched_count": 2,
							"account":       "alice@example.com",
						})
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()
				testCtx := withStoreResolverConfig(t, &config.Config{
					Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
				})

				var stdout bytes.Buffer
				root := newRegisteredStageDeleteTestRoot(t, testCtx)
				root.SetOut(&stdout)
				root.SetArgs([]string{"stage-delete", "from:news@shop.example.com", "--source-id", "7"})

				require.NoError(t, root.Execute())
				assert.Equal(t, "7", gotGmailSourceID)
				assert.Equal(t, "7", gotDeepSourceID)
				assert.Equal(t, []int64{101, 102}, gotStageReq.MessageIds)
				assert.Equal(t, []string{"/api/v1/explore", "/api/v1/messages/gmail-ids", "/api/v1/search/deep", "/api/v1/deletions"}, routes)
				assert.Equal(t,
					"Preflight: 3 matching item(s); 2 message(s) can be staged; 1 item(s) will be skipped.\n"+
						"Staged 2 message(s) for deletion in batch batch-live-1.\n"+
						"1 of 3 item(s) were skipped: not found, already deleted, or not deletable from their source (such as chats, meetings, or mail from other sources).\n"+
						"Review with 'msgvault show-deletion batch-live-1', then execute with 'msgvault delete-staged batch-live-1'.\n",
					stdout.String(),
				)
			})
		}
	})
}

// TestStageDeleteQueryWithoutAnalyticalCacheEndToEnd exercises stage-delete
// with a search query against a real API server backed by either SQLite
// ([analytics].engine = "sql") or PostgreSQL (when MSGVAULT_TEST_DB is set).
func TestStageDeleteQueryWithoutAnalyticalCacheEndToEnd(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)

	home := t.TempDir()
	serverCfg := &config.Config{
		HomeDir: home,
		Data:    config.DataConfig{DataDir: home},
		Server:  config.ServerConfig{APIKey: "test-stage-delete-key"},
	}

	aliceSrc, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(t, err)
	bobSrc, err := st.GetOrCreateSource("gmail", "bob@example.com")
	require.NoError(t, err)
	mboxSrc, err := st.GetOrCreateSource("mbox", "archive@example.com")
	require.NoError(t, err)

	newsParticipant, err := st.EnsureParticipant("news@shop.example.com", "Shop News", "shop.example.com")
	require.NoError(t, err)
	importedOnlyParticipant, err := st.EnsureParticipant("imported-only@shop.example.com", "Imported Sender", "shop.example.com")
	require.NoError(t, err)

	seedMessage := func(src *store.Source, sourceMsgID, subject, body string, senderID int64, deleted bool) int64 {
		t.Helper()
		convID, err := st.EnsureConversation(ctx, src.ID, "conv-"+sourceMsgID, subject)
		require.NoError(t, err)
		sentAt := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		msg := &store.Message{
			ConversationID:  convID,
			SourceID:        src.ID,
			SourceMessageID: sourceMsgID,
			MessageType:     "email",
			SentAt:          sql.NullTime{Time: sentAt, Valid: true},
			Subject:         sql.NullString{String: subject, Valid: true},
			Snippet:         sql.NullString{String: body, Valid: true},
			SenderID:        sql.NullInt64{Int64: senderID, Valid: true},
			SizeEstimate:    int64(len(body)),
		}
		msgID, err := st.UpsertMessage(msg)
		require.NoError(t, err)
		require.NoError(t, st.UpsertMessageBody(msgID, sql.NullString{String: body, Valid: true}, sql.NullString{}))
		require.NoError(t, st.ReplaceMessageRecipients(msgID, "from", []int64{senderID}, []string{"Shop News"}))
		if deleted {
			require.NoError(t, st.MarkMessageDeletedContext(ctx, src.ID, sourceMsgID))
		}
		return msgID
	}

	seedMessage(aliceSrc, "gm-alice-1", "Weekly promo", "specialpromo offer one", newsParticipant, false)
	seedMessage(aliceSrc, "gm-alice-2", "Weekly update", "regular newsletter two", newsParticipant, false)
	seedMessage(aliceSrc, "gm-alice-deleted", "Already deleted", "specialpromo old", newsParticipant, true)
	seedMessage(bobSrc, "gm-bob-1", "Bob newsletter", "bob offer", newsParticipant, false)
	seedMessage(mboxSrc, "mbox-news-1", "Weekly promo", "imported promo", newsParticipant, false)
	seedMessage(mboxSrc, "mbox-imp-1", "Imported one", "first imported message", importedOnlyParticipant, false)
	seedMessage(mboxSrc, "mbox-imp-2", "Imported two", "second imported message", importedOnlyParticipant, false)

	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	mode := api.AnalyticsModeSQL
	if st.IsPostgreSQL() {
		mode = api.AnalyticsModePostgres
	}
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config:        serverCfg,
		Store:         &storeAPIAdapter{store: st, config: serverCfg, logger: slog.New(slog.DiscardHandler)},
		Engine:        engine,
		AnalyticsMode: mode,
		Logger:        slog.New(slog.DiscardHandler),
	})
	httpServer := httptest.NewServer(srv.Router())
	t.Cleanup(httpServer.Close)

	// Populate FTS through the server so its completeness flag is marked ready synchronously.
	rebuildReq, err := http.NewRequestWithContext(ctx, http.MethodPost, httpServer.URL+"/api/v1/cli/rebuild-fts", http.NoBody)
	require.NoError(t, err)
	rebuildReq.Header.Set("Authorization", "Bearer test-stage-delete-key")
	rebuildResp, err := httpServer.Client().Do(rebuildReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rebuildResp.StatusCode)
	_, err = io.Copy(io.Discard, rebuildResp.Body)
	require.NoError(t, err)
	require.NoError(t, rebuildResp.Body.Close())

	testCtx := withStoreResolverConfig(t, &config.Config{
		HomeDir: home,
		Data:    config.DataConfig{DataDir: home},
		Remote:  config.RemoteConfig{URL: httpServer.URL, APIKey: "test-stage-delete-key", AllowInsecure: true},
	})

	runCLI := func(args ...string) (string, error) {
		var stdout bytes.Buffer
		root := newRegisteredStageDeleteTestRoot(t, testCtx)
		root.SilenceUsage = true
		root.SilenceErrors = true
		root.SetOut(&stdout)
		root.SetArgs(append([]string{"stage-delete"}, args...))
		err := root.Execute()
		return stdout.String(), err
	}

	t.Run("non_deletable_only_reports_preflight_and_explains_why", func(t *testing.T) {
		out, err := runCLI("from:imported-only@shop.example.com", "--dry-run")
		require.ErrorContains(t, err, "nothing the search matched can be deleted")
		assert.Equal(t,
			"Preflight: 2 matching item(s); 0 message(s) can be staged; 2 item(s) will be skipped.\n",
			out,
		)
	})

	t.Run("zero_matches_returns_no_messages_matched", func(t *testing.T) {
		out, err := runCLI("from:nobody@shop.example.com", "--dry-run")
		require.ErrorContains(t, err, "No messages matched")
		assert.Empty(t, out)
	})

	t.Run("multi_source_selection_guides_source_id", func(t *testing.T) {
		out, err := runCLI("from:news@shop.example.com", "--dry-run")
		require.ErrorContains(t, err, "once per source with --source-id")
		assert.Equal(t,
			"Preflight: 4 matching item(s); 3 message(s) can be staged; 1 item(s) will be skipped.\n",
			out,
		)
	})

	t.Run("dry_run_scoped_by_source_id_excludes_already_deleted", func(t *testing.T) {
		out, err := runCLI("from:news@shop.example.com", "--source-id", strconv.FormatInt(aliceSrc.ID, 10), "--dry-run")
		require.NoError(t, err)
		assert.Equal(t, "Dry run: 2 message(s) would be staged; no deletion batch was created.\n", out)
	})

	t.Run("free_text_search_uses_fts_and_stages_dry_run", func(t *testing.T) {
		out, err := runCLI("specialpromo", "--source-id", strconv.FormatInt(aliceSrc.ID, 10), "--dry-run")
		require.NoError(t, err)
		assert.Equal(t, "Dry run: 1 message(s) would be staged; no deletion batch was created.\n", out)
	})

	t.Run("mixed_deletable_and_imported_stages_deletable_subset_and_reports_skipped", func(t *testing.T) {
		out, err := runCLI("from:news@shop.example.com subject:promo")
		require.NoError(t, err)
		assert.Contains(t, out, "Preflight: 2 matching item(s); 1 message(s) can be staged; 1 item(s) will be skipped.\n")
		assert.Contains(t, out, "Staged 1 message(s) for deletion in batch ")
		assert.Contains(t, out, "1 of 2 item(s) were skipped:")

		mgr, err := deletion.NewManager(filepath.Join(serverCfg.Data.DataDir, "deletions"))
		require.NoError(t, err)
		manifests, err := mgr.ListPending()
		require.NoError(t, err)
		require.Len(t, manifests, 1)
		assert.Equal(t, []string{"gm-alice-1"}, manifests[0].GmailIDs)
	})

	t.Run("source_scoped_stage_creates_manifest_with_active_gmail_ids", func(t *testing.T) {
		out, err := runCLI("from:news@shop.example.com", "--source-id", strconv.FormatInt(aliceSrc.ID, 10))
		require.NoError(t, err)
		assert.Contains(t, out, "Staged 2 message(s) for deletion in batch ")
		assert.NotContains(t, out, "were skipped")

		mgr, err := deletion.NewManager(filepath.Join(serverCfg.Data.DataDir, "deletions"))
		require.NoError(t, err)
		manifests, err := mgr.ListPending()
		require.NoError(t, err)
		require.Len(t, manifests, 2)
		var foundTwo bool
		for _, m := range manifests {
			if len(m.GmailIDs) == 2 {
				assert.ElementsMatch(t, []string{"gm-alice-1", "gm-alice-2"}, m.GmailIDs)
				foundTwo = true
			}
		}
		assert.True(t, foundTwo, "expected staged manifest with both active Gmail IDs")
	})
}
