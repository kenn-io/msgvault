package githubsync

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/go-github/v88/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClientAccountAndGraphQL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer synthetic-token", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/user":
			_, _ = fmt.Fprint(w, `{"login":"ExampleUser","id":42}`)
		case "/graphql":
			assert.Equal(t, http.MethodPost, r.Method)
			_, _ = fmt.Fprint(w, `{"data":{"viewer":{"login":"ExampleUser"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	base := server.URL + "/"
	api, err := github.NewClient(github.WithAuthToken("synthetic-token"), github.WithURLs(&base, nil))
	require.NoError(t, err)
	client := &Client{api: api}
	user, err := client.Account(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "ExampleUser", user.GetLogin())
	var response struct {
		Data struct {
			Viewer struct{ Login string } `json:"viewer"`
		} `json:"data"`
	}
	require.NoError(t, client.GraphQL(t.Context(), map[string]string{"query": "query { viewer { login } }"}, &response))
	assert.Equal(t, "ExampleUser", response.Data.Viewer.Login)
}
