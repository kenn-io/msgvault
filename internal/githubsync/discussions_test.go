package githubsync

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiscussionCloseReopenClose(t *testing.T) {
	phase := 0
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch phase {
		case 0:
			_, _ = fmt.Fprint(w, `{"data":{"node":{"id":"D1","closed":true,"closedAt":"2026-01-01T00:00:00Z","comments":{"pageInfo":{}}}}}`)
		case 1:
			_, _ = fmt.Fprint(w, `{"data":{"node":{"id":"D1","closed":false,"comments":{"pageInfo":{}}}}}`)
		default:
			_, _ = fmt.Fprint(w, `{"data":{"node":{"id":"D1","closed":true,"closedAt":"2026-01-03T00:00:00Z","comments":{"pageInfo":{}}}}}`)
		}
	})
	state := threadState{NodeID: "D1", Discussion: true}
	_, first, err := client.discussion(t.Context(), &state)
	require.NoError(t, err)
	phase = 1
	_, second, err := client.discussion(t.Context(), &state)
	require.NoError(t, err)
	phase = 2
	_, third, err := client.discussion(t.Context(), &state)
	require.NoError(t, err)
	assert.NotEqual(t, first[1].key, third[1].key)
	require.Len(t, second, 1)
}

func TestDiscussionDiscoveryKeepsEarlierPageOnError(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"data":{"viewer":{"activity":{"nodes":[{"id":"D1","number":5,"repository":{"nameWithOwner":"example/repo"}}],"pageInfo":{"hasNextPage":true}}}}}`)
	})
	refs, err := client.discoverDiscussions(t.Context())
	require.ErrorContains(t, err, "lacks cursor")
	require.Len(t, refs, 1)
	assert.Equal(t, "D1", refs[0].key())
}

func TestDiscussionOverflowReplies(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if strings.Contains(request.Query, "... on DiscussionComment") {
			assert.Equal(t, "next", request.Variables["after"])
			_, _ = fmt.Fprint(w, `{"data":{"node":{"replies":{"nodes":[{"id":"C2","body":"overflow"}],"pageInfo":{}}}}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":{"node":{"id":"D1","comments":{"nodes":[{"id":"C1","replies":{"nodes":[],"pageInfo":{"hasNextPage":true,"endCursor":"next"}}}],"pageInfo":{}}}}}`)
	})
	_, messages, err := client.discussion(t.Context(), &threadState{NodeID: "D1", Discussion: true})
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "discussion_comment:C2", messages[2].key)
	assert.Equal(t, "overflow", messages[2].body)
}

func TestDiscussionOpeningEvidenceExcludesComments(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"data":{"node":{"id":"D1","body":"Opening","comments":{"nodes":[{"id":"C1","body":"Comment","replies":{"nodes":[{"id":"C2","body":"Reply"}]}}]}}}}`)
	})
	_, messages, err := client.discussion(t.Context(), &threadState{NodeID: "D1", Discussion: true})
	require.NoError(t, err)
	require.Len(t, messages, 3)
	evidence, err := json.Marshal(messages[0].raw)
	require.NoError(t, err)
	assert.NotContains(t, string(evidence), "comments")
	assert.NotContains(t, string(evidence), "Comment")
	assert.Contains(t, string(evidence), "Opening")
}
