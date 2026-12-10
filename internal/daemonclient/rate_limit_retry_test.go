package daemonclient

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDaemonClientRetries429WithRetryAfterAcrossEndpoints(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		var (
			mu     sync.Mutex
			bodies []string
		)
		var getCalls, postCalls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/cli/accounts":
				if getCalls.Add(1) <= 2 {
					w.Header().Set("Retry-After", "2")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"error":"rate_limit_exceeded","message":"Too many requests. Please slow down."}`))
					return
				}
				_, _ = w.Write([]byte(`{"accounts":[]}`))
			case "/api/v1/query":
				raw, err := io.ReadAll(r.Body)
				assert.NoError(err)
				mu.Lock()
				bodies = append(bodies, string(raw))
				mu.Unlock()
				if postCalls.Add(1) == 1 {
					w.Header().Set("Retry-After", "3")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"error":"rate_limit_exceeded","message":"Too many requests. Please slow down."}`))
					return
				}
				_, _ = w.Write([]byte(`{"columns":["n"],"rows":[[1]],"row_count":1,"truncated":false}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))

		client, err := New(Config{URL: srv.URL, AllowInsecure: true, HTTPClient: srv.Client()})
		require.NoError(err)

		start := time.Now()
		accounts, err := client.GetCLIAccounts(t.Context())
		require.NoError(err)
		assert.Empty(accounts)
		assert.Equal(int32(3), getCalls.Load())
		assert.Equal(4*time.Second, time.Since(start))

		postStart := time.Now()
		res, err := client.RunSQLQuery(t.Context(), "SELECT 1")
		require.NoError(err)
		require.NotNil(res)
		assert.Equal(int32(2), postCalls.Load())
		assert.Equal(3*time.Second, time.Since(postStart))
		require.Len(bodies, 2)
		assert.Equal(bodies[0], bodies[1], "POST retry must replay the original JSON body")
	})
}

func TestDaemonClientDoesNotRetry429WithoutRetryAfterOrNonReplayableBody(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/with-header" {
				w.Header().Set("Retry-After", "1")
			}
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate_limit_exceeded","message":"slow down"}`))
		}))

		client, err := New(Config{URL: srv.URL, AllowInsecure: true, HTTPClient: srv.Client()})
		require.NoError(err)

		// Missing Retry-After returns 429 immediately without waiting.
		start := time.Now()
		_, err = client.GetCLIAccounts(t.Context())
		var apiErr *APIError
		require.ErrorAs(err, &apiErr)
		assert.Equal(http.StatusTooManyRequests, apiErr.Status)
		assert.Equal(int32(1), calls.Load())
		assert.Zero(time.Since(start))

		// Non-replayable streaming body returns 429 immediately even with Retry-After.
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/with-header", io.NopCloser(strings.NewReader("stream")))
		require.NoError(err)
		req.GetBody = nil
		resp, err := doRequestWithRootContext(t.Context(), srv.Client(), req, maxErrorBodyBytes)
		require.NoError(err)
		defer func() { _ = resp.Body.Close() }()
		assert.Equal(http.StatusTooManyRequests, resp.StatusCode)
		assert.Equal(int32(2), calls.Load())
		assert.Zero(time.Since(start))
	})
}
