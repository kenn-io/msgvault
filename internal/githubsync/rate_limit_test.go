package githubsync

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-github/v88/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSyncRateLimitRetriesUncheckedThread(t *testing.T) {
	failed := true
	var order []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			_, _ = fmt.Fprint(w, `{"id":1,"login":"author"}`)
		case "/graphql":
			_, _ = fmt.Fprint(w, `{"data":{"viewer":{"repositoryDiscussions":{"nodes":[],"pageInfo":{}},"repositoryDiscussionComments":{"nodes":[],"pageInfo":{}}},"rateLimit":{"remaining":100,"cost":1}}}`)
		case "/users/author/events":
			_, _ = fmt.Fprint(w, `[{"id":"11","type":"IssuesEvent","repo":{"id":123,"name":"example/repo"},"payload":{"action":"opened","issue":{"number":7}}},{"id":"10","type":"IssuesEvent","repo":{"id":123,"name":"example/repo"},"payload":{"action":"opened","issue":{"number":8}}}]`)
		case "/repositories/123/issues/7", "/repositories/123/issues/8":
			order = append(order, r.URL.Path)
			if r.URL.Path == "/repositories/123/issues/8" && failed {
				w.Header().Set("X-RateLimit-Remaining", "0")
				http.Error(w, "rate limited", http.StatusForbidden)
				return
			}
			if r.URL.Path == "/repositories/123/issues/7" {
				_, _ = fmt.Fprint(w, `{"id":7,"number":7,"title":"First","user":{"login":"author"}}`)
			} else {
				_, _ = fmt.Fprint(w, `{"id":8,"number":8,"title":"Second","user":{"login":"author"}}`)
			}
		case "/repositories/123/issues/7/timeline", "/repositories/123/issues/8/timeline":
			_, _ = fmt.Fprint(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	base := server.URL + "/"
	newClient := func() *Client {
		api, err := github.NewClient(github.WithAuthToken("synthetic"), github.WithURLs(&base, nil))
		require.NoError(t, err)
		return &Client{api: api}
	}
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), SourceType, "1")
	require.NoError(t, err)
	summary, err := NewSyncer(st, newClient()).Sync(t.Context())
	require.Error(t, err)
	assert.Equal(t, 1, summary.Added)
	run, err := st.GetLatestSyncContext(t.Context(), source.ID, 0)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusFailed, run.Status)
	failed = false
	order = nil
	summary, err = NewSyncer(st, newClient()).Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, summary.Added)
	require.NotEmpty(t, order)
	assert.Equal(t, "/repositories/123/issues/8", order[0])
}

func TestGraphQLRateLimitDoesNotBlockREST(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"id":1,"login":"author"}`)
		case "/users/author/events":
			fmt.Fprint(w, `[{"type":"IssuesEvent","repo":{"id":123,"name":"example/repo"},"payload":{"action":"opened","issue":{"number":7}}}]`)
		case "/graphql":
			fmt.Fprint(w, `{"errors":[{"type":"RATE_LIMITED","message":"limited"}]}`)
		case "/repositories/123/issues/7":
			fmt.Fprint(w, `{"id":7,"title":"Issue","user":{"id":1,"login":"author"}}`)
		case "/repositories/123/issues/7/timeline":
			fmt.Fprint(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	base := server.URL + "/"
	api, err := github.NewClient(github.WithAuthToken("synthetic"), github.WithURLs(&base, nil))
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	summary, err := NewSyncer(st, &Client{api: api}).Sync(t.Context())
	require.ErrorIs(t, err, errGraphQLRateLimit)
	assert.Equal(t, 1, summary.Added)
}

func TestRESTRateLimitDoesNotBlockDiscussions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"id":1,"login":"author"}`)
		case "/users/author/events":
			w.Header().Set("X-RateLimit-Remaining", "0")
			http.Error(w, "limited", http.StatusForbidden)
		case "/graphql":
			var request struct {
				Query string `json:"query"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
			switch {
			case strings.Contains(request.Query, "repositoryDiscussionComments"):
				fmt.Fprint(w, `{"data":{"viewer":{"repositoryDiscussionComments":{"nodes":[],"pageInfo":{}}}}}`)
			case strings.Contains(request.Query, "repositoryDiscussions"):
				fmt.Fprint(w, `{"data":{"viewer":{"repositoryDiscussions":{"nodes":[{"id":"D1","number":5,"repository":{"nameWithOwner":"example/repo"}}],"pageInfo":{}}}}}`)
			default:
				fmt.Fprint(w, `{"data":{"node":{"id":"D1","number":5,"repository":{"nameWithOwner":"Example/Repo"},"body":"Hello","author":{"login":"author","databaseId":1},"comments":{"nodes":[],"pageInfo":{}}}}}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	base := server.URL + "/"
	api, err := github.NewClient(github.WithAuthToken("synthetic"), github.WithURLs(&base, nil))
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	summary, err := NewSyncer(st, &Client{api: api}).Sync(t.Context())
	require.Error(t, err)
	assert.Equal(t, 1, summary.Added)
}
