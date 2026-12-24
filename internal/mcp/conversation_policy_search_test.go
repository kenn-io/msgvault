package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/mcp/mcptest"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/mcp/searchapi"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/search"
)

func TestConversationPolicyIncludeColdNeverReranksCold(t *testing.T) {
	calls := 0
	h := newTestHandlers(&querytest.MockEngine{})
	h.HybridSearcher = mcptest.HybridSearcherFunc(func(context.Context, searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
		calls++
		return &searchapi.HybridSearchResult{}, nil
	})
	r := mcptest.RunToolExpectError(t, "semantic_search_messages", h.SemanticSearchMessages, map[string]any{"query": "needle include:cold"})
	assert.Contains(t, mcptest.ResultText(t, r), "lexical")
	assert.Zero(t, calls)
}

func TestConversationPolicyIncludeColdRemoteRoundTrip(t *testing.T) {
	calls := 0
	engine := &querytest.MockEngine{SearchFastWithStatsFunc: func(_ context.Context, q *search.Query, _ string, _ query.MessageFilter, _ query.ViewType, _, _ int) (*query.SearchFastResult, error) {
		calls++
		assert.True(t, q.IncludeCold)
		assert.Len(t, q.Alternatives, 2)
		return &query.SearchFastResult{Messages: []query.MessageSummary{}, TotalCount: 0}, nil
	}}
	h := newTestHandlers(engine)
	mcptest.RunTool[messages.SearchMetadataResponse](t, "search_metadata", h.SearchMetadata, map[string]any{"query": "subject:needle | subject:other include:cold"})
	assert.Equal(t, 1, calls)
}
