package rerank

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var fixtureCandidates = []string{
	"Votre colis sera livré mardi entre 9h et 12h.",
	"Reminder: team lunch on Friday at noon.",
	"Rechnung Nr. 4471 ist fällig.",
}

func newTestClient(t *testing.T, handler http.HandlerFunc, opts CohereOptions) *CohereClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	if opts.Endpoint == "" {
		opts.Endpoint = server.URL + "/api/v1"
	}
	if opts.Model == "" {
		opts.Model = "cohere/rerank-4-pro"
	}
	client, err := NewCohereClient(opts)
	require.NoError(t, err)
	return client
}

func writeJSONResponse(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

func TestCohereClientRerankContract(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	fixture, err := os.ReadFile("testdata/openrouter_rerank_response.json")
	require.NoError(err)

	var gotPath, gotAuth string
	var gotBody map[string]any
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, err := io.ReadAll(r.Body)
		assert.NoError(err)
		assert.NoError(json.Unmarshal(raw, &gotBody))
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(fixture)
	}, CohereOptions{APIKey: "sk-test"})

	result, err := client.Rerank(t.Context(), Request{Query: "package delivery", Candidates: fixtureCandidates})
	require.NoError(err)
	assert.Equal("/api/v1/rerank", gotPath)
	assert.Equal("Bearer sk-test", gotAuth)
	assert.Equal(map[string]any{
		"model":     "cohere/rerank-4-pro",
		"query":     "package delivery",
		"documents": []any{fixtureCandidates[0], fixtureCandidates[1], fixtureCandidates[2]},
		"top_n":     float64(len(fixtureCandidates)),
	}, gotBody)
	require.Len(result.Scores, 3)
	assert.InDelta(0.93982506, result.Scores[0], 1e-9)
	assert.InDelta(0.5093739, result.Scores[1], 1e-9)
	assert.InDelta(0.5560139, result.Scores[2], 1e-9)
	assert.Equal(1, result.Usage.Requests)
}

func TestCohereClientAcceptsRawLogitScores(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResponse(w, `{"results":[{"index":1,"relevance_score":4.25},{"index":0,"relevance_score":-2.5}]}`)
	}, CohereOptions{})

	result, err := client.Rerank(t.Context(), Request{Query: "q", Candidates: []string{"a", "b"}})
	require.NoError(err)
	require.Len(result.Scores, 2)
	assert.InDelta(-2.5, result.Scores[0], 1e-9)
	assert.InDelta(4.25, result.Scores[1], 1e-9)
}

func TestCohereClientErrorsAndValidation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		contentType  string
		body         string
		wantCategory string
	}{
		{"provider 502", http.StatusBadGateway, "application/json", `{"error":{"message":"upstream down"}}`, FailureProviderStatus},
		{"non-json", http.StatusOK, "text/html", `<html>ok</html>`, FailureInvalidResponse},
		{"partial results", http.StatusOK, "application/json", `{"results":[{"index":0,"relevance_score":0.5}]}`, FailureInvalidResponse},
		{"duplicate index", http.StatusOK, "application/json", `{"results":[{"index":0,"relevance_score":0.5},{"index":0,"relevance_score":0.2}]}`, FailureInvalidResponse},
		{"missing score", http.StatusOK, "application/json", `{"results":[{"index":0},{"index":1,"relevance_score":0.2}]}`, FailureInvalidResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}, CohereOptions{})
			_, err := client.Rerank(t.Context(), Request{Query: "q", Candidates: []string{"a", "b"}})
			require.Error(t, err)
			assert.Equal(t, tc.wantCategory, FailureCategory(err))
		})
	}
}

func TestCohereClientDoesNotFollowRedirectsAndBoundsRequests(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	var redirected atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected.Store(true)
	}))
	t.Cleanup(target.Close)
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/rerank", http.StatusTemporaryRedirect)
	}, CohereOptions{APIKey: "sk-test"})

	_, err := client.Rerank(t.Context(), Request{Query: "q", Candidates: []string{"a"}})
	require.Error(err)
	assert.Equal(FailureProviderStatus, FailureCategory(err))
	assert.False(redirected.Load(), "credentials must not be replayed across redirects")

	var calls atomic.Int32
	bounded := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writeJSONResponse(w, `{"results":[]}`)
	}, CohereOptions{})
	res, err := bounded.Rerank(t.Context(), Request{Query: "q"})
	require.NoError(err)
	assert.Empty(res.Scores)

	_, err = bounded.Rerank(t.Context(), Request{Query: " ", Candidates: []string{"a"}})
	assert.Equal(FailureRequest, FailureCategory(err))

	tooMany := make([]string, MaxCohereCandidates+1)
	for i := range tooMany {
		tooMany[i] = "x"
	}
	_, err = bounded.Rerank(t.Context(), Request{Query: "q", Candidates: tooMany})
	assert.Equal(FailureRequest, FailureCategory(err))
	assert.Zero(calls.Load())

	// Cancelled caller context maps to timeout/cancel without hanging.
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = bounded.Rerank(cancelCtx, Request{Query: "q", Candidates: []string{"a"}})
	require.Error(err)
	assert.Equal(FailureTimeout, FailureCategory(err))
}

func TestNewCohereClientValidatesOptions(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts CohereOptions
		want string
	}{
		{"missing endpoint", CohereOptions{Model: "m"}, "http or https URL"},
		{"unsupported scheme", CohereOptions{Endpoint: "ftp://example.com", Model: "m"}, "http or https URL"},
		{"credentials in URL", CohereOptions{Endpoint: "https://user:pw@example.com/v1", Model: "m"}, "must not contain"},
		{"query in URL", CohereOptions{Endpoint: "https://example.com/v1?key=x", Model: "m"}, "must not contain"},
		{"missing model", CohereOptions{Endpoint: "https://example.com/v1"}, "model is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewCohereClient(tc.opts)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
	client, err := NewCohereClient(CohereOptions{Endpoint: "https://openrouter.ai/api/v1/", Model: " cohere/rerank-4-pro "})
	require.NoError(t, err)
	assert.Equal(t, "cohere/rerank-4-pro", client.Model())
	assert.Equal(t, "https://openrouter.ai/api/v1/rerank", client.url)
}
