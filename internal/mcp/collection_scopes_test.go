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
	"go.kenn.io/msgvault/internal/mcp/messages"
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
	h := newTestHandlers(e)
	for _, tc := range []struct {
		name string
		want []int64
	}{{"one", []int64{first}}, {"empty", nil}, {"both", []int64{first, second}}} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			got := mcptest.RunTool[messages.ListMessagesResponse](t, messages.ToolListMessages, h.ListMessages, map[string]any{"collection": tc.name})
			ids := make([]int64, 0, len(got.Data))
			for _, m := range got.Data {
				ids = append(ids, m.ID)
			}
			assert.ElementsMatch(tc.want, ids)
			found := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, messages.ToolSearchMetadata, h.SearchMetadata, map[string]any{"query": "subject:collection", "collection": tc.name})
			ids = ids[:0]
			for _, m := range found.Data {
				ids = append(ids, m.ID)
			}
			assert.ElementsMatch(tc.want, ids)
		})
	}
	_, err = h.ResolveReadSelection(t.Context(), "account", map[string]any{"collection": "one"})
	require.ErrorContains(err, "mutually exclusive")
	_, err = h.ResolveReadSelection(t.Context(), "", map[string]any{"collection": ""})
	require.ErrorContains(err, "collection name is required")
	_, err = h.ResolveReadSelection(t.Context(), "", map[string]any{"collection": "missing"})
	require.ErrorContains(err, "collection not found")
	for _, tc := range []struct {
		id         int64
		collection string
		denied     bool
	}{{first, "one", false}, {second, "one", true}, {first, "empty", true}} {
		got := mcptest.CallToolDirect(t, messages.ToolGetMessage, h.GetMessage, map[string]any{"id": float64(tc.id), "collection": tc.collection})
		assertions.Equal(tc.denied, got.IsError)
		if tc.denied {
			assertions.Contains(mcptest.ResultText(t, got), "message not found")
		}
	}
	body := mcptest.RunToolExpectError(t, messages.ToolSearchMessageBodies, h.SearchMessageBodies, map[string]any{"query": "fixture", "collection": "both"})
	assertions.Contains(mcptest.ResultText(t, body), "collection contains multiple sources")
	unscoped := mcptest.RunTool[messages.AggregateResponse](t, messages.ToolAggregate, h.Aggregate, map[string]any{"group_by": "time"})
	assertions.NotEmpty(unscoped.Data)
	empty := mcptest.RunTool[messages.AggregateResponse](t, messages.ToolAggregate, h.Aggregate, map[string]any{"group_by": "time", "collection": "empty"})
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
			names := []string{messages.ToolAggregate, messages.ToolGetMessage, messages.ToolListMessages, messages.ToolSearchMessageBodies, messages.ToolSearchMessages, messages.ToolSearchMetadata}
			if !tc.delegated {
				names = append(names, messages.ToolSemanticSearchMessages)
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
	h.HybridSearcher = mcptest.HybridSearcherFunc(func(_ context.Context, req searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
		require.Less(calls, 3)
		assert.Equal([]string{"many", "many", "empty"}[calls], req.Collection)
		calls++
		return &searchapi.HybridSearchResult{}, nil
	})
	mcptest.RunTool[messages.SearchMessageBodiesResponse](t, messages.ToolSemanticSearchMessages, h.SemanticSearchMessages, map[string]any{"query": "fixture", "collection": "many"})
	mcptest.RunTool[messages.SearchMessageBodiesResponse](t, messages.ToolSearchMessages, h.SearchMessages, map[string]any{"query": "fixture", "mode": "hybrid", "collection": "many"})
	mcptest.RunTool[messages.SearchMessageBodiesResponse](t, messages.ToolSemanticSearchMessages, h.SemanticSearchMessages, map[string]any{"query": "fixture", "collection": "empty"})
	assert.Equal(3, calls)
	result, err := h.SemanticSearchMessages(t.Context(), contract.Request{Arguments: map[string]any{"query": "subject:fixture", "collection": "empty"}})
	require.NoError(err)
	assert.True(result.IsError)
	assert.Contains(mcptest.ResultText(t, result), "missing_free_text")
	assert.Equal(3, calls)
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
		var listResp messages.ListMessagesResponse
		callJSON(messages.ToolListMessages, map[string]any{"collection": tc.collection}, &listResp)
		listIDs := make([]int64, 0, len(listResp.Data))
		for _, m := range listResp.Data {
			listIDs = append(listIDs, m.ID)
		}
		assert.ElementsMatch(tc.want, listIDs, "list_messages %s", tc.collection)

		var searchResp mcptest.PaginatedSearchMessages
		callJSON(messages.ToolSearchMetadata, map[string]any{"query": "subject:alpine", "collection": tc.collection}, &searchResp)
		searchIDs := make([]int64, 0, len(searchResp.Data))
		for _, m := range searchResp.Data {
			searchIDs = append(searchIDs, m.ID)
		}
		assert.ElementsMatch(tc.want, searchIDs, "search_metadata %s", tc.collection)

		var aggResp messages.AggregateResponse
		callJSON(messages.ToolAggregate, map[string]any{"group_by": "time", "collection": tc.collection}, &aggResp)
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
		var bodyResp messages.SearchMessageBodiesResponse
		callJSON(messages.ToolSearchMessageBodies, map[string]any{"query": "alpine", "collection": tc.collection}, &bodyResp)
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

	assert.Contains(callErrorText(session, messages.ToolSearchMessageBodies, map[string]any{"query": "alpine", "collection": "both"}), "collection contains multiple sources")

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
			Name:      messages.ToolGetMessage,
			Arguments: map[string]any{"id": tc.id, "collection": tc.collection},
		})
		require.NoError(callErr)
		assert.Equal(tc.denied, got.IsError, "get_message %d %s", tc.id, tc.collection)
	}

	assert.Contains(callErrorText(session, messages.ToolListMessages, map[string]any{"collection": store.DefaultCollectionName}), "collection not found")

	olderSession := task5ConnectClient(t, ServeOptions{Engine: engine, CollectionScopesAvailable: false}, false)
	assert.Contains(callErrorText(olderSession, messages.ToolListMessages, map[string]any{"collection": "selected"}), "collection")
}
