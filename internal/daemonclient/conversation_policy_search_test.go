package daemonclient

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
)

func TestConversationPolicyIncludeColdRemoteRoundTrip(t *testing.T) {
	calls := 0
	s := newGeneratedClientAdapterStore(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		q := search.ParseOR(r.URL.Query().Get("q"))
		assert.True(t, q.IncludeCold)
		assert.Len(t, q.Alternatives, 2)
		writeJSONResponse(t, w, map[string]any{"query": r.URL.Query().Get("q"), "count": 0, "has_more": false, "messages": []any{}})
	})
	_, err := NewEngineAdapter(s).Search(t.Context(), search.ParseOR("subject:needle | subject:other include:cold"), 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
}

func TestConversationPolicyIncludeColdNeverReranksCold(t *testing.T) {
	calls := 0
	s := newGeneratedClientAdapterStore(t, func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(http.StatusInternalServerError) })
	e := NewEngineAdapter(s)
	_, err := e.SearchSemanticMessages(t.Context(), query.SemanticMessageSearchRequest{Query: "needle include:cold"})
	require.ErrorContains(t, err, "use Fast or Deep search with include:cold")
	require.ErrorIs(t, err, query.ErrSemanticSearchRefused)
	assert.Zero(t, calls)
}

func TestSemanticSearchRefusalsWrapTheSharedSentinel(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request query.SemanticMessageSearchRequest
		message string
	}{
		{
			name:    "multi-account scope",
			request: query.SemanticMessageSearchRequest{Query: "needle", Filter: query.MessageFilter{SourceIDs: []int64{1, 2}}},
			message: "multi-account source scope",
		},
		{
			name:    "display-name scope",
			request: query.SemanticMessageSearchRequest{Query: "needle", Filter: query.MessageFilter{SenderName: "Alice"}},
			message: "display-name or empty-value scope",
		},
		{
			name:    "blank query",
			request: query.SemanticMessageSearchRequest{Query: "  "},
			message: "requires a query",
		},
		{
			name:    "operators only",
			request: query.SemanticMessageSearchRequest{Query: "from:alice@example.com"},
			message: "requires free text",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			s := newGeneratedClientAdapterStore(t, func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(http.StatusInternalServerError) })

			_, err := NewEngineAdapter(s).SearchSemanticMessages(t.Context(), tc.request)

			require.ErrorIs(t, err, query.ErrSemanticSearchRefused)
			require.ErrorContains(t, err, tc.message)
			assert.Zero(t, calls)
		})
	}
}
