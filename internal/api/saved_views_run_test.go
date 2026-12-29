package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/explorecatalog"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/savedview"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

// newSavedViewRunTestServer serves Saved Views from a real SQLite store and
// runs them against the committed DuckDB explore fixture: two live messages in
// source 1 and one in source 2.
func newSavedViewRunTestServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	st := testutil.NewSQLiteTestStore(t)
	_, err := st.GetOrCreateSource("mbox", "primary@example.com")
	require.NoError(t, err)
	srv := NewServerWithOptions(ServerOptions{
		Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:          &mockStore{},
		SavedViewStore: savedview.NewCatalog(st),
		Engine:         newExploreDuckDBFixture(t),
		Logger:         testLogger(),
	})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	return srv, st
}

func createRunTestView(t *testing.T, st *store.Store, name, state string) *store.SavedView {
	t.Helper()
	view, err := savedview.NewCatalog(st).CreateSavedView(t.Context(), store.SavedViewInput{
		Name: name, CanonicalState: json.RawMessage(state), SchemaVersion: store.CurrentSavedViewSchemaVersion,
	})
	require.NoError(t, err)
	return view
}

func runSavedView(t *testing.T, srv *Server, id int64, body string) (*httptest.ResponseRecorder, RunSavedViewResponse) {
	t.Helper()
	response := postExploreJSON(t, srv, savedViewsPath+"/"+strconv.FormatInt(id, 10)+"/run", body)
	var page RunSavedViewResponse
	if response.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page), response.Body.String())
	}
	return response, page
}

func TestRunSavedViewExecutesEntriesWithTheExploreContract(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	srv, st := newSavedViewRunTestServer(t)
	view := createRunTestView(t, st, "Primary archive", `{
		"filters":[{"field":"source_id","operator":"in","values":["1"]}],
		"presentation":"conversations",
		"sort":[{"field":"occurred_at","direction":"desc"}],
		"columns":["kind","title"]
	}`)

	first, page := runSavedView(t, srv, view.ID, `{"limit":1}`)
	requirements.Equal(http.StatusOK, first.Code, first.Body.String())
	assertions.Equal(view.ID, page.SavedView.ID)
	assertions.JSONEq(string(view.CanonicalState), string(page.SavedView.CanonicalState))
	assertions.Equal(string(savedview.ResultEntries), page.ResultKind)
	requirements.NotNil(page.TotalCount)
	assertions.Equal(int64(2), *page.TotalCount, "the legacy source_id alias filters the Explore source dimension")
	requirements.Len(page.Rows, 1)
	assertions.Equal("Newest", page.Rows[0].Title, "conversations runs the same descending entry query as table")
	assertions.NotEmpty(page.CacheRevision)
	requirements.NotEmpty(page.NextCursor)
	assertions.Empty(page.Groups)
	assertions.Empty(page.Files)

	second, next := runSavedView(t, srv, view.ID, `{"limit":1,"cursor":"`+page.NextCursor+`"}`)
	requirements.Equal(http.StatusOK, second.Code, second.Body.String())
	requirements.Len(next.Rows, 1)
	assertions.Equal("Older", next.Rows[0].Title)
	assertions.Empty(next.NextCursor)
}

func TestRunSavedViewPreservesVersionedPipeMeaning(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	st, engine := newExploreSearchFixture(t, []string{"alpha | gamma", "alpha", "gamma"})
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: st, SavedViewStore: savedview.NewCatalog(st),
		Engine: engine, Logger: testLogger(),
	})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	view, err := savedview.NewCatalog(st).CreateSavedView(t.Context(), store.SavedViewInput{
		Name: "v1 literal AND", SchemaVersion: 1,
		CanonicalState: json.RawMessage(`{"query":"alpha | gamma","search_mode":"full_text"}`),
	})
	requirements.NoError(err)
	response, page := runSavedView(t, srv, view.ID, `{"limit":1}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	requirements.NotNil(page.TotalCount)
	assertions.Equal(int64(1), *page.TotalCount)
	requirements.Len(page.Rows, 1)
	requirements.NotNil(page.Rows[0].AnchorMessageID)
	assertions.Equal(int64(1), *page.Rows[0].AnchorMessageID)
}

func TestRunSavedViewConversationScopeFullText(t *testing.T) {
	t.Parallel()
	srv, st := newScopedFullTextServer(t)
	scoped := createRunTestView(t, st, "Scoped full text", `{"query":"alpha","search_mode":"full_text",
		"filters":[{"field":"conversation_scope","operator":"in","values":["source:2","conversation:101","conversation:103"]}]}`)
	response, page := runSavedView(t, srv, scoped.ID, `{"limit":1}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NotNil(t, page.TotalCount)
	assert.Equal(t, int64(2), *page.TotalCount)
	assert.Equal(t, []query.SavedViewScopeCount{
		{Value: "conversation:101", Count: 1}, {Value: "conversation:103", Count: 1}, {Value: "source:2", Count: 1},
	}, page.ScopeCounts)

	srv.lexicalCandidateCap = 1
	response, page = runSavedView(t, srv, scoped.ID, `{}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.True(t, page.CandidatePoolSaturated)
	assert.Nil(t, page.TotalCount)
	assert.Empty(t, page.ScopeCounts)

	mixed := createRunTestView(t, st, "Mixed scope", `{"query":"alpha","search_mode":"full_text",
 "filters":[{"field":"conversation_scope","operator":"in","values":["source:2","conversation:103"]}]}`)
	response, page = runSavedView(t, srv, mixed.ID, `{}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.False(t, page.CandidatePoolSaturated)
	require.Len(t, page.Rows, 1)
	assert.Equal(t, []query.SavedViewScopeCount{{Value: "conversation:103", Count: 1}, {Value: "source:2", Count: 1}}, page.ScopeCounts)

	// The oldest match is outside the unfiltered pool. Either pure scope
	// must find it before the cap, with an exact count.
	for _, selector := range []string{"source:2", "conversation:103"} {
		view := createRunTestView(t, st, selector, `{"query":"alpha","search_mode":"full_text",
			"filters":[{"field":"conversation_scope","operator":"in","values":["`+selector+`"]}]}`)
		resp, exact := runSavedView(t, srv, view.ID, `{}`)
		require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
		assert.False(t, exact.CandidatePoolSaturated)
		require.Len(t, exact.Rows, 1)
		require.NotNil(t, exact.Rows[0].AnchorMessageID)
		assert.Equal(t, int64(3), *exact.Rows[0].AnchorMessageID)
		assert.Equal(t, []query.SavedViewScopeCount{{Value: selector, Count: 1}}, exact.ScopeCounts)
	}
}

func TestRunSavedViewExecutesGroupsAtTheFirstChainLevel(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	srv, st := newSavedViewRunTestServer(t)
	view := createRunTestView(t, st, "By source then participant", `{"grouping":["source","participant"]}`)

	response, page := runSavedView(t, srv, view.ID, `{}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	assertions.Equal(string(savedview.ResultGroups), page.ResultKind)
	requirements.Len(page.Groups, 2)
	assertions.Equal("1", page.Groups[0].Key)
	assertions.Equal(int64(2), page.Groups[0].Count)
	requirements.NotNil(page.TotalCount)
	assertions.Equal(int64(2), *page.TotalCount)
	assertions.Empty(page.Rows)
}

func TestRunSavedViewCalendarGroupsUseRequestedTimezoneAndNewestFirst(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	engine := &peopleAPIEngine{MockEngine: &querytest.MockEngine{}, groupResult: &query.ExploreGroupResponse{
		Rows: []query.ExploreGroupRow{{Key: "2026-07", Count: 1}}, TotalCount: 2, CacheRevision: "cache-1",
	}}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: &mockStore{}, SavedViewStore: savedview.NewCatalog(st), Engine: engine, Logger: testLogger()})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	for _, dimension := range []string{"month", "year"} {
		t.Run(dimension, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			view := createRunTestView(t, st, dimension, `{"grouping":["`+dimension+`"]}`)
			response, page := runSavedView(t, srv, view.ID, `{"limit":1,"timezone":"America/New_York"}`)
			requirements.Equal(http.StatusOK, response.Code, response.Body.String())
			assertions.Equal("America/New_York", engine.groupRequest.Timezone)
			assertions.Equal(query.SortSpec{Field: "key", Direction: "desc"}, engine.groupRequest.Sort)
			requirements.NotEmpty(page.NextCursor)
			response, _ = runSavedView(t, srv, view.ID, `{"limit":1,"timezone":"America/New_York","cursor":"`+page.NextCursor+`"}`)
			requirements.Equal(http.StatusOK, response.Code, response.Body.String())
			assertions.Equal(1, engine.groupRequest.Page.Offset)
			response, _ = runSavedView(t, srv, view.ID, `{"limit":1,"timezone":"UTC","cursor":"`+page.NextCursor+`"}`)
			assertions.Equal(http.StatusBadRequest, response.Code, response.Body.String())
			response, _ = runSavedView(t, srv, view.ID, `{"limit":1}`)
			requirements.Equal(http.StatusOK, response.Code, response.Body.String())
			assertions.Empty(engine.groupRequest.Timezone, "the engine defaults an omitted timezone to UTC")
		})
	}
}

func TestRunSavedViewExecutesFilesPresentation(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	srv, st := newSavedViewRunTestServer(t)
	view := createRunTestView(t, st, "Attachments", `{"presentation":"files"}`)

	response, page := runSavedView(t, srv, view.ID, `{"limit":1}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	assertions.Equal(string(savedview.ResultFiles), page.ResultKind)
	requirements.Len(page.Files, 1)
	assertions.Equal("newest.pdf", page.Files[0].Filename)
	requirements.NotNil(page.TotalCount)
	assertions.Equal(int64(2), *page.TotalCount)
	assertions.NotEmpty(page.NextCursor)
}

// staleSavedViewStore serves a definition an older binary could have written
// before the store enforced the executable vocabulary.
type staleSavedViewStore struct {
	SavedViewStore

	view store.SavedView
}

func (s *staleSavedViewStore) GetSavedView(context.Context, int64) (*store.SavedView, error) {
	view := s.view
	return &view, nil
}

func TestRunSavedViewRelaysSavedViewAndExploreErrors(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	srv, st := newSavedViewRunTestServer(t)
	view := createRunTestView(t, st, "Everything", `{}`)

	missing, _ := runSavedView(t, srv, view.ID+1, `{}`)
	assertions.Equal(http.StatusNotFound, missing.Code, missing.Body.String())
	assertions.Contains(missing.Body.String(), "saved_view_not_found")

	tooMany, _ := runSavedView(t, srv, view.ID, `{"limit":101}`)
	assertions.Equal(http.StatusBadRequest, tooMany.Code, tooMany.Body.String())
	assertions.Contains(tooMany.Body.String(), "invalid_limit")

	badCursor, _ := runSavedView(t, srv, view.ID, `{"cursor":"not-a-cursor"}`)
	assertions.Equal(http.StatusBadRequest, badCursor.Code, badCursor.Body.String())
	assertions.Contains(badCursor.Body.String(), "invalid_cursor", "Explore errors pass through unchanged")

	srv.savedViewStore = &staleSavedViewStore{view: store.SavedView{
		ID: 1, Name: "Stale", SchemaVersion: 4, CanonicalState: json.RawMessage(`{}`), Revision: 1,
	}}
	stale, _ := runSavedView(t, srv, 1, `{}`)
	assertions.Equal(http.StatusBadRequest, stale.Code, stale.Body.String())
	assertions.Contains(stale.Body.String(), "invalid_saved_view")

	srv.savedViewStore = &staleSavedViewStore{view: store.SavedView{
		ID: 1, Name: "Stale", SchemaVersion: 1, Revision: 1,
		CanonicalState: json.RawMessage(`{"sort":[{"field":"size","direction":"asc"}]}`),
	}}
	bySize, _ := runSavedView(t, srv, 1, `{}`)
	assertions.Equal(http.StatusBadRequest, bySize.Code, bySize.Body.String())
	assertions.Contains(bySize.Body.String(), "sort[0] must be occurred_at desc or asc")
}

func TestRunSavedViewKeepsOldestFirstSort(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	srv, st := newSavedViewRunTestServer(t)
	newestView := createRunTestView(t, st, "Newest", `{}`)
	oldestView := createRunTestView(t, st, "Oldest", `{"sort":[{"field":"occurred_at","direction":"asc"}]}`)

	response, newest := runSavedView(t, srv, newestView.ID, `{}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	response, oldest := runSavedView(t, srv, oldestView.ID, `{}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	requirements.Greater(len(oldest.Rows), 1)
	assertions.True(slices.IsSortedFunc(oldest.Rows, func(a, b query.EntryRow) int {
		return a.OccurredAt.Compare(b.OccurredAt)
	}), "rows run oldest first")
	assertions.Equal(newest.Rows[len(newest.Rows)-1].Key, oldest.Rows[0].Key)
}

func TestRunSavedViewRejectsInvalidStoredDefinitions(t *testing.T) {
	t.Parallel()
	srv, st := newSavedViewRunTestServer(t)
	cases := map[string]string{
		"non-numeric source ID": `{"filters":[{"field":"source","operator":"in","values":["primary"]}]}`,
		"invalid timestamp":     `{"filters":[{"field":"after","operator":"eq","values":["yesterday"]}]}`,
		"semantic empty query":  `{"search_mode":"semantic"}`,
		"semantic blank query":  `{"query":" \t\n ","search_mode":"semantic"}`,
		"hybrid empty query":    `{"search_mode":"hybrid"}`,
		"hybrid blank query":    `{"query":" \t\n ","search_mode":"hybrid"}`,
		"semantic oldest first": `{"query":"invoice","search_mode":"semantic","sort":[{"field":"occurred_at","direction":"asc"}]}`,
	}
	for name, state := range cases {
		t.Run(name, func(t *testing.T) {
			// The store accepts these v1 definitions, as older API versions did.
			view := createRunTestView(t, st, name, state)
			response, _ := runSavedView(t, srv, view.ID, `{}`)
			assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
			var failure apiwire.ErrorResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &failure))
			assert.Equal(t, "invalid_saved_view", failure.Error)
		})
	}
}

// TestSavedViewLifecycleThroughDaemonClient drives the daemon client the MCP
// server embeds against a real API server, store, and explore engine, so the
// revision contract and the run translation are proven on the production
// path rather than on canned responses.
func TestSavedViewLifecycleThroughDaemonClient(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	srv, _ := newSavedViewRunTestServer(t)
	daemon := httptest.NewServer(srv.Router())
	t.Cleanup(daemon.Close)
	client, err := daemonclient.New(daemonclient.Config{
		URL: daemon.URL, AllowInsecure: true, HTTPClient: daemon.Client(), Context: t.Context(),
	})
	requirements.NoError(err)
	ctx := t.Context()

	description := "Quarterly review"
	created, err := client.CreateSavedView(ctx, store.SavedViewInput{
		Name: "Invoices", Description: &description, SchemaVersion: store.CurrentSavedViewSchemaVersion,
		CanonicalState: json.RawMessage(`{"filters":[{"field":"source","operator":"in","values":["1"]}],"presentation":"table"}`),
	})
	requirements.NoError(err)
	assertions.Equal(int64(1), created.Revision)

	_, err = client.CreateSavedView(ctx, store.SavedViewInput{
		Name: "Invoices", SchemaVersion: store.CurrentSavedViewSchemaVersion,
		CanonicalState: json.RawMessage(`{"filters":[{"field":"subject","operator":"eq","values":["x"]}]}`),
	})
	requirements.ErrorIs(err, store.ErrSavedViewInvalidState, "the store's vocabulary is the only one")

	listed, err := client.ListSavedViews(ctx)
	requirements.NoError(err)
	requirements.Len(listed, 1)
	assertions.Equal(created.ID, listed[0].ID)

	name, cleared := "Receipts", ""
	updated, err := client.UpdateSavedView(ctx, created.ID, created.Revision, savedview.Patch{
		Name: &name, Description: &cleared,
	})
	requirements.NoError(err)
	assertions.Equal(int64(2), updated.Revision)
	assertions.Equal("Receipts", updated.Name)
	assertions.Nil(updated.Description, "an empty description clears it")

	_, err = client.UpdateSavedView(ctx, created.ID, created.Revision, savedview.Patch{Name: &name})
	requirements.ErrorIs(err, store.ErrSavedViewRevisionConflict)

	page, err := client.RunSavedView(ctx, created.ID, 10, "", "")
	requirements.NoError(err)
	assertions.Equal("Receipts", page.View.Name)
	assertions.Equal(savedview.ResultEntries, page.ResultKind)
	assertions.Equal(2, page.Returned())
	requirements.NotNil(page.TotalCount)
	assertions.Equal(int64(2), *page.TotalCount)
	assertions.Equal("Newest", page.Rows[0].Title)

	requirements.NoError(client.DeleteSavedView(ctx, created.ID, updated.Revision))
	_, err = client.GetSavedView(ctx, created.ID)
	requirements.ErrorIs(err, store.ErrSavedViewNotFound)
	_, err = client.RunSavedView(ctx, created.ID, 10, "", "")
	requirements.ErrorIs(err, store.ErrSavedViewNotFound)
}

// TestExploreRequestEnumsMatchTheCatalog pins the static struct tags the
// OpenAPI document is generated from to the catalog the store validates
// Saved Views against, so the two cannot drift apart silently.
func TestExploreRequestEnumsMatchTheCatalog(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	enumTag := func(value any, field string) []string {
		structField, ok := reflect.TypeOf(value).FieldByName(field)
		require.True(t, ok, "field %s", field)
		return strings.Split(structField.Tag.Get("enum"), ",")
	}
	assertions.ElementsMatch(explorecatalog.FilterDimensions(), enumTag(ExploreFilter{}, "Dimension"))
	assertions.ElementsMatch(explorecatalog.SearchModes(), enumTag(ExploreHTTPRequest{}, "SearchMode"))
	assertions.ElementsMatch(explorecatalog.Presentations(), enumTag(ExploreHTTPRequest{}, "Presentation"))
	assertions.Equal([]string{explorecatalog.EntrySortField}, enumTag(ExploreSort{}, "Field"))
	assertions.ElementsMatch(explorecatalog.EntrySortDirections(), enumTag(ExploreSort{}, "Direction"))
}

// Semantic search covers active messages only. Its ranked candidates
// cannot provide exact counts for the selected conversations.
func TestRunSavedViewSemanticFilesDeclareDeletionScopeAndOmitScopeCounts(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := newExploreDuckDBFixture(t)
	backend := &fakeVectorBackend{
		active:     &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		searchHits: []vector.Hit{{MessageID: 1, Score: .9, Rank: 1}},
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	st := testutil.NewSQLiteTestStore(t)
	srv := NewServerWithOptions(ServerOptions{
		Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:          &mockStore{messages: []APIMessage{{ID: 1}}, total: 1, stats: &StoreStats{}},
		SavedViewStore: savedview.NewCatalog(st), Engine: engine, HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	view := createRunTestView(t, st, "Semantic files", `{"query":"alpha","search_mode":"semantic","presentation":"files","filters":[{"field":"conversation_scope","operator":"eq","values":["conversation:101"]}]}`)

	response, page := runSavedView(t, srv, view.ID, `{}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	assertions.Equal(string(savedview.ResultFiles), page.ResultKind)
	assertions.Equal("active", page.SearchDeletionScope)
	assertions.NotEmpty(page.CandidateSnapshotID)
	assertions.Empty(page.ScopeCounts)
}

func TestRunSavedViewConversationScope(t *testing.T) {
	t.Parallel()
	srv, st := newSavedViewRunTestServer(t)
	const scope = `{"field":"conversation_scope","operator":"in","values":["source:2","conversation:101","conversation:999","conversation:101"]}`
	view := createRunTestView(t, st, "Mixed", `{"filters":[`+scope+`]}`)
	want := []query.SavedViewScopeCount{{Value: "conversation:101", Count: 1}, {Value: "conversation:999"}, {Value: "source:2", Count: 1}}
	first, page := runSavedView(t, srv, view.ID, `{"limit":1}`)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	assert.JSONEq(t, string(view.CanonicalState), string(page.SavedView.CanonicalState))
	assert.Equal(t, want, page.ScopeCounts)
	require.NotNil(t, page.TotalCount)
	assert.Equal(t, int64(2), *page.TotalCount)
	require.Len(t, page.Rows, 1)
	assert.Equal(t, int64(1), page.Rows[0].SourceID)
	assert.Equal(t, "archive-a@example.com", page.Rows[0].SourceIdentifier)
	assert.Equal(t, "Older", page.Rows[0].Title)
	require.NotEmpty(t, page.NextCursor)
	second, next := runSavedView(t, srv, view.ID, `{"limit":1,"cursor":"`+page.NextCursor+`"}`)
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	assert.NotContains(t, second.Body.String(), "scope_counts")
	require.Len(t, next.Rows, 1)
	assert.Equal(t, int64(2), next.Rows[0].SourceID)
	assert.Equal(t, "archive-b@example.com", next.Rows[0].SourceIdentifier)
	assert.Empty(t, next.NextCursor)

	grouped := createRunTestView(t, st, "Grouped", `{"filters":[`+scope+`],"grouping":["source"]}`)
	resp, groups := runSavedView(t, srv, grouped.ID, `{}`)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.Equal(t, want, groups.ScopeCounts)
	require.Len(t, groups.Groups, 2)
	for _, group := range groups.Groups {
		assert.Equal(t, int64(1), group.Count)
	}

	filesView := createRunTestView(t, st, "Files", `{"filters":[`+scope+`],"presentation":"files"}`)
	resp, files := runSavedView(t, srv, filesView.ID, `{}`)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.Equal(t, want, files.ScopeCounts)
	require.Len(t, files.Files, 1)
	assert.Equal(t, "older.txt", files.Files[0].Filename)

	drill := createRunTestView(t, st, "Drill", `{"filters":[`+scope+`,{"field":"source","operator":"eq","values":["1"]}]}`)
	resp, narrowed := runSavedView(t, srv, drill.ID, `{}`)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	require.Len(t, narrowed.Rows, 1)
	assert.Equal(t, "Older", narrowed.Rows[0].Title)
}

func TestRunSavedViewConversationScopeHidesColdAndDeletedRooms(t *testing.T) {
	t.Parallel()
	srv, st, _ := liveExploreTestServer(t)
	srv.savedViewStore = savedview.NewCatalog(st)
	_, err := st.DB().ExecContext(t.Context(), `INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type,title)
 VALUES(2,1,'private','group_chat','Hidden room'),(3,1,'removed','group_chat','Removed room');
 INSERT INTO messages(source_id,source_message_id,conversation_id,message_type,snippet,sent_at,deleted_at)
 VALUES(1,'secret',2,'slack','Secret content','2026-07-03',NULL),(1,'removed',3,'slack','Removed content','2026-07-04','2026-07-05')`)
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), 1, "private", "cold"))
	view := createRunTestView(t, st, "Hidden IDs", `{"filters":[{"field":"conversation_scope","operator":"in","values":["conversation:2","conversation:3"]}]}`)
	resp, page := runSavedView(t, srv, view.ID, `{}`)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.Empty(t, page.Rows)
	assert.Equal(t, []query.SavedViewScopeCount{{Value: "conversation:2"}, {Value: "conversation:3"}}, page.ScopeCounts)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM messages WHERE conversation_id=3;
 DELETE FROM conversations WHERE id=3;
 INSERT INTO conversations(source_id,source_conversation_id,conversation_type) VALUES(1,'replacement','group_chat');
 INSERT INTO messages(source_id,source_message_id,conversation_id,message_type,snippet,sent_at)
 VALUES(1,'new',last_insert_rowid(),'slack','Unrelated content','2026-07-06')`)
	require.NoError(t, err)
	resp, page = runSavedView(t, srv, view.ID, `{}`)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.Empty(t, page.Rows)
	assert.Equal(t, []query.SavedViewScopeCount{{Value: "conversation:2"}, {Value: "conversation:3"}}, page.ScopeCounts)
}

func TestConversationScopeFilterValidation(t *testing.T) {
	t.Parallel()
	srv, _ := newSavedViewRunTestServer(t)
	for _, filters := range []string{
		`{"field":"conversation_scope","operator":"in","values":["source:1","conversation:0"]}`,
		`{"field":"conversation_scope","operator":"eq","values":["source:1"]},{"field":"conversation_scope","operator":"eq","values":["conversation:103"]}`,
	} {
		resp := postExploreJSON(t, srv, savedViewsPath, `{"name":"Bad scope","schema_version":2,"canonical_state":{"filters":[`+filters+`]}}`)
		assert.Equal(t, http.StatusBadRequest, resp.Code, resp.Body.String())
		assert.Contains(t, resp.Body.String(), "invalid_saved_view")
	}
}
