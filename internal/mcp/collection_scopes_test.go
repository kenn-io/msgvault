package mcp

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/mcptest"
	"go.kenn.io/msgvault/internal/mcp/searchapi"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type collectionTestEngine struct {
	query.Engine

	collections []query.CollectionScope
	listCalls   int
}

func (e *collectionTestEngine) ListCollectionScopes(context.Context) ([]query.CollectionScope, error) {
	e.listCalls++
	return e.collections, nil
}

func (e *collectionTestEngine) GetCollectionScope(_ context.Context, name string) (query.CollectionScope, error) {
	for _, scope := range e.collections {
		if scope.Name == name {
			return scope, nil
		}
	}
	return query.CollectionScope{}, store.ErrCollectionNotFound
}

func TestCollectionScopesFilterRealMessageReads(t *testing.T) {
	assertions := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	other, err := f.Store.GetOrCreateSource("imap", "other@example.test")
	require.NoError(err)
	first := f.NewMessage().WithSubject("collection fixture").WithSentAt(time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)).Create(t, f.Store)
	convID, err := f.Store.EnsureConversation(t.Context(), other.ID, "other-thread", "Other Thread")
	require.NoError(err)
	second := storetest.NewMessage(other.ID, convID).WithSourceMessageID("other").WithSubject("collection fixture").Create(t, f.Store)
	e := &collectionTestEngine{Engine: query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()), collections: []query.CollectionScope{{Name: "one", SourceIDs: []int64{f.Source.ID}}, {Name: "empty", SourceIDs: []int64{}}, {Name: "both", SourceIDs: []int64{f.Source.ID, other.ID}}}}
	local := newTestHandlers(e.Engine)
	_, err = local.resolveReadSelection(t.Context(), "", map[string]any{"source_id": float64(other.ID)})
	require.NoError(err)
	_, err = local.resolveReadSelection(t.Context(), "", map[string]any{"source_id": float64(99999)})
	require.ErrorContains(err, "source not found: 99999")
	h := newTestHandlers(e)
	for _, tc := range []struct {
		name string
		want []int64
	}{{"one", []int64{first}}, {"empty", nil}, {"both", []int64{first, second}}} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			got := mcptest.RunTool[listMessagesResponse](t, ToolListMessages, h.listMessages, map[string]any{"collection": tc.name})
			ids := make([]int64, 0, len(got.Data))
			for _, m := range got.Data {
				ids = append(ids, m.ID)
			}
			assert.ElementsMatch(tc.want, ids)
			found := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, ToolSearchMetadata, h.searchMetadata, map[string]any{"query": "subject:collection", "collection": tc.name})
			ids = ids[:0]
			for _, m := range found.Data {
				ids = append(ids, m.ID)
			}
			assert.ElementsMatch(tc.want, ids)
		})
	}
	_, err = h.resolveReadSelection(t.Context(), "account", map[string]any{"collection": "one"})
	require.ErrorContains(err, "mutually exclusive")
	_, err = h.resolveReadSelection(t.Context(), "", map[string]any{"collection": ""})
	require.ErrorContains(err, "collection name is required")
	_, err = h.resolveReadSelection(t.Context(), "", map[string]any{"collection": "missing"})
	require.ErrorContains(err, "collection not found")
	for _, tc := range []struct {
		id         int64
		collection string
		denied     bool
	}{{first, "one", false}, {second, "one", true}, {first, "empty", true}} {
		got := mcptest.CallToolDirect(t, ToolGetMessage, h.getMessage, map[string]any{"id": float64(tc.id), "collection": tc.collection})
		assertions.Equal(tc.denied, got.IsError)
		if tc.denied {
			assertions.Contains(mcptest.ResultText(t, got), "message not found")
		}
	}
	body := mcptest.RunToolExpectError(t, ToolSearchMessageBodies, h.searchMessageBodies, map[string]any{"query": "fixture", "collection": "both"})
	assertions.Contains(mcptest.ResultText(t, body), "collection contains multiple sources")
	unscoped := mcptest.RunTool[aggregateResponse](t, ToolAggregate, h.aggregate, map[string]any{"group_by": "time"})
	assertions.NotEmpty(unscoped.Data)
	empty := mcptest.RunTool[aggregateResponse](t, ToolAggregate, h.aggregate, map[string]any{"group_by": "time", "collection": "empty"})
	assertions.Empty(empty.Data)
	assertions.Zero(e.listCalls)
	listed := mcptest.RunTool[messageCollectionsResponse](t, ToolListMessageCollections, h.listMessageCollections, map[string]any{})
	assertions.ElementsMatch([]messageCollection{
		{Name: "one", SourceIDs: []int64{f.Source.ID}},
		{Name: "empty", SourceIDs: []int64{}},
		{Name: "both", SourceIDs: []int64{f.Source.ID, other.ID}},
	}, listed.Collections)
}

func TestCollectionCatalogAvailability(t *testing.T) {
	e := &collectionTestEngine{Engine: query.NewSQLiteEngine(nil), collections: []query.CollectionScope{{Name: "empty", SourceIDs: []int64{}}}}
	searcher := mcptest.HybridSearcherFunc(func(context.Context, searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
		return &searchapi.HybridSearchResult{}, nil
	})
	for _, tc := range []struct {
		name      string
		opts      ServeOptions
		available bool
		delegated bool
	}{
		{"owner", ServeOptions{Engine: e, CollectionScopesAvailable: true, HybridSearcher: searcher}, true, false},
		{"older daemon", ServeOptions{Engine: e, HybridSearcher: searcher}, false, false},
		{"no lister", ServeOptions{Engine: &querytest.MockEngine{}, CollectionScopesAvailable: true, HybridSearcher: searcher}, false, false},
		{"delegated", ServeOptions{Engine: e, CollectionScopesAvailable: true, HybridSearcher: searcher, DelegatedOnly: true, GrantPermissions: []string{string(agentgrant.PermissionSearchRead), string(agentgrant.PermissionMessageRead)}}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			tools := toolsByName(t, rawListTools(t, tc.opts, false))
			if tc.available {
				assert.Contains(tools, ToolListMessageCollections)
			} else {
				assert.NotContains(tools, ToolListMessageCollections)
			}
			names := []string{ToolAggregate, ToolGetMessage, ToolListMessages, ToolSearchMessageBodies, ToolSearchMessages, ToolSearchMetadata}
			if !tc.delegated {
				names = append(names, ToolSemanticSearchMessages)
			}
			for _, name := range names {
				require.Contains(tools, name)
				if tc.available {
					assert.Contains(toolPropertyNames(t, tools[name]), "collection", name)
				} else {
					assert.NotContains(toolPropertyNames(t, tools[name]), "collection", name)
				}
			}
		})
	}
}

func TestSemanticCollectionForwardedToHybridSearcher(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	e := &collectionTestEngine{Engine: &querytest.MockEngine{}, collections: []query.CollectionScope{{Name: "empty", SourceIDs: []int64{}}, {Name: "many", SourceIDs: []int64{42, 43}}}}
	h := newTestHandlers(e)
	calls := 0
	h.hybridSearcher = mcptest.HybridSearcherFunc(func(_ context.Context, req searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
		require.Less(calls, 3)
		assert.Equal([]string{"many", "many", "empty"}[calls], req.Collection)
		calls++
		return &searchapi.HybridSearchResult{}, nil
	})
	mcptest.RunTool[searchMessageBodiesResponse](t, ToolSemanticSearchMessages, h.semanticSearchMessages, map[string]any{"query": "fixture", "collection": "many"})
	mcptest.RunTool[searchMessageBodiesResponse](t, ToolSearchMessages, h.searchMessages, map[string]any{"query": "fixture", "mode": "hybrid", "collection": "many"})
	mcptest.RunTool[searchMessageBodiesResponse](t, ToolSemanticSearchMessages, h.semanticSearchMessages, map[string]any{"query": "fixture", "collection": "empty"})
	assert.Equal(3, calls)
	result, err := h.semanticSearchMessages(t.Context(), contract.Request{Arguments: map[string]any{"query": "subject:fixture", "collection": "empty"}})
	require.NoError(err)
	assert.True(result.IsError)
	assert.Contains(mcptest.ResultText(t, result), "missing_free_text")
	assert.Equal(3, calls)
}

func TestSearchMessagesForwardsSourceID(t *testing.T) {
	h := newTestHandlers(&querytest.MockEngine{})
	h.hybridSearcher = mcptest.HybridSearcherFunc(func(_ context.Context, req searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
		assert.Equal(t, new(int64(7)), req.SourceID)
		return &searchapi.HybridSearchResult{}, nil
	})
	args := map[string]any{"query": "plan", "mode": "hybrid", "source_id": float64(7)}
	mcptest.RunTool[searchMessageBodiesResponse](t, ToolSearchMessages, h.searchMessages, args)
	mcptest.RunTool[searchMessageBodiesResponse](t, ToolSemanticSearchMessages, h.semanticSearchMessages, args)
	h.similarSearcher = mcptest.SimilarSearcherFunc(func(_ context.Context, req searchapi.SimilarSearchRequest) (*searchapi.SimilarSearchResult, error) {
		assert.Equal(t, new(int64(7)), req.SourceID)
		return &searchapi.SimilarSearchResult{}, nil
	})
	mcptest.RunTool[similarResponse](t, ToolFindSimilarMessages, h.findSimilarMessages, map[string]any{"message_id": float64(1), "source_id": float64(7)})
}

func TestCollectionScopesThroughDaemonAndSDK(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	first, firstID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "first@example.test", "first", "first alpine fixture", "alpine body")
	require.NoError(err)
	second, secondID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "second@example.test", "second", "other alpine fixture", "alpine body")
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET sent_at = ? WHERE id IN (?, ?)"), "2025-01-01T00:00:00Z", firstID, secondID)
	require.NoError(err)
	_, err = st.CreateCollection("selected", "", []int64{first.ID})
	require.NoError(err)
	_, err = st.CreateCollection("empty", "", []int64{second.ID})
	require.NoError(err)
	require.NoError(st.RemoveSourcesFromCollection("empty", []int64{second.ID}))
	_, err = st.CreateCollection("both", "", []int64{first.ID, second.ID})
	require.NoError(err)

	cfg := &config.Config{Server: config.ServerConfig{APIKey: "owner"}}
	cfg.Data.DataDir = t.TempDir()
	server := httptest.NewServer(api.NewServerWithOptions(api.ServerOptions{
		Config: cfg,
		Store:  st,
		Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()),
		Logger: slog.New(slog.DiscardHandler),
	}).Router())
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, APIKey: "owner", AllowInsecure: true})
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })

	engine := daemonclient.NewEngineAdapter(client)
	session := task5ConnectClient(t, ServeOptions{Engine: engine, CollectionScopesAvailable: true}, false)

	callJSON := func(name string, args map[string]any, dst any) {
		t.Helper()
		res, callErr := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
		require.NoError(callErr, name)
		require.False(res.IsError, "%s returned error: %v", name, res.Content)
		raw, marshalErr := json.Marshal(res.StructuredContent)
		require.NoError(marshalErr, name)
		require.NoError(json.Unmarshal(raw, dst), name)
	}

	for _, name := range []string{ToolSearchMetadata, ToolSearchMessages, ToolListMessages} {
		args := map[string]any{"source_id": second.ID}
		if name != ToolListMessages {
			args["query"] = "subject:alpine"
		}
		var page mcptest.PaginatedSearchMessages
		callJSON(name, args, &page)
		require.Len(page.Data, 1, name)
		assert.Equal(secondID, page.Data[0].ID, name)
	}
	var body searchMessageBodiesResponse
	callJSON(ToolSearchMessageBodies, map[string]any{"query": "alpine", "source_id": second.ID}, &body)
	require.Len(body.Data, 1)
	assert.Equal(secondID, body.Data[0].ID)
	var counts aggregateResponse
	callJSON(ToolAggregate, map[string]any{"group_by": "time", "source_id": second.ID}, &counts)
	require.Len(counts.Data, 1)
	assert.Equal(int64(1), counts.Data[0].Count)

	var listed messageCollectionsResponse
	callJSON(ToolListMessageCollections, map[string]any{}, &listed)
	assert.ElementsMatch([]messageCollection{
		{Name: "selected", SourceIDs: []int64{first.ID}},
		{Name: "empty", SourceIDs: []int64{}},
		{Name: "both", SourceIDs: []int64{first.ID, second.ID}},
	}, listed.Collections)

	for _, tc := range []struct {
		collection string
		want       []int64
	}{
		{"selected", []int64{firstID}},
		{"empty", nil},
		{"both", []int64{firstID, secondID}},
	} {
		var listResp listMessagesResponse
		callJSON(ToolListMessages, map[string]any{"collection": tc.collection}, &listResp)
		listIDs := make([]int64, 0, len(listResp.Data))
		for _, m := range listResp.Data {
			listIDs = append(listIDs, m.ID)
		}
		assert.ElementsMatch(tc.want, listIDs, "list_messages %s", tc.collection)

		var searchResp mcptest.PaginatedSearchMessages
		callJSON(ToolSearchMetadata, map[string]any{"query": "subject:alpine", "collection": tc.collection}, &searchResp)
		searchIDs := make([]int64, 0, len(searchResp.Data))
		for _, m := range searchResp.Data {
			searchIDs = append(searchIDs, m.ID)
		}
		assert.ElementsMatch(tc.want, searchIDs, "search_metadata %s", tc.collection)

		var aggResp aggregateResponse
		callJSON(ToolAggregate, map[string]any{"group_by": "time", "collection": tc.collection}, &aggResp)
		if len(tc.want) == 0 {
			assert.Empty(aggResp.Data, "aggregate %s", tc.collection)
		} else {
			require.Len(aggResp.Data, 1, "aggregate %s", tc.collection)
			assert.Equal(int64(len(tc.want)), aggResp.Data[0].Count, "aggregate %s", tc.collection)
		}
	}

	for _, tc := range []struct {
		collection string
		want       []int64
	}{
		{"selected", []int64{firstID}},
		{"empty", nil},
	} {
		var bodyResp searchMessageBodiesResponse
		callJSON(ToolSearchMessageBodies, map[string]any{"query": "alpine", "collection": tc.collection}, &bodyResp)
		bodyIDs := make([]int64, 0, len(bodyResp.Data))
		for _, m := range bodyResp.Data {
			bodyIDs = append(bodyIDs, m.ID)
		}
		assert.ElementsMatch(tc.want, bodyIDs, "search_message_bodies %s", tc.collection)
	}

	callErrorText := func(sess *sdkmcp.ClientSession, name string, args map[string]any) string {
		t.Helper()
		res, callErr := sess.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
		require.NoError(callErr, name)
		require.True(res.IsError, "%s expected tool error", name)
		require.NotEmpty(res.Content, name)
		text, ok := res.Content[0].(*sdkmcp.TextContent)
		require.True(ok, "%s expected text error content", name)
		return text.Text
	}

	assert.Contains(callErrorText(session, ToolListMessages, map[string]any{"source_id": 99999}), "source not found: 99999")
	for _, key := range []string{"account", "collection"} {
		assert.Contains(callErrorText(session, ToolListMessages, map[string]any{"source_id": second.ID, key: "selected"}), "mutually exclusive")
	}
	assert.Contains(callErrorText(session, ToolSearchMessageBodies, map[string]any{"query": "alpine", "collection": "both"}), "collection contains multiple sources")

	for _, tc := range []struct {
		id         int64
		collection string
		denied     bool
	}{
		{firstID, "selected", false},
		{secondID, "selected", true},
		{firstID, "empty", true},
	} {
		got, callErr := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
			Name:      ToolGetMessage,
			Arguments: map[string]any{"id": tc.id, "collection": tc.collection},
		})
		require.NoError(callErr)
		assert.Equal(tc.denied, got.IsError, "get_message %d %s", tc.id, tc.collection)
	}

	assert.Contains(callErrorText(session, ToolListMessages, map[string]any{"collection": store.DefaultCollectionName}), "collection not found")

	olderSession := task5ConnectClient(t, ServeOptions{Engine: engine, CollectionScopesAvailable: false}, false)
	assert.Contains(callErrorText(olderSession, ToolListMessages, map[string]any{"collection": "selected"}), "collection")
}

func TestStageDeletionSourceID(t *testing.T) {
	f := storetest.New(t)
	other, err := f.Store.GetOrCreateSource("msmail", f.Source.Identifier)
	require.NoError(t, err)
	conv, err := f.Store.EnsureConversation(t.Context(), other.ID, "other", "Other")
	require.NoError(t, err)
	sent := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)
	f.NewMessage().WithSourceMessageID("chosen").WithSentAt(sent).Create(t, f.Store)
	storetest.NewMessage(other.ID, conv).WithSourceMessageID("other").WithSentAt(sent).Create(t, f.Store)

	saver := &captureDeletionManifestSaver{}
	session := task5ConnectClient(t, ServeOptions{Engine: query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()), ManifestSaver: saver, DataDir: t.TempDir()}, true)
	for _, tc := range []struct {
		args    map[string]any
		wantErr string
	}{
		{map[string]any{"after": "2024-01-01", "account": f.Source.Identifier}, "stage_deletion"},
		{map[string]any{"after": "2024-01-01", "account": f.Source.Identifier, "source_id": f.Source.ID}, "mutually exclusive"},
		{map[string]any{"after": "2024-01-01", "source_id": 99999}, "source not found"},
		{map[string]any{"after": "2024-01-01", "source_id": f.Source.ID}, ""},
		{map[string]any{"query": "after:2024-01-01", "source_id": f.Source.ID}, ""},
	} {
		saver.manifest = nil
		res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: ToolStageDeletion, Arguments: tc.args})
		require.NoError(t, err)
		if tc.wantErr != "" {
			require.True(t, res.IsError)
			require.NotEmpty(t, res.Content)
			text, ok := res.Content[0].(*sdkmcp.TextContent)
			require.True(t, ok, "expected text error content")
			assert.Contains(t, text.Text, tc.wantErr)
			assert.Nil(t, saver.manifest)
			continue
		}
		require.False(t, res.IsError, "%v", res.Content)
		require.NotNil(t, saver.manifest)
		assert.Equal(t, []string{"chosen"}, saver.manifest.GmailIDs)
	}
}
