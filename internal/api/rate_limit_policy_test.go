package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector/visual"
)

func TestGeneralRateLimiterKeysAuthenticatedCredentialsSeparatelyFromIP(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	authRPS := 1.0
	authBurst := 2
	srv := NewServer(&config.Config{
		Server: config.ServerConfig{
			APIKey:             "owner-key",
			AgentAccess:        true,
			RateLimitRPS:       1,
			RateLimitBurst:     1,
			AuthRateLimitRPS:   &authRPS,
			AuthRateLimitBurst: &authBurst,
			RemoteClients: []config.RemoteClientConfig{
				{ClientID: "cli-a", APIKey: "remote-key-a"},
				{ClientID: "cli-b", APIKey: "remote-key-b"},
			},
		},
	}, &mockStore{}, nil, testLogger())
	t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	// Freeze refills so burst counts are deterministic.
	srv.rateLimiter.rate = 0
	srv.authRateLimiter.rate = 0

	sources := []agentgrant.SourceRef{{ID: 1, Type: "gmail", Identifier: "user@example.test"}}
	_, grantA, _, err := srv.agentGrants.Issue("agent-a", []agentgrant.Permission{agentgrant.PermissionStatsRead}, sources, time.Time{})
	require.NoError(err)
	_, grantB, _, err := srv.agentGrants.Issue("agent-b", []agentgrant.Permission{agentgrant.PermissionStatsRead}, sources, time.Time{})
	require.NoError(err)

	const sharedProxyIP = "198.51.100.10:43210"
	doGet := func(header, value string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
		req.RemoteAddr = sharedProxyIP
		if header != "" {
			req.Header.Set(header, value)
		}
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		return w
	}

	// Exhaust the strict IP bucket with failed credentials.
	require.Equal(http.StatusUnauthorized, doGet("X-Api-Key", "wrong-key").Code)
	ipBlocked := doGet("X-Api-Key", "wrong-key")
	require.Equal(http.StatusTooManyRequests, ipBlocked.Code)
	assert.Equal(rateLimitScopeIP, ipBlocked.Header().Get(rateLimitScopeHeader))
	assert.NotEmpty(ipBlocked.Header().Get("Retry-After"))

	// Even with the IP bucket exhausted, each authenticated credential on the
	// same proxy IP still gets its own full burst of 2.
	for range 2 {
		require.Equal(http.StatusOK, doGet("X-Api-Key", "owner-key").Code)
	}
	ownerBlocked := doGet("X-Api-Key", "owner-key")
	require.Equal(http.StatusTooManyRequests, ownerBlocked.Code)
	assert.Equal(rateLimitScopeCredential, ownerBlocked.Header().Get(rateLimitScopeHeader))

	// Remote clients cli-a and cli-b each get independent buckets.
	for range 2 {
		require.Equal(http.StatusOK, doGet("X-Api-Key", "remote-key-a").Code)
	}
	assert.Equal(http.StatusTooManyRequests, doGet("X-Api-Key", "remote-key-a").Code)
	require.Equal(http.StatusOK, doGet("X-Api-Key", "remote-key-b").Code)

	// Agent grants A and B each get independent buckets.
	for range 2 {
		require.Equal(http.StatusOK, doGet(apiprotocol.AgentTokenHeader, grantA).Code)
	}
	grantBlocked := doGet(apiprotocol.AgentTokenHeader, grantA)
	require.Equal(http.StatusTooManyRequests, grantBlocked.Code)
	assert.Equal(rateLimitScopeCredential, grantBlocked.Header().Get(rateLimitScopeHeader))
	require.Equal(http.StatusOK, doGet(apiprotocol.AgentTokenHeader, grantB).Code)

	// Browser sessions are keyed by session rather than IP.
	sessionID, _, err := srv.sessions.create()
	require.NoError(err)
	doSessionGet := func() *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
		req.RemoteAddr = sharedProxyIP
		req.Header.Set("Cookie", sessionCookieName+"="+sessionID)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		return w
	}
	for range 2 {
		require.Equal(http.StatusOK, doSessionGet().Code)
	}
	sessionBlocked := doSessionGet()
	require.Equal(http.StatusTooManyRequests, sessionBlocked.Code)
	assert.Equal(rateLimitScopeCredential, sessionBlocked.Header().Get(rateLimitScopeHeader))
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
	require.Nil(srv.authRateLimiter)

	for range 30 {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
		req.RemoteAddr = "203.0.113.20:5555"
		req.Header.Set("X-Api-Key", "owner-key")
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		require.Equal(http.StatusOK, w.Code)
	}

	// Unauthenticated traffic still hits the strict IP limiter.
	req1 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
	req1.RemoteAddr = "203.0.113.20:5555"
	w1 := httptest.NewRecorder()
	srv.Router().ServeHTTP(w1, req1)
	require.Equal(http.StatusUnauthorized, w1.Code)

	req2 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
	req2.RemoteAddr = "203.0.113.20:5555"
	w2 := httptest.NewRecorder()
	srv.Router().ServeHTTP(w2, req2)
	require.Equal(http.StatusTooManyRequests, w2.Code)
	require.Equal(rateLimitScopeIP, w2.Header().Get(rateLimitScopeHeader))
}

func TestChangeFeedRateLimitKeyedByCredentialBehindSharedIP(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	lister := &stubChangedMessageLister{mockStore: &mockStore{}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{
			APIPort: 8080,
			APIKey:  "owner-key",
		}},
		Store:  lister,
		Logger: testLogger(),
	})
	t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	srv.changesRateLimiter.rate = 0
	srv.changesRateLimiter.burst = 1

	sessionID, _, err := srv.sessions.create()
	require.NoError(err)

	const sharedIP = "198.51.100.42:12345"
	getWithKey := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/changes?limit=1", nil)
		req.RemoteAddr = sharedIP
		req.Header.Set("X-Api-Key", key)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		return w
	}
	getWithSession := func(id string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/changes?limit=1", nil)
		req.RemoteAddr = sharedIP
		req.Header.Set("Cookie", sessionCookieName+"="+id)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		return w
	}

	require.Equal(http.StatusOK, getWithKey("owner-key").Code)
	blocked := getWithKey("owner-key")
	require.Equal(http.StatusTooManyRequests, blocked.Code)
	assert.Equal(rateLimitScopeChangeFeed, blocked.Header().Get(rateLimitScopeHeader))

	// A second credential (browser session) from the same IP has its own bucket.
	require.Equal(http.StatusOK, getWithSession(sessionID).Code)
	sessionBlocked := getWithSession(sessionID)
	require.Equal(http.StatusTooManyRequests, sessionBlocked.Code)
	assert.Equal(rateLimitScopeChangeFeed, sessionBlocked.Header().Get(rateLimitScopeHeader))
}

func TestRouteSlotSemaphoreQueuesAndEmitsTiming(t *testing.T) {
	t.Parallel()
	st := testutil.NewSQLiteTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{Server: config.ServerConfig{
				APIPort: 8080,
				APIKey:  "owner-key",
			}},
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
			call := calls
			mu.Unlock()
			if call == 1 {
				close(started)
				<-release
			}
			return visual.Status{}, nil
		}, nil)

		// First caller holds the single visual coverage slot for 500ms.
		firstDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/multimodal/status?coverage=1", nil)
			req.RemoteAddr = "198.51.100.50:1111"
			req.Header.Set("X-Api-Key", "owner-key")
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			firstDone <- w
		}()
		<-started

		// Second distinct credential queues briefly instead of immediately failing.
		secondDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/multimodal/status?coverage=1", nil)
			req.RemoteAddr = "198.51.100.50:2222"
			req.Header.Set("Cookie", sessionCookieName+"="+sessionID)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			secondDone <- w
		}()

		synctest.Wait()
		time.Sleep(500 * time.Millisecond)
		close(release)

		firstResp := <-firstDone
		secondResp := <-secondDone
		require.Equal(http.StatusOK, firstResp.Code, firstResp.Body.String())
		require.Equal(http.StatusOK, secondResp.Code, secondResp.Body.String())
		assert.Contains(secondResp.Header().Get("Server-Timing"), "route-queue;dur=")
		assert.Contains(secondResp.Header().Get("Server-Timing"), `desc="visual_coverage"`)

		// Immediate repeat by owner reports Retry-After > 1s matching the 15s interval.
		repeatReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/multimodal/status?coverage=1", nil)
		repeatReq.RemoteAddr = "198.51.100.50:3333"
		repeatReq.Header.Set("X-Api-Key", "owner-key")
		repeatResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(repeatResp, repeatReq)
		require.Equal(http.StatusTooManyRequests, repeatResp.Code)
		assert.Equal(rateLimitScopeVisualCoverage, repeatResp.Header().Get(rateLimitScopeHeader))
		retrySecs, err := strconv.Atoi(repeatResp.Header().Get("Retry-After"))
		require.NoError(err)
		assert.Greater(retrySecs, 1, "visual coverage Retry-After should reflect its 15s refill interval")
	})
}

func TestRouteSlotSaturationReturns429WithScopeAndTiming(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:  &stubChangedMessageLister{mockStore: &mockStore{}},
			Logger: testLogger(),
		})
		defer func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) }()
		srv.routeSlotWait = 200 * time.Millisecond

		// Fill all change-feed concurrency slots.
		for range changeFeedConcurrency {
			srv.changesSlots.slots <- struct{}{}
		}
		defer func() {
			for range changeFeedConcurrency {
				<-srv.changesSlots.slots
			}
		}()

		start := time.Now()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/changes?limit=1", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(http.StatusTooManyRequests, w.Code, w.Body.String())
		assert.Equal(rateLimitScopeChangeFeed, w.Header().Get(rateLimitScopeHeader))
		assert.Equal("1", w.Header().Get("Retry-After"))
		assert.Contains(w.Header().Get("Server-Timing"), "route-queue;dur=")
		assert.Equal(200*time.Millisecond, time.Since(start))
	})
}
