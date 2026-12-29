package cmd

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestStoreAPIAdapterServesPersonFactRoutes(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	participantID, err := st.EnsureParticipantByIdentifier(
		"email", "person-facts-adapter@example.test", "Person Facts Adapter")
	requirements.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(participantID)
	requirements.NoError(err)

	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{}, Store: &storeAPIAdapter{store: st},
		Logger: slog.New(slog.DiscardHandler),
	})
	for _, path := range []string{
		"/api/v1/person-fact-targets",
		fmt.Sprintf("/api/v1/people/%d/fact-pins", person.ID),
	} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)

		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
		requirements.Equal("no-store", response.Header().Get("Cache-Control"))
	}
}

func TestPersonFactsGeneratedPinsResponseDecodesBadPersonID(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertions.Equal("/api/v1/people/7/fact-pins", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, err := w.Write([]byte(`{"error":"bad_request","message":"invalid person ID"}`))
		assertions.NoError(err)
	}))
	t.Cleanup(server.Close)
	testCtx := withStoreResolverConfig(t, &config.Config{
		Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
	})

	client, _, err := OpenHTTPStore(testCtx)
	requirements.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	generatedClient, err := client.GeneratedClient()
	requirements.NoError(err)
	response, err := generatedClient.ListPersonFactPinsWithResponse(testCtx,
		&generated.ListPersonFactPinsRequestOptions{
			PathParams: &generated.ListPersonFactPinsPath{ID: 7},
		})
	requirements.Error(err)
	requirements.NotNil(response)
	requirements.NotNil(response.JSON400)
	requirements.Equal("bad_request", response.JSON400.ErrorData)
}
