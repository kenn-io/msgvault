package mcp

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/mcptest"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestMediaSearchMCPDaemonRoundTrip(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Parallel()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/api/v1/media/search", r.URL.Path)
		if r.URL.Query().Get("limit") == "101" {
			assert.Empty(r.URL.Query().Get("person_id"))
			assert.Equal("from_person", r.URL.Query().Get("direction"))
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_media_search","message":"invalid media search"}`))
			return
		}
		assert.Equal("7", r.URL.Query().Get("person_id"))
		assert.Equal([]string{"from_person"}, r.URL.Query()["direction"])
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("q") == "project decision" {
			assert.Equal("semantic", r.URL.Query().Get("mode"))
			_, _ = w.Write([]byte(`{"actual_mode":"semantic","degradations":[],"coverage":{"state":"complete","binding_required":true,"scoped_documents":1,"complete_documents":1},"pending_occurrences":0,"unavailable_occurrences":0,"attribution_unavailable":0,"partial":false,"truncated":false,"results":[{"message_id":21,"conversation_id":12,"attachment_id":23,"origin":"generated","excerpt":"we settled the decision"}],"attachments":{"requested_mode":"semantic","actual_mode":"semantic","coverage":{"state":"complete","binding_required":true,"scoped_documents":1,"complete_documents":1},"partial":false,"degradations":[],"truncated":false,"results":[{"message_id":11,"conversation_id":12,"attachment_id":13,"filename":"notes.pdf","containing_title":"Planning","excerpt":""}]}}`))
			return
		}
		assert.Equal("quarterly numbers", r.URL.Query().Get("q"))
		assert.Equal("lexical", r.URL.Query().Get("mode"))
		_, _ = w.Write([]byte(`{"actual_mode":"lexical","degradations":[],"coverage":{"binding_required":false,"scoped_documents":1,"complete_documents":1,"state":"complete"},"pending_occurrences":0,"unavailable_occurrences":0,"attribution_unavailable":0,"partial":false,"truncated":false,"results":[{"message_id":11,"conversation_id":12,"attachment_id":13,"origin":"supplied","excerpt":"quarterly numbers"}]}`))
	}))
	t.Cleanup(daemon.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: daemon.URL, AllowInsecure: true, HTTPClient: daemon.Client()})
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	h := &handlers{mediaSearcher: client}
	response := mcptest.RunTool[generated.MediaSearchResponse](t, ToolSearchMedia, h.searchMedia, map[string]any{"query": "quarterly numbers", "person_id": float64(7), "directions": []any{"from_person"}})
	require.Len(response.Results, 1)
	assert.Equal(int64(11), response.Results[0].MessageID)
	assert.Equal(generated.MediaSearchResultOriginSupplied, response.Results[0].Origin)
	semantic := mcptest.RunTool[generated.MediaSearchResponse](t, ToolSearchMedia, h.searchMedia, map[string]any{"query": "project decision", "person_id": float64(7), "directions": []any{"from_person"}, "mode": "semantic"})
	assert.Equal("semantic", semantic.ActualMode)
	require.Len(semantic.Results, 1)
	assert.Equal(int64(21), semantic.Results[0].MessageID)
	require.NotNil(semantic.Attachments)
	require.Len(semantic.Attachments.Results, 1)
	assert.Empty(semantic.Attachments.Results[0].Excerpt)
	tools := toolsByName(t, rawListTools(t, ServeOptions{MediaSearcher: client}, false))
	assert.ElementsMatch([]any{"lexical", "semantic", "hybrid"}, toolInputProperty(t, tools[ToolSearchMedia], "mode")["enum"])
	delegated := mcptest.RunToolExpectError(t, ToolSearchMedia, h.searchMedia, map[string]any{"query": "words", "limit": float64(101), "directions": []any{"from_person"}})
	assert.Contains(mcptest.ResultText(t, delegated), "API error (400): invalid media search")
	assert.True(searchMediaDefinition().availability(capabilitiesFor(ServeOptions{MediaSearcher: client})))
	assert.False(searchMediaDefinition().availability(capabilitiesFor(ServeOptions{})))
}

func TestMediaSearchMCPOperationInProgress(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Parallel()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/api/v1/media/search", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"operation_in_progress","message":"msgvault activity has been running for 9m26s"}`))
	}))
	t.Cleanup(daemon.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: daemon.URL, AllowInsecure: true, HTTPClient: daemon.Client(), BusyWaitLimit: -1})
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	h := &handlers{mediaSearcher: client}
	res := mcptest.RunToolExpectError(t, ToolSearchMedia, h.searchMedia, map[string]any{"query": "quarterly numbers"})
	assert.Equal("operation_in_progress: msgvault activity has been running for 9m26s; retry later", mcptest.ResultText(t, res))
}
