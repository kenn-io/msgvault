package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonauth"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector/visual"
)

func TestGeneralRateLimiterKeysAuthenticatedCredentialsSeparatelyFromIP(t *testing.T) {
	t.Parallel()
	require := require.New(t)

	authRPS := 1.0
	authBurst := 2
	srv := NewServer(&config.Config{
		Server: config.ServerConfig{
			APIKey:             "owner-key-of-20-chars",
			AgentAccess:        true,
			RateLimitRPS:       1,
			RateLimitBurst:     1,
			AuthRateLimitRPS:   &authRPS,
			AuthRateLimitBurst: &authBurst,
			RemoteClients: []config.RemoteClientConfig{
				{ClientID: "cli-a", APIKey: "remote-key-a-20-chars"},
				{ClientID: "cli-b", APIKey: "remote-key-b-20-chars"},
			},
		},
	}, &mockStore{}, nil, testLogger())
	t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	srv.rateLimiter.rate = 0
	srv.authRateLimiter.rate = 0

	sources := []agentgrant.SourceRef{{ID: 1, Type: "gmail", Identifier: "user@example.test"}}
	_, grantA, _, err := srv.agentGrants.Issue("agent-a", []agentgrant.Permission{agentgrant.PermissionStatsRead}, sources, time.Time{})
	require.NoError(err)
	_, grantB, _, err := srv.agentGrants.Issue("agent-b", []agentgrant.Permission{agentgrant.PermissionStatsRead}, sources, time.Time{})
	require.NoError(err)
	sessionID, _, err := srv.sessions.create()
	require.NoError(err)

	const sharedProxyIP = "198.51.100.10:43210"
	doGet := func(header, value string) int {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
		req.RemoteAddr = sharedProxyIP
		if header != "" {
			req.Header.Set(header, value)
		}
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		return w.Code
	}

	// Failed credentials exhaust only the strict IP bucket.
	require.Equal(http.StatusUnauthorized, doGet("X-Api-Key", "wrong-key"))
	require.Equal(http.StatusTooManyRequests, doGet("X-Api-Key", "wrong-key"))

	// Distinct authenticated credentials behind the same proxy IP each get their own burst of 2.
	for _, cred := range [][2]string{
		{"X-Api-Key", "owner-key-of-20-chars"},
		{"X-Api-Key", "remote-key-a-20-chars"},
		{"X-Api-Key", "remote-key-b-20-chars"},
		{apiprotocol.AgentTokenHeader, grantA},
		{apiprotocol.AgentTokenHeader, grantB},
		{"Cookie", sessionCookieName + "=" + sessionID},
	} {
		require.Equal(http.StatusOK, doGet(cred[0], cred[1]), cred)
		require.Equal(http.StatusOK, doGet(cred[0], cred[1]), cred)
		require.Equal(http.StatusTooManyRequests, doGet(cred[0], cred[1]), cred)
	}
}

func TestGeneralRateLimiterDisabledForAuthenticatedWhenZero(t *testing.T) {
	t.Parallel()
	require := require.New(t)

	zero := 0.0
	srv := NewServer(&config.Config{
		Server: config.ServerConfig{
			APIKey:           "owner-key",
			RateLimitRPS:     1,
			RateLimitBurst:   1,
			AuthRateLimitRPS: &zero,
		},
	}, &mockStore{}, nil, testLogger())
	t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	srv.rateLimiter.rate = 0

	for range 25 {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
		req.RemoteAddr = "203.0.113.20:5555"
		req.Header.Set("X-Api-Key", "owner-key")
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		require.Equal(http.StatusOK, w.Code)
	}

	// Unauthenticated traffic remains limited by IP.
	for i, want := range []int{http.StatusUnauthorized, http.StatusTooManyRequests} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
		req.RemoteAddr = "203.0.113.20:5555"
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		require.Equal(want, w.Code, "attempt %d", i)
	}
}

func TestRouteGuardsKeyByCredentialAndQueueOnConcurrencyCap(t *testing.T) {
	t.Parallel()
	st := testutil.NewSQLiteTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{Server: config.ServerConfig{APIPort: 8080, APIKey: "owner-key"}},
			Store:  st,
			Engine: &querytest.MockEngine{},
			Logger: testLogger(),
		})
		defer func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) }()
		srv.routeSlotWait = 2 * time.Second

		sessionID, _, err := srv.sessions.create()
		require.NoError(err)

		started := make(chan struct{})
		release := make(chan struct{})
		var calls int
		var mu sync.Mutex
		srv.SetVisualOperations(nil, nil, nil, func(_ context.Context, includeCoverage bool) (visual.Status, error) {
			if !includeCoverage {
				return visual.Status{}, nil
			}
			mu.Lock()
			calls++
			first := calls == 1
			mu.Unlock()
			if first {
				close(started)
				<-release
			}
			return visual.Status{}, nil
		}, nil)

		// Two distinct credentials behind the same IP share the 1-slot visual scan cap:
		// the second queues briefly until the first releases instead of failing immediately.
		firstDone := make(chan int, 1)
		go func() {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/multimodal/status?coverage=1", nil)
			req.RemoteAddr = "198.51.100.50:1111"
			req.Header.Set("X-Api-Key", "owner-key")
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			firstDone <- w.Code
		}()
		<-started

		secondDone := make(chan int, 1)
		go func() {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/multimodal/status?coverage=1", nil)
			req.RemoteAddr = "198.51.100.50:2222"
			req.Header.Set("Cookie", sessionCookieName+"="+sessionID)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			secondDone <- w.Code
		}()

		synctest.Wait()
		mu.Lock()
		inFlightCalls := calls
		mu.Unlock()
		assert.Equal(1, inFlightCalls, "second scan must wait for the first scan to release the concurrency slot")
		assert.Empty(secondDone, "second request must stay queued while the first scan holds the slot")
		time.Sleep(500 * time.Millisecond)
		close(release)

		assert.Equal(http.StatusOK, <-firstDone)
		assert.Equal(http.StatusOK, <-secondDone)

		// When all slots stay full past routeSlotWait, callers get 429 with Retry-After.
		require.True(srv.visualCoverageSlots.TryAcquire(1))
		defer srv.visualCoverageSlots.Release(1)
		srv.routeSlotWait = 200 * time.Millisecond
		srv.visualCoverageRateLimiter.Close()
		srv.visualCoverageRateLimiter = NewRateLimiter(10, 10)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/multimodal/status?coverage=1", nil)
		req.RemoteAddr = "198.51.100.50:3333"
		req.Header.Set("X-Api-Key", "owner-key")
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		require.Equal(http.StatusTooManyRequests, w.Code)
		assert.Equal("1", w.Header().Get("Retry-After"))
	})
}

func TestShortKeysMeetTheLimitOfFailedGuesses(t *testing.T) {
	t.Parallel()
	const short, long, remote = "hunter2", "0123456789abcdef0123", "remote-pw"
	for _, tc := range []struct {
		name, serverKey, key, token, address string
		want                                 int
	}{
		{"short key behind a local proxy", short, short, "", "127.0.0.1:4242", http.StatusTooManyRequests},
		{"short key from another computer", short, short, "", "198.51.100.10:4242", http.StatusTooManyRequests},
		{"short remote client key", long, remote, "", "127.0.0.1:4242", http.StatusTooManyRequests},
		{"command on this computer", short, short, "runtime-token", "127.0.0.1:4242", http.StatusOK},
		{"wrong runtime token", short, short, "guess", "127.0.0.1:4242", http.StatusTooManyRequests},
		{"long key", long, long, "", "127.0.0.1:4242", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{
				APIKey: tc.serverKey, RateLimitRPS: 1, RateLimitBurst: 2,
				RemoteClients: []config.RemoteClientConfig{{ClientID: "reader", APIKey: remote}},
			}}, Store: &mockStore{}, Logger: testLogger(), ShutdownToken: "runtime-token"})
			t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
			srv.rateLimiter.rate = 0
			get := func(key, token string) int {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
				req.RemoteAddr = tc.address
				req.Header.Set("X-Api-Key", key)
				if token != "" {
					proof, err := daemonauth.ClientProof(token)
					require.NoError(t, err)
					req.Header.Set(apiprotocol.LocalClientProofHeader, proof)
				}
				w := httptest.NewRecorder()
				srv.Router().ServeHTTP(w, req)
				return w.Code
			}
			require.Equal(t, http.StatusOK, get(tc.key, tc.token), "nobody guessed yet")
			for range 2 {
				require.Equal(t, http.StatusUnauthorized, get("wrong", ""))
			}
			require.Equal(t, http.StatusTooManyRequests, get("wrong", ""))
			assert.Equal(t, tc.want, get(tc.key, tc.token))
		})
	}
}
