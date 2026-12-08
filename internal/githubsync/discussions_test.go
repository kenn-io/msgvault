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
)

func TestDiscussionDiscoveryAndReplies(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		switch {
		case strings.Contains(req.Query, "repositoryDiscussionComments"):
			_, _ = fmt.Fprint(w, `{"data":{"viewer":{"repositoryDiscussionComments":{"nodes":[{"discussion":{"number":5,"repository":{"nameWithOwner":"Example/Repo"}}}],"pageInfo":{}}},"rateLimit":{"remaining":100,"cost":1}}}`)
		case strings.Contains(req.Query, "repositoryDiscussions"):
			_, _ = fmt.Fprint(w, `{"data":{"viewer":{"repositoryDiscussions":{"nodes":[],"pageInfo":{}}},"rateLimit":{"remaining":100,"cost":1}}}`)
		case strings.Contains(req.Query, "repository(owner:"):
			_, _ = fmt.Fprint(w, `{"data":{"repository":{"discussion":{"id":"D1","title":"Hello","closed":true,"closedAt":"2026-01-04T00:00:00Z","body":"Opening","createdAt":"2026-01-01T00:00:00Z","author":{"login":"Author","databaseId":1},"comments":{"nodes":[{"id":"C1","body":"First","createdAt":"2026-01-02T00:00:00Z","author":{"login":"Other","databaseId":2},"replies":{"nodes":[{"id":"C2","body":"Reply","createdAt":"2026-01-03T00:00:00Z","author":{"login":"Author","databaseId":1}}],"pageInfo":{}}}],"pageInfo":{}}}},"rateLimit":{"remaining":100,"cost":1}}}`)
		default:
			http.Error(w, "unexpected query", 400)
		}
	}))
	t.Cleanup(server.Close)
	base := server.URL + "/"
	api, err := github.NewClient(github.WithAuthToken("synthetic"), github.WithURLs(&base, nil))
	require.NoError(t, err)
	client := &Client{api: api}
	refs, err := client.discoverDiscussions(t.Context())
	require.NoError(t, err)
	require.Len(t, refs, 1)
	assert.Equal(t, "example/repo/discussions/5", refs[0].key())
	title, messages, err := client.discussion(t.Context(), &refs[0])
	require.NoError(t, err)
	assert.Equal(t, "Hello", title)
	require.Len(t, messages, 4)
	assert.Equal(t, "discussion_closed:D1:1767484800", messages[1].key)
	assert.Equal(t, "closed this discussion", messages[1].body)
	assert.Nil(t, messages[1].sender)
	assert.Equal(t, "discussion_comment:C2", messages[3].key)
	assert.Equal(t, "Author", messages[3].sender.GetLogin())
}

func TestDiscussionRateLimitError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"errors":[{"type":"RATE_LIMITED","message":"quota exceeded"}]}`)
	}))
	t.Cleanup(server.Close)
	base := server.URL + "/"
	api, err := github.NewClient(github.WithAuthToken("synthetic"), github.WithURLs(&base, nil))
	require.NoError(t, err)
	_, err = (&Client{api: api}).query(t.Context(), "query { viewer { login } }", nil)
	require.ErrorIs(t, err, errGraphQLRateLimit)
}

func TestDiscussionCloseReopenClose(t *testing.T) {
	phase := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch phase {
		case 0:
			fmt.Fprint(w, `{"data":{"repository":{"discussion":{"id":"D1","closed":true,"closedAt":"2026-01-01T00:00:00Z","comments":{"pageInfo":{}}}}}}`)
		case 1:
			fmt.Fprint(w, `{"data":{"repository":{"discussion":{"id":"D1","closed":false,"updatedAt":"2026-01-02T00:00:00Z","comments":{"pageInfo":{}}}}}}`)
		default:
			fmt.Fprint(w, `{"data":{"repository":{"discussion":{"id":"D1","closed":true,"closedAt":"2026-01-03T00:00:00Z","comments":{"pageInfo":{}}}}}}`)
		}
	}))
	t.Cleanup(server.Close)
	base := server.URL + "/"
	api, err := github.NewClient(github.WithAuthToken("synthetic"), github.WithURLs(&base, nil))
	require.NoError(t, err)
	client := &Client{api: api}
	state := threadState{Repo: "example/repo", Number: 1, Discussion: true}
	_, first, err := client.discussion(t.Context(), &state)
	require.NoError(t, err)
	require.NotNil(t, state.ClosedAt)
	phase = 1
	_, second, err := client.discussion(t.Context(), &state)
	require.NoError(t, err)
	assert.Nil(t, state.ClosedAt)
	phase = 2
	_, third, err := client.discussion(t.Context(), &state)
	require.NoError(t, err)
	assert.NotEqual(t, first[1].key, third[1].key)
	assert.Contains(t, second[1].key, "discussion_reopened:D1:")
}

func TestDiscussionDiscoveryKeepsEarlierPageOnError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"viewer":{"repositoryDiscussions":{"nodes":[{"number":5,"repository":{"nameWithOwner":"example/repo"}}],"pageInfo":{"hasNextPage":true}}}}}`)
	}))
	t.Cleanup(server.Close)
	base := server.URL + "/"
	api, err := github.NewClient(github.WithAuthToken("synthetic"), github.WithURLs(&base, nil))
	require.NoError(t, err)
	refs, err := (&Client{api: api}).discoverDiscussions(t.Context())
	require.ErrorContains(t, err, "lacks cursor")
	require.Len(t, refs, 1)
	assert.Equal(t, "example/repo/discussions/5", refs[0].key())
}
