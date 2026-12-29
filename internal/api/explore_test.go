package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestExploreRejectsUnknownFilterDimension(t *testing.T) {
	t.Parallel()
	srv := newTestServerWithEngine(t, newExploreDuckDBFixture(t))
	response := postExploreJSON(t, srv, "/api/v1/explore", `{"filters":[{"dimension":"sql","values":["select *"]}]}`)
	assert.Equal(t, http.StatusBadRequest, response.Code)
	assert.Contains(t, response.Body.String(), "unknown filter dimension")
}

func TestExploreMailingListFilterAcceptsValuesAndConjoinsRepeats(t *testing.T) {
	t.Parallel()
	context, err := exploreContext([]ExploreFilter{
		{Dimension: "mailing_list", Values: []string{"<one@example.test>", "<two@example.test>"}},
		{Dimension: "mailing_list", Values: []string{"<ONE@EXAMPLE.TEST>"}},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"<one@example.test>", "<two@example.test>"}, context.MailingLists)
	assert.Equal(t, [][]string{{"<ONE@EXAMPLE.TEST>"}}, context.AdditionalMailingListGroups)
}

func TestParseMessageFilterPreservesExactListID(t *testing.T) {
	t.Parallel()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/messages/filter?list_id=%3CDev_1%40Example.Test%3E", nil)
	filter, err := parseMessageFilter(request)
	require.NoError(t, err)
	assert.Equal(t, "<Dev_1@Example.Test>", filter.ListID)
}

func TestExploreCursorAcceptsCanonicalFilterValueOrdering(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	srv := newTestServerWithEngine(t, newExploreDuckDBFixture(t))
	first := postExploreJSON(t, srv, "/api/v1/explore", `{
		"filters":[{"dimension":"source","values":["2","1"]}],"limit":1
	}`)
	requirements.Equal(http.StatusOK, first.Code, first.Body.String())
	var page ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(first.Body.Bytes(), &page))
	requirements.NotEmpty(page.NextCursor)

	second := postExploreJSON(t, srv, "/api/v1/explore", `{
		"filters":[{"dimension":"source","values":["1","2"]}],"limit":1,"cursor":"`+page.NextCursor+`"
	}`)
	requirements.Equal(http.StatusOK, second.Code, second.Body.String())
	var secondPage ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(second.Body.Bytes(), &secondPage))
	requirements.Len(secondPage.Rows, 1)
	assertions.Equal("Older", secondPage.Rows[0].Title)
	assertions.Equal(page.CacheRevision, secondPage.CacheRevision)
}

func TestExploreOldestFirstPagesAndBindsCursorToDirection(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	srv := newTestServerWithEngine(t, newExploreDuckDBFixture(t))
	readAll := func(sort string) []query.EntryRow {
		var rows []query.EntryRow
		cursor := ""
		for {
			response := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":1,"sort":`+sort+`,"cursor":"`+cursor+`"}`)
			requirements.Equal(http.StatusOK, response.Code, response.Body.String())
			var page ExploreHTTPResponse
			requirements.NoError(json.Unmarshal(response.Body.Bytes(), &page))
			rows = append(rows, page.Rows...)
			if page.NextCursor == "" {
				return rows
			}
			cursor = page.NextCursor
		}
	}
	newest := readAll(`[{"field":"occurred_at","direction":"desc"}]`)
	oldest := readAll(`[{"field":"occurred_at","direction":"asc"}]`)
	requirements.Greater(len(oldest), 1)
	requirements.Len(oldest, len(newest))
	assertions.True(slices.IsSortedFunc(oldest, func(a, b query.EntryRow) int {
		return a.OccurredAt.Compare(b.OccurredAt)
	}), "oldest-first pages walk forward in time")
	assertions.Equal(newest[len(newest)-1].Key, oldest[0].Key)

	first := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":1}`)
	requirements.Equal(http.StatusOK, first.Code, first.Body.String())
	var page ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(first.Body.Bytes(), &page))
	requirements.NotEmpty(page.NextCursor)
	bulk := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":5000,"cursor":"`+page.NextCursor+`"}`)
	requirements.Equal(http.StatusOK, bulk.Code, bulk.Body.String())
	var rest ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(bulk.Body.Bytes(), &rest))
	assertions.Equal(newest, append(page.Rows, rest.Rows...))
	assertions.Empty(rest.NextCursor)
	oversized := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":5001}`)
	assertions.Equal(http.StatusBadRequest, oversized.Code)

	flipped := postExploreJSON(t, srv, "/api/v1/explore",
		`{"limit":1,"sort":[{"field":"occurred_at","direction":"asc"}],"cursor":"`+page.NextCursor+`"}`)
	assertions.Equal(http.StatusBadRequest, flipped.Code, flipped.Body.String())
	assertions.Contains(flipped.Body.String(), "invalid_cursor", "a newest-first cursor cannot continue an oldest-first listing")
}

func TestExploreRejectsOldestFirstRelevanceSearch(t *testing.T) {
	t.Parallel()
	srv := newTestServerWithEngine(t, newExploreDuckDBFixture(t))
	for _, mode := range []string{"semantic", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			response := postExploreJSON(t, srv, "/api/v1/explore",
				`{"query":"invoice","search_mode":"`+mode+`","sort":[{"field":"occurred_at","direction":"asc"}]}`)
			assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
			assert.Contains(t, response.Body.String(), "invalid_sort")
		})
	}
}

func TestExploreHybridUnavailable(t *testing.T) {
	t.Parallel()
	engine := newExploreDuckDBFixture(t)
	for _, tc := range []struct {
		status VectorStatus
		code   string
	}{
		{VectorStatusDisabled, "vector_not_enabled"},
		{VectorStatusInitializing, "vector_initializing"},
		{VectorStatusError, "vector_init_failed"},
	} {
		t.Run(string(tc.status), func(t *testing.T) {
			srv := newTestServerWithEngine(t, engine)
			switch tc.status {
			case VectorStatusDisabled:
				srv.SetVectorDisabled()
			case VectorStatusInitializing:
				srv.SetVectorInitializing()
			case VectorStatusError:
				srv.SetVectorInitError(errors.New("provider failed"))
			}
			response := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"invoice","search_mode":"hybrid"}`)
			require.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
			var body apiwire.ErrorResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			assert.Equal(t, tc.code, body.Error)
		})
	}
}

func TestExploreUnavailableReturnsNamedReadinessAndRecovery(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	srv, _ := newTestServerWithMockStore(t)
	response := postExploreJSON(t, srv, "/api/v1/explore", `{}`)
	requirements.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
	var body ExploreCacheUnavailableResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	assertions.Equal("analytical_cache_unavailable", body.Error)
	assertions.Equal(cachepub.CacheAbsent, body.Readiness)
	assertions.NotEmpty(body.RecoveryAction)
}

func TestExploreReportsTransientCacheInitialization(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	opts := testServerOptions(t, nil)
	opts.AnalyticsMode = AnalyticsModeInitializing
	srv := NewServerWithOptions(opts)

	response := postExploreJSON(t, srv, "/api/v1/explore", `{}`)
	requirements.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
	var body ExploreCacheUnavailableResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	assertions.Equal("analytical_cache_unavailable", body.Error)
	assertions.Equal(cachepub.CacheReadiness("building"), body.Readiness)
	assertions.Equal("The analytical cache is being prepared", body.Message)
	assertions.Empty(body.RecoveryAction, "an in-progress automatic build must not prescribe a manual rebuild")
	var generatedBody generated.ExploreCacheUnavailableResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &generatedBody))
	requirements.NoError(generatedBody.Validate(), "the generated client must accept the server's building response")
}

func TestLiveExploreRebuildRecoveryAndPublication(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	srv, _, _ := liveExploreTestServer(t)
	srv.SetAnalyticsInitializationActive(true)
	response := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":1}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var page ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &page))
	requirements.Len(page.Rows, 1)
	assertions.Equal("Newest", page.Rows[0].Title)
	assertions.Contains(page.Warnings[0], "while the analytical cache rebuilds")
	requirements.NotEmpty(page.NextCursor)
	srv.SetAnalyticsInitializationActive(false)
	next := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":1,"cursor":"`+page.NextCursor+`"}`)
	requirements.Equal(http.StatusOK, next.Code, next.Body.String())
	var second ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(next.Body.Bytes(), &second))
	requirements.Len(second.Rows, 1)
	assertions.Equal("Older", second.Rows[0].Title)
	assertions.Equal(page.CacheRevision, second.CacheRevision)
	assertions.Contains(second.Warnings[0], "then restart msgvault")

	refused := postExploreJSON(t, srv, "/api/v1/explore/preflight", `{"selection":{"mode":"all_matching","predicate":{},"cache_revision":"`+page.CacheRevision+`"}}`)
	assertions.Equal(http.StatusServiceUnavailable, refused.Code, refused.Body.String())

	srv.SetAnalyticsEngine(newExploreDuckDBFixture(t), AnalyticsModeDuckDB)
	changed := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":1,"cursor":"`+page.NextCursor+`"}`)
	assertions.Equal(http.StatusConflict, changed.Code, changed.Body.String())
	assertions.Contains(changed.Body.String(), "archive_revision_changed")
}

func TestExploreMarksRefreshPendingAndNamesEngineWhileRebuildOutstanding(t *testing.T) {
	t.Parallel()
	srv, _, _ := liveExploreTestServer(t)
	scheduled := false
	srv.analyticsRefreshPending = func() bool { return scheduled }
	refresh := func() string {
		response := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":1}`)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		assert.Equal(t, AnalyticsModeSQLFallback, response.Header().Get(analyticsEngineHeaderName))
		return response.Header().Get(analyticsRefreshHeaderName)
	}
	assert.Empty(t, refresh())
	scheduled = true
	assert.Equal(t, "pending", refresh(), "a scheduled or running rebuild")
	scheduled = false
	srv.SetAnalyticsInitializationActive(true)
	assert.Equal(t, "pending", refresh(), "initialization still active")
	srv.SetAnalyticsInitializationActive(false)
	assert.Empty(t, refresh())
}

func TestLiveExploreWarnings(t *testing.T) {
	srv, _, _ := liveExploreTestServer(t)
	pending, failed := true, false
	srv.archiveUpgradePendingFunc = func() bool { return pending }
	srv.archiveUpgradeFailedFunc = func() bool { return failed }
	for _, tc := range []struct {
		pending, failed bool
		mode, message   string
	}{
		{true, false, AnalyticsModeSQLFallback, "Grouping, person filters, semantic search, and bulk actions are unavailable during the upgrade."},
		{true, true, AnalyticsModeSQLFallback, "retry after one minute"},
		{false, false, AnalyticsModeSQL, ""},
	} {
		pending, failed = tc.pending, tc.failed
		srv.SetAnalyticsEngine(srv.QueryEngine(), tc.mode)
		response := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":1}`)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var page ExploreHTTPResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
		require.NotEmpty(t, page.Rows)
		if tc.message == "" {
			assert.Empty(t, page.Warnings)
		} else {
			require.NotEmpty(t, page.Warnings)
			assert.Contains(t, page.Warnings[0], tc.message)
		}
	}
}

func TestLiveExploreOmitsCacheWarningsForEmptyArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	engine := analytics.NewLiveExploreEngine(st.DB(), path)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	empty := newTestServerWithEngine(t, engine)
	filled, _, _ := liveExploreTestServer(t)
	for _, tc := range []struct {
		name       string
		srv        *Server
		rebuilding bool
		request    string
		warning    string
	}{
		{"empty archive while rebuilding", empty, true, `{}`, ""},
		{"empty archive without a cache", empty, false, `{}`, ""},
		{"no matches while rebuilding", filled, true, `{"filters":[{"dimension":"source","values":["99"]}]}`, "while the analytical cache rebuilds"},
		{"no matches without a cache", filled, false, `{"filters":[{"dimension":"source","values":["99"]}]}`, "build-cache --full-rebuild"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.srv.SetAnalyticsEngine(tc.srv.QueryEngine(), AnalyticsModeSQLFallback)
			tc.srv.SetAnalyticsInitializationActive(tc.rebuilding)
			response := postExploreJSON(t, tc.srv, "/api/v1/explore", tc.request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var page ExploreHTTPResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
			require.Empty(t, page.Rows)
			if tc.warning == "" {
				assert.Empty(t, page.Warnings)
				return
			}
			require.Len(t, page.Warnings, 1)
			assert.Contains(t, page.Warnings[0], tc.warning)
		})
	}
}

func TestLiveExplorePaginationAcrossUpgradeRevisions(t *testing.T) {
	srv, st, _ := liveExploreTestServer(t)
	srv.store = st
	_, err := st.DB().ExecContext(t.Context(), `WITH RECURSIVE ids(n) AS (SELECT 10 UNION ALL SELECT n+1 FROM ids WHERE n<129)
	 INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at) SELECT n,1,'page-' || n,1,'email','2026-07-01T00:00:00Z' FROM ids`)
	require.NoError(t, err)
	srv.archiveUpgradePendingFunc = func() bool { return true }
	gate := NewSerialOperationGate()
	srv.operationGate = gate
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "archive upgrade")
	require.True(t, ok)
	t.Cleanup(release)
	first := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":500}`)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	var page ExploreHTTPResponse
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &page))
	require.Len(t, page.Rows, 50)
	require.NotEmpty(t, page.NextCursor)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET hidden_text_present = TRUE WHERE id = 1`)
	require.NoError(t, err)
	next := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":500,"cursor":"`+page.NextCursor+`"}`)
	require.Equal(t, http.StatusOK, next.Code, next.Body.String())
	var second ExploreHTTPResponse
	require.NoError(t, json.Unmarshal(next.Body.Bytes(), &second))
	require.Len(t, second.Rows, 72)
	assert.Empty(t, second.NextCursor)
	keys := make(map[string]struct{}, 122)
	for _, row := range append(page.Rows, second.Rows...) {
		keys[row.Key] = struct{}{}
	}
	assert.Len(t, keys, 122)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), 1, "thread", "cold"))
	changed := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":500,"cursor":"`+page.NextCursor+`"}`)
	require.Equal(t, http.StatusConflict, changed.Code, changed.Body.String())
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), 1, "thread", ""))
	first = postExploreJSON(t, srv, "/api/v1/explore", `{"limit":500}`)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &page))
	require.NotEmpty(t, page.NextCursor)
	release()
	changed = postExploreJSON(t, srv, "/api/v1/explore", `{"limit":500,"cursor":"`+page.NextCursor+`"}`)
	require.Equal(t, http.StatusConflict, changed.Code, changed.Body.String())
	retryRelease, ok := gate.BeginLabeledWorkContext(t.Context(), "archive upgrade")
	require.True(t, ok)
	defer retryRelease()
	changed = postExploreJSON(t, srv, "/api/v1/explore", `{"limit":500,"cursor":"`+page.NextCursor+`"}`)
	require.Equal(t, http.StatusConflict, changed.Code, changed.Body.String())
	retryRelease()
	srv.archiveUpgradePendingFunc = func() bool { return false }
	normal := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":500}`)
	require.Equal(t, http.StatusOK, normal.Code, normal.Body.String())
	var normalPage ExploreHTTPResponse
	require.NoError(t, json.Unmarshal(normal.Body.Bytes(), &normalPage))
	require.Len(t, normalPage.Rows, 122)
}

func liveExploreTestServer(t *testing.T) (*Server, *store.Store, string) {
	t.Helper()
	requirements := require.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	_, err := st.DB().ExecContext(t.Context(), `INSERT INTO sources(id,source_type,identifier) VALUES(1,'gmail','archive@example.test');
 INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(1,1,'thread','email_thread');
 INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,subject,snippet,sent_at) VALUES
 (1,1,'older',1,'email','Older','needle OR needle','2026-07-01T00:00:00Z'),(2,1,'newest',1,'email','Newest','needle OR needle','2026-07-02T00:00:00Z'); INSERT INTO message_bodies(message_id,body_text) VALUES(1,'needle OR needle'),(2,'needle OR needle');`)
	requirements.NoError(err)
	_, err = st.RebuildFTS(nil)
	requirements.NoError(err)
	engine := analytics.NewLiveExploreEngine(st.DB(), path)
	t.Cleanup(func() { requirements.NoError(engine.Close()) })
	srv := newTestServerWithEngine(t, engine)
	srv.SetAnalyticsEngine(engine, AnalyticsModeSQLFallback)
	return srv, st, path
}

func TestLiveExploreRefusesSemanticBeforeCandidatesOrReader(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	srv, _, _ := liveExploreTestServer(t)
	engine, ok := srv.queryEngineForContext(t.Context()).(*analytics.LiveExploreEngine)
	requirements.True(ok)
	_, release, _, err := engine.BeginExploreSnapshot(t.Context())
	requirements.NoError(err)
	defer release()
	for _, mode := range []string{"semantic", "hybrid"} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/explore", bytes.NewBufferString(`{"query":"needle","search_mode":"`+mode+`"}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)
		cancel()
		assertions.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
		assertions.Contains(response.Body.String(), "analytical_cache_unavailable")
	}
}

type liveExploreSearchStore struct {
	*mockStore

	archive          *store.Store
	beforeCandidates func()
}

func (s *liveExploreSearchStore) SearchMessageIDsQueryContext(ctx context.Context, q *search.Query, limit int) ([]int64, int64, error) {
	if s.beforeCandidates != nil {
		s.beforeCandidates()
	}
	return s.archive.SearchMessageIDsQueryContext(ctx, q, limit)
}

func TestLiveExploreSearchSharesSnapshot(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	srv, st, path := liveExploreTestServer(t)
	writer, err := store.OpenForTest(t.Context(), path)
	requirements.NoError(err)
	t.Cleanup(func() { requirements.NoError(writer.Close()) })
	mock, ok := srv.store.(*mockStore)
	requirements.True(ok)
	searchStore := &liveExploreSearchStore{mockStore: mock, archive: st}
	srv.store = searchStore
	searchStore.beforeCandidates = func() {
		_, err := writer.DB().ExecContext(t.Context(), "DELETE FROM messages WHERE id=2")
		requirements.NoError(err)
		searchStore.beforeCandidates = nil
	}
	first := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"needle OR needle","search_mode":"full_text","limit":1}`)
	requirements.Equal(http.StatusOK, first.Code, first.Body.String())
	var page ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(first.Body.Bytes(), &page))
	requirements.Len(page.Rows, 1)
	assertions.Equal("Newest", page.Rows[0].Title)
	requirements.NotNil(page.TotalCount)
	assertions.Equal(int64(2), *page.TotalCount)

	t.Run("keeps fallback search when FTS backfill finishes mid-request", func(t *testing.T) {
		testutil.SkipIfPostgres(t, "SQLite-specific deferred FTS search readiness test")
		require := require.New(t)
		assert := assert.New(t)
		ctx := t.Context()

		dbPath := filepath.Join(t.TempDir(), "live-explore-fts-readiness.db")
		seed, err := store.OpenForTest(ctx, dbPath)
		require.NoError(err)
		require.NoError(seed.InitSchemaContext(ctx))
		_, err = seed.DB().ExecContext(ctx, `
			INSERT INTO sources(id,source_type,identifier) VALUES(1,'gmail','explore-fts@example.test');
			INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(1,1,'thread-fts','email_thread');
			INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,subject,snippet,sent_at)
			VALUES(1,1,'msg-fts',1,'email','ExploreFallbackSubject','ExploreFallbackSnippet','2026-07-02T00:00:00Z');
			INSERT INTO message_bodies(message_id,body_text) VALUES(1,'ExploreBodyOnlyNeedle');
			DROP TABLE IF EXISTS messages_fts;
			DELETE FROM archive_metadata WHERE key = 'metadata_fts_version';
		`)
		require.NoError(err)
		require.NoError(seed.Close())

		archive, err := store.OpenForTest(ctx, dbPath)
		require.NoError(err)
		t.Cleanup(func() { require.NoError(archive.Close()) })
		finish, err := archive.PrepareSchemaForDaemonContext(ctx)
		require.NoError(err)
		require.NotNil(finish)
		require.False(archive.FTSSearchReady())

		engine := analytics.NewLiveExploreEngine(archive.DB(), dbPath)
		engine.SetFTSSearchReady(archive.FTSSearchReady)
		t.Cleanup(func() { require.NoError(engine.Close()) })

		ftsSrv := newTestServerWithEngine(t, engine)
		ftsSrv.SetAnalyticsEngine(engine, AnalyticsModeSQLFallback)
		ftsMock, ok := ftsSrv.store.(*mockStore)
		require.True(ok)
		ftsSearchStore := &liveExploreSearchStore{mockStore: ftsMock, archive: archive}
		ftsSrv.store = ftsSearchStore
		ftsSearchStore.beforeCandidates = func() {
			// Finish deferred FTS backfill after BeginExploreSnapshot pinned the
			// pre-backfill WAL snapshot and before SearchMessageIDsQueryContext runs.
			require.NoError(finish(ctx))
			require.True(archive.FTSSearchReady())
			ftsSearchStore.beforeCandidates = nil
		}

		spanning := postExploreJSON(t, ftsSrv, "/api/v1/explore", `{"query":"ExploreFallbackSubject","search_mode":"full_text","limit":10}`)
		require.Equal(http.StatusOK, spanning.Code, spanning.Body.String())
		var spanningPage ExploreHTTPResponse
		require.NoError(json.Unmarshal(spanning.Body.Bytes(), &spanningPage))
		require.Len(spanningPage.Rows, 1, "in-flight live Explore search spanning FTS completion must keep fallback search")
		assert.Equal("ExploreFallbackSubject", spanningPage.Rows[0].Title)

		after := postExploreJSON(t, ftsSrv, "/api/v1/explore", `{"query":"ExploreBodyOnlyNeedle","search_mode":"full_text","limit":10}`)
		require.Equal(http.StatusOK, after.Code, after.Body.String())
		var afterPage ExploreHTTPResponse
		require.NoError(json.Unmarshal(after.Body.Bytes(), &afterPage))
		require.Len(afterPage.Rows, 1, "subsequent live Explore search after backfill finishes must use FTS5")
		assert.Equal("ExploreFallbackSubject", afterPage.Rows[0].Title)
	})
}

func TestExploreUnavailableUsesRequestInitializationSnapshot(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	opts := testServerOptions(t, nil)
	opts.AnalyticsMode = AnalyticsModeSQLFallback
	opts.AnalyticsInitializationActive = true
	srv := NewServerWithOptions(opts)
	snapshot := srv.currentAnalyticsState()
	srv.SetAnalyticsInitializationActive(false)

	response := httptest.NewRecorder()
	ctx := context.WithValue(t.Context(), analyticsEngineContextKey{}, snapshot)
	srv.writeExploreUnavailable(ctx, response, cachepub.CacheAbsent)

	requirements.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
	var body ExploreCacheUnavailableResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	assertions.Equal(cachepub.CacheReadiness("building"), body.Readiness)
}

func TestExploreServerStateBoundsAndExpiresTransientCapabilities(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	state := newExploreServerState(func() time.Time { return now })
	oldestOperationToken := state.issueOperation("oldest-selection", 1, "cache")
	var operationToken string
	for range exploreStateMaxEntries + 10 {
		now = now.Add(time.Millisecond)
		state.issueSnapshot(exploreCandidateSnapshot{RequestHash: "request", IDs: []int64{1}})
		operationToken = state.issueOperation("selection", 1, "cache")
		state.putMatchCounts(randomExploreToken(), map[string]int64{"row": 1})
	}
	state.mu.Lock()
	assertions.LessOrEqual(len(state.snapshots), exploreStateMaxEntries)
	assertions.LessOrEqual(len(state.operations), exploreStateMaxEntries)
	assertions.LessOrEqual(len(state.matchCounts), exploreStateMaxEntries)
	state.mu.Unlock()
	_, oldestOperationExists := state.operation(oldestOperationToken, "oldest-selection")
	assertions.False(oldestOperationExists, "the oldest operation grant is evicted at capacity")
	_, wrongSelectionExists := state.operation(operationToken, "other-selection")
	assertions.False(wrongSelectionExists, "operation grants stay bound to their preflight selection")
	grant, operationExists := state.operation(operationToken, "selection")
	assertions.True(operationExists)
	assertions.Equal(int64(1), grant.Count)
	assertions.Equal("cache", grant.Revision)

	now = now.Add(exploreCandidateSnapshotTTL + time.Second)
	state.issueSnapshot(exploreCandidateSnapshot{RequestHash: "fresh"})
	_, operationExists = state.operation(operationToken, "selection")
	assertions.False(operationExists)
	state.mu.Lock()
	assertions.Len(state.snapshots, 1)
	assertions.Empty(state.matchCounts)
	state.mu.Unlock()
}

func TestLiveExploreRejectsCursorAfterChatMoves(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	srv, st, _ := liveExploreTestServer(t)
	_, err := st.DB().ExecContext(t.Context(), `INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(2,1,'chat','group_chat'); INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at) VALUES(3,1,'chat-old',2,'whatsapp','2026-06-01T00:00:00Z')`)
	require.NoError(err)
	response := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":1}`)
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var first ExploreHTTPResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &first))
	require.NotEmpty(first.NextCursor)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at) VALUES(4,1,'chat-new',2,'whatsapp','2026-07-03T00:00:00Z')`)
	require.NoError(err)
	response = postExploreJSON(t, srv, "/api/v1/explore", `{"limit":1,"cursor":"`+first.NextCursor+`"}`)
	assert.Equal(t, http.StatusConflict, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "archive_revision_changed")
}

func TestExploreDraftRow(t *testing.T) {
	srv, st, _ := liveExploreTestServer(t)
	srv.store = st
	_, err := st.DB().ExecContext(t.Context(), "UPDATE messages SET is_sent=FALSE WHERE id=2")
	require.NoError(t, err)
	response := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"needle","search_mode":"full_text"}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var page struct {
		Rows []query.EntryRow `json:"rows"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
	require.Len(t, page.Rows, 2)
	for _, row := range page.Rows {
		require.NotNil(t, row.AnchorMessageID)
		assert.Equal(t, *row.AnchorMessageID == 2, row.IsDraft)
	}

	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(2,1,'chat','direct_chat');
 INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,snippet,sent_at,is_sent) VALUES
 (3,1,'incoming',2,'sms','haystack','2026-07-03T00:00:00Z',TRUE),(4,1,'unsent',2,'sms','haystack reply','2026-07-04T00:00:00Z',FALSE);
 INSERT INTO message_bodies(message_id,body_text) VALUES(3,'haystack'),(4,'haystack reply');`)
	require.NoError(t, err)
	_, err = st.RebuildFTS(nil)
	require.NoError(t, err)
	response = postExploreJSON(t, srv, "/api/v1/explore", `{"query":"haystack","search_mode":"full_text"}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	page.Rows = nil
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
	require.Len(t, page.Rows, 1)
	assert.Equal(t, query.EntryConversation, page.Rows[0].Kind)
	assert.True(t, page.Rows[0].IsDraft)
}
