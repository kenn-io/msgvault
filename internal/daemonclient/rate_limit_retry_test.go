package daemonclient

import (
	"context"
	"fmt"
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

func TestDaemonClientRetries429WithRetryAfterAndCredentialRefresh(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		var (
			mu       sync.Mutex
			issued   int
			expiryBy = map[string]time.Time{}
			bodies   []string
			auths    []string
		)
		credential := func(context.Context) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			issued++
			token := fmt.Sprintf("bearer-%d", issued)
			expiryBy[token] = time.Now().Add(35 * time.Second)
			return token, nil
		}

		var getCalls, postCalls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/cli/accounts":
				if getCalls.Add(1) == 1 {
					w.Header().Set("Retry-After", "2")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"error":"rate_limit_exceeded","message":"slow down"}`))
					return
				}
				_, _ = w.Write([]byte(`{"accounts":[]}`))
			case "/api/v1/query":
				raw, err := io.ReadAll(r.Body)
				assert.NoError(err)
				authHeader := r.Header.Get("Authorization")
				token := strings.TrimPrefix(authHeader, "Bearer ")
				mu.Lock()
				bodies = append(bodies, string(raw))
				auths = append(auths, authHeader)
				expiresAt := expiryBy[token]
				mu.Unlock()
				if !time.Now().Before(expiresAt) {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"error":"unauthorized","message":"expired"}`))
					return
				}
				if postCalls.Add(1) == 1 {
					// Wait longer than the 35s token TTL to verify credential refresh on retry.
					w.Header().Set("Retry-After", "45")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"error":"rate_limit_exceeded","message":"slow down"}`))
					return
				}
				_, _ = w.Write([]byte(`{"columns":["n"],"rows":[[1]],"row_count":1,"truncated":false}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))

		client, err := New(Config{URL: srv.URL, AllowInsecure: true, Credential: credential, HTTPClient: srv.Client()})
		require.NoError(err)

		start := time.Now()
		accounts, err := client.GetCLIAccounts(t.Context())
		require.NoError(err)
		assert.Empty(accounts)
		assert.Equal(int32(2), getCalls.Load())
		assert.Equal(2*time.Second, time.Since(start))

		postStart := time.Now()
		res, err := client.RunSQLQuery(t.Context(), "SELECT 1")
		require.NoError(err)
		require.NotNil(res)
		assert.Equal(int32(2), postCalls.Load())
		assert.Equal(45*time.Second, time.Since(postStart))
		require.Len(auths, 2)
		assert.NotEqual(auths[0], auths[1], "retry after expiry must use a refreshed bearer")
		require.Len(bodies, 2)
		assert.Equal(bodies[0], bodies[1])
	})
}

func TestDaemonClientDoesNotRetry429WithoutRetryAfter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate_limit_exceeded","message":"slow down"}`))
		}))

		client, err := New(Config{URL: srv.URL, AllowInsecure: true, HTTPClient: srv.Client()})
		require.NoError(t, err)

		start := time.Now()
		_, err = client.GetCLIAccounts(t.Context())
		var apiErr *APIError
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusTooManyRequests, apiErr.Status)
		assert.Equal(t, int32(1), calls.Load())
		assert.Zero(t, time.Since(start))
	})
}
