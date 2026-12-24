package mcp

import (
	"context"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/msgvault/internal/mcp/mcptest"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

func TestUnattributedAccountNarrowsTextQueries(t *testing.T) {
	assert := assert.New(t)
	source := int64(1)
	var bodyQuery, fastQuery *search.Query
	engine := &querytest.MockEngine{
		Accounts: []query.AccountInfo{{ID: 1, Identifier: "alice@example.com", SourceType: "gmail"}},
		SearchMessageBodiesFunc: func(_ context.Context, q *search.Query, _, _ int) ([]query.MessageSummary, error) {
			bodyQuery = q
			return nil, nil
		},
		GetDeletionTargetsBySearchBoundedFunc: func(_ context.Context, q *search.Query, filter query.MessageFilter, _ query.DeletionSearchMode, _ int) ([]query.DeletionTarget, int, error) {
			assert.Empty(filter.AccountScopes)
			assert.Equal(&source, filter.SourceID)
			fastQuery = q
			return []query.DeletionTarget{{MessageID: 100, SourceID: 1, SourceType: "gmail", SourceIdentifier: "alice@example.com", SourceMessageID: "m100"}}, 1, nil
		},
	}
	h := &handlers{
		Handlers: messages.Handlers{Engine: engine},
		dataDir:  t.TempDir(),
	}
	key := store.VirtualUnattributedKey(1)

	mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_message_bodies", h.SearchMessageBodies, map[string]any{"query": "invoice", "account": key})
	mcptest.RunTool[stageDeletionResponse](t, "stage_deletion", h.stageDeletion, map[string]any{"query": "invoice", "account": key})

	want := []search.AccountScope{{SourceID: &source, Unattributed: true}}
	if assert.NotNil(bodyQuery) {
		assert.Equal(want, bodyQuery.AccountScopes)
	}
	if assert.NotNil(fastQuery) {
		assert.Equal(want, fastQuery.AccountScopes)
	}
}
