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

func TestPullRequestReviewAndMerge(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repositories/123/issues/8":
			_, _ = fmt.Fprint(w, `{"id":20,"number":8,"title":"Change","body":"Opening","user":{"login":"author"},"pull_request":{"url":"https://example.test/pulls/8"}}`)
		case "/repositories/123/pulls/8":
			_, _ = fmt.Fprint(w, `{}`)
		case "/repositories/123/issues/8/timeline":
			_, _ = fmt.Fprint(w, `[{"id":24,"event":"reviewed","state":"COMMENTED","body":""},{"id":21,"event":"reviewed","state":"APPROVED","body":"","user":{"login":"reviewer"},"submitted_at":"2026-01-02T00:00:00Z"},{"id":22,"event":"merged","actor":{"login":"maintainer"},"created_at":"2026-01-03T00:00:00Z"}]`)
		case "/repositories/123/pulls/8/comments":
			_, _ = fmt.Fprint(w, `[{"id":23,"body":"Inline","user":{"login":"reviewer"},"created_at":"2026-01-02T01:00:00Z"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	base := server.URL + "/"
	api, err := github.NewClient(github.WithAuthToken("synthetic"), github.WithURLs(&base, nil))
	require.NoError(t, err)
	_, _, messages, unchanged, err := (&Client{api: api}).thread(t.Context(), &threadState{RepoID: 123, Number: 8})
	require.NoError(t, err)
	assert.False(t, unchanged)
	assert.Contains(t, messages[1].body, "approved")
	require.Len(t, messages, 4)
	assert.Equal(t, []string{"issue:20", "review:21", "event:22", "review_comment:23"}, []string{messages[0].key, messages[1].key, messages[2].key, messages[3].key})
}

func TestPullRequestReviewAfterUnchangedIssue(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		assert.Equal(t, "/repositories/123/issues/8", r.URL.Path)
		assert.Equal(t, `"stable"`, r.Header.Get("If-None-Match"))
		w.WriteHeader(http.StatusNotModified)
	}))
	t.Cleanup(server.Close)
	base := server.URL + "/"
	api, err := github.NewClient(github.WithAuthToken("synthetic"), github.WithURLs(&base, nil))
	require.NoError(t, err)
	_, etag, messages, unchanged, err := (&Client{api: api}).thread(t.Context(), &threadState{RepoID: 123, Number: 8, ETag: `"stable"`})
	require.NoError(t, err)
	assert.True(t, unchanged)
	assert.Equal(t, `"stable"`, etag)
	assert.Empty(t, messages)
	assert.Equal(t, 1, requests)
}

func TestPullRequestChangedValidatorRefreshesComments(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repositories/123/issues/8":
			if r.Header.Get("If-None-Match") != "" {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			fmt.Fprint(w, `{"id":20,"number":8,"title":"Change","pull_request":{"url":"https://example.test/pulls/8"}}`)
		case "/repositories/123/pulls/8":
			if r.Header.Get("If-None-Match") != "" {
				assert.Equal(t, `"old"`, r.Header.Get("If-None-Match"))
			}
			w.Header().Set("ETag", `"new"`)
			fmt.Fprint(w, `{}`)
		case "/repositories/123/issues/8/timeline":
			fmt.Fprint(w, `[]`)
		case "/repositories/123/pulls/8/comments":
			fmt.Fprint(w, `[{"id":23,"body":"Inline","user":{"login":"reviewer"},"created_at":"2026-01-02T01:00:00Z"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	base := server.URL + "/"
	api, err := github.NewClient(github.WithAuthToken("synthetic"), github.WithURLs(&base, nil))
	require.NoError(t, err)
	state := threadState{RepoID: 123, Number: 8, ETag: `"stable"`, PullRequest: true, PullETag: `"old"`}
	_, _, messages, unchanged, err := (&Client{api: api}).thread(t.Context(), &state)
	require.NoError(t, err)
	assert.False(t, unchanged)
	require.Len(t, messages, 2)
	assert.Equal(t, "review_comment:23", messages[1].key)
	assert.Equal(t, `"new"`, state.PullETag)
}

func TestPullRequestStableValidatorAvoidsTimeline(t *testing.T) {
	timeline := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repositories/123/issues/8":
			if r.Header.Get("If-None-Match") == `"issue"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"issue"`)
			fmt.Fprint(w, `{"id":20,"pull_request":{"url":"https://example.test/pulls/8"}}`)
		case "/repositories/123/pulls/8":
			if r.Header.Get("If-None-Match") == `"pull"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"pull"`)
			fmt.Fprint(w, `{}`)
		case "/repositories/123/issues/8/timeline":
			timeline++
			fmt.Fprint(w, `[]`)
		case "/repositories/123/pulls/8/comments":
			fmt.Fprint(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	base := server.URL + "/"
	api, err := github.NewClient(github.WithAuthToken("synthetic"), github.WithURLs(&base, nil))
	require.NoError(t, err)
	state := threadState{RepoID: 123, Number: 8}
	for range 4 {
		_, etag, _, _, err := (&Client{api: api}).thread(t.Context(), &state)
		require.NoError(t, err)
		state.ETag = etag
	}
	assert.Equal(t, 1, timeline)
}
