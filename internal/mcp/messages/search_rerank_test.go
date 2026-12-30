package messages

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/searchapi"
	"go.kenn.io/msgvault/internal/query/querytest"
)

type rerankHybridSearcherStub struct {
	lastReq searchapi.HybridSearchRequest
	result  *searchapi.HybridSearchResult
	err     error
}

func (s *rerankHybridSearcherStub) SearchHybrid(_ context.Context, req searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
	s.lastReq = req
	if s.err != nil {
		return nil, s.err
	}
	return s.result, nil
}

func TestSemanticSearchMCPForwardsRerankAndTranslatesUnavailable(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	score := 0.91
	stub := &rerankHybridSearcherStub{
		result: &searchapi.HybridSearchResult{
			Hits: []searchapi.HybridSearchHit{{ID: 7, RerankScore: &score}},
			Timings: searchapi.HybridSearchTimings{
				QueryEmbeddingMS: 5, RetrievalMS: 8, HydrationMS: 2, RerankMS: 42,
			},
			Rerank: &searchapi.HybridRerank{Applied: true, Model: "cohere/rerank-4-pro", Candidates: 10},
		},
	}
	h := &Handlers{
		Engine:         &querytest.MockEngine{},
		HybridSearcher: stub,
	}

	res, err := h.SemanticSearchMessages(t.Context(), contract.Request{
		Arguments: map[string]any{"query": "invoice", "mode": "hybrid", "explain": true, "rerank": true},
	})
	require.NoError(err)
	require.False(res.IsError)
	require.NotNil(stub.lastReq.Rerank)
	assert.True(*stub.lastReq.Rerank)

	var body map[string]any
	require.NoError(json.Unmarshal([]byte(res.Text), &body))
	rerankMeta, ok := body["rerank"].(map[string]any)
	require.True(ok)
	assert.Equal(true, rerankMeta["applied"])
	assert.Equal("cohere/rerank-4-pro", rerankMeta["model"])

	// Daemon returning rerank_unavailable becomes an actionable MCP tool error, not internal error.
	stub.err = &daemonclient.APIError{Status: http.StatusServiceUnavailable, Code: "rerank_unavailable", Message: "not configured"}
	res, err = h.SemanticSearchMessages(t.Context(), contract.Request{
		Arguments: map[string]any{"query": "invoice", "mode": "hybrid", "rerank": true},
	})
	require.NoError(err)
	assert.True(res.IsError)
	assert.Contains(res.Text, "rerank_unavailable")
}
