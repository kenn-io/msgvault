package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/stacktest"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/apitest"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
)

// newBackupFreezeTestServer returns a server wired with a real serial
// operation gate, so freeze begin/end tests observe genuine gate contention
// against another gated endpoint instead of a canned recording double.
func newBackupFreezeTestServer(cfg *config.Config) *Server {
	if cfg == nil {
		cfg = &config.Config{Server: config.ServerConfig{APIPort: 8080}}
	}
	return NewServerWithOptions(ServerOptions{
		Config:        cfg,
		Logger:        testLogger(),
		OperationGate: NewSerialOperationGate(),
	})
}

func loopbackRequest(ctx context.Context, target string, body []byte) *http.Request {
	var req *http.Request
	if body == nil {
		req = httptest.NewRequestWithContext(ctx, http.MethodPost, target, nil)
	} else {
		req = httptest.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	req.RemoteAddr = "127.0.0.1:54321"
	return req
}

// beginBackupFreeze issues a loopback Begin request and returns the token.
func beginBackupFreeze(t *testing.T, srv *Server) string {
	t.Helper()
	req := loopbackRequest(t.Context(), backupFreezeBeginPath, nil)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code, "begin status: %s", resp.Body.String())
	var out backupFreezeBeginResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &out), "decode begin response")
	require.NotEmpty(t, out.Token, "begin token")
	return out.Token
}

func endBackupFreeze(t *testing.T, token string) *http.Request {
	t.Helper()
	body, err := json.Marshal(backupFreezeEndRequest{Token: token})
	require.NoError(t, err, "marshal end request")
	return loopbackRequest(t.Context(), backupFreezeEndPath, body)
}

// gatedProbeStatus posts to a cheap gated route (mirrors the existing
// operation_gate_test.go convention of probing POST /api/v1/accounts) and
// returns the response status.
func gatedProbeStatus(ctx context.Context, srv *Server) int {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/accounts", nil)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	return resp.Code
}

func TestBackupFreezeBeginBlocksGateUntilEnd(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		srv := newBackupFreezeTestServer(nil)
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		// Before any freeze, the gated probe reaches the handler (400: no body).
		assert.Equal(http.StatusBadRequest, gatedProbeStatus(t.Context(), srv), "gate open before freeze")

		token := beginBackupFreeze(t, srv)

		probeResp := httptest.NewRecorder()
		probeReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/accounts", nil)
		srv.Router().ServeHTTP(probeResp, probeReq)
		require.Equal(http.StatusServiceUnavailable, probeResp.Code, "gated probe while frozen: %s", probeResp.Body.String())
		var errResp apiwire.ErrorResponse
		require.NoError(json.Unmarshal(probeResp.Body.Bytes(), &errResp), "decode error envelope")
		assert.Equal("operation_in_progress", errResp.Error, "error code")
		assert.Contains(errResp.Message, "backup freeze", "message names the freeze holder")

		endResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(endResp, endBackupFreeze(t, token))
		require.Equal(http.StatusOK, endResp.Code, "end status: %s", endResp.Body.String())

		assert.Equal(http.StatusBadRequest, gatedProbeStatus(t.Context(), srv), "gate reopens after end")
	})
}

// TestBackupFreezeBeginReturnsBusyWithinBoundWhenGateHeld pins the fix
// bounding handleBackupFreezeBegin's gate wait with operationGateWaitLimit,
// the same as the generic gate middleware's beginGateWorkBounded. Before the
// fix, Begin queued on the raw, unbounded request context and would hang for
// as long as the holder kept the gate, instead of failing fast with the
// gate-busy response.
func TestBackupFreezeBeginReturnsBusyWithinBoundWhenGateHeld(t *testing.T) { //nolint:paralleltest // swaps the package-level operationGateWaitLimit
	assert := assert.New(t)
	require := require.New(t)

	oldLimit := operationGateWaitLimit
	operationGateWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = oldLimit })

	srv := newBackupFreezeTestServer(nil)
	lg, ok := srv.operationGate.(LabeledOperationGate)
	require.True(ok, "operation gate must implement LabeledOperationGate")
	release, ok := lg.BeginLabeledWorkContext(t.Context(), "msgvault embeddings build")
	require.True(ok, "occupy gate")
	defer release()

	resp := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		srv.Router().ServeHTTP(resp, loopbackRequest(t.Context(), backupFreezeBeginPath, nil))
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		require.FailNow("begin did not return within the bounded gate wait")
	}

	assert.Equal(http.StatusServiceUnavailable, resp.Code, "begin status: %s", resp.Body.String())
	var errResp apiwire.ErrorResponse
	require.NoError(json.Unmarshal(resp.Body.Bytes(), &errResp), "decode error envelope")
	assert.Equal("operation_in_progress", errResp.Error, "error code")
	assert.Contains(errResp.Message, "msgvault embeddings build", "message names the holder")
}

func TestBackupFreezeSecondBeginWhileActiveFails(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	srv := newBackupFreezeTestServer(nil)

	token := beginBackupFreeze(t, srv)

	secondResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(secondResp, loopbackRequest(t.Context(), backupFreezeBeginPath, nil))
	assert.Equal(http.StatusConflict, secondResp.Code, "second begin status: %s", secondResp.Body.String())
	var errResp apiwire.ErrorResponse
	require.NoError(json.Unmarshal(secondResp.Body.Bytes(), &errResp), "decode error envelope")
	assert.Equal("backup_freeze_active", errResp.Error, "error code")

	// Clean up: End with the original token still succeeds.
	endResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(endResp, endBackupFreeze(t, token))
	assert.Equal(http.StatusOK, endResp.Code, "end status: %s", endResp.Body.String())
}

func TestBackupFreezeEndRejectsBogusTokenThenSucceedsOnce(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	srv := newBackupFreezeTestServer(nil)

	token := beginBackupFreeze(t, srv)

	bogusResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(bogusResp, endBackupFreeze(t, "not-the-real-token"))
	require.Equal(http.StatusBadRequest, bogusResp.Code, "bogus token status: %s", bogusResp.Body.String())
	var errResp apiwire.ErrorResponse
	require.NoError(json.Unmarshal(bogusResp.Body.Bytes(), &errResp), "decode error envelope")
	assert.Equal("backup_freeze_not_active", errResp.Error, "error code")

	firstEndResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(firstEndResp, endBackupFreeze(t, token))
	require.Equal(http.StatusOK, firstEndResp.Code, "first end status: %s", firstEndResp.Body.String())

	secondEndResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(secondEndResp, endBackupFreeze(t, token))
	assert.Equal(http.StatusBadRequest, secondEndResp.Code, "second end with same token should fail")
}

func TestBackupFreezeAllowsCheckpointRetryBudget(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		srv := newBackupFreezeTestServer(nil)
		defer func() { require.NoError(t, srv.Shutdown(t.Context())) }()
		token := beginBackupFreeze(t, srv)

		// Kit can spend 255 seconds in busy waits plus five seconds of backoff.
		synctest.Sleep(270 * time.Second)
		assert.Equal(t, http.StatusServiceUnavailable, gatedProbeStatus(t.Context(), srv),
			"writes must remain gated while checkpoint retries finish")

		endResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(endResp, endBackupFreeze(t, token))
		require.Equal(t, http.StatusOK, endResp.Code, "freeze end: %s", endResp.Body.String())
		assert.Equal(t, http.StatusBadRequest, gatedProbeStatus(t.Context(), srv), "writes resume after freeze end")
	})
}

func TestBackupFreezeWatchdogAutoReleasesGateAndInvalidatesToken(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		buf := &syncBuffer{}
		logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Logger:        logger,
			OperationGate: NewSerialOperationGate(),
		})
		defer func() { require.NoError(srv.Shutdown(t.Context()), "shutdown") }()

		token := beginBackupFreeze(t, srv)

		synctest.Sleep(5 * time.Minute)
		assert.Equal(http.StatusBadRequest, gatedProbeStatus(t.Context(), srv),
			"gate should auto-release after watchdog fires")
		logLine := apitest.FindJSONLogLine(t, buf.String(), "backup freeze watchdog fired; releasing operation gate")
		assert.Equal("ERROR", logLine["level"], "watchdog log level")
		assert.Equal(token, logLine["token"], "watchdog log token")

		endResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(endResp, endBackupFreeze(t, token))
		assert.Equal(http.StatusBadRequest, endResp.Code, "end after watchdog fire should fail: %s", endResp.Body.String())
		var errResp apiwire.ErrorResponse
		require.NoError(json.Unmarshal(endResp.Body.Bytes(), &errResp), "decode error envelope")
		assert.Equal("backup_freeze_not_active", errResp.Error, "error code")
	})
}

func TestBackupFreezeBeginSameHostOnly(t *testing.T) { //nolint:paralleltest // swaps the package-level backupFreezeLocalAddrs
	srv := newBackupFreezeTestServer(nil)

	// Pretend this machine owns 192.168.50.5: a daemon bound to its LAN
	// address sees same-host freeze calls arrive from that address.
	oldAddrs := backupFreezeLocalAddrs
	backupFreezeLocalAddrs = func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("192.168.50.5"), Mask: net.CIDRMask(24, 32)},
		}, nil
	}
	t.Cleanup(func() { backupFreezeLocalAddrs = oldAddrs })

	cases := []struct {
		name       string
		remoteAddr string
		wantStatus int
	}{
		{"loopback allowed", "127.0.0.1:54321", http.StatusOK},
		{"ipv6 loopback allowed", "[::1]:54321", http.StatusOK},
		{"own interface address allowed", "192.168.50.5:54321", http.StatusOK},
		{"same subnet but not this host blocked", "192.168.50.6:54321", http.StatusNotFound},
		{"remote blocked", "8.8.8.8:54321", http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, backupFreezeBeginPath, nil)
			req.RemoteAddr = tc.remoteAddr
			resp := httptest.NewRecorder()
			srv.Router().ServeHTTP(resp, req)
			assert.Equal(tc.wantStatus, resp.Code, "body: %s", resp.Body.String())

			// Clean up so a passing case does not leave a freeze active for
			// the next table row.
			if resp.Code == http.StatusOK {
				var out backupFreezeBeginResponse
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &out), "decode begin response")
				endResp := httptest.NewRecorder()
				srv.Router().ServeHTTP(endResp, endBackupFreeze(t, out.Token))
				require.Equal(t, http.StatusOK, endResp.Code, "cleanup end status")
			}
		})
	}
}

func TestBackupFreezeBeginRequiresAuthWhenKeyConfigured(t *testing.T) { //nolint:paralleltest // swaps the package-level backupFreezeLocalAddrs
	const key = "secret-key"
	srv := newBackupFreezeTestServer(&config.Config{Server: config.ServerConfig{APIKey: key}})

	oldAddrs := backupFreezeLocalAddrs
	backupFreezeLocalAddrs = func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("192.168.50.5"), Mask: net.CIDRMask(24, 32)},
		}, nil
	}
	t.Cleanup(func() { backupFreezeLocalAddrs = oldAddrs })

	cases := []struct {
		name       string
		remoteAddr string
		reqKey     string
		wantStatus int
	}{
		{"loopback valid key allowed", "127.0.0.1:54321", key, http.StatusOK},
		{"loopback missing key blocked", "127.0.0.1:54321", "", http.StatusUnauthorized},
		{"loopback bad key blocked", "127.0.0.1:54321", "wrong", http.StatusUnauthorized},
		{"own interface valid key allowed", "192.168.50.5:54321", key, http.StatusOK},
		{"own interface missing key blocked", "192.168.50.5:54321", "", http.StatusUnauthorized},
		{"remote valid key blocked", "8.8.8.8:54321", key, http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, backupFreezeBeginPath, nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.reqKey != "" {
				req.Header.Set("X-Api-Key", tc.reqKey)
			}
			resp := httptest.NewRecorder()
			srv.Router().ServeHTTP(resp, req)
			assert.Equal(tc.wantStatus, resp.Code, "body: %s", resp.Body.String())

			if resp.Code == http.StatusOK {
				var out backupFreezeBeginResponse
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &out), "decode begin response")
				endReq := endBackupFreeze(t, out.Token)
				endReq.Header.Set("X-Api-Key", tc.reqKey)
				endResp := httptest.NewRecorder()
				srv.Router().ServeHTTP(endResp, endReq)
				require.Equal(t, http.StatusOK, endResp.Code, "cleanup end status")
			}
		})
	}
}

func TestBackupFreezeEndRejectsInvalidJSON(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	srv := newBackupFreezeTestServer(nil)

	req := loopbackRequest(t.Context(), backupFreezeEndPath, []byte("not json"))
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	assert.Equal(http.StatusBadRequest, resp.Code, "status: %s", resp.Body.String())
}

func TestBackupFreezeQuiescesReadersUntilEndOrWatchdog(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		var quiesced, resumed int
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Logger:        testLogger(),
			OperationGate: NewSerialOperationGate(),
			BackupQuiesce: func(context.Context) (func(), error) {
				quiesced++
				return func() { resumed++ }, nil
			},
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		token := beginBackupFreeze(t, srv)
		assert.Equal(1, quiesced)
		assert.Equal(0, resumed, "readers stay stopped while frozen")
		endResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(endResp, endBackupFreeze(t, token))
		require.Equal(http.StatusOK, endResp.Code, "end status: %s", endResp.Body.String())
		assert.Equal(1, resumed, "end resumes readers")

		beginBackupFreeze(t, srv)
		synctest.Sleep(backupFreezeWatchdogTimeout)
		assert.Equal(2, resumed, "watchdog resumes readers")
	})
}

func TestBackupFreezeBeginFailsAndReleasesGateWhenReadersDoNotStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		var waited time.Duration
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Logger:        testLogger(),
			OperationGate: NewSerialOperationGate(),
			BackupQuiesce: func(ctx context.Context) (func(), error) {
				start := time.Now()
				<-ctx.Done()
				waited = time.Since(start)
				return nil, fmt.Errorf("the running analytics cache build did not stop: %w", ctx.Err())
			},
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, loopbackRequest(t.Context(), backupFreezeBeginPath, nil))
		require.Equal(http.StatusServiceUnavailable, resp.Code, "begin status: %s", resp.Body.String())
		var errResp apiwire.ErrorResponse
		require.NoError(json.Unmarshal(resp.Body.Bytes(), &errResp), "decode error envelope")
		assert.Equal("backup_readers_busy", errResp.Error)
		assert.Contains(errResp.Message, "analytics cache build did not stop")
		assert.Equal(backupFreezeQuiesceTimeout, waited, "quiesce wait is bounded")

		assert.Equal(http.StatusBadRequest, gatedProbeStatus(t.Context(), srv), "gate released after failed begin")
		second := httptest.NewRecorder()
		srv.Router().ServeHTTP(second, loopbackRequest(t.Context(), backupFreezeBeginPath, nil))
		assert.Equal(http.StatusServiceUnavailable, second.Code, "a later begin is not blocked by a stale freeze: %s", second.Body.String())
		assert.NotContains(second.Body.String(), "backup_freeze_active")
	})
}

func TestBackupFreezeWaitsForFastAPIReadWithinGraceThenFreezes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		started := make(chan struct{})
		releaseQuery := make(chan struct{})
		var queryCtxErr atomic.Pointer[error]
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Logger:        testLogger(),
			OperationGate: NewSerialOperationGate(),
			SQLQueryRunner: func(ctx context.Context, _ string, _ bool) (*query.QueryResult, *CacheBuildAccepted, error) {
				close(started)
				select {
				case <-releaseQuery:
					err := ctx.Err()
					queryCtxErr.Store(&err)
					return &query.QueryResult{Columns: []string{"n"}, Rows: [][]any{{1}}}, nil, nil
				case <-ctx.Done():
					err := ctx.Err()
					queryCtxErr.Store(&err)
					return nil, nil, err
				}
			},
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		queryResp := httptest.NewRecorder()
		queryDone := make(chan struct{})
		go func() {
			defer close(queryDone)
			req := loopbackRequest(t.Context(), queryEndpointPath, []byte(`{"sql":"SELECT 1"}`))
			srv.Router().ServeHTTP(queryResp, req)
		}()
		<-started

		beginResp := httptest.NewRecorder()
		beginDone := make(chan struct{})
		go func() {
			defer close(beginDone)
			srv.Router().ServeHTTP(beginResp, loopbackRequest(t.Context(), backupFreezeBeginPath, nil))
		}()

		synctest.Sleep(time.Second)
		select {
		case <-beginDone:
			require.FailNow("begin must wait for the in-flight read to finish")
		default:
		}
		select {
		case <-queryDone:
			require.FailNow("in-flight read must not be canceled within the grace window")
		default:
		}

		close(releaseQuery)
		<-queryDone
		<-beginDone

		require.Equal(http.StatusOK, queryResp.Code, "fast read completes cleanly: %s", queryResp.Body.String())
		require.NoError(*queryCtxErr.Load(), "fast read context was not canceled")
		require.Equal(http.StatusOK, beginResp.Code, "begin succeeds once read drains: %s", beginResp.Body.String())

		var out backupFreezeBeginResponse
		require.NoError(json.Unmarshal(beginResp.Body.Bytes(), &out))
		endResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(endResp, endBackupFreeze(t, out.Token))
		assert.Equal(http.StatusOK, endResp.Code)
	})
}

func TestBackupFreezeCancelsSlowInFlightAPIReadAfterGrace(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		buf := &syncBuffer{}
		logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		started := make(chan struct{})
		var observedErr atomic.Pointer[error]
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Logger:        logger,
			OperationGate: NewSerialOperationGate(),
			SQLQueryRunner: func(ctx context.Context, _ string, _ bool) (*query.QueryResult, *CacheBuildAccepted, error) {
				close(started)
				<-ctx.Done()
				err := ctx.Err()
				observedErr.Store(&err)
				return nil, nil, err
			},
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		queryResp := httptest.NewRecorder()
		queryDone := make(chan struct{})
		go func() {
			defer close(queryDone)
			req := loopbackRequest(t.Context(), queryEndpointPath, []byte(`{"sql":"SELECT 1"}`))
			srv.Router().ServeHTTP(queryResp, req)
		}()
		<-started

		// Let the query age before the freeze begins.
		synctest.Sleep(15 * time.Second)

		beginStart := time.Now()
		token := beginBackupFreeze(t, srv)
		beginElapsed := time.Since(beginStart)
		<-queryDone

		assert.Equal(backupFreezeReadGraceTimeout, beginElapsed, "begin cancels slow read at grace boundary")
		require.ErrorIs(*observedErr.Load(), context.Canceled)
		require.Equal(http.StatusServiceUnavailable, queryResp.Code, "canceled read response: %s", queryResp.Body.String())
		var errResp apiwire.ErrorResponse
		require.NoError(json.Unmarshal(queryResp.Body.Bytes(), &errResp))
		assert.Equal("query_canceled", errResp.Error)

		logLine := apitest.FindJSONLogLine(t, buf.String(), "canceling in-flight API read for backup freeze")
		assert.Equal("WARN", logLine["level"])
		assert.Equal(http.MethodPost, logLine["method"])
		assert.Equal(queryEndpointPath, logLine["path"])
		assert.Equal("20s", logLine["age"])

		endResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(endResp, endBackupFreeze(t, token))
		assert.Equal(http.StatusOK, endResp.Code)
	})
}

func TestBackupFreezeFailsFastNamingBlockingAPIReadAndReleasesGates(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		started := make(chan struct{})
		releaseStuck := make(chan struct{})
		store := &mockStore{messages: []APIMessage{{ID: 1, Subject: "hello"}}}
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         store,
			Logger:        testLogger(),
			OperationGate: NewSerialOperationGate(),
			SQLQueryRunner: func(_ context.Context, _ string, _ bool) (*query.QueryResult, *CacheBuildAccepted, error) {
				close(started)
				// Deliberately ignore ctx.Done() to simulate an uninterruptible reader.
				<-releaseStuck
				return &query.QueryResult{}, nil, nil
			},
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		stuckResp := httptest.NewRecorder()
		stuckDone := make(chan struct{})
		go func() {
			defer close(stuckDone)
			req := loopbackRequest(t.Context(), queryEndpointPath, []byte(`{"sql":"SELECT 1"}`))
			srv.Router().ServeHTTP(stuckResp, req)
		}()
		<-started

		synctest.Sleep(45 * time.Second)

		beginStart := time.Now()
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, loopbackRequest(t.Context(), backupFreezeBeginPath, nil))
		assert.Equal(backupFreezeQuiesceTimeout, time.Since(beginStart), "begin fails within quiesce budget, not minutes")
		require.Equal(http.StatusServiceUnavailable, resp.Code, "begin status: %s", resp.Body.String())

		var errResp apiwire.ErrorResponse
		require.NoError(json.Unmarshal(resp.Body.Bytes(), &errResp))
		assert.Equal("backup_readers_busy", errResp.Error)
		assert.Contains(errResp.Message, "POST /api/v1/query")
		assert.Contains(errResp.Message, "running for 1m15s")

		// Writer gate and read gate must both be released after a failed begin.
		assert.Equal(http.StatusBadRequest, gatedProbeStatus(t.Context(), srv), "writer gate released")
		msgResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(msgResp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages", nil))
		assert.Equal(http.StatusOK, msgResp.Code, "new API reads are not left frozen: %s", msgResp.Body.String())

		// A second begin while the stuck read is still active must still see and name it.
		secondResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(secondResp, loopbackRequest(t.Context(), backupFreezeBeginPath, nil))
		require.Equal(http.StatusServiceUnavailable, secondResp.Code, "second begin: %s", secondResp.Body.String())
		var secondErr apiwire.ErrorResponse
		require.NoError(json.Unmarshal(secondResp.Body.Bytes(), &secondErr))
		assert.Equal("backup_readers_busy", secondErr.Error)
		assert.Contains(secondErr.Message, "POST /api/v1/query")
		assert.Contains(secondErr.Message, "running for 1m45s")

		// Once the stuck read finishes, begin succeeds.
		close(releaseStuck)
		<-stuckDone
		token := beginBackupFreeze(t, srv)
		endResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(endResp, endBackupFreeze(t, token))
		assert.Equal(http.StatusOK, endResp.Code)
	})
}

func TestBackupFreezeHoldsNewAPIReadsUntilEndOrWatchdog(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		const apiKey = "secret-key"
		var queryCalls atomic.Int32
		store := &mockStore{messages: []APIMessage{{ID: 1, Subject: "hello"}}}
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080, APIKey: apiKey, AgentAccess: true}},
			Store:         store,
			Logger:        testLogger(),
			OperationGate: NewSerialOperationGate(),
			SQLQueryRunner: func(_ context.Context, _ string, _ bool) (*query.QueryResult, *CacheBuildAccepted, error) {
				queryCalls.Add(1)
				return &query.QueryResult{Columns: []string{"n"}, Rows: [][]any{{1}}}, nil, nil
			},
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		_, grantToken, _, err := srv.agentGrants.Issue(
			"reader-agent",
			[]agentgrant.Permission{agentgrant.PermissionSearchRead},
			[]agentgrant.SourceRef{{ID: 1, Type: "gmail", Identifier: "reader@example.test"}},
			time.Time{},
		)
		require.NoError(err)

		beginReq := loopbackRequest(t.Context(), backupFreezeBeginPath, nil)
		beginReq.Header.Set("X-Api-Key", apiKey)
		beginResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(beginResp, beginReq)
		require.Equal(http.StatusOK, beginResp.Code, beginResp.Body.String())
		var beginOut backupFreezeBeginResponse
		require.NoError(json.Unmarshal(beginResp.Body.Bytes(), &beginOut))

		// Health endpoints and unauthenticated requests are not blocked by the freeze.
		healthResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(healthResp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil))
		assert.Equal(http.StatusOK, healthResp.Code)

		authHealthReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
		authHealthReq.Header.Set("X-Api-Key", apiKey)
		authHealthResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(authHealthResp, authHealthReq)
		assert.Equal(http.StatusOK, authHealthResp.Code)
		assert.Contains(authHealthResp.Body.String(), "backup freeze")

		unauthResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(unauthResp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages", nil))
		assert.Equal(http.StatusUnauthorized, unauthResp.Code, "unauthenticated requests do not wait on freeze")

		// A delegated caller hitting an owner-only GET is rejected immediately
		// without waiting on or observing the freeze.
		delegatedDeniedReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/settings", nil)
		delegatedDeniedReq.Header.Set(apiprotocol.AgentTokenHeader, grantToken)
		delegatedDeniedResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(delegatedDeniedResp, delegatedDeniedReq)
		assert.Equal(http.StatusUnauthorized, delegatedDeniedResp.Code, "denied delegated read does not wait on freeze")

		// A mid-freeze POST /api/v1/query waits at the gate until freeze/end.
		heldQueryResp := httptest.NewRecorder()
		heldQueryDone := make(chan struct{})
		go func() {
			defer close(heldQueryDone)
			req := loopbackRequest(t.Context(), queryEndpointPath, []byte(`{"sql":"SELECT 1"}`))
			req.Header.Set("X-Api-Key", apiKey)
			srv.Router().ServeHTTP(heldQueryResp, req)
		}()

		synctest.Sleep(2 * time.Second)
		assert.Zero(queryCalls.Load(), "mid-freeze query must not run before freeze ends")
		select {
		case <-heldQueryDone:
			require.FailNow("mid-freeze query returned while freeze was active")
		default:
		}

		// Ending the freeze immediately unblocks the waiting query.
		endReq := endBackupFreeze(t, beginOut.Token)
		endReq.Header.Set("X-Api-Key", apiKey)
		endResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(endResp, endReq)
		require.Equal(http.StatusOK, endResp.Code)

		<-heldQueryDone
		assert.Equal(http.StatusOK, heldQueryResp.Code, "held query completes after end: %s", heldQueryResp.Body.String())
		assert.Equal(int32(1), queryCalls.Load())

		// During a longer freeze, owner and delegated reads fail with operation_in_progress
		// after operationGateWaitLimit without entering their handlers.
		beginReq2 := loopbackRequest(t.Context(), backupFreezeBeginPath, nil)
		beginReq2.Header.Set("X-Api-Key", apiKey)
		beginResp2 := httptest.NewRecorder()
		srv.Router().ServeHTTP(beginResp2, beginReq2)
		require.Equal(http.StatusOK, beginResp2.Code)

		ownerBusyReq := loopbackRequest(t.Context(), queryEndpointPath, []byte(`{"sql":"SELECT 1"}`))
		ownerBusyReq.Header.Set("X-Api-Key", apiKey)
		ownerBusyResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(ownerBusyResp, ownerBusyReq)
		require.Equal(http.StatusServiceUnavailable, ownerBusyResp.Code, ownerBusyResp.Body.String())
		var ownerErr apiwire.ErrorResponse
		require.NoError(json.Unmarshal(ownerBusyResp.Body.Bytes(), &ownerErr))
		assert.Equal("operation_in_progress", ownerErr.Error)
		assert.Contains(ownerErr.Message, "backup freeze")
		assert.Equal(int32(1), queryCalls.Load(), "timed-out mid-freeze query must never run")

		delegatedReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages", nil)
		delegatedReq.Header.Set(apiprotocol.AgentTokenHeader, grantToken)
		delegatedResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(delegatedResp, delegatedReq)
		require.Equal(http.StatusServiceUnavailable, delegatedResp.Code, delegatedResp.Body.String())
		var delegatedErr apiwire.ErrorResponse
		require.NoError(json.Unmarshal(delegatedResp.Body.Bytes(), &delegatedErr))
		assert.Equal("operation_in_progress", delegatedErr.Error)
		assert.Equal("another operation is running", delegatedErr.Message, "delegated error omits internal freeze label")

		// Watchdog expiry also unfreezes API reads.
		synctest.Sleep(backupFreezeWatchdogTimeout)
		afterWatchdogReq := loopbackRequest(t.Context(), queryEndpointPath, []byte(`{"sql":"SELECT 1"}`))
		afterWatchdogReq.Header.Set("X-Api-Key", apiKey)
		afterWatchdogResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(afterWatchdogResp, afterWatchdogReq)
		assert.Equal(http.StatusOK, afterWatchdogResp.Code, afterWatchdogResp.Body.String())
		assert.Equal(int32(2), queryCalls.Load())
	})
}

func TestBackupFreezeDoesNotBlockBackupCreateCLIRunAndQuiescesReadOnlyCLIRun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		readStarted := make(chan struct{})
		readCanceled := make(chan error, 1)
		var srv *Server
		store := &mockStore{
			runFunc: func(ctx context.Context, req CLIRunRequest, emit func(CLIRunEvent) error) error {
				if len(req.Args) >= 2 && req.Args[0] == "backup" && req.Args[1] == "create" {
					token := beginBackupFreeze(t, srv)
					endResp := httptest.NewRecorder()
					srv.Router().ServeHTTP(endResp, endBackupFreeze(t, token))
					require.Equal(http.StatusOK, endResp.Code)
					return emit(CLIRunEvent{Type: "stdout", Data: "snapshot ok\n"})
				}
				close(readStarted)
				<-ctx.Done()
				readCanceled <- ctx.Err()
				return ctx.Err()
			},
		}
		srv = NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         store,
			Logger:        testLogger(),
			OperationGate: NewSerialOperationGate(),
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		// Start a slow read-only cli/run command.
		exportResp := httptest.NewRecorder()
		exportDone := make(chan struct{})
		go func() {
			defer close(exportDone)
			req := loopbackRequest(t.Context(), "/api/v1/cli/run", []byte(`{"args":["export-messages"]}`))
			srv.Router().ServeHTTP(exportResp, req)
		}()
		<-readStarted

		// Run backup create via /api/v1/cli/run; its nested freeze/begin must
		// cancel the read-only export without deadlocking on backup create itself.
		backupResp := httptest.NewRecorder()
		backupReq := loopbackRequest(t.Context(), "/api/v1/cli/run", []byte(`{"args":["backup","create"]}`))
		srv.Router().ServeHTTP(backupResp, backupReq)
		<-exportDone

		assert.Equal(http.StatusOK, backupResp.Code, backupResp.Body.String())
		assert.Contains(backupResp.Body.String(), "snapshot ok")
		assert.ErrorIs(<-readCanceled, context.Canceled)
	})
}

func TestBackupFreezeDoesNotBlockOrCancelLogsCLIRun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		logsStarted := make(chan struct{})
		releaseLogs := make(chan struct{})
		var logsCtxErr atomic.Pointer[error]
		store := &mockStore{
			runFunc: func(ctx context.Context, _ CLIRunRequest, emit func(CLIRunEvent) error) error {
				close(logsStarted)
				select {
				case <-releaseLogs:
					err := ctx.Err()
					logsCtxErr.Store(&err)
					return emit(CLIRunEvent{Type: "stdout", Data: "tail ended\n"})
				case <-ctx.Done():
					err := ctx.Err()
					logsCtxErr.Store(&err)
					return ctx.Err()
				}
			},
		}
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         store,
			Logger:        testLogger(),
			OperationGate: NewSerialOperationGate(),
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		logsResp := httptest.NewRecorder()
		logsDone := make(chan struct{})
		go func() {
			defer close(logsDone)
			req := loopbackRequest(t.Context(), "/api/v1/cli/run", []byte(`{"args":["logs","--follow"]}`))
			srv.Router().ServeHTTP(logsResp, req)
		}()
		<-logsStarted

		// Begin must return immediately without waiting for the 5s grace window
		// or canceling the active logs --follow stream.
		beginStart := time.Now()
		token := beginBackupFreeze(t, srv)
		assert.Zero(time.Since(beginStart), "logs --follow must not delay freeze begin")
		select {
		case <-logsDone:
			require.FailNow("logs --follow must stay alive during backup freeze")
		default:
		}

		endResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(endResp, endBackupFreeze(t, token))
		require.Equal(http.StatusOK, endResp.Code)

		close(releaseLogs)
		<-logsDone
		assert.Equal(http.StatusOK, logsResp.Code, logsResp.Body.String())
		require.NoError(*logsCtxErr.Load(), "logs --follow context was not canceled")
	})
}

func TestBackupFreezeGatesReadsThroughLibraryHandler(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		queryStarted := make(chan struct{})
		var queryErr atomic.Pointer[error]
		store := &mockStore{messages: []APIMessage{{ID: 1, Subject: "library"}}}
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         store,
			Logger:        testLogger(),
			OperationGate: NewSerialOperationGate(),
			SQLQueryRunner: func(ctx context.Context, _ string, _ bool) (*query.QueryResult, *CacheBuildAccepted, error) {
				close(queryStarted)
				<-ctx.Done()
				err := ctx.Err()
				queryErr.Store(&err)
				return nil, nil, err
			},
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()
		handler := srv.Handler(nil)

		// In-flight POST /api/v1/query through Server.Handler is canceled after grace.
		queryResp := httptest.NewRecorder()
		queryDone := make(chan struct{})
		go func() {
			defer close(queryDone)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, queryEndpointPath, bytes.NewReader([]byte(`{"sql":"SELECT 1"}`)))
			req.Header.Set("Content-Type", "application/json")
			handler.ServeHTTP(queryResp, req)
		}()
		<-queryStarted

		beginResp := httptest.NewRecorder()
		handler.ServeHTTP(beginResp, httptest.NewRequestWithContext(t.Context(), http.MethodPost, backupFreezeBeginPath, nil))
		require.Equal(http.StatusOK, beginResp.Code, beginResp.Body.String())
		<-queryDone
		require.ErrorIs(*queryErr.Load(), context.Canceled)
		assert.Equal(http.StatusServiceUnavailable, queryResp.Code)

		var beginOut backupFreezeBeginResponse
		require.NoError(json.Unmarshal(beginResp.Body.Bytes(), &beginOut))

		// Mid-freeze GET /api/v1/messages through Server.Handler waits until End.
		msgResp := httptest.NewRecorder()
		msgDone := make(chan struct{})
		go func() {
			defer close(msgDone)
			handler.ServeHTTP(msgResp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages", nil))
		}()
		synctest.Sleep(2 * time.Second)
		select {
		case <-msgDone:
			require.FailNow("mid-freeze read through Server.Handler must wait until End")
		default:
		}

		endBody, err := json.Marshal(backupFreezeEndRequest(beginOut))
		require.NoError(err)
		endReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, backupFreezeEndPath, bytes.NewReader(endBody))
		endReq.Header.Set("Content-Type", "application/json")
		endResp := httptest.NewRecorder()
		handler.ServeHTTP(endResp, endReq)
		require.Equal(http.StatusOK, endResp.Code)

		<-msgDone
		assert.Equal(http.StatusOK, msgResp.Code, msgResp.Body.String())
	})
}

func TestBackupFreezeCancelsDetachedStatsSnapshotRefresh(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		var calls atomic.Int32
		secondStarted := make(chan struct{})
		secondCanceled := make(chan error, 1)
		store := &mockStore{
			stats: &StoreStats{MessageCount: 42},
			getStatsContextFunc: func(ctx context.Context) error {
				if calls.Add(1) == 1 {
					return nil
				}
				close(secondStarted)
				<-ctx.Done()
				secondCanceled <- ctx.Err()
				return ctx.Err()
			},
		}
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         store,
			Logger:        testLogger(),
			OperationGate: NewSerialOperationGate(),
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		// Prime the snapshot cache so a later slow refresh can return stale while
		// leaving its background goroutine running.
		firstResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(firstResp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stats", nil))
		require.Equal(http.StatusOK, firstResp.Code)

		staleResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(staleResp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stats", nil))
		require.Equal(http.StatusOK, staleResp.Code, "stats returns stale after wait budget")
		<-secondStarted

		// No HTTP request is in flight now, only the detached background stats refresh.
		token := beginBackupFreeze(t, srv)
		select {
		case err := <-secondCanceled:
			require.ErrorIs(err, context.Canceled)
		default:
			require.FailNow("detached stats refresh must be canceled and drained before begin returns")
		}

		endResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(endResp, endBackupFreeze(t, token))
		assert.Equal(http.StatusOK, endResp.Code)
	})
}

type routerFreezeCoordinator struct {
	srv   *Server
	token string
}

func (c *routerFreezeCoordinator) Begin(ctx context.Context) error {
	resp := httptest.NewRecorder()
	c.srv.Router().ServeHTTP(resp, loopbackRequest(ctx, backupFreezeBeginPath, nil))
	if resp.Code != http.StatusOK {
		return fmt.Errorf("freeze begin status %d: %s", resp.Code, resp.Body.String())
	}
	var out backupFreezeBeginResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		return err
	}
	c.token = out.Token
	return nil
}

func (c *routerFreezeCoordinator) End(ctx context.Context) error {
	body, err := json.Marshal(backupFreezeEndRequest{Token: c.token})
	if err != nil {
		return err
	}
	resp := httptest.NewRecorder()
	c.srv.Router().ServeHTTP(resp, loopbackRequest(ctx, backupFreezeEndPath, body))
	if resp.Code != http.StatusOK {
		return fmt.Errorf("freeze end status %d: %s", resp.Code, resp.Body.String())
	}
	return nil
}

func TestBackupFreezeCheckpointsRealSQLiteWALWhenAPIReadBlocksCheckpoint(t *testing.T) {
	t.Parallel()
	// The freeze gives running reads a grace period before it cancels them.
	synctest.Test(t, testBackupFreezeCheckpointsRealSQLiteWAL)
}

func testBackupFreezeCheckpointsRealSQLiteWAL(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dbPath := filepath.Join(t.TempDir(), "msgvault.db")
	writer, err := sql.Open("sqlite3", "file:"+dbPath+"?_journal_mode=WAL")
	require.NoError(err)
	writer.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = writer.Close() })
	_, err = writer.ExecContext(t.Context(), "PRAGMA wal_autocheckpoint=0")
	require.NoError(err)
	_, err = writer.ExecContext(t.Context(), "CREATE TABLE messages (id INTEGER PRIMARY KEY, subject TEXT)")
	require.NoError(err)
	_, err = writer.ExecContext(t.Context(), "INSERT INTO messages (subject) VALUES ('one'), ('two')")
	require.NoError(err)

	readStarted := make(chan struct{})
	srv := NewServerWithOptions(ServerOptions{
		Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Logger:        testLogger(),
		OperationGate: NewSerialOperationGate(),
		SQLQueryRunner: func(ctx context.Context, _ string, _ bool) (*query.QueryResult, *CacheBuildAccepted, error) {
			ro, openErr := sql.Open("sqlite3", "file:"+dbPath+"?mode=ro")
			if openErr != nil {
				return nil, nil, openErr
			}
			defer func() { _ = ro.Close() }()
			tx, txErr := ro.BeginTx(context.WithoutCancel(ctx), &sql.TxOptions{ReadOnly: true})
			if txErr != nil {
				return nil, nil, txErr
			}
			defer func() { _ = tx.Rollback() }()
			var n int
			if scanErr := tx.QueryRowContext(context.WithoutCancel(ctx), "SELECT count(*) FROM messages").Scan(&n); scanErr != nil {
				return nil, nil, scanErr
			}
			close(readStarted)
			<-ctx.Done()
			return nil, nil, ctx.Err()
		},
	})
	t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })

	queryResp := httptest.NewRecorder()
	queryDone := make(chan struct{})
	go func() {
		defer close(queryDone)
		req := loopbackRequest(t.Context(), queryEndpointPath, []byte(`{"sql":"SELECT count(*) FROM messages"}`))
		srv.Router().ServeHTTP(queryResp, req)
	}()
	select {
	case <-readStarted:
	case <-time.After(10 * time.Second):
		stacktest.Dump(t)
		require.FailNow("API read did not open its SQLite read transaction")
	}

	// Prove the in-flight API read genuinely blocks a truncating WAL checkpoint.
	probeDB, err := sql.Open("sqlite3", "file:"+dbPath+"?_busy_timeout=0")
	require.NoError(err)
	t.Cleanup(func() { _ = probeDB.Close() })
	var busy, logFrames, checkpointed int
	require.NoError(probeDB.QueryRowContext(t.Context(), "PRAGMA wal_checkpoint(TRUNCATE)").
		Scan(&busy, &logFrames, &checkpointed))
	require.NotZero(busy, "in-flight API read transaction must block wal_checkpoint(TRUNCATE)")

	session, err := backup.OpenFrozenSession(t.Context(), dbPath, &routerFreezeCoordinator{srv: srv})
	require.NoError(err, "OpenFrozenSession must succeed once freeze cancels the blocking API read")
	t.Cleanup(func() { _ = session.Close() })
	assert.Positive(session.PageCount)

	select {
	case <-queryDone:
	case <-time.After(10 * time.Second):
		stacktest.Dump(t)
		require.FailNow("canceled API read goroutine did not exit")
	}
	assert.Equal(http.StatusServiceUnavailable, queryResp.Code, queryResp.Body.String())
	var errResp apiwire.ErrorResponse
	require.NoError(json.Unmarshal(queryResp.Body.Bytes(), &errResp))
	assert.Equal("query_canceled", errResp.Error)
}
