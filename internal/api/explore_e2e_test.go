package api

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/calsync"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

func TestPeopleFullTextWithSourceAndAccountIdentity(t *testing.T) {
	t.Parallel()
	fixture := newExploreIdentityAPIFixtureWithStore(t, testutil.NewTestStore(t))
	for _, tc := range []struct{ direction, participant string }{{"sender", "2"}, {"recipient", "1"}} {
		predicate := fmt.Sprintf(`{"query":"alpha","search_mode":"full_text","filters":[{"dimension":"source","values":["1"]},{"dimension":"identity","values":["1","bob@members.example",%q]}]}`, tc.direction)
		for _, path := range []string{"/api/v1/participants/search", "/api/v1/participants/" + tc.participant + "/summary"} {
			body := predicate
			if strings.HasSuffix(path, "/search") {
				body = fmt.Sprintf(`{"predicate":%s}`, predicate)
			}
			response := postExploreJSON(t, fixture.server, path, body)
			assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
		}
	}
}

func TestExploreHTTPUsesCommittedDuckDBReadModel(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := newExploreDuckDBFixture(t)
	srv := newTestServerWithEngine(t, engine)

	response := postExploreJSON(t, srv, "/api/v1/explore", `{
		"filters":[{"dimension":"source","values":["1"]}],
		"presentation":"table",
		"sort":[{"field":"occurred_at","direction":"desc"}],
		"limit":1
	}`)

	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var body map[string]any
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	assertions.InDelta(2, body["total_count"], 0)
	assertions.NotEmpty(body["cache_revision"])
	assertions.NotEmpty(body["next_cursor"])
	rows, ok := body["rows"].([]any)
	requirements.True(ok)
	requirements.Len(rows, 1)
	row, ok := rows[0].(map[string]any)
	requirements.True(ok)
	assertions.Equal("Newest", row["title"])
}

func TestExploreResourceLimitExplainsRecovery(t *testing.T) {
	t.Parallel()
	_, analyticsDir := newExploreDuckDBFixtureWithDir(t)
	engine, err := analytics.Open(t.Context(), analyticsDir, "", nil, query.DuckDBOptions{
		MemoryLimit: "1MB",
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	srv := newTestServerWithEngine(t, engine)

	for _, path := range []string{"/api/v1/explore", "/api/v1/files/search"} {
		t.Run(path, func(t *testing.T) {
			assertions := assert.New(t)
			response := postExploreJSON(t, srv, path, `{ "limit": 100 }`)
			assertions.Equal(http.StatusServiceUnavailable, response.Code)
			var body apiwire.ErrorResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			assertions.Equal("query_resource_exhausted", body.Error, response.Body.String())
			assertions.Contains(body.Message, "analytics.query_memory_limit")
			assertions.Contains(body.Message, "analytics.query_temp_limit")
			assertions.Contains(body.Message, "restart")
		})
	}
}

func TestExploreGroupsAndFilesUseCompleteDuckDBFacts(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := newExploreDuckDBFixture(t)
	srv := newTestServerWithEngine(t, engine)

	groups := postExploreJSON(t, srv, "/api/v1/explore/groups", `{
		"grouping":["source"],"sort":[{"field":"count","direction":"desc"}],"limit":10
	}`)
	requirements.Equal(http.StatusOK, groups.Code, groups.Body.String())
	var groupBody struct {
		Rows []struct {
			Key   string `json:"key"`
			Count int64  `json:"count"`
		} `json:"rows"`
		TotalCount int64 `json:"total_count"`
	}
	requirements.NoError(json.Unmarshal(groups.Body.Bytes(), &groupBody))
	requirements.Len(groupBody.Rows, 2)
	assertions.Equal("1", groupBody.Rows[0].Key)
	assertions.Equal(int64(2), groupBody.Rows[0].Count)
	assertions.Equal(int64(2), groupBody.TotalCount)

	files := postExploreJSON(t, srv, "/api/v1/explore/files", `{"predicate":{"presentation":"table"},"limit":10}`)
	requirements.Equal(http.StatusOK, files.Code, files.Body.String())
	var fileBody struct {
		Files []query.ExploreFileFact `json:"files"`
	}
	requirements.NoError(json.Unmarshal(files.Body.Bytes(), &fileBody))
	requirements.Len(fileBody.Files, 2)
	assertions.Equal("newest.pdf", fileBody.Files[0].Filename)
	assertions.Equal("older.txt", fileBody.Files[1].Filename)
}

func TestExploreParticipantGroupsResolveDurableLabelsEndToEnd(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	srv := newTestServerWithEngine(t, newExploreDuckDBFixture(t))

	response := postExploreJSON(t, srv, "/api/v1/explore/groups", `{
		"grouping":["participant"],"sort":[{"field":"key","direction":"asc"}],"limit":10
	}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var body struct {
		Rows []query.ExploreGroupRow `json:"rows"`
	}
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	requirements.Len(body.Rows, 2)
	assertions.Equal("1", body.Rows[0].Key)
	assertions.Equal("Alice", body.Rows[0].Label)
	assertions.Equal(int64(3), body.Rows[0].Count)
	assertions.Equal("2", body.Rows[1].Key)
	assertions.Equal("Bob", body.Rows[1].Label)
	assertions.Equal(int64(1), body.Rows[1].Count)
}

// TestExploreGroupsGroupKeyHydratesLowRankedGroupEndToEnd pins the wire
// mapping of the group_key request field: at limit 1 the default count-desc
// ranking returns Alice, so the keyed request resolving Bob proves the exact
// lookup reaches the engine instead of the ranked listing.
func TestExploreGroupsGroupKeyHydratesLowRankedGroupEndToEnd(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	srv := newTestServerWithEngine(t, newExploreDuckDBFixture(t))

	response := postExploreJSON(t, srv, "/api/v1/explore/groups", `{
		"grouping":["participant"],"group_key":"2","limit":1
	}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var body struct {
		Rows       []query.ExploreGroupRow `json:"rows"`
		TotalCount int64                   `json:"total_count"`
		NextCursor string                  `json:"next_cursor"`
	}
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	requirements.Len(body.Rows, 1, "Alice outranks Bob; group_key must still resolve Bob at limit 1")
	assertions.Equal("2", body.Rows[0].Key)
	assertions.Equal("Bob", body.Rows[0].Label)
	assertions.Equal(int64(1), body.Rows[0].Count)
	assertions.Equal(int64(1), body.TotalCount)
	assertions.Empty(body.NextCursor)

	missing := postExploreJSON(t, srv, "/api/v1/explore/groups", `{
		"grouping":["participant"],"group_key":"999","limit":1
	}`)
	requirements.Equal(http.StatusOK, missing.Code, missing.Body.String())
	requirements.NoError(json.Unmarshal(missing.Body.Bytes(), &body))
	assertions.Empty(body.Rows)
	assertions.Equal(int64(0), body.TotalCount)
}

func TestExplorePreflightBlocksDeletionAcrossAccounts(t *testing.T) {
	t.Parallel()
	engine, _ := newExploreDuckDBFixtureWithClusters(t, exploreFixtureDefaultMessages, exploreFixtureDefaultRecipients, "", 3, identityCacheFixtureOptions{
		sources: `(1::BIGINT, 'a@example.test', 'gmail'), (2::BIGINT, 'b@example.test', 'msmail')`,
	})
	srv := newTestServerWithEngine(t, engine)
	response := postExploreJSON(t, srv, "/api/v1/explore/preflight", fmt.Sprintf(`{
		"selection":{"mode":"all_matching","predicate":{},"cache_revision":%q}
	}`, cacheRevision(t, srv)))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var review ExplorePreflightResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &review))
	assert.Contains(t, review.UnavailableActions, ExploreUnavailableAction{
		Action: "stage_deletion", Reason: "multi_account_selection:a@example.test (gmail), b@example.test (msmail)",
	})
}

func TestExplorePreflightPinsRevisionAndExcludesCompletePredicate(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := &rawExploreEngine{Engine: newExploreDuckDBFixture(t)}
	srv := newTestServerWithEngine(t, engine)
	explore := postExploreJSON(t, srv, "/api/v1/explore", `{"filters":[{"dimension":"source","values":["1"]}],"limit":10}`)
	requirements.Equal(http.StatusOK, explore.Code, explore.Body.String())
	var explored struct {
		CacheRevision string `json:"cache_revision"`
	}
	requirements.NoError(json.Unmarshal(explore.Body.Bytes(), &explored))

	preflight := postExploreJSON(t, srv, "/api/v1/explore/preflight", fmt.Sprintf(`{
		"selection":{"mode":"all_matching","predicate":{"filters":[{"dimension":"source","values":["1"]}],"presentation":"table"},
		"exclusions":["source:1:message:m1"],"cache_revision":%q}
	}`, explored.CacheRevision))
	requirements.Equal(http.StatusOK, preflight.Code, preflight.Body.String())
	var body struct {
		Count              int64                      `json:"count"`
		EstimatedBytes     int64                      `json:"estimated_bytes"`
		OperationToken     string                     `json:"operation_token"`
		ActionTargets      []ExploreActionTarget      `json:"action_targets"`
		UnavailableActions []ExploreUnavailableAction `json:"unavailable_actions"`
	}
	requirements.NoError(json.Unmarshal(preflight.Body.Bytes(), &body))
	assertions.Equal(int64(1), body.Count)
	assertions.Equal(int64(220), body.EstimatedBytes)
	assertions.NotEmpty(body.OperationToken)
	assertions.Equal([]ExploreActionTarget{{Action: "export", MessageID: 2, Filename: "message-2.eml"}}, body.ActionTargets)
	assertions.Equal([]int64{2}, engine.rawRequests)
	assertions.Contains(body.UnavailableActions, ExploreUnavailableAction{
		Action: "open_in_source", Reason: "trusted_source_link_unavailable",
	})

	multi := postExploreJSON(t, srv, "/api/v1/explore/preflight", fmt.Sprintf(`{
		"selection":{"mode":"all_matching","predicate":{"filters":[{"dimension":"source","values":["1"]}]},"cache_revision":%q}
	}`, explored.CacheRevision))
	requirements.Equal(http.StatusOK, multi.Code, multi.Body.String())
	var multiBody ExplorePreflightResponse
	requirements.NoError(json.Unmarshal(multi.Body.Bytes(), &multiBody))
	assertions.Empty(multiBody.ActionTargets)
	assertions.Equal([]int64{2}, engine.rawRequests, "multi-row preflight must not request raw message data")
	assertions.Contains(multiBody.UnavailableActions, ExploreUnavailableAction{
		Action: "export", Reason: "browser_export_requires_single_message",
	})

	conflict := postExploreJSON(t, srv, "/api/v1/explore/preflight", `{
		"selection":{"mode":"all_matching","predicate":{"presentation":"table"},"cache_revision":"cache-old"}
	}`)
	assertions.Equal(http.StatusConflict, conflict.Code, conflict.Body.String())
	assertions.Contains(conflict.Body.String(), "archive_revision_changed")

	unavailable := postExploreJSON(t, srv, "/api/v1/explore/preflight", fmt.Sprintf(`{
		"selection":{"mode":"all_matching","predicate":{"filters":[{"dimension":"source","values":["2"]}]},"cache_revision":%q}
	}`, explored.CacheRevision))
	requirements.Equal(http.StatusOK, unavailable.Code, unavailable.Body.String())
	var unavailableBody ExplorePreflightResponse
	requirements.NoError(json.Unmarshal(unavailable.Body.Bytes(), &unavailableBody))
	assertions.Contains(unavailableBody.UnavailableActions, ExploreUnavailableAction{
		Action: "stage_deletion", Reason: "selection_contains_items_that_cannot_be_deleted_from_source",
	})
	assertions.Contains(unavailableBody.UnavailableActions, ExploreUnavailableAction{
		Action: "export_files", Reason: "selection_contains_no_files",
	})
	assertions.Contains(unavailableBody.UnavailableActions, ExploreUnavailableAction{
		Action: "export", Reason: "selection_has_no_exportable_raw_message",
	})
	assertions.Contains(unavailableBody.UnavailableActions, ExploreUnavailableAction{
		Action: "open_in_source", Reason: "trusted_source_link_unavailable",
	})
}

func TestExplorePreflightWaitsForFinalCacheAfterProvisionalInstall(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	engine := newExploreDuckDBFixture(t)
	srv := newTestServerWithEngine(t, engine)
	revision := cacheRevision(t, srv)
	preflight := func() *httptest.ResponseRecorder {
		return postExploreJSON(t, srv, "/api/v1/explore/preflight", fmt.Sprintf(`{
			"selection":{"mode":"all_matching","predicate":{"filters":[{"dimension":"source","values":["2"]}]},"cache_revision":%q}
		}`, revision))
	}

	// A cache installed before its freshness check finishes may list changes
	// made while the daemon was stopped, so a selection waits for the final one.
	srv.SetProvisionalAnalyticsEngine(engine, AnalyticsModeDuckDB)
	provisional := preflight()
	assertions.Equal(http.StatusServiceUnavailable, provisional.Code, provisional.Body.String())
	srv.SetAnalyticsEngine(engine, AnalyticsModeDuckDB)
	published := preflight()
	assertions.Equal(http.StatusOK, published.Code, published.Body.String())
}

func TestExploreFullTextAndVisibleMatchCountsUseExactCandidates(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := newExploreDuckDBFixture(t)
	store := &mockStore{
		messages: []APIMessage{{ID: 1, Subject: "Older", Snippet: "alpha match"}, {ID: 2, Subject: "Newest", Snippet: "alpha beta"}},
		total:    2, stats: &StoreStats{},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store, Engine: engine, Logger: testLogger(),
	})

	explore := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"alpha","search_mode":"full_text","limit":10}`)
	requirements.Equal(http.StatusOK, explore.Code, explore.Body.String())
	var explored struct {
		CacheRevision    string                 `json:"cache_revision"`
		SearchProvenance query.SearchProvenance `json:"search_provenance"`
	}
	requirements.NoError(json.Unmarshal(explore.Body.Bytes(), &explored))
	assertions.NotEmpty(explored.SearchProvenance.LexicalIndexRevision)

	counts := postExploreJSON(t, srv, "/api/v1/explore/match-counts", `{
		"predicate":{"query":"alpha","search_mode":"full_text"},
		"row_keys":["source:1:message:m1","source:1:message:m2"]
	}`)
	requirements.Equal(http.StatusOK, counts.Code, counts.Body.String())
	var body ExploreMatchCountsResponse
	requirements.NoError(json.Unmarshal(counts.Body.Bytes(), &body))
	assertions.Equal([]ExploreRowMatchCount{
		{RowKey: "source:1:message:m1", Count: 1},
		{RowKey: "source:1:message:m2", Count: 1},
	}, body.Counts)
	assertions.Equal(explored.CacheRevision, body.CacheRevision)
	assertions.Equal(explored.SearchProvenance.LexicalIndexRevision, body.LexicalRevision)
	assertions.NotEmpty(body.CanonicalQueryHash)
}

func TestExploreFullTextPaginationRejectsChangedLexicalRevision(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := newExploreDuckDBFixture(t)
	store := &mockStore{
		messages: []APIMessage{{ID: 1}, {ID: 2}},
		total:    2, stats: &StoreStats{},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store, Engine: engine, Logger: testLogger(),
	})

	first := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"alpha","search_mode":"full_text","limit":1}`)
	requirements.Equal(http.StatusOK, first.Code, first.Body.String())
	var firstPage ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(first.Body.Bytes(), &firstPage))
	requirements.NotEmpty(firstPage.NextCursor)

	store.messages = []APIMessage{{ID: 2}}
	store.total = 1
	second := postExploreJSON(t, srv, "/api/v1/explore", fmt.Sprintf(
		`{"query":"alpha","search_mode":"full_text","limit":1,"cursor":%q}`, firstPage.NextCursor,
	))
	assertions.Equal(http.StatusConflict, second.Code, second.Body.String())
	assertions.Contains(second.Body.String(), "search_revision_changed")
}

func TestExploreSemanticIssuesBoundedSnapshotWithoutInventingTotal(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := newExploreDuckDBFixture(t)
	backend := &fakeVectorBackend{
		active:     &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		searchHits: []vector.Hit{{MessageID: 1, Score: .9, Rank: 1}, {MessageID: 2, Score: .8, Rank: 2}},
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	store := &mockStore{
		messages: []APIMessage{{ID: 1, Subject: "Older", Snippet: "older excerpt"}, {ID: 2, Subject: "Newest", Snippet: "newer excerpt"}},
		total:    2, stats: &StoreStats{},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store, Engine: engine,
		HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})

	response := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"alpha","search_mode":"semantic","limit":10}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var raw map[string]json.RawMessage
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &raw))
	assertions.NotContains(raw, "total_count")
	var body ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	assertions.NotEmpty(body.CandidateSnapshotID)
	requirements.NotNil(body.SearchProvenance.VectorGeneration)
	assertions.Equal(int64(7), *body.SearchProvenance.VectorGeneration)
	requirements.Len(body.Rows, 2)
	assertions.Equal(int64(1), *body.Rows[0].AnchorMessageID)
	assertions.Equal("older excerpt", body.Rows[0].Match.StrongestExcerpt)
	requirements.NotNil(body.Rows[0].Match.SemanticScore)
	assertions.InDelta(.9, *body.Rows[0].Match.SemanticScore, 0.0001)
	assertions.Equal(exploreMaxLimit, backend.searchLimit)
}

type exploreClusterStore struct {
	*fileCatalogStore

	members []int64
}

func (s *exploreClusterStore) ClusterMembers(id int64) ([]int64, error) {
	if len(s.members) == 0 {
		return []int64{id}, nil
	}
	return append([]int64(nil), s.members...), nil
}

func (s *exploreClusterStore) ClusterEdges(int64) ([]store.LinkEdge, error) {
	return nil, nil
}

func TestPersonFilesSemanticSearchIntersectsDirectionScopeEndToEnd(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	engine := newExploreDuckDBFixture(t)
	backend := &fakeVectorBackend{
		active:     &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		searchHits: []vector.Hit{{MessageID: 2, Score: .9, Rank: 1}, {MessageID: 3, Score: .8, Rank: 2}},
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	messageStore := &mockStore{
		messages: []APIMessage{{ID: 2, Subject: "Newest"}, {ID: 3, Subject: "Other source"}},
		total:    2, stats: &StoreStats{},
	}
	catalog := &fileCatalogStore{mockStore: messageStore, files: map[int64]store.FileMetadata{
		12: {ID: 12, MessageID: 2, ConversationID: 102, Filename: "newest.pdf", MimeType: "application/pdf"},
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  &exploreClusterStore{fileCatalogStore: catalog, members: []int64{1}}, Engine: engine,
		HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})

	response := postExploreJSON(t, srv, "/api/v1/participants/1/files/search", `{
		"predicate":{"query":"alpha","search_mode":"semantic"},
		"directions":["from_person"],
		"sort":{"field":"occurred_at","direction":"desc"},
		"limit":10
	}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var body PersonFileSearchHTTPResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	requirements.Len(body.Files, 1)
	assertions.Equal("newest.pdf", body.Files[0].Filename)
	assertions.Equal([]int64{1}, body.Files[0].PersonProvenance.ParticipantIDs)
	assertions.Equal([]query.PersonFileRole{query.PersonFileRoleFrom}, body.Files[0].PersonProvenance.Roles)
	assertions.Equal([]query.PersonFileDirection{query.PersonFileFromPerson}, body.Files[0].PersonProvenance.Directions)
	assertions.NotEmpty(body.CandidateSnapshotID)
}

func TestExploreSemanticPaginationFollowsSnapshotRankNotArchiveDate(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := newExploreDuckDBFixture(t)
	backend := &fakeVectorBackend{
		active:     &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		searchHits: []vector.Hit{{MessageID: 1, Score: .9, Rank: 1}, {MessageID: 2, Score: .8, Rank: 2}},
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	store := &mockStore{messages: []APIMessage{{ID: 1}, {ID: 2}}, total: 2, stats: &StoreStats{}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store, Engine: engine,
		HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})
	first := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"alpha","search_mode":"semantic","limit":1}`)
	requirements.Equal(http.StatusOK, first.Code, first.Body.String())
	var firstPage ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(first.Body.Bytes(), &firstPage))
	requirements.Len(firstPage.Rows, 1)
	assertions.Equal(int64(1), *firstPage.Rows[0].AnchorMessageID)
	requirements.NotEmpty(firstPage.NextCursor)

	second := postExploreJSON(t, srv, "/api/v1/explore", fmt.Sprintf(`{"query":"alpha","search_mode":"semantic","limit":1,"cursor":%q}`, firstPage.NextCursor))
	requirements.Equal(http.StatusOK, second.Code, second.Body.String())
	var secondPage ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(second.Body.Bytes(), &secondPage))
	requirements.Len(secondPage.Rows, 1)
	assertions.Equal(int64(2), *secondPage.Rows[0].AnchorMessageID)
}

// TestExploreSnapshotReuseRevalidatesActiveGeneration guards the cached
// snapshot path against generation swaps: a one-off scoped rebuild (or any
// full rebuild) can activate a new generation without changing the daemon's
// configured scope, so the status stays ready and only the snapshot pins
// the retired generation. Reuse must re-run the issuing path's
// active-generation check instead of serving retired candidates.
func TestExploreSnapshotReuseRevalidatesActiveGeneration(t *testing.T) {
	t.Parallel()
	vecCfg := vector.Config{
		Enabled:    true,
		Embeddings: vector.EmbeddingsConfig{Model: "test", Dimension: 2},
	}
	fingerprint := vecCfg.GenerationFingerprint()
	newSnapshotServer := func(t *testing.T) (*Server, *fakeVectorBackend, string) {
		t.Helper()
		engine := newExploreDuckDBFixture(t)
		backend := &fakeVectorBackend{
			active:     &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: fingerprint, State: vector.GenerationActive},
			searchHits: []vector.Hit{{MessageID: 1, Score: .9, Rank: 1}, {MessageID: 2, Score: .8, Rank: 2}},
		}
		hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: fingerprint})
		store := &mockStore{messages: []APIMessage{{ID: 1}, {ID: 2}}, total: 2, stats: &StoreStats{}}
		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store, Engine: engine,
			HybridEngine: hybridEngine, Backend: backend, VectorCfg: vecCfg, Logger: testLogger(),
		})
		first := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"alpha","search_mode":"semantic","limit":1}`)
		require.Equal(t, http.StatusOK, first.Code, first.Body.String())
		var firstPage ExploreHTTPResponse
		require.NoError(t, json.Unmarshal(first.Body.Bytes(), &firstPage))
		require.NotEmpty(t, firstPage.NextCursor)
		return srv, backend, firstPage.NextCursor
	}

	t.Run("same-fingerprint generation swap expires the snapshot", func(t *testing.T) {
		srv, backend, cursor := newSnapshotServer(t)
		backend.active = &vector.Generation{ID: 8, Model: "test", Dimension: 2, Fingerprint: fingerprint, State: vector.GenerationActive}

		second := postExploreJSON(t, srv, "/api/v1/explore", fmt.Sprintf(
			`{"query":"alpha","search_mode":"semantic","limit":1,"cursor":%q}`, cursor))
		assert.Equal(t, http.StatusConflict, second.Code, second.Body.String())
		assert.Contains(t, second.Body.String(), "candidate_snapshot_expired")
	})

	t.Run("fingerprint change returns index_stale", func(t *testing.T) {
		srv, backend, cursor := newSnapshotServer(t)
		backend.active = &vector.Generation{ID: 8, Model: "test", Dimension: 2, Fingerprint: fingerprint + ":ssrc-3", State: vector.GenerationActive}

		second := postExploreJSON(t, srv, "/api/v1/explore", fmt.Sprintf(
			`{"query":"alpha","search_mode":"semantic","limit":1,"cursor":%q}`, cursor))
		assert.Equal(t, http.StatusServiceUnavailable, second.Code, second.Body.String())
		assert.Contains(t, second.Body.String(), "index_stale")
	})

	t.Run("unchanged generation keeps serving the snapshot", func(t *testing.T) {
		srv, _, cursor := newSnapshotServer(t)
		second := postExploreJSON(t, srv, "/api/v1/explore", fmt.Sprintf(
			`{"query":"alpha","search_mode":"semantic","limit":1,"cursor":%q}`, cursor))
		assert.Equal(t, http.StatusOK, second.Code, second.Body.String())
	})
}

func TestExploreSemanticPreflightRequiresAndReusesCandidateSnapshot(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := newExploreDuckDBFixture(t)
	backend := &fakeVectorBackend{
		active:     &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		searchHits: []vector.Hit{{MessageID: 1, Score: .9, Rank: 1}, {MessageID: 2, Score: .8, Rank: 2}},
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	store := &mockStore{messages: []APIMessage{{ID: 1}, {ID: 2}}, total: 2, stats: &StoreStats{}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store, Engine: engine,
		HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})
	explore := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"alpha","search_mode":"semantic","limit":10}`)
	requirements.Equal(http.StatusOK, explore.Code, explore.Body.String())
	var explored ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(explore.Body.Bytes(), &explored))

	preflight := postExploreJSON(t, srv, "/api/v1/explore/preflight", fmt.Sprintf(`{
		"selection":{"mode":"all_matching","predicate":{"query":"alpha","search_mode":"semantic","grouping":["source"]},
		"cache_revision":%q,"search_provenance":{"vector_generation":7},"candidate_snapshot_id":%q}
	}`, explored.CacheRevision, explored.CandidateSnapshotID))
	requirements.Equal(http.StatusOK, preflight.Code, preflight.Body.String())
	var body ExplorePreflightResponse
	requirements.NoError(json.Unmarshal(preflight.Body.Bytes(), &body))
	assertions.Equal(int64(2), body.Count)
	assertions.Equal(int64(330), body.EstimatedBytes)
	assertions.Equal(int64(7), *body.SearchProvenance.VectorGeneration)
}

func TestExploreIdentityFilterDirectionsAndHydrationAcrossSearchModes(t *testing.T) {
	t.Parallel()
	fixture := newExploreIdentityAPIFixture(t)
	tests := []struct {
		name string
		body string
	}{
		{
			name: "base",
			body: exploreIdentityRequest("any", "", "", 10),
		},
		{
			name: "full text",
			body: exploreIdentityRequest("any", "alpha", exploreSearchModeFullText, 10),
		},
		{
			name: "semantic",
			body: exploreIdentityRequest("any", "alpha", exploreSearchModeSemantic, 10),
		},
		{
			name: "hybrid",
			body: exploreIdentityRequest("any", "alpha", exploreSearchModeHybrid, 10),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			callsBefore := fixture.store.matchCalls
			response := postExploreJSON(t, fixture.server, "/api/v1/explore", tt.body)
			require.Equal(http.StatusOK, response.Code, response.Body.String())
			var body ExploreHTTPResponse
			require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
			require.Len(body.Rows, 2)
			assert.Equal(callsBefore+1, fixture.store.matchCalls)
			assert.ElementsMatch([]int64{1, 2}, fixture.store.matchIDs[len(fixture.store.matchIDs)-1])

			rowsByMessage := make(map[int64]query.EntryRow, len(body.Rows))
			for _, row := range body.Rows {
				require.NotNil(row.AnchorMessageID)
				rowsByMessage[*row.AnchorMessageID] = row
				assert.NotNil(row.MatchedSenderIdentities)
				assert.NotNil(row.MatchedRecipientIdentities)
			}
			assert.Equal([]string{"Bob@Members.Example"}, rowsByMessage[1].MatchedSenderIdentities)
			assert.Empty(rowsByMessage[1].MatchedRecipientIdentities)
			assert.Empty(rowsByMessage[2].MatchedSenderIdentities)
			assert.Equal([]string{"Bob@Members.Example"}, rowsByMessage[2].MatchedRecipientIdentities)
			assert.Equal("Older", rowsByMessage[1].Title)
			assert.Equal([]string{"Bob"}, rowsByMessage[1].ParticipantLabels)
			assert.Equal("Newest", rowsByMessage[2].Title)
			assert.Equal([]string{"Alice", "Bob"}, rowsByMessage[2].ParticipantLabels)
			assert.NotContains(rowsByMessage, int64(3), "the shared participant address must not leak across sources")
		})
	}

	directions := []struct {
		direction string
		wantIDs   []int64
	}{
		{direction: "sender", wantIDs: []int64{1}},
		{direction: "recipient", wantIDs: []int64{2}},
	}
	for _, tt := range directions {
		t.Run(tt.direction, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			response := postExploreJSON(t, fixture.server, "/api/v1/explore", exploreIdentityRequest(tt.direction, "", "", 10))
			require.Equal(http.StatusOK, response.Code, response.Body.String())
			var body ExploreHTTPResponse
			require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
			gotIDs := make([]int64, 0, len(body.Rows))
			for _, row := range body.Rows {
				require.NotNil(row.AnchorMessageID)
				gotIDs = append(gotIDs, *row.AnchorMessageID)
			}
			assert.ElementsMatch(tt.wantIDs, gotIDs)
		})
	}
}

func TestExploreIdentityFilterCursorCanonicalizesEmptyDirectionAsAny(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixture := newExploreIdentityAPIFixture(t)
	emptyDirection := postExploreJSON(t, fixture.server, "/api/v1/explore", exploreIdentityRequest("", "", "", 1))
	require.Equal(http.StatusOK, emptyDirection.Code, emptyDirection.Body.String())
	var emptyPage ExploreHTTPResponse
	require.NoError(json.Unmarshal(emptyDirection.Body.Bytes(), &emptyPage))
	require.NotEmpty(emptyPage.NextCursor)

	explicitAny := postExploreJSON(t, fixture.server, "/api/v1/explore", exploreIdentityRequest("any", "", "", 1))
	require.Equal(http.StatusOK, explicitAny.Code, explicitAny.Body.String())
	var anyPage ExploreHTTPResponse
	require.NoError(json.Unmarshal(explicitAny.Body.Bytes(), &anyPage))
	assert.Equal(emptyPage.NextCursor, anyPage.NextCursor)

	secondRequest := fmt.Sprintf(`{
		"filters":[
			{"dimension":"source","values":["1"]},
			{"dimension":"identity","values":["1","BOB@MEMBERS.EXAMPLE","any"]}
		],
		"limit":1,
		"cursor":%q
	}`, emptyPage.NextCursor)
	second := postExploreJSON(t, fixture.server, "/api/v1/explore", secondRequest)
	require.Equal(http.StatusOK, second.Code, second.Body.String())
	var secondPage ExploreHTTPResponse
	require.NoError(json.Unmarshal(second.Body.Bytes(), &secondPage))
	require.Len(secondPage.Rows, 1)
	assert.NotNil(secondPage.Rows[0].MatchedSenderIdentities)
	assert.NotNil(secondPage.Rows[0].MatchedRecipientIdentities)
}

func TestExploreFilesIdentityCursorCanonicalizesEmptyDirectionAsAny(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	fixture := newExploreIdentityAPIFixture(t)

	requestBody := func(direction string) string {
		return fmt.Sprintf(`{
			"predicate":{"filters":[
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["1","BOB@MEMBERS.EXAMPLE",%q]}
			]},
			"limit":1
		}`, direction)
	}
	emptyDirection := postExploreJSON(t, fixture.server, "/api/v1/explore/files", requestBody(""))
	requirements.Equal(http.StatusOK, emptyDirection.Code, emptyDirection.Body.String())
	var emptyPage ExploreFilesHTTPResponse
	requirements.NoError(json.Unmarshal(emptyDirection.Body.Bytes(), &emptyPage))
	requirements.NotEmpty(emptyPage.NextCursor)

	explicitAny := postExploreJSON(t, fixture.server, "/api/v1/explore/files", requestBody("any"))
	requirements.Equal(http.StatusOK, explicitAny.Code, explicitAny.Body.String())
	var anyPage ExploreFilesHTTPResponse
	requirements.NoError(json.Unmarshal(explicitAny.Body.Bytes(), &anyPage))
	assertions.Equal(emptyPage.NextCursor, anyPage.NextCursor)

	secondRequest := fmt.Sprintf(`{
		"predicate":{"filters":[
			{"dimension":"source","values":["1"]},
			{"dimension":"identity","values":["1","BOB@MEMBERS.EXAMPLE","any"]}
		]},
		"limit":1,
		"cursor":%q
	}`, emptyPage.NextCursor)
	second := postExploreJSON(t, fixture.server, "/api/v1/explore/files", secondRequest)
	requirements.Equal(http.StatusOK, second.Code, second.Body.String())
	var secondPage ExploreFilesHTTPResponse
	requirements.NoError(json.Unmarshal(second.Body.Bytes(), &secondPage))
	requirements.Len(secondPage.Files, 1)
	assertions.Equal("older.txt", secondPage.Files[0].Filename)
}

func TestExploreIdentityFilterResolvesForGroupsFilesPreflightAndMatchCounts(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixture := newExploreIdentityAPIFixture(t)
	identityFilters := `[
		{"dimension":"source","values":["1"]},
		{"dimension":"identity","values":["1","BOB@MEMBERS.EXAMPLE","any"]}
	]`

	groups := postExploreJSON(t, fixture.server, "/api/v1/explore/groups", fmt.Sprintf(`{
		"grouping":["source"],"filters":%s
	}`, identityFilters))
	require.Equal(http.StatusOK, groups.Code, groups.Body.String())
	var groupsBody ExploreGroupsHTTPResponse
	require.NoError(json.Unmarshal(groups.Body.Bytes(), &groupsBody))
	require.Len(groupsBody.Rows, 1)
	assert.Equal("1", groupsBody.Rows[0].Key)
	assert.Equal(int64(2), groupsBody.Rows[0].Count)

	files := postExploreJSON(t, fixture.server, "/api/v1/explore/files", fmt.Sprintf(`{
		"predicate":{"filters":%s},"limit":10
	}`, identityFilters))
	require.Equal(http.StatusOK, files.Code, files.Body.String())
	var filesBody ExploreFilesHTTPResponse
	require.NoError(json.Unmarshal(files.Body.Bytes(), &filesBody))
	assert.Equal(int64(2), filesBody.TotalCount)
	assert.Len(filesBody.Files, 2)

	preflight := postExploreJSON(t, fixture.server, "/api/v1/explore/preflight", fmt.Sprintf(`{
		"selection":{
			"mode":"all_matching",
			"predicate":{"filters":%s},
			"cache_revision":%q
		}
	}`, identityFilters, cacheRevision(t, fixture.server)))
	require.Equal(http.StatusOK, preflight.Code, preflight.Body.String())
	var preflightBody ExplorePreflightResponse
	require.NoError(json.Unmarshal(preflight.Body.Bytes(), &preflightBody))
	assert.Equal(int64(2), preflightBody.Count)

	matchCounts := postExploreJSON(t, fixture.server, "/api/v1/explore/match-counts", fmt.Sprintf(`{
		"predicate":{"query":"alpha","search_mode":"full_text","filters":%s},
		"row_keys":["source:1:message:m1","source:1:message:m2"]
	}`, identityFilters))
	require.Equal(http.StatusOK, matchCounts.Code, matchCounts.Body.String())
	var matchCountsBody ExploreMatchCountsResponse
	require.NoError(json.Unmarshal(matchCounts.Body.Bytes(), &matchCountsBody))
	assert.Equal([]ExploreRowMatchCount{
		{RowKey: "source:1:message:m1", Count: 1},
		{RowKey: "source:1:message:m2", Count: 1},
	}, matchCountsBody.Counts)
}

func TestExploreGroupsIdentityFilterPreservesTupleOrderAndNormalizesEmptyDirection(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	fixture := newExploreIdentityAPIFixture(t)
	response := postExploreJSON(t, fixture.server, "/api/v1/explore/groups", `{
		"grouping":["source"],
		"filters":[
			{"dimension":"source","values":["1"]},
			{"dimension":"identity","values":["1","bob@members.example",""]}
		]
	}`)

	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var body ExploreGroupsHTTPResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	require.Len(body.Rows, 1)
	assert.Equal("1", body.Rows[0].Key)
	assert.Equal(int64(2), body.Rows[0].Count)
}

func TestExploreHydrationUsesEmptyArraysForRowsWithoutAnchors(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	base := newExploreDuckDBFixture(t)
	engine := &anchorlessExploreEngine{Engine: base}
	srv := newTestServerWithEngine(t, engine)

	response := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":1}`)

	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var body ExploreHTTPResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	require.Len(body.Rows, 1)
	assert.Nil(body.Rows[0].AnchorMessageID)
	assert.NotNil(body.Rows[0].MatchedSenderIdentities)
	assert.Empty(body.Rows[0].MatchedSenderIdentities)
	assert.NotNil(body.Rows[0].MatchedRecipientIdentities)
	assert.Empty(body.Rows[0].MatchedRecipientIdentities)
}

type anchorlessExploreEngine struct {
	*analytics.Engine
}

func (e *anchorlessExploreEngine) Explore(ctx context.Context, request query.ExploreRequest) (*query.ExploreResponse, error) {
	result, err := e.Engine.Explore(ctx, request)
	if err == nil && len(result.Rows) > 0 {
		result.Rows[0].AnchorMessageID = nil
	}
	return result, err
}

type recordingMessageIdentityTestStore interface {
	MessageStore
	CtxMessageStore
	ctxMessageSearcher
	MessageIdentityStore
	CLIStore
	ContextCLIStore
	fileMetadataCatalog
	visualRevisionSource
	ClusterLookupStore
	directory.PersonProfileStore
	relationshipDirectoryStore
	sharedProfileStore
	ConversationPolicyRevision(ctx context.Context) (int64, error)
}

type recordingMessageIdentityStore struct {
	recordingMessageIdentityTestStore

	Store        *store.Store
	resolveCalls int
	matchCalls   int
	matchIDs     [][]int64
}

func newRecordingMessageIdentityStore(st *store.Store) *recordingMessageIdentityStore {
	return &recordingMessageIdentityStore{recordingMessageIdentityTestStore: st, Store: st}
}

func (s *recordingMessageIdentityStore) ResolveAccountIdentityContext(
	ctx context.Context,
	sourceID int64,
	identifier string,
) (store.ResolvedAccountIdentity, error) {
	s.resolveCalls++
	return s.Store.ResolveAccountIdentityContext(ctx, sourceID, identifier)
}

func (s *recordingMessageIdentityStore) MatchMessageIdentitiesContext(
	ctx context.Context,
	messageIDs []int64,
) (map[int64]store.MessageIdentityMatch, error) {
	s.matchCalls++
	s.matchIDs = append(s.matchIDs, append([]int64(nil), messageIDs...))
	return s.Store.MatchMessageIdentitiesContext(ctx, messageIDs)
}

type exploreIdentityAPIFixture struct {
	server *Server
	store  *recordingMessageIdentityStore
}

func newExploreIdentityAPIFixture(t *testing.T) exploreIdentityAPIFixture {
	t.Helper()
	return newExploreIdentityAPIFixtureWithStore(t, testutil.NewSQLiteTestStore(t))
}

func newExploreIdentityAPIFixtureWithStore(t *testing.T, st *store.Store) exploreIdentityAPIFixture {
	t.Helper()
	requirements := require.New(t)
	sourceA, err := st.GetOrCreateSource("gmail", "archive-a@example.com")
	requirements.NoError(err)
	sourceB, err := st.GetOrCreateSource("imap", "archive-b@example.com")
	requirements.NoError(err)
	requirements.Equal(int64(1), sourceA.ID)
	requirements.Equal(int64(2), sourceB.ID)
	conversationA, err := st.EnsureConversation(t.Context(), sourceA.ID, "thread-a", "Thread A")
	requirements.NoError(err)
	conversationB, err := st.EnsureConversation(t.Context(), sourceB.ID, "thread-b", "Thread B")
	requirements.NoError(err)
	aliceID, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	requirements.NoError(err)
	bobID, err := st.EnsureParticipant("BOB@MEMBERS.EXAMPLE", "Bob", "members.example")
	requirements.NoError(err)
	requirements.Equal(int64(1), aliceID)
	requirements.Equal(int64(2), bobID)

	messages := []struct {
		sourceID       int64
		conversationID int64
		sourceMessage  string
		senderID       int64
		sentAt         time.Time
	}{
		{sourceA.ID, conversationA, "m1", bobID, time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)},
		{sourceA.ID, conversationA, "m2", aliceID, time.Date(2026, 7, 18, 11, 0, 0, 0, time.UTC)},
		{sourceB.ID, conversationB, "m3", aliceID, time.Date(2026, 7, 18, 9, 0, 0, 0, time.UTC)},
	}
	for i, message := range messages {
		messageID, err := st.UpsertMessage(&store.Message{
			ConversationID: message.conversationID, SourceID: message.sourceID,
			SourceMessageID: message.sourceMessage, MessageType: "email",
			SentAt:   sql.NullTime{Time: message.sentAt, Valid: true},
			SenderID: sql.NullInt64{Int64: message.senderID, Valid: true},
			Subject:  sql.NullString{String: "alpha", Valid: true}, SizeEstimate: 100,
		})
		requirements.NoError(err)
		requirements.Equal(int64(i+1), messageID)
		requirements.NoError(st.UpsertMessageBody(messageID, sql.NullString{String: "alpha", Valid: true}, sql.NullString{}))
	}
	for i := range 10 {
		requirements.NoError(st.UpsertAttachment(
			t.Context(),
			3,
			fmt.Sprintf("fixture-padding-%d.bin", i),
			"application/octet-stream",
			"",
			fmt.Sprintf("fixture-padding-%d", i),
			1,
		))
	}
	requirements.NoError(st.UpsertAttachment(t.Context(), 1, "older.txt", "text/plain", "", "", 10))
	requirements.NoError(st.UpsertAttachment(t.Context(), 2, "newest.pdf", "application/pdf", "", "", 20))
	requirements.NoError(st.ReplaceMessageRecipients(1, "from", []int64{bobID}, []string{"Bob"}))
	requirements.NoError(st.ReplaceMessageRecipients(2, "from", []int64{aliceID}, []string{"Alice"}))
	requirements.NoError(st.ReplaceMessageRecipients(2, "to", []int64{bobID}, []string{"Bob"}))
	requirements.NoError(st.ReplaceMessageRecipients(3, "from", []int64{aliceID}, []string{"Alice"}))
	requirements.NoError(st.ReplaceMessageRecipients(3, "to", []int64{bobID}, []string{"Bob"}))
	requirements.NoError(st.AddAccountIdentity(sourceA.ID, "Bob@Members.Example", "manual"))
	requirements.NoError(st.AddAccountIdentity(sourceB.ID, "source-two@example.test", "manual"))
	_, err = st.BackfillFTS(nil)
	requirements.NoError(err)

	recipients := `(1::BIGINT, 2::BIGINT, 'from', 'Bob'),
		(2::BIGINT, 1::BIGINT, 'from', 'Alice'),
		(2::BIGINT, 2::BIGINT, 'to', 'Bob'),
		(3::BIGINT, 1::BIGINT, 'from', 'Alice'),
		(3::BIGINT, 2::BIGINT, 'to', 'Bob')`
	engine := newExploreDuckDBFixtureWithRecipients(t, recipients)
	backend := &fakeFusingBackend{
		fakeVectorBackend: &fakeVectorBackend{
			active: &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		},
		fusedHits: []vector.FusedHit{
			{MessageID: 1, RRFScore: .9, VectorScore: .9},
			{MessageID: 2, RRFScore: .8, VectorScore: .8},
			{MessageID: 3, RRFScore: .7, VectorScore: .7},
		},
	}
	backend.searchHits = []vector.Hit{
		{MessageID: 1, Score: .9, Rank: 1},
		{MessageID: 2, Score: .8, Rank: 2},
		{MessageID: 3, Score: .7, Rank: 3},
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	recordingStore := newRecordingMessageIdentityStore(st)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  recordingStore, Engine: engine, HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})
	return exploreIdentityAPIFixture{server: srv, store: recordingStore}
}

func exploreIdentityRequest(direction, queryText, searchMode string, limit int) string {
	search := ""
	if queryText != "" || searchMode != "" {
		search = fmt.Sprintf(`,"query":%q,"search_mode":%q`, queryText, searchMode)
	}
	return fmt.Sprintf(`{
		"filters":[
			{"dimension":"source","values":["1"]},
			{"dimension":"identity","values":["1","BOB@MEMBERS.EXAMPLE",%q]}
		],
		"limit":%d%s
	}`, direction, limit, search)
}

func postExploreJSON(t *testing.T, srv *Server, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, req)
	return response
}

func newExploreDuckDBFixture(t *testing.T) *analytics.Engine {
	t.Helper()
	return newExploreDuckDBFixtureWithRecipients(t, exploreFixtureDefaultRecipients)
}

type rawExploreEngine struct {
	*analytics.Engine

	rawRequests []int64
}

func (e *rawExploreEngine) GetMessageRaw(_ context.Context, id int64) ([]byte, error) {
	e.rawRequests = append(e.rawRequests, id)
	if id == 1 || id == 2 {
		return []byte("From: archive-a@example.com\r\n\r\nraw"), nil
	}
	return nil, nil
}

// exploreFixtureDefaultMessages is the standard messages table for the
// explore DuckDB fixture: two live messages in source 1 and one in source 2.
const exploreFixtureDefaultMessages = `(1::BIGINT, 1::BIGINT, 'm1', 101::BIGINT, 'Older', 'alpha match', TIMESTAMP '2026-07-18 10:00:00', 100::BIGINT, true, 1::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', NULL::VARCHAR, false, 2026, 7),
	(2::BIGINT, 1::BIGINT, 'm2', 102::BIGINT, 'Newest', 'alpha beta', TIMESTAMP '2026-07-18 11:00:00', 200::BIGINT, true, 1::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', NULL::VARCHAR, false, 2026, 7),
	(3::BIGINT, 2::BIGINT, 'm3', 103::BIGINT, 'Other source', 'beta', TIMESTAMP '2026-07-18 09:00:00', 300::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', NULL::VARCHAR, false, 2026, 7)`

const exploreFixtureDefaultRecipients = `(1::BIGINT, 1::BIGINT, 'from', 'Alice'), (2::BIGINT, 1::BIGINT, 'from', 'Alice'), (3::BIGINT, 1::BIGINT, 'from', 'Alice'), (3::BIGINT, 2::BIGINT, 'to', 'Bob')`

func newExploreDuckDBFixtureWithDir(t *testing.T) (*analytics.Engine, string) {
	t.Helper()
	return newExploreDuckDBFixtureWithMessages(t, exploreFixtureDefaultMessages, 3)
}

// newExploreDuckDBFixtureWithMessages builds the explore Parquet fixture with
// a caller-supplied messages VALUES list (matching the standard column list
// below) so tests can vary message rows — e.g. mark one source-deleted —
// while sharing the surrounding sources/participants/attachments tables.
func newExploreDuckDBFixtureWithMessages(
	t *testing.T, messageValues string, lastMessageID int64,
) (*analytics.Engine, string) {
	t.Helper()
	return newExploreDuckDBFixtureWithMessagesAndRecipients(
		t, messageValues, exploreFixtureDefaultRecipients, lastMessageID,
	)
}

func newExploreDuckDBFixtureWithRecipients(t *testing.T, recipientValues string) *analytics.Engine {
	t.Helper()
	key, build := exploreFixture(t, exploreFixtureDefaultMessages, recipientValues, "", 3, identityCacheFixtureOptions{})
	return sharedAnalyticsEngine(t, key, build)
}

func newExploreDuckDBFixtureWithMessagesAndRecipients(
	tb testing.TB, messageValues, recipientValues string, lastMessageID int64,
) (*analytics.Engine, string) {
	tb.Helper()
	return newExploreDuckDBFixtureWithClusters(tb, messageValues, recipientValues, "", lastMessageID, identityCacheFixtureOptions{})
}

// newExploreDuckDBFixtureWithClusters also commits participant_clusters rows
// (participant_id, canonical_id); empty clusterValues commits no clusters.
func newExploreDuckDBFixtureWithClusters(
	tb testing.TB, messageValues, recipientValues, clusterValues string, lastMessageID int64,
	options identityCacheFixtureOptions,
) (*analytics.Engine, string) {
	tb.Helper()
	key, build := exploreFixture(tb, messageValues, recipientValues, clusterValues, lastMessageID, options)
	analyticsDir := cachedAnalyticsFixture(tb, key, build)
	engine, err := analytics.Open(tb.Context(), analyticsDir, "", nil, fixtureEngineOptions)
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, engine.Close()) })
	return engine, analyticsDir
}

// exploreFixture returns the fixture's key and the function that writes its files.
func exploreFixture(
	tb testing.TB, messageValues, recipientValues, clusterValues string, lastMessageID int64,
	options identityCacheFixtureOptions,
) (key string, build func(analyticsDir string)) {
	tb.Helper()
	clusters, noClusters := clusterValues, clusterValues == ""
	if options.sources == "" {
		options.sources = `(1::BIGINT, 'archive-a@example.com', 'gmail'), (2::BIGINT, 'archive-b@example.com', 'imap')`
	}
	if noClusters {
		clusters = `(0::BIGINT, 0::BIGINT)`
	}
	tables := []struct {
		dir, file, columns, values string
		empty                      bool
	}{
		{
			dir: "messages/year=2026", file: "messages.parquet",
			columns: "id, source_id, source_message_id, conversation_id, subject, snippet, sent_at, size_estimate, has_attachments, attachment_count, deleted_from_source_at, sender_id, owner_participant_id, message_type, list_id, is_from_me, year, month",
			values:  cmp.Or(messageValues, exploreFixtureDefaultMessages), empty: messageValues == "",
		},
		{dir: "sources", file: "sources.parquet", columns: "id, account_email, source_type", values: options.sources},
		{dir: "participants", file: "participants.parquet", columns: "id, email_address, domain, display_name, phone_number", values: `(1::BIGINT, 'alice@example.com', 'example.com', 'Alice', ''), (2::BIGINT, 'bob@members.example', 'members.example', 'Bob', '')`},
		{dir: "participant_identifiers", file: "participant_identifiers.parquet", columns: "participant_id, identifier_type, identifier_value, display_value, is_primary", values: `(1::BIGINT, 'email', 'alice@example.com', 'alice@example.com', true), (2::BIGINT, 'email', 'bob@members.example', 'bob@members.example', true)`},
		{dir: "message_recipients", file: "message_recipients.parquet", columns: "message_id, participant_id, recipient_type, display_name", values: recipientValues},
		{dir: "labels", file: "labels.parquet", columns: "id, name", values: `(0::BIGINT, '')`, empty: true},
		{dir: "message_labels", file: "message_labels.parquet", columns: "message_id, label_id", values: `(0::BIGINT, 0::BIGINT)`, empty: true},
		{dir: "attachments", file: "attachments.parquet", columns: "attachment_id, message_id, size, filename", values: `(11::BIGINT, 1::BIGINT, 10::BIGINT, 'older.txt'), (12::BIGINT, 2::BIGINT, 20::BIGINT, 'newest.pdf')`},
		{dir: "conversations", file: "conversations.parquet", columns: "id, source_conversation_id, title, conversation_type", values: `(101::BIGINT, 'c1', '', 'email'), (102::BIGINT, 'c2', '', 'email'), (103::BIGINT, 'c3', '', 'email')`},
		{dir: "conversation_participants", file: "conversation_participants.parquet", columns: "conversation_id, participant_id", values: `(0::BIGINT, 0::BIGINT)`, empty: true},
		{dir: "owner_participants", file: "owner_participants.parquet", columns: "source_id, participant_id", values: `(0::BIGINT, 0::BIGINT)`, empty: true},
		{dir: "participant_clusters", file: "participant_clusters.parquet", columns: "participant_id, canonical_id", values: clusters, empty: noClusters},
	}
	key = fmt.Sprintf("explore %q %d %+v", []string{messageValues, recipientValues, clusterValues}, lastMessageID, options)
	return key, func(analyticsDir string) {
		db, err := sql.Open("duckdb", "?threads=1")
		require.NoError(tb, err)
		defer func() { require.NoError(tb, db.Close()) }()
		for _, table := range tables {
			dir := filepath.Join(analyticsDir, table.dir)
			require.NoError(tb, os.MkdirAll(dir, 0o755))
			where := ""
			if table.empty {
				where = " WHERE false"
			}
			path := filepath.ToSlash(filepath.Join(dir, table.file))
			projection := identityFixtureProjection(table.dir)
			if strings.HasPrefix(table.dir, "messages/") {
				projection += ", false AS archive_only"
			}
			_, err := db.ExecContext(tb.Context(), fmt.Sprintf("COPY (SELECT %s FROM (VALUES %s) AS t(%s)%s) TO '%s' (FORMAT PARQUET)", projection, table.values, table.columns, where, path))
			require.NoError(tb, err, "write %s", table.dir)
		}
		ensureIdentityCacheFixtureDatasets(tb, db, analyticsDir, options)
		fingerprint, err := cachepub.CacheDatasetFingerprint(analyticsDir)
		require.NoError(tb, err)
		state, err := json.Marshal(cachepub.CacheSyncState{
			LastMessageID: lastMessageID, LastSyncAt: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC),
			SchemaVersion: cachepub.CacheSchemaVersion, PublishedAt: time.Date(2026, 7, 18, 12, 1, 0, 0, time.UTC),
			DatasetFingerprint: fingerprint,
		})
		require.NoError(tb, err)
		require.NoError(tb, os.WriteFile(cachepub.CacheStatePath(analyticsDir), state, 0o600))
	}
}

func TestExploreGroupsSupportsDailyActivity(t *testing.T) {
	t.Parallel()
	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{}}
	srv := newTestServerWithEngine(t, engine)
	response := postExploreJSON(t, srv, "/api/v1/explore/groups", `{"grouping":["day"],"timezone":"Pacific/Pago_Pago","sent_only":true,"limit":366}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "Pacific/Pago_Pago", engine.groupRequest.Timezone)
	assert.True(t, engine.groupRequest.Explore.SentOnly)
}

func TestExploreGroupOverviewSerialization(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	now := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{}, groupResult: &query.ExploreGroupResponse{
		Rows: []query.ExploreGroupRow{{Key: "2024-05", TotalItems: 4, LatestAt: now}},
		Overview: &query.ExploreGroupOverview{
			FirstAt: now, Activity: []query.ExploreGroupActivity{{Bucket: "2024-05-01", Count: 2}},
			CoParticipants: []query.ExploreGroupCoParticipant{},
		},
	}}
	srv := newTestServerWithEngine(t, engine)
	keyed := postExploreJSON(t, srv, "/api/v1/explore/groups", `{"grouping":["month"],"group_key":"2024-05"}`)
	require.Equal(http.StatusOK, keyed.Code, keyed.Body.String())
	var detail struct {
		Rows     []map[string]any `json:"rows"`
		Overview map[string]any   `json:"overview"`
	}
	require.NoError(json.Unmarshal(keyed.Body.Bytes(), &detail))
	require.NotNil(detail.Overview)
	assert.Equal("2024-05-01T12:00:00Z", detail.Overview["first_at"])
	assert.Equal([]any{map[string]any{"bucket": "2024-05-01", "count": float64(2)}}, detail.Overview["activity"])
	require.Len(detail.Rows, 1)
	assert.InDelta(4, detail.Rows[0]["total_items"], 0)
}

func TestExploreConversationsPresentation(t *testing.T) {
	t.Parallel()
	srv := newTestServerWithEngine(t, newExploreDuckDBFixture(t))
	first := postExploreJSON(t, srv, "/api/v1/explore", `{"presentation":"conversations","limit":1}`)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	var page ExploreHTTPResponse
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &page))
	require.NotEmpty(t, page.NextCursor)
	groups := postExploreJSON(t, srv, "/api/v1/explore/groups", `{"presentation":"conversations","grouping":["source"],"limit":1}`)
	require.Equal(t, http.StatusOK, groups.Code, groups.Body.String())
	var groupPage ExploreGroupsHTTPResponse
	require.NoError(t, json.Unmarshal(groups.Body.Bytes(), &groupPage))
	require.NotEmpty(t, groupPage.NextCursor)
}

func TestRelationshipCalendarAllDayDates(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	mock := gcal.NewMockAPI()
	mock.Calendars = []gcal.Calendar{{ID: "primary", AccessRole: "owner"}}
	midnight := time.Date(2024, 4, 3, 0, 0, 0, 0, time.UTC)
	events := []gcal.Event{
		{ID: "retreat", Start: gcal.EventDateTime{Date: "2018-11-04"}, End: gcal.EventDateTime{Date: "2018-11-05"}},
		{ID: "offsite", Start: gcal.EventDateTime{Date: "2024-04-01"}, End: gcal.EventDateTime{Date: "2024-04-02"}},
		{ID: "newyear", Start: gcal.EventDateTime{Date: "2024-01-01"}, End: gcal.EventDateTime{Date: "2024-01-02"}},
		{ID: "timed", Start: gcal.EventDateTime{DateTime: midnight}, End: gcal.EventDateTime{DateTime: midnight.Add(time.Hour)}},
	}
	for i := range events {
		events[i].Status = gcal.StatusConfirmed
		events[i].Summary = events[i].ID
		events[i].Organizer = gcal.Person{Email: "owner@example.com"}
		events[i].Attendees = []gcal.Attendee{{Email: "guest@example.com"}}
	}
	mock.FullEvents["primary"] = [][]gcal.Event{events}
	mock.FullSyncToken["primary"] = "T1"
	_, err := calsync.New(mock, st, calsync.Options{AccountEmail: "owner@example.com"}).Full(t.Context())
	r.NoError(err)
	id, err := st.EnsureParticipant("guest@example.com", "", "example.com")
	r.NoError(err)
	cache := filepath.Join(dir, "analytics")
	_, err = cachebuild.Build(t.Context(), path, cache, false)
	r.NoError(err)
	engine, err := analytics.Open(t.Context(), cache, "", st.DB(), query.DuckDBOptions{PolicyStore: st, Threads: 1})
	r.NoError(err)
	defer func() { _ = engine.Close() }()
	var offsite int64
	r.NoError(st.DB().QueryRowContext(t.Context(), "SELECT id FROM messages WHERE subject = 'offsite'").Scan(&offsite))
	backend := &fakeFusingBackend{
		fakeVectorBackend: &fakeVectorBackend{active: &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive}},
		fusedHits:         []vector.FusedHit{{MessageID: offsite, RRFScore: .9, VectorScore: .9}},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: engine, Backend: backend,
		HybridEngine: hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"}), Logger: testLogger(),
	})
	timelinePath := fmt.Sprintf("/api/v1/participants/%d/timeline", id)
	invalid := postExploreJSON(t, srv, timelinePath, `{"timezone":"Nowhere/Special"}`)
	assert.Equal(t, http.StatusBadRequest, invalid.Code, invalid.Body.String())
	// São Paulo skipped midnight when daylight saving time began.
	response := postExploreJSON(t, srv, timelinePath, `{
		"timezone":"America/Sao_Paulo","query":"retreat","search_mode":"full_text",
		"filters":[
			{"dimension":"after","values":["2018-11-04T01:00:00-02:00"]},
			{"dimension":"before","values":["2018-11-05T00:00:00-02:00"]}
		]
	}`)
	r.Equal(http.StatusOK, response.Code, response.Body.String())
	var retreat ExploreHTTPResponse
	r.NoError(json.Unmarshal(response.Body.Bytes(), &retreat))
	r.Len(retreat.Rows, 1)
	assert.Equal(t, "retreat", retreat.Rows[0].Title)
	t.Run("partial day", func(t *testing.T) {
		srv.lexicalCandidateCap = 1
		defer func() { srv.lexicalCandidateCap = 0 }()
		res := postExploreJSON(t, srv, timelinePath, `{
			"timezone":"America/New_York","query":"offsite | timed","search_mode":"full_text",
			"filters":[{"dimension":"after","values":["2024-04-01T12:00:00-04:00"]}]
		}`)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var result ExploreHTTPResponse
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &result))
		assert.False(t, result.CandidatePoolSaturated)
		require.Len(t, result.Rows, 1)
		assert.Equal(t, "timed", result.Rows[0].Title)
	})

	for _, zone := range []string{"America/New_York", "UTC", "Asia/Tokyo"} {
		cal, err := engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{CanonicalID: id, Year: 2024, Timezone: zone})
		r.NoError(err)
		var dates []string
		for _, day := range cal.Days {
			if day.Meetings > 0 {
				dates = append(dates, day.Date)
			}
		}
		timed := "2024-04-03"
		if zone == "America/New_York" {
			timed = "2024-04-02"
		}
		assert.Equal(t, []string{"2024-01-01", "2024-04-01", timed}, dates, zone)

		if zone != "America/New_York" {
			continue // Listing a day goes wrong only where UTC midnight is on the previous local day.
		}

		// Listing a day returns what the calendar marked on it.
		location, err := time.LoadLocation(zone)
		r.NoError(err)
		list := func(date, mode string, hour int) []string {
			start, err := time.ParseInLocation(time.DateOnly, date, location)
			r.NoError(err)
			end := start.AddDate(0, 0, 1)
			if hour != 0 {
				start = start.Add(time.Duration(hour) * time.Hour)
				end = start.Add(time.Hour)
			}
			request := ExploreHTTPRequest{Timezone: zone, Filters: []ExploreFilter{
				{Dimension: "after", Values: []string{start.Format(time.RFC3339)}},
				{Dimension: "before", Values: []string{end.Format(time.RFC3339)}},
			}}
			if mode != "" {
				request.Query = "offsite"
				request.SearchMode = mode
			}
			data, err := json.Marshal(request)
			r.NoError(err)
			response := postExploreJSON(t, srv, timelinePath, string(data))
			r.Equal(http.StatusOK, response.Code, response.Body.String())
			var result ExploreHTTPResponse
			r.NoError(json.Unmarshal(response.Body.Bytes(), &result))
			if mode == "hybrid" {
				snapshot, ok := srv.exploreState.snapshot(result.CandidateSnapshotID, exploreSnapshotRequestHash(request))
				r.True(ok)
				assert.Equal(t, []int64{offsite}, snapshot.LexicalIDs)
				request.Timezone = "Europe/London"
				_, ok = srv.exploreState.snapshot(result.CandidateSnapshotID, exploreSnapshotRequestHash(request))
				assert.False(t, ok)
			}
			var titles []string
			for _, row := range result.Rows {
				titles = append(titles, row.Title)
				if row.Title == "offsite" {
					r.NotNil(row.AnchorMessageID)
					r.Equal(offsite, *row.AnchorMessageID)
				}
			}
			return titles
		}
		listed := func(date string) []string { return list(date, "", 0) }
		assert.Equal(t, []string{"offsite"}, listed("2024-04-01"), zone)
		assert.Equal(t, []string{"timed"}, listed(timed), zone)
		for _, mode := range []string{"full_text", "hybrid"} {
			assert.Equal(t, []string{"offsite"}, list("2024-04-01", mode, 0), mode)
		}
		assert.Empty(t, list("2024-04-01", "", 15))
		assert.Empty(t, listed("2024-03-31"))
	}
}

func TestExploreFirstSyncWithEmptyCache(t *testing.T) {
	t.Parallel()
	_, dir := newExploreDuckDBFixtureWithMessages(t, "", 0)
	path := filepath.Join(t.TempDir(), "archive.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	source, err := st.GetOrCreateSource("gmail", "archive-a@example.com")
	require.NoError(t, err)
	room, err := st.EnsureConversationWithType(source.ID, "thread", "email", "Thread")
	require.NoError(t, err)
	engine, err := analytics.Open(t.Context(), dir, path, st.DB(), fixtureEngineOptions)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{}, Engine: engine, Logger: testLogger(),
		Store: &liveExploreSearchStore{mockStore: &mockStore{stats: &StoreStats{}}, archive: st},
	})
	save := func(i int, subject string) {
		t.Helper()
		id, err := st.UpsertMessage(&store.Message{
			SourceID: source.ID, SourceMessageID: fmt.Sprintf("m%d", i+1), MessageType: "email", ConversationID: room,
			Subject: sql.NullString{String: subject, Valid: true},
			SentAt:  sql.NullTime{Time: time.Date(2026, 7, 18, 10+i, 0, 0, 0, time.UTC), Valid: true},
		})
		require.NoError(t, err)
		require.NoError(t, st.UpsertFTS(id, subject, "", "", "", ""))
	}
	save(0, "Older")
	save(1, "Invoice")
	save(2, "Newest")
	page := func(body string, want ...int64) ExploreHTTPResponse {
		t.Helper()
		response := postExploreJSON(t, srv, "/api/v1/explore", body)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var result ExploreHTTPResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		assert.Empty(t, result.Warnings)
		require.Len(t, result.Rows, len(want))
		for i, id := range want {
			assert.Equal(t, &id, result.Rows[i].AnchorMessageID)
			assert.True(t, result.Rows[i].NotInCache)
		}
		return result
	}
	page(fmt.Sprintf(`{"filters":[{"dimension":"account","values":[%q]}]}`, store.VirtualUnattributedKey(source.ID)), 3, 2, 1)
	first := page(`{"limit":2}`, 3, 2)
	require.NotNil(t, first.TotalCount)
	assert.Equal(t, int64(3), *first.TotalCount)
	assert.True(t, strings.HasPrefix(first.CacheRevision, "live-"))
	require.NotEmpty(t, first.NextCursor)
	next := fmt.Sprintf(`{"limit":2,"cursor":%q}`, first.NextCursor)
	last := page(next, 1)
	assert.Equal(t, first.CacheRevision, last.CacheRevision)
	assert.Empty(t, last.NextCursor)
	page(`{"query":"Invoice","search_mode":"full_text"}`, 2)

	response := postExploreJSON(t, srv, "/api/v1/explore", `{"filters":[{"dimension":"participant","values":["1"]}]}`)
	assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
}

func TestExploreNewMailBeforeCachePublish(t *testing.T) {
	t.Parallel()
	type fixture struct {
		st    *store.Store
		srv   *Server
		dir   string
		state cachepub.CacheSyncState
		add   func(string, time.Time) int64
		page  func(string) ExploreHTTPResponse
	}
	setup := func(t *testing.T) fixture {
		t.Helper()
		_, dir := newExploreDuckDBFixtureWithDir(t)
		state, err := cachepub.ReadCacheSyncState(dir)
		require.NoError(t, err)
		path := filepath.Join(t.TempDir(), "archive.db")
		st := testutil.NewSQLiteTestStoreAt(t, path)
		source, err := st.GetOrCreateSource("gmail", "archive-a@example.com")
		require.NoError(t, err)
		engine, err := analytics.Open(t.Context(), dir, path, st.DB(), fixtureEngineOptions)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, engine.Close()) })
		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{}, Engine: engine, Logger: testLogger(),
			Store: &mockStore{messages: []APIMessage{{ID: 1}, {ID: 3}, {ID: 4}}, total: 3, stats: &StoreStats{}},
		})
		now := state.LastSyncAt
		room, err := st.EnsureConversationWithType(source.ID, "thread", "email", "Thread")
		require.NoError(t, err)
		add := func(key string, sent time.Time) int64 {
			t.Helper()
			id, err := st.UpsertMessage(&store.Message{
				SourceID: source.ID, SourceMessageID: key, MessageType: "email", ConversationID: room,
				SentAt: sql.NullTime{Time: sent, Valid: true},
			})
			require.NoError(t, err)
			return id
		}
		for i := 1; i <= 3; i++ {
			add(fmt.Sprintf("m%d", i), now.Add(-time.Hour))
		}
		page := func(body string) ExploreHTTPResponse {
			t.Helper()
			response := postExploreJSON(t, srv, "/api/v1/explore", body)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var result ExploreHTTPResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			require.NotNil(t, result.TotalCount)
			assert.Equal(t, state.Revision(), result.CacheRevision)
			return result
		}
		return fixture{st, srv, dir, state, add, page}
	}

	t.Run("resynced mail waits for publication", func(t *testing.T) {
		f := setup(t)
		cached := f.page(`{"limit":2}`).Rows
		require.Len(t, cached, 2)
		filter := store.PurgeFilter{MessageIDs: []int64{1}}
		plan, err := f.st.PlanPurgeContext(t.Context(), filter)
		require.NoError(t, err)
		_, err = f.st.ExecutePurgeContext(t.Context(), filter, plan.Total, plan.Digest)
		require.NoError(t, err)
		f.add("m1", f.state.LastSyncAt.Add(time.Hour))
		assert.Equal(t, cached[:1], f.page(`{"limit":1}`).Rows, "the old key is on the next page")
		f.add("new", f.state.LastSyncAt)
		assert.Equal(t, cached, f.page(`{"limit":2}`).Rows, "the whole batch waits even when the old key is on this page")
	})

	f := setup(t)
	add, page, now := f.add, f.page, f.state.LastSyncAt
	require.Equal(t, int64(4), add("m4", now))
	check := func(result ExploreHTTPResponse, total int64, want ...int64) {
		t.Helper()
		assert.Equal(t, total, *result.TotalCount)
		var ids []int64
		for _, row := range result.Rows {
			require.NotNil(t, row.AnchorMessageID)
			ids = append(ids, *row.AnchorMessageID)
		}
		assert.Equal(t, want, ids)
	}
	first := page(`{"limit":2}`)
	check(first, 3, 4, 2)
	require.Len(t, first.Rows, 2)
	assert.True(t, first.Rows[0].NotInCache)
	assert.False(t, first.Rows[1].NotInCache)
	assert.Equal(t, first.Rows, page(`{"limit":2}`).Rows)
	next := page(fmt.Sprintf(`{"limit":2,"cursor":%q}`, first.NextCursor))
	check(next, 3, 1, 3)
	assert.Empty(t, next.NextCursor)

	onlyNew := page(`{"limit":1}`)
	check(onlyNew, 3, 4)
	cursor := onlyNew.NextCursor
	for _, id := range []int64{2, 1, 3} {
		require.NotEmpty(t, cursor)
		part := page(fmt.Sprintf(`{"limit":1,"cursor":%q}`, cursor))
		check(part, 3, id)
		cursor = part.NextCursor
	}
	assert.Empty(t, cursor)

	// A duplicate hidden before publication must not use up the one slot.
	duplicate := add("duplicate", now)
	_, err := f.st.MergeDuplicates(t.Context(), 4, []int64{duplicate}, "batch-test")
	require.NoError(t, err)
	check(page(`{"limit":1}`), 3, 4)

	chat, err := f.st.GetOrCreateSource("whatsapp", "chat@example.com")
	require.NoError(t, err)
	direct, err := f.st.EnsureConversationWithType(chat.ID, "direct", "direct_chat", "Direct")
	require.NoError(t, err)
	chatID, err := f.st.UpsertMessage(&store.Message{
		SourceID: chat.ID, SourceMessageID: "chat", MessageType: "whatsapp", ConversationID: direct,
		SentAt: sql.NullTime{Time: now.Add(time.Hour), Valid: true},
	})
	require.NoError(t, err)
	check(page(`{}`), 3, 4, 2, 1, 3)
	backdated := add("backdated", now.Add(-24*time.Hour))
	check(page(`{}`), 3, 4, 2, 1, 3, backdated)
	for _, tc := range []struct {
		body  string
		total int64
		ids   []int64
	}{
		{`{"sort":[{"field":"occurred_at","direction":"asc"}]}`, 3, []int64{3, 1, 2}},
		{`{"filters":[{"dimension":"source","values":["1"]}]}`, 2, []int64{2, 1}},
		{`{"query":"Older","search_mode":"full_text"}`, 2, []int64{4, 1, 3}},
	} {
		check(page(tc.body), tc.total, tc.ids...)
	}

	searchPage := func(limit int, cursor string) ExploreHTTPResponse {
		t.Helper()
		return page(fmt.Sprintf(`{"query":"Older","search_mode":"full_text","limit":%d,"cursor":%q}`, limit, cursor))
	}
	result := searchPage(1, "")
	check(result, 2, 4)
	for _, id := range []int64{1, 3} {
		require.NotEmpty(t, result.NextCursor)
		result = searchPage(1, result.NextCursor)
		check(result, 2, id)
	}
	assert.Empty(t, result.NextCursor)

	mock := f.srv.store.(*mockStore)
	matches := mock.messages
	mock.messages = []APIMessage{}
	mock.total = 0
	check(searchPage(4, ""), 0)

	mock.messages = append(matches, APIMessage{ID: chatID}, APIMessage{ID: backdated})
	mock.total = 5
	check(searchPage(4, ""), 2, 4, 1, 3, backdated)
	check(searchPage(2, ""), 2, 4, 1) // The chat doesn't count toward the limit.
	check(searchPage(1, ""), 2, 1)

	mock.messages = []APIMessage{{ID: 1}, {ID: 3}, {ID: backdated}}
	mock.total = 3
	result = searchPage(1, "")
	check(result, 2, 1)
	require.NotEmpty(t, result.NextCursor)
	result = searchPage(1, result.NextCursor)
	check(result, 2, 3)
	assert.Empty(t, result.NextCursor)

	mock.messages = matches
	for i := range 101 {
		add(fmt.Sprintf("batch-%d", i), now.Add(time.Minute))
	}
	check(searchPage(2, ""), 2, 4, 1)
	check(page(`{"limit":2}`), 3, 2, 1)
	batch := page(`{"limit":500}`)
	require.Len(t, batch.Rows, 106)
	for _, row := range batch.Rows[:101] {
		assert.True(t, row.NotInCache)
	}
	assert.Equal(t, int64(3), *batch.TotalCount)
	assert.Empty(t, batch.NextCursor)

	f.state.PublishedAt = f.state.PublishedAt.Add(time.Minute)
	data, err := json.Marshal(f.state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cachepub.CacheStatePath(f.dir), data, 0o600))
	body := fmt.Sprintf(`{"limit":1,"cursor":%q}`, onlyNew.NextCursor)
	conflict := postExploreJSON(t, f.srv, "/api/v1/explore", body)
	assert.Equal(t, http.StatusConflict, conflict.Code, conflict.Body.String())
	assert.Contains(t, conflict.Body.String(), "archive_revision_changed")
}
