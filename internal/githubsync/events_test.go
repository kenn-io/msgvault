package githubsync

import (
	"encoding/json"
	"testing"

	"github.com/google/go-github/v88/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
			event := &github.Event{Type: &tc.kind, Repo: &github.Repository{ID: github.Ptr(int64(123)), Name: github.Ptr("Example/Repo")}, RawPayload: &raw}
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
			event := &github.Event{Type: &kind, Repo: &github.Repository{ID: github.Ptr(int64(123)), Name: github.Ptr("example/repo")}, RawPayload: &raw}
			_, ok, err := eventThread(event)
			require.NoError(t, err)
			assert.False(t, ok, "%s %s", kind, action)
		}
	}
}
