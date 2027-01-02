package githubsync

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPullRequestReviewAndMerge(t *testing.T) {
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/repositories/123/issues/8":          body(`{"id":20,"number":8,"title":"Change","body":"Opening","user":{"login":"author"},"pull_request":{"url":"https://example.test/pulls/8"}}`),
		"/repositories/123/pulls/8":           body(`{}`),
		"/repositories/123/issues/8/timeline": body(`[{"id":24,"event":"reviewed","state":"COMMENTED","body":""},{"id":21,"event":"reviewed","state":"APPROVED","body":"","user":{"login":"reviewer"},"submitted_at":"2026-01-02T00:00:00Z"},{"id":22,"event":"merged","actor":{"login":"maintainer"},"created_at":"2026-01-03T00:00:00Z"}]`),
		"/repositories/123/pulls/8/comments":  body(`[{"id":23,"body":"Inline","user":{"login":"reviewer"},"created_at":"2026-01-02T01:00:00Z"}]`),
	})
	_, messages, err := client.thread(t.Context(), &threadState{RepoID: 123, Number: 8})
	require.NoError(t, err)
	require.Len(t, messages, 5)
	assert.True(t, messages[1].updateOnly, "an empty comment review only updates an archived one")
	assert.False(t, messages[2].updateOnly, "an approval is archived without a summary")
	assert.Contains(t, messages[2].body, "approved")
	assert.Equal(t, []string{"issue:20", "review:24", "review:21", "event:22", "review_comment:23"}, []string{messages[0].key, messages[1].key, messages[2].key, messages[3].key, messages[4].key})
}

func TestUnchangedIssueUsesOneConditionalRequest(t *testing.T) {
	requests := 0
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		assert.Equal(t, "/repositories/123/issues/8", r.URL.Path)
		assert.Equal(t, `"stable"`, r.Header.Get("If-None-Match"))
		w.WriteHeader(http.StatusNotModified)
	})
	state := threadState{RepoID: 123, Number: 8, ETag: `"stable"`}
	_, messages, err := client.thread(t.Context(), &state)
	require.NoError(t, err)
	assert.Equal(t, `"stable"`, state.ETag)
	assert.Empty(t, messages)
	assert.Equal(t, 1, requests)
}

func TestPullRequestChangedValidatorRefreshesComments(t *testing.T) {
	pullRequests := 0
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/repositories/123/issues/8": func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("If-None-Match") != "" {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			_, _ = fmt.Fprint(w, `{"id":20,"number":8,"title":"Change","pull_request":{"url":"https://example.test/pulls/8"}}`)
		},
		"/repositories/123/pulls/8": func(w http.ResponseWriter, r *http.Request) {
			pullRequests++
			if r.Header.Get("If-None-Match") != "" {
				assert.Equal(t, `"old"`, r.Header.Get("If-None-Match"))
			}
			w.Header().Set("ETag", `"new"`)
			_, _ = fmt.Fprint(w, `{}`)
		},
		"/repositories/123/pulls/8/comments": body(`[{"id":23,"body":"Inline","user":{"login":"reviewer"},"created_at":"2026-01-02T01:00:00Z"}]`),
	})
	state := threadState{RepoID: 123, Number: 8, ETag: `"stable"`, PullRequest: true, PullETag: `"old"`}
	_, messages, err := client.thread(t.Context(), &state)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "review_comment:23", messages[1].key)
	assert.Equal(t, `"new"`, state.PullETag)
	assert.Equal(t, 1, pullRequests)
}

func TestPullRequestStableValidatorAvoidsTimeline(t *testing.T) {
	timeline := 0
	validated := func(etag, text string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			_, _ = fmt.Fprint(w, text)
		}
	}
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/repositories/123/issues/8":          validated(`"issue"`, `{"id":20,"pull_request":{"url":"https://example.test/pulls/8"}}`),
		"/repositories/123/pulls/8":           validated(`"pull"`, `{}`),
		"/repositories/123/issues/8/timeline": func(w http.ResponseWriter, r *http.Request) { timeline++; _, _ = fmt.Fprint(w, `[]`) },
		"/repositories/123/pulls/8/comments":  body(`[]`),
	})
	state := threadState{RepoID: 123, Number: 8}
	for range 2 {
		_, _, err := client.thread(t.Context(), &state)
		require.NoError(t, err)
	}
	assert.Equal(t, 1, timeline)
}

func TestEventThread(t *testing.T) {
	for _, tc := range []struct{ kind, payload string }{
		{"IssuesEvent", `{"action":"opened","issue":{"number":7}}`},
		{"IssueCommentEvent", `{"action":"opened","issue":{"number":7}}`},
		{"PullRequestEvent", `{"action":"opened","number":7}`},
		{"PullRequestReviewEvent", `{"pull_request":{"number":7}}`},
		{"PullRequestReviewCommentEvent", `{"pull_request":{"number":7}}`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			raw := json.RawMessage(tc.payload)
			event := &github.Event{Type: &tc.kind, Repo: &github.Repository{ID: new(int64(123)), Name: new("Example/Repo")}, RawPayload: &raw}
			thread, ok, err := eventThread(event)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, threadState{RepoID: 123, Number: 7}, thread)
		})
	}
}

func TestEventThreadRequiresWrittenActivity(t *testing.T) {
	for _, kind := range []string{"IssuesEvent", "PullRequestEvent"} {
		for _, action := range []string{"closed", "labeled", "assigned"} {
			raw := json.RawMessage(`{"action":"` + action + `","number":7,"issue":{"number":7}}`)
			event := &github.Event{Type: &kind, Repo: &github.Repository{ID: new(int64(123)), Name: new("example/repo")}, RawPayload: &raw}
			_, ok, err := eventThread(event)
			require.NoError(t, err)
			assert.False(t, ok, "%s %s", kind, action)
		}
	}
}
