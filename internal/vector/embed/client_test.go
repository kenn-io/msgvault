package embed

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kennembed/embedserver"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
)

type requestConsentState struct{ active atomic.Bool }

func (s *requestConsentState) HasActivePersonSemanticEmbeddingConsent(
	context.Context, string,
) (bool, error) {
	return s.active.Load(), nil
}

func newSemanticRequestGate(endpoint string) (*requestConsentState, vector.SemanticPersonEmbeddingGate) {
	consent := &requestConsentState{}
	consent.active.Store(true)
	config := vector.Config{
		Enabled: true,
		Embeddings: vector.EmbeddingsConfig{
			Endpoint: endpoint, Model: "m", Dimension: 1,
		},
		People: vector.PeopleConfig{
			Enabled: true, RetentionPosture: "zero_data_retention", TrainingPosture: "no_training",
		},
	}
	return consent, vector.NewExactSemanticPersonEmbeddingGate(
		func() (vector.Config, error) { return config, nil }, consent,
	)
}

// writeEmbeddings writes an OpenAI-compatible embeddings response using the
// provided vectors. It panics on encoding failure; that never happens for
// fixed test payloads.
func writeEmbeddings(t *testing.T, w http.ResponseWriter, vecs [][]float32) {
	t.Helper()
	type item struct {
		Embedding []float32 `json:"embedding"`
		Index     int       `json:"index"`
	}
	payload := struct {
		Data  []item `json:"data"`
		Model string `json:"model"`
	}{Model: "test-model"}
	for i, v := range vecs {
		payload.Data = append(payload.Data, item{Embedding: v, Index: i})
	}
	w.Header().Set("Content-Type", "application/json")
	require.NoError(t, json.NewEncoder(w).Encode(payload), "encode response")
}

type embeddingRequest struct {
	Input      []string `json:"input"`
	Model      string   `json:"model"`
	Dimensions *int     `json:"dimensions"`
}

func decodeRequest(t *testing.T, r *http.Request) embeddingRequest {
	t.Helper()
	var req embeddingRequest
	require.NoError(t, json.NewDecoder(r.Body).Decode(&req), "decode request")
	return req
}

func newRecordingOpenAIClient(t *testing.T, dim int) (*Client, *[][]string) {
	t.Helper()
	calls := &[][]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeRequest(t, r)
		*calls = append(*calls, append([]string(nil), req.Input...))
		vectors := make([][]float32, len(req.Input))
		for i := range req.Input {
			vectors[i] = make([]float32, dim)
			vectors[i][0] = float32(i + 1)
		}
		writeEmbeddings(t, w, vectors)
	}))
	t.Cleanup(srv.Close)
	return NewClient(Config{Endpoint: srv.URL, Model: "test-model", Dimension: dim}), calls
}

// TestClient_EmbedDocumentsFlattensWithoutChangingOrder catches adapters that
// reorder chunks or lose document boundaries around a flat provider request.
func TestClient_EmbedDocumentsFlattensWithoutChangingOrder(t *testing.T) {
	client, calls := newRecordingOpenAIClient(t, 1)
	docs := []DocumentInput{{Chunks: []string{"a", "b"}}, {Chunks: []string{"c"}}}

	got, err := client.EmbedDocuments(t.Context(), docs)

	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a", "b", "c"}}, *calls)
	assert.Equal(t, [][][]float32{{{1}, {2}}, {{3}}}, got)
}

// TestClient_EmbedQueryUsesSingleInput catches query adapters that batch or
// discard the one vector returned by the flat provider request.
func TestClient_EmbedQueryUsesSingleInput(t *testing.T) {
	client, calls := newRecordingOpenAIClient(t, 1)

	got, err := client.EmbedQuery(t.Context(), "find this")

	require.NoError(t, err)
	assert.Equal(t, [][]string{{"find this"}}, *calls)
	assert.Equal(t, []float32{1}, got)
}

func TestClient_AppliesEmbeddingPrefixesByRole(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	var calls [][]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := decodeRequest(t, r)
		calls = append(calls, request.Input)
		vectors := make([][]float32, len(request.Input))
		for i := range vectors {
			vectors[i] = []float32{float32(i + 1)}
		}
		writeEmbeddings(t, w, vectors)
	}))
	t.Cleanup(server.Close)
	client := NewClient(Config{
		Endpoint: server.URL, Model: "test-model", Dimension: 1,
		DocumentPrefix: "search_document: ", QueryPrefix: "search_query: ",
	})

	_, err := client.EmbedDocuments(t.Context(), []DocumentInput{
		{Chunks: []string{"first chunk", "second chunk"}},
	})
	must.NoError(err)
	_, err = client.EmbedQuery(t.Context(), "find this")
	must.NoError(err)
	_, err = client.Embed(t.Context(), []string{"legacy worker chunk"})
	must.NoError(err)

	check.Equal([][]string{
		{"search_document: first chunk", "search_document: second chunk"},
		{"search_query: find this"},
		{"search_document: legacy worker chunk"},
	}, calls)
}

// TestClientBeforeRequestFencesEveryRetryAttempt catches a consent check that
// runs once around the logical embedding operation instead of immediately
// before every real HTTP attempt. Query retries are included because curated
// person search uses the same provider client surface as document embedding.
func TestClientBeforeRequestFencesEveryRetryAttempt(t *testing.T) {
	for _, test := range []struct {
		name string
		run  func(context.Context, *Client) error
	}{
		{
			name: "documents",
			run: func(ctx context.Context, client *Client) error {
				_, err := client.EmbedDocuments(ctx, []DocumentInput{{Chunks: []string{"curated person"}}})
				return err
			},
		},
		{
			name: "query",
			run: func(ctx context.Context, client *Client) error {
				_, err := client.EmbedQuery(ctx, "curated person query")
				return err
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			consent, gate := newSemanticRequestGate("https://embedding.example.test/v1")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				consent.active.Store(false)
				w.Header().Set("Retry-After", "0")
				http.Error(w, "rate limited", http.StatusTooManyRequests)
			}))
			t.Cleanup(server.Close)

			client := NewClient(Config{
				Endpoint: server.URL, Model: "m", Dimension: 1, MaxRetries: 3,
				BeforeRequest: gate.Check,
			})

			err := test.run(t.Context(), client)

			require.ErrorIs(t, err, vector.ErrSemanticPersonEmbeddingConsentRequired)
			assert.Equal(t, int32(1), requests.Load(),
				"revocation after the first 429 must fence the retry")
		})
	}
}

// TestClientBeforeRequestRejectsProviderRedirects catches gated person clients
// that let net/http replay a document or query body to a provider-selected URL.
func TestClientBeforeRequestRejectsProviderRedirects(t *testing.T) {
	operations := []struct {
		name string
		run  func(context.Context, *Client) error
	}{
		{
			name: "documents",
			run: func(ctx context.Context, client *Client) error {
				_, err := client.EmbedDocuments(ctx, []DocumentInput{{Chunks: []string{"curated person"}}})
				return err
			},
		},
		{
			name: "query",
			run: func(ctx context.Context, client *Client) error {
				_, err := client.EmbedQuery(ctx, "curated person query")
				return err
			},
		},
	}
	statuses := []struct {
		name string
		code int
	}{
		{name: "307", code: http.StatusTemporaryRedirect},
		{name: "308", code: http.StatusPermanentRedirect},
	}
	destinations := []struct {
		name        string
		crossOrigin bool
	}{
		{name: "same_origin"},
		{name: "cross_origin", crossOrigin: true},
	}

	for _, operation := range operations {
		for _, status := range statuses {
			for _, destination := range destinations {
				t.Run(operation.name+"/"+status.name+"/"+destination.name, func(t *testing.T) {
					var originRequests atomic.Int32
					var targetRequests atomic.Int32
					redirectLocation := "/redirected"
					if destination.crossOrigin {
						target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
							targetRequests.Add(1)
							writeEmbeddings(t, w, [][]float32{{1}})
						}))
						t.Cleanup(target.Close)
						redirectLocation = target.URL + "/redirected"
					}
					origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						switch r.URL.Path {
						case "/embeddings":
							originRequests.Add(1)
							w.Header().Set("Location", redirectLocation)
							w.WriteHeader(status.code)
						case "/redirected":
							targetRequests.Add(1)
							writeEmbeddings(t, w, [][]float32{{1}})
						default:
							http.NotFound(w, r)
						}
					}))
					t.Cleanup(origin.Close)
					_, gate := newSemanticRequestGate("https://embedding.example.test/v1")
					client := NewClient(Config{
						Endpoint: origin.URL, Model: "m", Dimension: 1, MaxRetries: 3,
						BeforeRequest: gate.Check,
					})

					err := operation.run(t.Context(), client)

					assert := assert.New(t)
					require.ErrorIs(t, err, ErrEmbeddingProviderRedirect)
					assert.Equal("embedding provider redirects are not allowed", err.Error())
					assert.Equal(int32(1), originRequests.Load(), "redirect responses must not be retried")
					assert.Zero(targetRequests.Load(), "person text must not reach the redirect target")
				})
			}
		}
	}
}

// TestClientWithoutBeforeRequestFollowsProviderRedirects protects the message
// client composition, which intentionally retains net/http's redirect behavior.
func TestClientWithoutBeforeRequestFollowsProviderRedirects(t *testing.T) {
	for _, status := range []struct {
		name string
		code int
	}{
		{name: "307", code: http.StatusTemporaryRedirect},
		{name: "308", code: http.StatusPermanentRedirect},
	} {
		t.Run(status.name, func(t *testing.T) {
			var originRequests atomic.Int32
			var targetRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/embeddings":
					originRequests.Add(1)
					w.Header().Set("Location", "/redirected")
					w.WriteHeader(status.code)
				case "/redirected":
					targetRequests.Add(1)
					request := decodeRequest(t, r)
					assert.Equal(t, []string{"message text"}, request.Input)
					writeEmbeddings(t, w, [][]float32{{1}})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			client := NewClient(Config{
				Endpoint: server.URL, Model: "m", Dimension: 1, MaxRetries: 1,
			})

			vector, err := client.EmbedQuery(t.Context(), "message text")

			assert := assert.New(t)
			require.NoError(t, err)
			assert.Equal([]float32{1}, vector)
			assert.Equal(int32(1), originRequests.Load())
			assert.Equal(int32(1), targetRequests.Load())
		})
	}
}

func TestClient_Embed_Success(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/embeddings", r.URL.Path)
		assert.Equal("application/json", r.Header.Get("Content-Type"))
		req := decodeRequest(t, r)
		assert.Len(req.Input, 2)
		assert.Equal("test-model", req.Model)
		// Dimension validates response width; servers must not be asked to truncate.
		assert.Nil(req.Dimensions)
		writeEmbeddings(t, w, [][]float32{
			{0.1, 0.2, 0.3},
			{0.4, 0.5, 0.6},
		})
	}))
	defer srv.Close()

	c := NewClient(Config{
		Endpoint:  srv.URL,
		Model:     "test-model",
		Dimension: 3,
	})
	vecs, err := c.Embed(t.Context(), []string{"hello", "world"})
	require.NoError(err, "Embed")
	require.Len(vecs, 2)
	for i, v := range vecs {
		assert.Len(v, 3, "vecs[%d]", i)
	}
	assert.InDelta(float32(0.1), vecs[0][0], 1e-6)
	assert.InDelta(float32(0.6), vecs[1][2], 1e-6)
}

func TestClient_Embed_DimensionMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeEmbeddings(t, w, [][]float32{{0.1, 0.2}})
	}))
	defer srv.Close()

	c := NewClient(Config{Endpoint: srv.URL, Model: "m", Dimension: 3})
	_, err := c.Embed(t.Context(), []string{"a"})
	require.Error(t, err, "expected dimension mismatch error")
	assert.ErrorIs(t, err, vector.ErrInvalidProviderVector)
}

func TestClient_Embed_Retries5xx(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n < 3 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		writeEmbeddings(t, w, [][]float32{{0.1, 0.2, 0.3}})
	}))
	defer srv.Close()

	c := NewClient(Config{Endpoint: srv.URL, Model: "m", Dimension: 3, MaxRetries: 3})
	vecs, err := c.Embed(t.Context(), []string{"a"})
	require.NoError(err, "Embed")
	assert.Equal(int32(3), attempts.Load())
	require.Len(vecs, 1)
	assert.Len(vecs[0], 3)
}

func TestClient_Embed_Does_Not_Retry_4xx(t *testing.T) {
	assert := assert.New(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"No models loaded"}`))
	}))
	defer srv.Close()

	c := NewClient(Config{Endpoint: srv.URL, Model: "m", Dimension: 3, MaxRetries: 5})
	_, err := c.Embed(t.Context(), []string{"a"})
	require.Error(t, err, "expected error for 4xx")
	assert.Equal(int32(1), attempts.Load(), "no retry on 4xx")
	require.ErrorContains(t, err, "400")
	assert.ErrorIs(err, ErrPermanent4xx)
}

func TestClient_Embed_AuthHeader(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		writeEmbeddings(t, w, [][]float32{{1, 2, 3}})
	}))
	defer srv.Close()

	c := NewClient(Config{Endpoint: srv.URL, APIKey: "secret-token", Model: "m", Dimension: 3})
	_, err := c.Embed(t.Context(), []string{"a"})
	require.NoError(t, err, "Embed")
	assert.Equal(t, "Bearer secret-token", gotAuth)
}

func TestClient_Embed_EmptyInput(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		writeEmbeddings(t, w, nil)
	}))
	defer srv.Close()

	c := NewClient(Config{Endpoint: srv.URL, Model: "m", Dimension: 3})

	vecs, err := c.Embed(t.Context(), nil)
	require.NoError(err, "nil input")
	assert.Nil(vecs)

	vecs, err = c.Embed(t.Context(), []string{})
	require.NoError(err, "empty input")
	assert.Nil(vecs)

	assert.Equal(int32(0), attempts.Load(), "no HTTP call for empty input")
}

func TestClient_Embed_GivesUpAfterMaxRetries(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := NewClient(Config{Endpoint: srv.URL, Model: "m", Dimension: 3, MaxRetries: 2})
	_, err := c.Embed(t.Context(), []string{"a"})
	require.Error(t, err, "expected error after exhausting retries")
	assert.Equal(t, int32(2), attempts.Load())
	assert.NotErrorIs(t, err, ErrPermanent4xx)
}

type silentConn struct {
	*tls.Conn
	drop *atomic.Bool
}

func (c *silentConn) Write(p []byte) (int, error) {
	if c.drop.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func TestClient_Embed_ReconnectsAfterSleep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, 2, r.ProtoMajor)
			writeEmbeddings(t, w, [][]float32{{1}})
		}))
		server.EnableHTTP2 = true
		tr := server.Client().Transport.(*http.Transport)
		dial := tr.DialTLSContext
		var dials atomic.Int32
		var drop atomic.Bool
		tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(ctx, network, addr)
			if err != nil || dials.Add(1) != 1 {
				return conn, err
			}
			tc := conn.(*tls.Conn)
			if err := tc.HandshakeContext(ctx); err != nil {
				tc.Close()
				return nil, err
			}
			return &silentConn{Conn: tc, drop: &drop}, nil
		}
		original := http.DefaultTransport
		http.DefaultTransport = tr
		defer func() { http.DefaultTransport = original }()
		client := NewClient(Config{Endpoint: "https://example.com", Model: "test-model", Dimension: 1, MaxRetries: 1})
		_, err := client.Embed(t.Context(), []string{"before"})
		require.NoError(t, err)
		require.Equal(t, int32(1), dials.Load())

		drop.Store(true)
		time.Sleep(30 * time.Second)
		vectors, err := client.Embed(t.Context(), []string{"after"})
		require.NoError(t, err)
		assert.Equal(t, [][]float32{{1}}, vectors)
		assert.Equal(t, int32(2), dials.Load())
	})
}

func TestClient_Embed_ContextCanceledDuringBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			http.Error(w, "boom", http.StatusInternalServerError)
		}))

		c := NewClient(Config{Endpoint: "http://127.0.0.1", Model: "m", Dimension: 3, MaxRetries: 10})
		c.http.Transport = srv.Client().Transport

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// Cancel shortly after start so we hit the backoff wait.
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()

		_, err := c.Embed(ctx, []string{"a"})
		require.Error(t, err, "expected error from canceled context")
		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestVoyageClient_ContextCancellationStopsRetryBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		var attempts atomic.Int32
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			http.Error(w, "transient", http.StatusServiceUnavailable)
		}))
		client := NewVoyageClient(VoyageConfig{Endpoint: "http://127.0.0.1", Model: "voyage-context-4", Dimension: 4, MaxRetries: 5})
		client.http.Transport = server.Client().Transport
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := client.EmbedQuery(ctx, "query")
			done <- err
		}()
		// In-memory I/O finishes before Wait observes the goroutine blocked on backoff.
		synctest.Wait()
		require.Equal(int32(1), attempts.Load())
		require.Empty(done)
		cancel()
		synctest.Wait()
		require.Len(done, 1, "cancellation interrupts backoff before its timer fires")
		err := <-done
		require.ErrorIs(err, context.Canceled)
		require.ErrorContains(err, "context canceled during backoff")
		assert.Equal(t, int32(1), attempts.Load(), "cancellation prevents another request")
	})
}

func TestClient_Embed_MissingIndex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Two response items preserve the expected raw count, but both target
		// index 0 so normalized index 1 remains missing.
		type item struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		}
		payload := struct {
			Data  []item `json:"data"`
			Model string `json:"model"`
		}{
			Data: []item{
				{Embedding: []float32{0.1, 0.2, 0.3}, Index: 0},
				{Embedding: []float32{0.4, 0.5, 0.6}, Index: 0},
			},
			Model: "m",
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(payload); err != nil {
			http.Error(w, "encode response", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{Endpoint: srv.URL, Model: "m", Dimension: 3})
	_, err := c.Embed(t.Context(), []string{"a", "b"})
	require.Error(t, err, "expected missing embedding error")
	assert.ErrorIs(t, err, vector.ErrInvalidProviderShape)
}

// TestClient_Embed_Retries429 verifies 429 Too Many Requests is
// treated as transient and retried rather than failing immediately.
func TestClient_Embed_Retries429(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n < 2 {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		writeEmbeddings(t, w, [][]float32{{0.1, 0.2, 0.3}})
	}))
	defer srv.Close()

	c := NewClient(Config{Endpoint: srv.URL, Model: "m", Dimension: 3, MaxRetries: 3})
	vecs, err := c.Embed(t.Context(), []string{"a"})
	require.NoError(err, "Embed")
	assert.Equal(int32(2), attempts.Load(), "retry after 429")
	require.Len(vecs, 1)
	assert.Len(vecs[0], 3)
}

// TestClient_Embed_HonorsRetryAfterOverridesBackoff verifies that a
// long Retry-After value stretches the retry wait past the default
// exponential backoff. Cancelling the context mid-wait must return
// a context-cancel error rather than racing the default-backoff
// deadline.
// TestClient_Embed_RetriesTruncatedBody verifies a truncated JSON
// response is treated as transient. Mid-stream cutoffs are common
// when the server hits a deadline, and the old code failed them
// outright.
func TestClient_Embed_RetriesTruncatedBody(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n < 2 {
			// Write a prefix then cut the connection mid-JSON.
			_, _ = w.Write([]byte(`{"data": [{"embedd`))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if h, ok := w.(http.Hijacker); ok {
				conn, _, err := h.Hijack()
				if err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		writeEmbeddings(t, w, [][]float32{{0.1, 0.2, 0.3}})
	}))
	defer srv.Close()

	c := NewClient(Config{Endpoint: srv.URL, Model: "m", Dimension: 3, MaxRetries: 3})
	vecs, err := c.Embed(t.Context(), []string{"a"})
	require.NoError(t, err, "Embed")
	assert.Equal(t, int32(2), attempts.Load(), "retry after truncated body")
	assert.Len(t, vecs, 1)
}

// The shared retry policy applies backoff even when Retry-After is zero.
func TestClient_Embed_RetriesRateLimitAndTimeout(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusRequestTimeout} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(status)
					return
				}
				writeEmbeddings(t, w, [][]float32{{1, 0, 0, 0}})
			}))
			t.Cleanup(srv.Close)
			c := NewClient(Config{Endpoint: srv.URL, Model: "m", Dimension: 4, MaxRetries: 3})
			vecs, err := c.Embed(t.Context(), []string{"hello"})
			require.NoError(t, err)
			require.Len(t, vecs, 1)
			assert.Equal(t, int32(2), calls.Load())
		})
	}
}

func TestClient_Embed_429NotPermanent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "0")
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := NewClient(Config{
		Endpoint: srv.URL, Model: "m", Dimension: 4, MaxRetries: 2,
	})
	_, err := c.Embed(t.Context(), []string{"hello"})
	require.Error(t, err, "expected error after retries exhausted")
	assert.NotErrorIs(t, err, ErrPermanent4xx, "429 should NOT match ErrPermanent4xx")
}

func TestClient_Embed_InvalidIndex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Return index 5 for a 1-input request.
		type item struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		}
		payload := struct {
			Data  []item `json:"data"`
			Model string `json:"model"`
		}{
			Data:  []item{{Embedding: []float32{0.1, 0.2, 0.3}, Index: 5}},
			Model: "m",
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(payload), "encode")
	}))
	defer srv.Close()

	c := NewClient(Config{Endpoint: srv.URL, Model: "m", Dimension: 3})
	_, err := c.Embed(t.Context(), []string{"a"})
	require.Error(t, err, "expected invalid index error")
	assert.ErrorIs(t, err, vector.ErrInvalidProviderShape)
}

// TestClient_Embed_RejectsExtraOrDuplicateResponseItems catches provider
// responses whose extra data items are hidden by normalized index slots.
func TestClient_Embed_RejectsExtraOrDuplicateResponseItems(t *testing.T) {
	type item struct {
		Embedding []float32 `json:"embedding"`
		Index     int       `json:"index"`
	}
	tests := []struct {
		name string
		data []item
	}{
		{
			name: "duplicate index",
			data: []item{
				{Embedding: []float32{0.1, 0.2, 0.3}, Index: 0},
				{Embedding: []float32{0.4, 0.5, 0.6}, Index: 0},
			},
		},
		{
			name: "extra index",
			data: []item{
				{Embedding: []float32{0.1, 0.2, 0.3}, Index: 0},
				{Embedding: []float32{0.4, 0.5, 0.6}, Index: 1},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				payload := struct {
					Data  []item `json:"data"`
					Model string `json:"model"`
				}{Data: test.data, Model: "m"}
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(payload); err != nil {
					http.Error(w, "encode response", http.StatusInternalServerError)
				}
			}))
			t.Cleanup(srv.Close)

			client := NewClient(Config{Endpoint: srv.URL, Model: "m", Dimension: 3})
			_, err := client.Embed(t.Context(), []string{"a"})

			require.Error(t, err)
			assert.ErrorIs(t, err, vector.ErrInvalidProviderShape)
		})
	}
}

func TestClientHostKitMapsPermanentError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "bad request", http.StatusBadRequest) }))
	t.Cleanup(server.Close)
	kit, err := embedclient.New(embedclient.Options{Model: embedconfig.Model{Name: "test", Dimensions: 2, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone}, Deployment: embedconfig.Deployment{BaseURL: server.URL, TrustPrivateNetwork: true}})
	require.NoError(t, err)
	_, err = NewClient(Config{Kit: kit, Model: "test", Dimension: 2}).Embed(t.Context(), []string{"example"})
	assert.ErrorIs(t, err, ErrPermanent4xx)
}

// TestClientKitGeminiPrefixesReachServerOnce catches a Kit text client that
// sends Gemini role prefixes twice or not at all. The Kit server's /embed
// route encodes text as given, so the client must add each prefix once.
func TestClientKitGeminiPrefixesReachServerOnce(t *testing.T) {
	backend := &testutil.KitBackend{Vector: []float32{0.6, 0.8}}
	server := httptest.NewServer(embedserver.Handler(backend, []string{"gemini-embedding-2"}))
	t.Cleanup(server.Close)
	client := NewClient(Config{
		API: embedconfig.APIKit, Endpoint: server.URL + "/v1", Model: "gemini-embedding-2", Dimension: 2,
		DocumentPrefix: "title: none | text: ", QueryPrefix: "task: search result | query: ",
	})
	_, err := client.Embed(t.Context(), []string{"x"})
	require.NoError(t, err)
	_, err = client.EmbedQuery(t.Context(), "q")
	require.NoError(t, err)
	dims, inputs := backend.Snapshot()
	assert.Equal(t, []embedclient.Input{
		{Role: embedconfig.RoleDocument, Text: "title: none | text: x"},
		{Role: embedconfig.RoleQuery, Text: "task: search result | query: q"},
	}, inputs)
	assert.Equal(t, []int{2, 2}, dims)
}

// A host-managed client sends text through its own transport, so the room
// policy captured for the work is checked before the text is handed over.
func TestClientHostKitChecksRoomPolicyBeforeSending(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"index": 0, "embedding": []float32{1, 0}}}, "model": "test"}))
	}))
	t.Cleanup(server.Close)
	kit, err := embedclient.New(embedclient.Options{Model: embedconfig.Model{Name: "test", Dimensions: 2, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone}, Deployment: embedconfig.Deployment{BaseURL: server.URL, TrustPrivateNetwork: true}})
	require.NoError(t, err)
	client := NewClient(Config{Kit: kit, Model: "test", Dimension: 2})

	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "workspace")
	require.NoError(t, err)
	_, err = st.EnsureConversation(t.Context(), source.ID, "room", "Room")
	require.NoError(t, err)
	ctx, err := st.CaptureConversationPolicyWork(t.Context())
	require.NoError(t, err)
	_, err = client.Embed(ctx, []string{"example"})
	require.NoError(t, err)
	require.Equal(t, int32(1), calls.Load())

	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), source.ID, "room", conversationpolicy.Cold))
	_, err = client.Embed(ctx, []string{"example"})
	require.ErrorIs(t, err, store.ErrConversationPolicyStale)
	assert.Equal(t, int32(1), calls.Load(), "text captured before the change is not sent")
}
