package githubsync

import (
	"errors"
	"fmt"
	"net/http"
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
	issue := func(w http.ResponseWriter, r *http.Request) {
		order = append(order, r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/8") && failed {
			w.Header().Set("X-RateLimit-Remaining", "0")
			http.Error(w, "rate limited", http.StatusForbidden)
			return
		}
		_, _ = fmt.Fprint(w, `{"id":`+strings.TrimPrefix(r.URL.Path, "/repositories/123/issues/")+`,"user":{"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`)
	}
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events": func(w http.ResponseWriter, r *http.Request) {
			if !failed {
				_, _ = fmt.Fprint(w, `[]`)
				return
			}
			_, _ = fmt.Fprint(w, `[{"id":"11","type":"IssuesEvent","repo":{"id":123,"name":"example/repo"},"payload":{"action":"opened","issue":{"number":7}}},{"id":"10","type":"IssuesEvent","repo":{"id":123,"name":"example/repo"},"payload":{"action":"opened","issue":{"number":8}}}]`)
		},
		"/repositories/123/issues/7": issue,
		"/repositories/123/issues/8": issue,
	})
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), SourceType, "1")
	require.NoError(t, err)
	summary, err := NewSyncer(st, client).Sync(t.Context())
	require.Error(t, err)
	assert.Equal(t, 1, summary.Added)
	run, err := st.GetLatestSyncContext(t.Context(), source.ID, 0)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusFailed, run.Status)
	failed = false
	order = nil
	summary, err = NewSyncer(st, client).Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, summary.Added)
	require.NotEmpty(t, order)
	assert.Equal(t, "/repositories/123/issues/8", order[0])
}

func TestRateLimitDoesNotBlockOtherAPI(t *testing.T) {
	t.Run("graphql", func(t *testing.T) {
		client := fakeGitHub(t, map[string]http.HandlerFunc{
			"/users/author/events":       body(`[{"type":"IssuesEvent","repo":{"id":123,"name":"example/repo"},"payload":{"action":"opened","issue":{"number":7}}}]`),
			"/graphql":                   body(`{"errors":[{"type":"RATE_LIMITED","message":"limited"}]}`),
			"/repositories/123/issues/7": body(`{"id":7,"title":"Issue","user":{"id":1,"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`),
		})
		st := testutil.NewTestStore(t)
		summary, err := NewSyncer(st, client).Sync(t.Context())
		require.ErrorIs(t, err, errGraphQLRateLimit)
		assert.Equal(t, 1, summary.Added)
	})
	t.Run("rest", func(t *testing.T) {
		client := fakeGitHub(t, map[string]http.HandlerFunc{
			"/users/author/events": func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-RateLimit-Remaining", "0")
				http.Error(w, "limited", http.StatusForbidden)
			},
			"/graphql": func(w http.ResponseWriter, r *http.Request) {
				switch query := graphQLQuery(t, r); {
				case strings.Contains(query, "repositoryDiscussions("):
					_, _ = fmt.Fprint(w, `{"data":{"viewer":{"activity":{"nodes":[{"id":"D1"}],"pageInfo":{}}}}}`)
				default:
					_, _ = fmt.Fprint(w, `{"data":{"viewer":{},"node":{"id":"D1","number":5,"repository":{"nameWithOwner":"Example/Repo"},"title":"Discussion","body":"Hello","createdAt":"2026-01-01T00:00:00Z","author":{"login":"author"},"comments":{"nodes":[],"pageInfo":{}}}}}`)
				}
			},
		})
		st := testutil.NewTestStore(t)
		summary, err := NewSyncer(st, client).Sync(t.Context())
		var rate *github.RateLimitError
		assert.True(t, errors.As(err, &rate), "expected REST rate limit, got %v", err)
		assert.Equal(t, 1, summary.Added)
	})
}
