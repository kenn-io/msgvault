package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apitest"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

type fileCatalogStore struct {
	*mockStore
	apitest.FileCatalog
}

func TestFileAdaptersResolveIdentityFilterOncePerRequest(t *testing.T) {
	t.Parallel()
	t.Run("search", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		fixture := newExploreIdentityAPIFixture(t)

		response := postExploreJSON(t, fixture.server, "/api/v1/files/search", `{
			"predicate":{"filters":[
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["1","BOB@MEMBERS.EXAMPLE","recipient"]}
			]}
		}`)

		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
		var body FileSearchHTTPResponse
		requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
		requirements.Len(body.Files, 1)
		assertions.Equal(int64(2), body.Files[0].MessageID)
		assertions.Equal(1, fixture.store.resolveCalls)
	})

	t.Run("groups", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		fixture := newExploreIdentityAPIFixture(t)

		response := postExploreJSON(t, fixture.server, "/api/v1/files/groups", `{
			"predicate":{"filters":[
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["1","BOB@MEMBERS.EXAMPLE","recipient"]}
			]},
			"grouping":["message_type"]
		}`)

		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
		var body FileGroupsHTTPResponse
		requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
		requirements.Len(body.Rows, 1)
		assertions.Equal("email", body.Rows[0].Key)
		assertions.Equal(int64(1), body.Rows[0].Count)
		assertions.Equal(1, fixture.store.resolveCalls)
	})
}

func TestFileSearchRejectsUnconfirmedOrSourceMismatchedIdentity(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		identifier string
		filters    string
	}{
		{
			name:       "unconfirmed",
			identifier: "unconfirmed-private@example.test",
			filters: `[
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["1","unconfirmed-private@example.test","any"]}
			]`,
		},
		{
			name:       "source mismatch",
			identifier: "source-two@example.test",
			filters: `[
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["2","source-two@example.test","any"]}
			]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newExploreIdentityAPIFixture(t)
			response := postExploreJSON(t, fixture.server, "/api/v1/files/search", `{
				"predicate":{"filters":`+tt.filters+`}
			}`)

			assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
			assert.Contains(t, response.Body.String(), "invalid_identity_filter")
			assert.NotContains(t, response.Body.String(), tt.identifier)
		})
	}
}

// TestGetFileEntryKeyMatchesExploreProducedKey pins the deep-link contract:
// the metadata endpoint's entry_key must equal the entry key the committed
// DuckDB read model produces for the same attachment, in the production
// source:<source-id>:message:<source-message-id> shape, so a metadata-only
// file deep link can select the containing explore entry exactly.
func TestGetFileEntryKeyMatchesExploreProducedKey(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := newExploreDuckDBFixture(t)
	catalog := &fileCatalogStore{mockStore: &mockStore{}, Files: map[int64]store.FileMetadata{
		11: {ID: 11, MessageID: 1, ConversationID: 101, SourceID: 1, SourceMessageID: "m1",
			MessageType: "email", ConversationType: "email", Filename: "older.txt"},
		12: {ID: 12, MessageID: 2, ConversationID: 102, SourceID: 1, SourceMessageID: "m2",
			MessageType: "email", ConversationType: "email", Filename: "newest.pdf"},
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  catalog, Engine: engine, Logger: testLogger(),
	})

	search := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/search",
		bytes.NewBufferString(`{"predicate":{},"limit":10}`))
	search.Header.Set("Content-Type", "application/json")
	searchResponse := httptest.NewRecorder()
	srv.Router().ServeHTTP(searchResponse, search)
	requirements.Equal(http.StatusOK, searchResponse.Code, searchResponse.Body.String())
	var searched FileSearchHTTPResponse
	requirements.NoError(json.NewDecoder(searchResponse.Body).Decode(&searched))
	requirements.Len(searched.Files, 2)

	for _, file := range searched.Files {
		metadata := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/files/%d", file.ID), nil)
		metadataResponse := httptest.NewRecorder()
		srv.Router().ServeHTTP(metadataResponse, metadata)
		requirements.Equal(http.StatusOK, metadataResponse.Code, metadataResponse.Body.String())
		var decoded FileMetadataResponse
		requirements.NoError(json.NewDecoder(metadataResponse.Body).Decode(&decoded))
		assertions.Equal(file.EntryKey, decoded.EntryKey,
			"metadata entry_key must match the explore-produced key for attachment %d", file.ID)
	}
	assertions.Equal("source:1:message:m2", searched.Files[0].EntryKey)
	assertions.Equal("source:1:message:m1", searched.Files[1].EntryKey)
}
