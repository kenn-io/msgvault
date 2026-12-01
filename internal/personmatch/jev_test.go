package personmatch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJevScoresMinimalPacketAndValidatesResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/systemone", r.URL.Path)
		assert.Equal(t, "Bearer fixture-key", r.Header.Get("Authorization"))
		assert.Equal(t, "msgvault-identity-scoring/1", r.Header.Get("User-Agent"))
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			assert.NoError(t, err)
			http.Error(w, "bad test request", http.StatusBadRequest)
			return
		}
		assert.Equal(t, "jev-1.13.0", body["model"])
		state, ok := body["state"].(map[string]any)
		if !assert.True(t, ok) {
			http.Error(w, "bad test state", http.StatusBadRequest)
			return
		}
		assert.NotContains(t, state, "notes")
		assert.NotContains(t, state, "messages")
		assert.NotContains(t, state, "full_contact_book")
		left, ok := state["left"].(map[string]any)
		if !assert.True(t, ok) {
			http.Error(w, "bad test endpoint", http.StatusBadRequest)
			return
		}
		assert.NotContains(t, left, "id")
		_, _ = w.Write([]byte(`{"model":"jev-1.13.0","answers":{"same_person":{"type":"noul","noul":0.81}}}`))
	}))
	defer server.Close()
	client := JevClient{Endpoint: server.URL + "/v1/systemone", ModelID: "jev-1.13.0", Key: "fixture-key", HTTPClient: server.Client()}
	judgment, err := client.Score(t.Context(), PairPacket{Left: PairEndpoint{Kind: "participant"}, Right: PairEndpoint{Kind: "participant"}})
	require.NoError(t, err)
	assert.InDelta(t, 0.81, judgment.Probability, 1e-9)
}

func TestJevDoesNotFollowRedirects(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	redirectRequests := 0
	redirectTargetRequests := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectTargetRequests++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"model":"jev-1.13.0","answers":{"same_person":{"type":"noul","noul":0.99}}}`))
	}))
	defer target.Close()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectRequests++
		http.Redirect(w, &http.Request{}, target.URL, http.StatusFound)
	}))
	defer provider.Close()

	client := JevClient{
		Endpoint: provider.URL + "/v1/systemone", ModelID: "jev-1.13.0", Key: "fixture-key",
		HTTPClient: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }},
	}
	_, err := client.Score(t.Context(), PairPacket{Left: PairEndpoint{Email: "private@example.invalid"}})
	must.ErrorContains(err, "jev returned HTTP 302")
	checks.Equal(1, redirectRequests)
	checks.Zero(redirectTargetRequests, "Jev must not send credentials or identity data to a redirect target")
}

func TestJevRetriesOverloadOnlyWithinBound(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"model":"jev-1.13.0","answers":{"same_person":{"type":"noul","noul":0.80}}}`))
	}))
	defer server.Close()
	client := JevClient{Endpoint: server.URL + "/v1/systemone", ModelID: "jev-1.13.0", Key: "fixture-key", HTTPClient: server.Client()}
	judgment, err := client.Score(t.Context(), PairPacket{})
	require.NoError(t, err)
	assert.Equal(t, 3, attempts)
	assert.InDelta(t, 0.80, judgment.Probability, 1e-9)
}

func TestJevHonorsCanceledContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer server.Close()
	client := JevClient{Endpoint: server.URL + "/v1/systemone", ModelID: "jev-1.13.0", Key: "fixture-key", HTTPClient: server.Client()}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the handler blocks past it
	defer cancel()
	_, err := client.Score(ctx, PairPacket{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestJevRejectsMalformedOrMismatchedResponse(t *testing.T) {
	for _, tc := range []struct{ name, response string }{
		{"wrong model", `{"model":"jev-latest","answers":{"same_person":{"type":"noul","noul":0.95}}}`},
		{"wrong answer", `{"model":"jev-1.13.0","answers":{"same_person":{"type":"choice","noul":0.95}}}`},
		{"missing probability", `{"model":"jev-1.13.0","answers":{"same_person":{"type":"noul"}}}`},
		{"out of range", `{"model":"jev-1.13.0","answers":{"same_person":{"type":"noul","noul":1.1}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(tc.response)) }))
			defer server.Close()
			client := JevClient{Endpoint: server.URL + "/v1/systemone", ModelID: "jev-1.13.0", Key: "fixture-key", HTTPClient: server.Client()}
			_, err := client.Score(t.Context(), PairPacket{})
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "fixture-key")
		})
	}
}

// An injected transport isolates the HTTP timeout contract without a real
// fifteen-second wait or network scheduling inside the virtual clock.
type jevDeadlineTransport struct{ t *testing.T }

func (rt jevDeadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	deadline, ok := r.Context().Deadline()
	assert.True(rt.t, ok)
	assert.Equal(rt.t, time.Now().Add(15*time.Second), deadline)
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"model":"jev-1.13.0","answers":{"same_person":{"type":"noul","noul":0.81}}}`))}, nil
}

func TestJevBoundsCustomClientTimeoutAndResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, timeout := range []time.Duration{0, time.Minute} {
			httpClient := &http.Client{Timeout: timeout, Transport: jevDeadlineTransport{t}}
			_, err := (JevClient{Endpoint: "https://provider.example.test", ModelID: "jev-1.13.0", Key: "fixture-key", HTTPClient: httpClient}).Score(t.Context(), PairPacket{})
			require.NoError(t, err)
			assert.Equal(t, timeout, httpClient.Timeout, "caller client is not mutated")
		}
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"model":"jev-1.13.0","answers":{"same_person":{"type":"noul","noul":0.81}}}`+strings.Repeat(" ", 1<<20))
	}))
	defer server.Close()
	_, err := (JevClient{Endpoint: server.URL, ModelID: "jev-1.13.0", Key: "fixture-key", HTTPClient: server.Client()}).Score(t.Context(), PairPacket{})
	require.ErrorContains(t, err, "read Jev response")
}
