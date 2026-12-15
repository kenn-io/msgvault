package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type recordingOperationGate struct {
	mu         sync.Mutex
	allow      bool
	beginCalls int
	doneCalls  int
}

func (g *recordingOperationGate) BeginWork() (func(), bool) {
	return g.BeginWorkContext(context.Background())
}

func (g *recordingOperationGate) BeginWorkContext(ctx context.Context) (func(), bool) {
	if ctx != nil && ctx.Err() != nil {
		return func() {}, false
	}
	g.mu.Lock()
	g.beginCalls++
	allow := g.allow
	g.mu.Unlock()
	if !allow {
		return func() {}, false
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.doneCalls++
			g.mu.Unlock()
		})
	}, true
}

func (g *recordingOperationGate) counts() (int, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.beginCalls, g.doneCalls
}

func TestOperationGateMiddlewareSkipsReadMethods(t *testing.T) {
	t.Parallel()
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
		t.Run(method, func(t *testing.T) {
			assert := assert.New(t)

			gate := &recordingOperationGate{allow: true}
			called := false
			handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusNoContent)
			}))

			req := httptest.NewRequestWithContext(t.Context(), method, "/api/v1/messages", nil)
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)
			assert.True(called, "handler called")
			assert.Equal(http.StatusNoContent, resp.Code, "status")
			begin, done := gate.counts()
			assert.Equal(0, begin, "begin calls")
			assert.Equal(0, done, "done calls")
		})
	}
}

func TestOperationGateMiddlewareBypassesUnauthenticatedRequests(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	gate := &recordingOperationGate{allow: false}
	called := false
	authorized := func(r *http.Request) bool {
		return r.Header.Get("X-Api-Key") == "secret"
	}
	handler := operationGateMiddleware(gate, authorized)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusUnauthorized)
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/sync", nil)
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	assert.True(called, "unauthenticated request passes through to the auth layer")
	assert.Equal(http.StatusUnauthorized, resp.Code, "status")
	begin, done := gate.counts()
	assert.Equal(0, begin, "unauthenticated request must not touch gate state")
	assert.Equal(0, done, "done calls")

	authedReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/sync", nil)
	authedReq.Header.Set("X-Api-Key", "secret")
	authedResp := httptest.NewRecorder()
	handler.ServeHTTP(authedResp, authedReq)
	begin, _ = gate.counts()
	assert.Equal(1, begin, "authenticated request is gated")
}

func TestOperationGateMiddlewareGatesMutatingMethods(t *testing.T) {
	t.Parallel()
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			gate := &recordingOperationGate{allow: true}
			handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))

			req := httptest.NewRequestWithContext(t.Context(), method, "/api/v1/cli/collections", nil)
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)

			assert.Equal(t, http.StatusNoContent, resp.Code, "status")
			begin, done := gate.counts()
			assert.Equal(t, 1, begin, "begin calls")
			assert.Equal(t, 1, done, "done calls")
		})
	}
}

func TestOperationGateMiddlewareSkipsUnauthorizedDelegatedCLIRun(t *testing.T) {
	t.Parallel()
	grant := &agentgrant.Grant{Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate}}
	for _, tc := range []struct {
		name    string
		grant   *agentgrant.Grant
		command string
		calls   int
	}{
		{name: "draft.create", grant: grant, command: CLIRunDraftReplyCommand, calls: 1},
		{name: "missing permission", grant: &agentgrant.Grant{}, command: CLIRunDraftReplyCommand},
		{name: "nil grant", command: CLIRunDraftReplyCommand},
		{name: "owner command", grant: grant, command: "remove-account"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			gate := &recordingOperationGate{allow: true}
			handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			body, err := json.Marshal(CLIRunRequest{Args: []string{tc.command, "42"}})
			require.NoError(t, err)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", strings.NewReader(string(body)))
			req = req.WithContext(context.WithValue(req.Context(), requestSecurityContextKey{}, requestSecurity{
				auth: requestAuthentication{Mode: AuthModeDelegated, Grant: tc.grant},
			}))
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)
			assert.Equal(http.StatusNoContent, resp.Code)
			begin, done := gate.counts()
			assert.Equal(tc.calls, begin)
			assert.Equal(tc.calls, done)
		})
	}
}

func TestOperationGateMiddlewareSkipsDaemonShutdownAndRestart(t *testing.T) {
	t.Parallel()
	for _, path := range []string{DaemonShutdownPath, "/api/v1/daemon/restart"} {
		t.Run(path, func(t *testing.T) {
			gate := &recordingOperationGate{allow: false}
			called := false
			handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusAccepted)
			}))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil)
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)
			assert.True(t, called, "handler called")
			assert.Equal(t, http.StatusAccepted, resp.Code, "status")
			begin, done := gate.counts()
			assert.Equal(t, 0, begin, "begin calls")
			assert.Equal(t, 0, done, "done calls")
		})
	}
}

func TestOperationGateMiddlewareSkipsLogCLIRunAndRestoresBody(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	gate := &recordingOperationGate{allow: false}
	handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Args []string `json:"args"`
		}
		if assert.NoError(json.NewDecoder(r.Body).Decode(&req), "decode body") {
			assert.Equal([]string{"logs", "--follow"}, req.Args, "args")
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", strings.NewReader(`{"args":["logs","--follow"]}`))
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	assert.Equal(http.StatusNoContent, resp.Code, "status")
	begin, done := gate.counts()
	assert.Equal(0, begin, "begin calls")
	assert.Equal(0, done, "done calls")
}

func TestOperationGateMiddlewareRejectsOversizedCLIRunInspectionBody(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	gate := &recordingOperationGate{allow: false}
	handlerCalled := false
	handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		handlerCalled = true
		w.WriteHeader(http.StatusNoContent)
	}))

	body := `{"args":["logs"],"padding":"` + strings.Repeat("x", 2<<20) + `"}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", strings.NewReader(body))
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	assert.Equal(http.StatusRequestEntityTooLarge, resp.Code, "status")
	assert.Equal("application/json", resp.Header().Get("Content-Type"), "content type")
	var errResp ErrorResponse
	if assert.NoError(json.Unmarshal(resp.Body.Bytes(), &errResp), "decode error envelope") {
		assert.Equal("request_too_large", errResp.Error, "error code")
	}
	assert.False(handlerCalled, "handler should not receive oversized classification body")
	begin, done := gate.counts()
	assert.Equal(0, begin, "begin calls")
	assert.Equal(0, done, "done calls")
}

func TestOperationGateMiddlewareStillGatesMutatingCLIRun(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
	}{
		{"create-subset", `{"args":["create-subset","subset"]}`},
		{"person sweep run", `{"args":["person","sweep","run","--person=7"]}`},
		{"person sweep status", `{"args":["person","sweep","status"]}`},
		{"policy set", `{"args":["policy","set","1","room","cold"]}`},
		{"import", `{"args":["import-mbox","archive.mbox"]}`},
		{"unknown flag", `{"args":["embeddings","--account","status","build"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			gate := &recordingOperationGate{allow: true}
			handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", strings.NewReader(tc.body))
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)

			assert.Equal(http.StatusNoContent, resp.Code, "status")
			begin, done := gate.counts()
			assert.Equal(1, begin, "begin calls")
			assert.Equal(1, done, "done calls")
		})
	}
}

func TestOperationGateMiddlewareRejectsUnavailableGate(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	gate := &recordingOperationGate{allow: false}
	called := false
	handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/accounts", nil)
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	assert.False(called, "handler should not run")
	assert.Equal(http.StatusServiceUnavailable, resp.Code, "status")
	assert.Equal("application/json", resp.Header().Get("Content-Type"), "content type")
	var errResp ErrorResponse
	if assert.NoError(json.Unmarshal(resp.Body.Bytes(), &errResp), "decode error envelope") {
		assert.Equal("server_busy", errResp.Error, "error code")
		assert.Equal("server is busy or shutting down", errResp.Message, "error message")
	}
	begin, done := gate.counts()
	assert.Equal(1, begin, "begin calls")
	assert.Equal(0, done, "done calls")
}

func TestOperationGateMiddlewareStopsWaitingWhenRequestContextCancels(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	gate := NewSerialOperationGate()
	release, ok := gate.BeginWork()
	require.True(ok, "occupy gate")

	handlerCalled := make(chan struct{}, 1)
	handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		handlerCalled <- struct{}{}
		w.WriteHeader(http.StatusNoContent)
	}))

	ctx, cancel := context.WithCancel(t.Context())
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/accounts", nil).WithContext(ctx)
	resp := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		handler.ServeHTTP(resp, req)
		close(done)
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		release()
		require.FailNow("handler did not return after request cancellation")
	}
	release()

	select {
	case <-handlerCalled:
		assert.Fail("handler should not run after request cancellation")
	default:
	}
	assert.Equal(http.StatusServiceUnavailable, resp.Code, "status")
}

type parkedContext struct {
	context.Context

	parked chan struct{}
	once   sync.Once
}

func (c *parkedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.parked) })
	return c.Context.Done()
}

func waitForParkedContext(t *testing.T, parked <-chan struct{}, work string) {
	t.Helper()
	select {
	case <-parked:
	case <-time.After(time.Second):
		require.FailNowf(t, "operation gate wait timed out", "%s did not park on the operation gate", work)
	}
}

func TestServerEmbeddingsCommandsLeaveOperationGateToRunner(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"embeddings", "--config", "status", "build"},
		{"embeddings", "optimize"},
		{"embeddings", "--verbose", "optimize", "--drop", "2"},
		{"embeddings", "-vv", "optimize"},
		{"embeddings", "--log-level", "debug", "optimize"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			gate := NewSerialOperationGate()
			release, ok := gate.BeginWorkContext(t.Context())
			require.True(ok)
			defer release()
			ran := false
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
				Store: &mockStore{runFunc: func(_ context.Context, req CLIRunRequest, _ func(CLIRunEvent) error) error {
					ran = true
					assert.Equal(args, req.Args)
					return nil
				}},
				Logger: testLogger(), OperationGate: gate,
			})
			defer func() { require.NoError(srv.Shutdown(t.Context())) }()
			body, err := json.Marshal(CLIRunRequest{Args: args})
			require.NoError(err)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			srv.Router().ServeHTTP(response, req)
			assert.True(ran, "the coordinator owns admission instead of middleware")
			assert.Equal(http.StatusOK, response.Code, response.Body.String())
		})
	}
}

func TestServerBackgroundOperationGateStopsWhenContextCancelsBehindRequest(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	gate := NewSerialOperationGate()
	srv := &Server{operationGate: gate}
	activeRelease, ok := gate.BeginLabeledWorkContext(t.Context(), "active work")
	require.True(ok, "hold gate")
	requestCtx, requestCancel := context.WithCancel(t.Context())
	requestParked := make(chan struct{})
	requestResult := make(chan bool, 1)
	go func() {
		release, acquired := gate.BeginRequestWorkContext(&parkedContext{
			Context: requestCtx,
			parked:  requestParked,
		}, "queued request")
		if acquired {
			release()
		}
		requestResult <- acquired
	}()
	waitForParkedContext(t, requestParked, "request")

	backgroundCtx, backgroundCancel := context.WithCancel(t.Context())
	backgroundParked := make(chan struct{})
	backgroundResult := make(chan bool, 1)
	go func() {
		release, acquired := srv.beginBackgroundOperationGateWork(&parkedContext{
			Context: backgroundCtx,
			parked:  backgroundParked,
		}, "background work")
		if acquired {
			release()
		}
		backgroundResult <- acquired
	}()
	waitForParkedContext(t, backgroundParked, "background work")

	backgroundCancel()
	select {
	case acquired := <-backgroundResult:
		assert.False(acquired, "parked background work must escape after context cancellation")
	case <-time.After(time.Second):
		require.FailNow("background acquisition did not return after context cancellation")
	}

	requestCancel()
	select {
	case acquired := <-requestResult:
		assert.False(acquired, "request cleanup should release its waiter")
	case <-time.After(time.Second):
		require.FailNow("request waiter did not clean up")
	}
	activeRelease()
	assert.False(gate.HasRequestWaiters(), "request waiter must be removed after cancellation")
}

func TestServerBackgroundOperationGateStopsWhenDrainStartsBehindRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		startDrain func(*SerialOperationGate) <-chan error
	}{
		{
			name: "StartDrain",
			startDrain: func(gate *SerialOperationGate) <-chan error {
				gate.StartDrain()
				return nil
			},
		},
		{
			name: "Drain",
			startDrain: func(gate *SerialOperationGate) <-chan error {
				done := make(chan error, 1)
				go func() { done <- gate.Drain(t.Context()) }()
				return done
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			gate := NewSerialOperationGate()
			srv := &Server{operationGate: gate}
			activeRelease, ok := gate.BeginLabeledWorkContext(t.Context(), "active work")
			require.True(ok, "hold gate")
			requestCtx, requestCancel := context.WithCancel(t.Context())
			requestParked := make(chan struct{})
			requestResult := make(chan bool, 1)
			go func() {
				release, acquired := gate.BeginRequestWorkContext(&parkedContext{
					Context: requestCtx,
					parked:  requestParked,
				}, "queued request")
				if acquired {
					release()
				}
				requestResult <- acquired
			}()
			waitForParkedContext(t, requestParked, "request")

			backgroundCtx := t.Context()
			backgroundParked := make(chan struct{})
			backgroundResult := make(chan bool, 1)
			go func() {
				release, acquired := srv.beginBackgroundOperationGateWork(&parkedContext{
					Context: backgroundCtx,
					parked:  backgroundParked,
				}, "background work")
				if acquired {
					release()
				}
				backgroundResult <- acquired
			}()
			waitForParkedContext(t, backgroundParked, "background work")

			drainDone := tt.startDrain(gate)
			select {
			case acquired := <-backgroundResult:
				assert.False(acquired, "parked background work must escape when drain starts")
			case <-time.After(time.Second):
				require.FailNow("background acquisition did not return after drain started")
			}
			select {
			case acquired := <-requestResult:
				assert.False(acquired, "queued request must be rejected during drain")
			case <-time.After(time.Second):
				require.FailNow("request waiter did not return after drain started")
			}

			requestCancel()
			activeRelease()
			if drainDone != nil {
				select {
				case err := <-drainDone:
					require.NoError(err, "drain")
				case <-time.After(time.Second):
					require.FailNow("drain did not finish after active work released")
				}
			}
		})
	}
}

func TestSerialOperationGateDrainRejectsQueuedWorkAndWaitsForActive(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	gate := NewSerialOperationGate()

	releaseActive, ok := gate.BeginWork()
	require.True(ok, "begin active work")

	queuedDone := make(chan bool, 1)
	go func() {
		releaseQueued, queuedOK := gate.BeginWorkContext(t.Context())
		if queuedOK {
			releaseQueued()
		}
		queuedDone <- queuedOK
	}()

	select {
	case queuedOK := <-queuedDone:
		assert.Fail("queued work returned before drain", "ok=%v", queuedOK)
	case <-time.After(25 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check: active work keeps queued work waiting
	}

	drainDone := make(chan error, 1)
	go func() {
		drainDone <- gate.Drain(t.Context())
	}()

	select {
	case queuedOK := <-queuedDone:
		assert.False(queuedOK, "queued work should be rejected by drain")
	case <-time.After(5 * time.Second):
		releaseActive()
		require.FailNow("queued work did not return after drain started")
	}

	select {
	case err := <-drainDone:
		assert.Fail("drain returned before active work released", "err=%v", err)
	case <-time.After(25 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check: unreleased active work keeps the drain waiting
	}

	releaseActive()
	select {
	case err := <-drainDone:
		require.NoError(err, "drain")
	case <-time.After(5 * time.Second):
		require.FailNow("drain did not finish after active work released")
	}

	releaseAfterDrain, ok := gate.BeginWork()
	if ok {
		releaseAfterDrain()
	}
	assert.False(ok, "new work should be rejected after drain")
}

func TestServerOperationGateWrapsMutatingRequests(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	gate := &recordingOperationGate{allow: true}
	srv := NewServerWithOptions(ServerOptions{
		Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Logger:        testLogger(),
		OperationGate: gate,
	})

	getReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil)
	getResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(getResp, getReq)
	assert.Equal(http.StatusOK, getResp.Code, "health status")

	postReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/accounts", nil)
	postResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(postResp, postReq)
	assert.Equal(http.StatusBadRequest, postResp.Code, "bad account request status")

	begin, done := gate.counts()
	require.Equal(1, begin, "mutating request should enter gate")
	assert.Equal(1, done, "mutating request should release gate")
}

func TestOperationGateMiddlewareSkipsReadOnlyCLIRunCommands(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
	}{
		{"export-messages", `{"args":["export-messages","--start","2026-07-20T00:00:00Z","--end","2026-07-21T00:00:00Z"]}`},
		{"diagnose-gmail-inventory", `{"args":["diagnose-gmail-inventory","--source-id","1","--json"]}`},
		{"export-discord", `{"args":["export-discord"]}`},
		{"list-folders", `{"args":["list-folders"]}`},
		{"list-telegram-chats", `{"args":["list-telegram-chats"]}`},
		{"attachment verify", `{"args":["attachment","verify","--limit=10","--json"]}`},
		{"policy list", `{"args":["policy","list"]}`},
		{"embeddings list", `{"args":["embeddings","list"]}`},
		{"embeddings value flag before status", `{"args":["embeddings","--source","42","--json=true","status"]}`},
		{"person sweep history", `{"args":["person","sweep","history","--json"]}`},
		{"person sweep show", `{"args":["person","sweep","show","--json","attempt-1"]}`},
		{"person tiers preview", `{"args":["person","tiers","preview","--json"]}`},
		{"person tiers explain", `{"args":["person","tiers","explain","7"]}`},
		{"list-deletions", `{"args":["list-deletions"]}`},
		{"show-deletion with id", `{"args":["show-deletion","batch-123"]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			gate := &recordingOperationGate{allow: false}
			called := false
			handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusNoContent)
			}))

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", strings.NewReader(tc.body))
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)

			assert.True(called, "read-only command should bypass the gate")
			assert.Equal(http.StatusNoContent, resp.Code, "status")
			begin, _ := gate.counts()
			assert.Equal(0, begin, "begin calls")
		})
	}
}

func TestOperationGateMiddlewareSkipsSelfGatedCLIRunCommands(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	gate := &recordingOperationGate{allow: false}
	called := false
	handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", strings.NewReader(`{"args":["backup","create"]}`))
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	assert.True(called, "self-gated command should bypass the middleware gate even while another holder is active")
	assert.Equal(http.StatusNoContent, resp.Code, "status")
	begin, _ := gate.counts()
	assert.Equal(0, begin, "begin calls")
}

func TestOperationGateMiddlewareSkipsReadOnlyPaths(t *testing.T) {
	t.Parallel()
	paths := []struct{ method, path string }{
		{http.MethodPost, "/api/v1/query"},
		{http.MethodPost, "/api/v1/query/archive"},
		{http.MethodPost, "/api/v1/cli/add-calendar/plan"},
		{http.MethodPost, "/api/v1/cli/delete-staged/plan"},
		{http.MethodPost, "/api/v1/cli/embeddings/plan"},
		{http.MethodPost, "/api/v1/cli/deduplicate/plan"},
		{http.MethodPost, "/api/v1/carddav/microsoft/authorize"},
		{http.MethodDelete, "/api/v1/carddav/microsoft/authorize/state"},
	}
	for _, tc := range paths {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			assert := assert.New(t)
			gate := &recordingOperationGate{allow: false}
			called := false
			handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusNoContent)
			}))

			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, nil)
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)

			assert.True(called, "read-only path should bypass the gate")
			begin, _ := gate.counts()
			assert.Equal(0, begin, "begin calls")
		})
	}
}

func TestOperationGateMiddlewareSkipsReadOnlyAnalyticalPosts(t *testing.T) {
	t.Parallel()
	paths := []string{
		"/api/v1/explore",
		"/api/v1/explore/groups",
		"/api/v1/explore/preflight",
		"/api/v1/explore/match-counts",
		"/api/v1/explore/files",
		"/api/v1/files/search",
		"/api/v1/files/groups",
		"/api/v1/participants/search",
		"/api/v1/participants/7/summary",
		"/api/v1/participants/7/timeline",
		"/api/v1/participants/7/files/search",
		"/api/v1/people/7/files/search",
		"/api/v1/domains/search",
		"/api/v1/domains/example.com/summary",
		"/api/v1/domains/example.com/timeline",
		"/api/v1/domains/example.com/files/search",
		"/api/v1/relationships",
		"/api/v1/relationships/7/calendar",
		"/api/v1/relationships/7/timeline",
		"/api/v1/meetings/actions",
		"/api/v1/meetings/context",
		"/api/v1/meetings/metrics",
		"/api/v1/search/coverage",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			assert := assert.New(t)
			gate := &recordingOperationGate{allow: false}
			called := false
			handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusNoContent)
			}))

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(`{}`))
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)

			assert.True(called, "read-only analytical POST should bypass the gate")
			assert.Equal(http.StatusNoContent, resp.Code, "status")
			begin, _ := gate.counts()
			assert.Equal(0, begin, "begin calls")
		})
	}
}

func TestOperationGateMessageTagsExactRoute(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path       string
		wantStatus int
	}{
		{"/api/v1/messages/7/tags", http.StatusNoContent},
		{"/api/v1/messages/7/attachments/tags", http.StatusServiceUnavailable},
	} {
		t.Run(tc.path, func(t *testing.T) {
			assert := assert.New(t)
			gate := &recordingOperationGate{allow: false}
			called := false
			handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader(`{}`))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			assert.Equal(tc.wantStatus, response.Code)
			assert.Equal(tc.wantStatus == http.StatusNoContent, called)
		})
	}
}

func TestOperationGateMiddlewareSkipsTelegramChatsRefreshWhileGateHeld(t *testing.T) {
	t.Parallel()
	gate := NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "msgvault sync-telegram")
	require.True(t, ok, "occupy operation gate")
	defer release()

	called := false
	handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodPost, telegramChatsRefreshPath, http.NoBody))

	assert.True(t, called, "Telegram chat refresh should bypass the held operation gate")
	assert.Equal(t, http.StatusOK, resp.Code)
}

func TestOperationGateMiddlewareSkipsCardDAVAccountTestWhileGateHeld(t *testing.T) { //nolint:paralleltest // swaps the package-level operationGateWaitLimit
	require := require.New(t)
	assert := assert.New(t)

	oldLimit := operationGateWaitLimit
	operationGateWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = oldLimit })

	gate := NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "msgvault sync")
	require.True(ok, "occupy operation gate")
	defer release()

	called := false
	handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, cardDAVAccountTestPath, strings.NewReader(`{}`))
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	assert.True(called, "CardDAV connection test should bypass the held operation gate")
	assert.Equal(http.StatusNoContent, resp.Code, "status")
}

// TestReadOnlyPostRoutePatternsMatchExplorationRoutes pins the gate's
// read-only POST table to the registered analytical routes: every POST
// operation tagged "Exploration" (registerExploreRoute and the search
// coverage route) must be classified read-only, and the table must not
// carry stale entries for routes that no longer exist. The remote-image proxy,
// CardDAV account test, participant completion, evidence preparation, Saved View
// run, meeting actions, context, and metrics, and message tag endpoints are
// pinned non-Exploration entries. Message tags acquire the gate in their handler
// for writes. Each entry must remain a POST route.
func TestReadOnlyPostRoutePatternsMatchExplorationRoutes(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	doc := OpenAPIDocument()
	remoteImage := doc.Paths[remoteImagePath]
	require.NotNil(remoteImage, "remote-image proxy route must exist")
	require.NotNil(remoteImage.Post, "remote-image proxy must be registered as POST")
	require.Nil(remoteImage.Get, "remote-image proxy must not be reachable via GET")
	cardDAVAccountTest := doc.Paths[cardDAVAccountTestPath]
	require.NotNil(cardDAVAccountTest, "CardDAV account test route must exist")
	require.NotNil(cardDAVAccountTest.Post, "CardDAV account test must be registered as POST")
	require.Nil(cardDAVAccountTest.Get, "CardDAV account test must not be reachable via GET")
	completionPath := "/api/v1/participants/completions"
	completion := doc.Paths[completionPath]
	require.NotNil(completion, "participant completion route must exist")
	require.NotNil(completion.Post, "participant completion must be registered as POST")

	messageTagsPath := "/api/v1/messages/{id}/tags"
	messageTags := doc.Paths[messageTagsPath]
	require.NotNil(messageTags, "message tags route must exist")
	require.NotNil(messageTags.Post, "message tags must be registered as POST")

	meetingActionsPath := "/api/v1/meetings/actions"
	meetingContextPath := "/api/v1/meetings/context"
	meetingMetricsPath := "/api/v1/meetings/metrics"

	expected := []string{remoteImagePath, cardDAVAccountTestPath, telegramChatsRefreshPath, completionPath, kataEvidencePreparePath, "/api/v1/saved-views/{id}/run", messageTagsPath, "/api/v1/people/delivery-policy/read", meetingActionsPath, meetingContextPath, meetingMetricsPath, "/api/v1/sources/{source_id}/account-attribution/repair", "/api/v1/messages/{id}/archive"}
	for path, item := range doc.Paths {
		if item.Post != nil && slices.Contains(item.Post.Tags, "Exploration") {
			expected = append(expected, path)
		}
	}
	slices.Sort(expected)
	table := slices.Clone(readOnlyPostRoutePatterns)
	slices.Sort(table)
	assert.Equal(t, expected, table,
		"readOnlyPostRoutePatterns must match the POST routes tagged Exploration plus the "+
			"pinned POST routes that bypass the middleware gate; classify new analytical routes consciously in "+
			"operation_gate.go")
}

// gateAnalyticsEngine backs the read-only analytical routes with minimal
// successful responses so gate-bypass tests can assert 200s end to end.
type gateAnalyticsEngine struct {
	*querytest.MockEngine
}

func (e *gateAnalyticsEngine) Explore(context.Context, query.ExploreRequest) (*query.ExploreResponse, error) {
	return &query.ExploreResponse{CacheRevision: "rev"}, nil
}

func (e *gateAnalyticsEngine) ExploreCoverage(context.Context, query.ExploreCoverageRequest, func([]int64) error) (*query.ExploreCoverageResult, error) {
	return &query.ExploreCoverageResult{}, nil
}

func (e *gateAnalyticsEngine) ExploreGroups(context.Context, query.ExploreGroupRequest) (*query.ExploreGroupResponse, error) {
	return &query.ExploreGroupResponse{}, nil
}

func (e *gateAnalyticsEngine) ExploreSelectionStats(context.Context, query.ExploreSelectionRequest) (*query.ExploreSelectionStats, error) {
	return &query.ExploreSelectionStats{}, nil
}

func (e *gateAnalyticsEngine) ExploreFiles(context.Context, query.ExploreFilesRequest) (*query.ExploreFilesResponse, error) {
	return &query.ExploreFilesResponse{}, nil
}

func (e *gateAnalyticsEngine) ExploreMatchCounts(context.Context, query.ExploreMatchCountsRequest) (*query.ExploreMatchCountsResponse, error) {
	return &query.ExploreMatchCountsResponse{}, nil
}

func (e *gateAnalyticsEngine) SearchPeople(context.Context, query.PersonSearchRequest) (*query.PersonSearchResponse, error) {
	return &query.PersonSearchResponse{}, nil
}

func (e *gateAnalyticsEngine) GetPerson(context.Context, int64, query.Context, []int64) (*query.PersonSummary, error) {
	return &query.PersonSummary{ID: 7}, nil
}

func (e *gateAnalyticsEngine) GetPersonSummary(context.Context, int64, query.ExploreRequest, []int64) (*query.PersonSearchResponse, error) {
	return &query.PersonSearchResponse{Rows: []query.PersonSummary{{ID: 7}}}, nil
}

func (e *gateAnalyticsEngine) SearchDomains(context.Context, query.DomainSearchRequest) (*query.DomainSearchResponse, error) {
	return &query.DomainSearchResponse{}, nil
}

func (e *gateAnalyticsEngine) GetDomain(context.Context, string, query.Context) (*query.DomainSummary, error) {
	return &query.DomainSummary{}, nil
}

func (e *gateAnalyticsEngine) GetDomainSummary(context.Context, string, query.ExploreRequest) (*query.DomainSearchResponse, error) {
	return &query.DomainSearchResponse{}, nil
}

func (e *gateAnalyticsEngine) Relationships(context.Context, query.RelationshipsRequest) (*query.RelationshipsResponse, error) {
	return &query.RelationshipsResponse{}, nil
}

func (e *gateAnalyticsEngine) RelationshipTimeline(context.Context, query.RelationshipTimelineRequest) (*query.RelationshipTimelineResponse, error) {
	return &query.RelationshipTimelineResponse{}, nil
}

func (e *gateAnalyticsEngine) RelationshipCalendar(context.Context, query.RelationshipCalendarRequest) (*query.RelationshipCalendarResponse, error) {
	return &query.RelationshipCalendarResponse{}, nil
}

func (e *gateAnalyticsEngine) ResolveCanonicalParticipant(_ context.Context, id int64) (int64, error) {
	return id, nil
}

func (e *gateAnalyticsEngine) ListPersonInboxes(context.Context, query.PersonInboxRequest) (*query.PersonInboxResponse, error) {
	return &query.PersonInboxResponse{Rows: []query.PersonInboxRow{}, CacheRevision: "rev"}, nil
}

func (e *gateAnalyticsEngine) SearchFiles(context.Context, query.FileSearchRequest) (*query.FileSearchResponse, error) {
	return &query.FileSearchResponse{}, nil
}

// gateFilesStore adds the file-metadata catalog capability the files search
// route requires so the gate-bypass test can exercise it end to end.
type gateFilesStore struct {
	*mockStore
}

func (s *gateFilesStore) GetFileMetadata(context.Context, int64) (*store.FileMetadata, error) {
	return &store.FileMetadata{}, nil
}

func (s *gateFilesStore) GetFileMetadataBatch(context.Context, []int64) (map[int64]store.FileMetadata, error) {
	return map[int64]store.FileMetadata{}, nil
}

// TestServerReadOnlyAnalyticalPostsBypassHeldOperationGate is the regression
// for read-only analytical POSTs queueing behind archive operations: while a
// long operation holds the gate, representative analytical endpoints must
// answer immediately instead of returning operation_in_progress, and a
// mutating POST must still be turned away naming the holder.
func TestServerReadOnlyAnalyticalPostsBypassHeldOperationGate(t *testing.T) { //nolint:paralleltest // swaps the package-level operationGateWaitLimit
	require := require.New(t)
	assert := assert.New(t)

	oldLimit := operationGateWaitLimit
	operationGateWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = oldLimit })

	gate := NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "msgvault embeddings build")
	require.True(ok, "occupy gate")
	defer release()

	st := testutil.NewSQLiteTestStore(t)
	view := createRunTestView(t, st, "Everything", `{}`)
	srv := NewServerWithOptions(ServerOptions{
		Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:          &gateFilesStore{mockStore: &mockStore{}},
		Engine:         &gateAnalyticsEngine{MockEngine: &querytest.MockEngine{}},
		Logger:         testLogger(),
		OperationGate:  gate,
		SavedViewStore: st,
	})

	readOnly := []string{
		"/api/v1/explore",
		"/api/v1/relationships",
		"/api/v1/participants/search",
		"/api/v1/files/search",
		"/api/v1/participants/7/summary",
	}
	for _, path := range readOnly {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, req)
		assert.Equal(http.StatusOK, resp.Code, "%s must succeed while the gate is held: %s", path, resp.Body.String())
	}

	run, page := runSavedView(t, srv, view.ID, `{}`)
	assert.Equal(http.StatusOK, run.Code, run.Body.String())
	assert.Equal(view.ID, page.SavedView.ID)

	mutating := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/deletions", strings.NewReader(`{}`))
	mutating.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, mutating)
	require.Equal(http.StatusServiceUnavailable, resp.Code, "mutating POST must still gate")
	var errResp ErrorResponse
	require.NoError(json.Unmarshal(resp.Body.Bytes(), &errResp), "decode error envelope")
	assert.Equal("operation_in_progress", errResp.Error, "error code")
	assert.Contains(errResp.Message, "msgvault embeddings build", "message names the holder")
}

func TestServerParticipantInboxesBypassesHeldOperationGate(t *testing.T) {
	t.Parallel()
	gate := NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "msgvault embeddings build")
	require.True(t, ok, "occupy gate")
	defer release()

	srv := NewServerWithOptions(ServerOptions{
		Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:         &gateFilesStore{mockStore: &mockStore{}},
		Engine:        &gateAnalyticsEngine{MockEngine: &querytest.MockEngine{}},
		Logger:        testLogger(),
		OperationGate: gate,
	})
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet, "/api/v1/participants/7/inboxes", nil))

	assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
}

func TestOperationGateMiddlewareNamesHolderWhenBusy(t *testing.T) { //nolint:paralleltest // swaps the package-level operationGateWaitLimit
	require := require.New(t)
	assert := assert.New(t)

	oldLimit := operationGateWaitLimit
	operationGateWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = oldLimit })

	gate := NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "msgvault embeddings build")
	require.True(ok, "occupy gate")
	defer release()

	handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", strings.NewReader(`{"args":["sync","user@example.com"]}`))
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	assert.Equal(http.StatusServiceUnavailable, resp.Code, "status")
	var errResp ErrorResponse
	require.NoError(json.Unmarshal(resp.Body.Bytes(), &errResp), "decode error envelope")
	assert.Equal("operation_in_progress", errResp.Error, "error code")
	assert.Contains(errResp.Message, "msgvault embeddings build", "message names the holder")
}

func TestOperationGateMiddlewareReportsShutdownWhenDraining(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	gate := NewSerialOperationGate()
	gate.StartDrain()

	handler := operationGateMiddleware(gate, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/accounts", nil)
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	assert.Equal(http.StatusServiceUnavailable, resp.Code, "status")
	var errResp ErrorResponse
	require.NoError(json.Unmarshal(resp.Body.Bytes(), &errResp), "decode error envelope")
	assert.Equal("server_busy", errResp.Error, "error code")
}

func TestSerialOperationGateHolderTracksLabel(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	gate := NewSerialOperationGate()
	_, _, held := gate.Holder()
	assert.False(held, "idle gate has no holder")

	release, ok := gate.BeginLabeledWorkContext(t.Context(), "a scheduled sync")
	require.True(ok, "acquire gate")
	label, since, held := gate.Holder()
	assert.True(held, "held while acquired")
	assert.Equal("a scheduled sync", label, "holder label")
	assert.False(since.IsZero(), "holder since")

	release()
	_, _, held = gate.Holder()
	assert.False(held, "released gate has no holder")
}

func TestSerialOperationGateCountsRequestWaiters(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		gate := NewSerialOperationGate()
		release, ok := gate.BeginLabeledWorkContext(t.Context(), "a scheduled sync")
		require.True(ok, "occupy gate")
		defer release()
		assert.False(gate.HasRequestWaiters(), "no waiters yet")

		acquired := make(chan bool, 1)
		go func() {
			waiterRelease, waiterOK := gate.BeginRequestWorkContext(t.Context(), "msgvault sync")
			if waiterOK {
				waiterRelease()
			}
			acquired <- waiterOK
		}()

		synctest.Wait()
		assert.True(gate.HasRequestWaiters(), "queued request counts as waiter")

		release()
		synctest.Wait()
		assert.True(<-acquired, "waiter acquires after release")
		assert.False(gate.HasRequestWaiters(), "waiter count returns to zero")
	})
}

func TestSerialOperationGatePrioritizesQueuedRequestOverBackgroundWork(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)

		gate := NewSerialOperationGate()
		releaseActive, ok := gate.BeginLabeledWorkContext(t.Context(), "first scheduled sync")
		require.True(ok, "occupy gate")
		defer releaseActive()

		type acquisition struct {
			release func()
			ok      bool
		}
		requestAcquired := make(chan acquisition, 1)
		backgroundAcquired := make(chan acquisition, 1)
		var request acquisition
		var background acquisition
		defer func() {
			releaseActive()
			synctest.Wait()
			if request.release == nil {
				select {
				case request = <-requestAcquired:
				default:
				}
			}
			if request.release != nil {
				request.release()
			}
			synctest.Wait()
			if background.release == nil {
				select {
				case background = <-backgroundAcquired:
				default:
				}
			}
			if background.release != nil {
				background.release()
			}
			synctest.Wait()
		}()
		go func() {
			release, acquired := gate.BeginRequestWorkContext(t.Context(), "meeting import")
			requestAcquired <- acquisition{release: release, ok: acquired}
		}()
		synctest.Wait()
		require.True(gate.HasRequestWaiters(),
			"request must register before the next background admission")

		go func() {
			release, acquired := gate.BeginLabeledWorkContext(t.Context(), "manual sync")
			backgroundAcquired <- acquisition{release: release, ok: acquired}
		}()
		synctest.Wait()
		select {
		case result := <-backgroundAcquired:
			if result.ok {
				result.release()
			}
			require.FailNow("background work returned while the gate was held", "ok=%v", result.ok)
		default:
		}

		releaseActive()
		synctest.Wait()
		request = <-requestAcquired
		require.True(request.ok, "queued request must acquire after active work releases")
		synctest.Wait()
		select {
		case result := <-backgroundAcquired:
			if result.ok {
				result.release()
			}
			require.FailNow("background work acquired before the request released", "ok=%v", result.ok)
		default:
		}

		request.release()
		synctest.Wait()
		background = <-backgroundAcquired
		require.True(background.ok, "background work waits and then acquires")
		background.release()
		require.False(gate.HasRequestWaiters(), "request waiter drains")
	})
}

func TestBeginLabeledOperationGateWorkCountsAsRequestWaiter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		gate := NewSerialOperationGate()
		srv := &Server{operationGate: gate}

		holderRelease, ok := gate.BeginLabeledWorkContext(t.Context(), "a scheduled sync")
		require.True(ok, "occupy gate")
		defer holderRelease()

		acquired := make(chan bool, 1)
		go func() {
			release, workOK := srv.beginLabeledOperationGateWork(t.Context(), "a search index build")
			if workOK {
				release()
			}
			acquired <- workOK
		}()

		synctest.Wait()
		assert.True(gate.HasRequestWaiters(),
			"in-handler gate work must count as a request waiter so scheduled jobs yield")

		holderRelease()
		synctest.Wait()
		assert.True(<-acquired, "handler work acquires after release")
	})
}

func TestCLIRunEnvAllowedPermitsConfiguredAPIKeyEnv(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	srv := &Server{cfg: &config.Config{}}
	srv.cfg.Vector.Embeddings.APIKeyEnv = "MSGVAULT_EMBED_API_KEY"
	srv.cfg.People.Enrichment.SuppressionKeyEnv = "MSGVAULT_ENRICHMENT_SUPPRESSION_KEY"
	srv.cfg.People.Enrichment.Providers = []personenrichment.ProviderConfig{{
		APIKeyEnv: "MSGVAULT_EXA_API_KEY",
	}}

	assert.True(srv.cliRunEnvAllowed("MSGVAULT_IMAP_PASSWORD"), "static allowlist entry")
	assert.True(srv.cliRunEnvAllowed("MSGVAULT_EMBED_API_KEY"), "configured embedding api_key_env")
	assert.True(srv.cliRunEnvAllowed("MSGVAULT_ENRICHMENT_SUPPRESSION_KEY"),
		"configured enrichment suppression key")
	assert.True(srv.cliRunEnvAllowed("MSGVAULT_EXA_API_KEY"), "configured enrichment provider key")
	assert.False(srv.cliRunEnvAllowed("PATH"), "arbitrary env stays rejected")

	unconfigured := &Server{cfg: &config.Config{}}
	assert.False(unconfigured.cliRunEnvAllowed("MSGVAULT_EMBED_API_KEY"),
		"key env rejected when not configured")
}

func healthResponseForServer(t *testing.T, srv *Server) HealthResponse {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code, "health status")
	var body HealthResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body), "decode health body")
	return body
}

func newOperationHealthTestServer(gate OperationGate) *Server {
	return NewServerWithOptions(ServerOptions{
		Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Logger:        testLogger(),
		OperationGate: gate,
	})
}

func TestHealthReportsActiveOperation(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	gate := NewSerialOperationGate()
	srv := newOperationHealthTestServer(gate)

	release, ok := gate.BeginLabeledWorkContext(t.Context(), "POST /api/v1/auth/token/alice@example.com")
	require.True(ok, "acquire gate")
	defer release()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	require.Equal(http.StatusOK, resp.Code, "health status")
	var body map[string]any
	require.NoError(json.Unmarshal(resp.Body.Bytes(), &body), "decode health body")
	operation, ok := body["operation"].(map[string]any)
	require.True(ok, "health must report the gate holder")
	assert.Equal(true, operation["busy"], "health must report busy state")
	assert.NotContains(operation, "label", "public health must not leak operation labels")
	assert.NotContains(operation, "started_at", "public health must not leak operation start times")
}

func TestAuthenticatedHealthReportsActiveOperationDetails(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	gate := NewSerialOperationGate()
	srv := NewServerWithOptions(ServerOptions{
		Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080, APIKey: "secret-key"}},
		Logger:        testLogger(),
		OperationGate: gate,
	})

	release, ok := gate.BeginLabeledWorkContext(t.Context(), "POST /api/v1/auth/token/alice@example.com")
	require.True(ok, "acquire gate")
	defer release()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
	req.Header.Set("X-Api-Key", "secret-key")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	require.Equal(http.StatusOK, resp.Code, "health status")
	var body map[string]any
	require.NoError(json.Unmarshal(resp.Body.Bytes(), &body), "decode health body")
	operation, ok := body["operation"].(map[string]any)
	require.True(ok, "health must report the gate holder")
	assert.Equal(true, operation["busy"], "health must report busy state")
	assert.Equal("POST /api/v1/auth/token/alice@example.com", operation["label"])
	assert.Contains(operation, "started_at")
}

func TestHealthLabelsUnlabeledGateHolder(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	gate := NewSerialOperationGate()
	srv := newOperationHealthTestServer(gate)

	release, ok := gate.BeginWork()
	require.True(ok, "acquire gate")
	defer release()

	body := healthResponseForServer(t, srv)
	require.NotNil(body.Operation, "health must report the gate holder")
	assert.True(t, body.Operation.Busy, "health must report busy state")
	assert.Empty(t, body.Operation.Label, "public health must not include operation labels")
	assert.Nil(t, body.Operation.StartedAt, "public health must not include operation start times")
}

func TestHealthOmitsOperationWhenGateIdle(t *testing.T) {
	t.Parallel()
	srv := newOperationHealthTestServer(NewSerialOperationGate())

	body := healthResponseForServer(t, srv)
	assert.Nil(t, body.Operation, "idle gate must not report an operation")
}

// TestOperationHealthPrefersActivityOverGateLabel verifies a request-scoped
// activity (which can carry live progress) wins over the gate holder's static
// label, and that health falls back to the gate label once the activity ends.
func TestOperationHealthPrefersActivityOverGateLabel(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	gate := NewSerialOperationGate()
	srv := newOperationHealthTestServer(gate)

	release, ok := gate.BeginLabeledWorkContext(t.Context(), "a search index build")
	require.True(ok, "acquire gate")
	defer release()

	end := srv.beginActivity("building the search index")
	srv.setActivityLabel("building the search index (2/4 messages)")

	op := srv.operationHealth()
	require.NotNil(op, "activity must be reported")
	assert.Equal("building the search index (2/4 messages)", op.Label,
		"activity label must win over the gate label")

	end()
	op = srv.operationHealth()
	require.NotNil(op, "gate holder must still be reported after the activity ends")
	assert.Equal("a search index build", op.Label, "gate label after activity end")
}

// TestBeginActivityNestingAndIdempotentEnd verifies overlapping activities
// share one label (first begin wins, last end clears) and that calling an end
// func twice does not clear a newer activity.
func TestBeginActivityNestingAndIdempotentEnd(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	srv := newOperationHealthTestServer(nil)

	endFirst := srv.beginActivity("checking the search index")
	endSecond := srv.beginActivity("building the search index")

	label, _, active := srv.currentActivity()
	assert.True(active, "activity must be active while begun")
	assert.Equal("checking the search index", label, "first begin sets the label")

	endFirst()
	endFirst() // second call must be a no-op, not a double decrement
	_, _, active = srv.currentActivity()
	assert.True(active, "activity must stay active until the last end")

	endSecond()
	_, _, active = srv.currentActivity()
	assert.False(active, "last end must clear the activity")
}

func TestWriteOperationGateBusyReportsFailedArchiveUpgrade(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	gate := NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "archive upgrade")
	require.True(ok)
	defer release()

	// Healthy upgrade hold reports running duration.
	wHealthy := httptest.NewRecorder()
	reqHealthy := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/accounts", nil)
	writeOperationGateBusyWithUpgradeFailed(wHealthy, reqHealthy, gate, func() bool { return false })
	require.Equal(http.StatusServiceUnavailable, wHealthy.Code)
	var healthyErr ErrorResponse
	require.NoError(json.Unmarshal(wHealthy.Body.Bytes(), &healthyErr))
	assert.Equal("operation_in_progress", healthyErr.Error)
	assert.Contains(healthyErr.Message, "archive upgrade has been running for")

	// Failed upgrade hold surfaces retry and daemon-log guidance to owner callers.
	wFailed := httptest.NewRecorder()
	reqFailed := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/accounts", nil)
	writeOperationGateBusyWithUpgradeFailed(wFailed, reqFailed, gate, func() bool { return true })
	require.Equal(http.StatusServiceUnavailable, wFailed.Code)
	var failedErr ErrorResponse
	require.NoError(json.Unmarshal(wFailed.Body.Bytes(), &failedErr))
	assert.Equal("operation_in_progress", failedErr.Error)
	assert.Equal("archive upgrade failed and is retrying every minute; writes stay paused until it succeeds. Check the daemon log.", failedErr.Message)

	// Delegated callers still receive the generic busy message without holder details.
	wDelegated := httptest.NewRecorder()
	reqDelegated := httptest.NewRequestWithContext(
		context.WithValue(t.Context(), requestSecurityContextKey{}, requestSecurity{auth: requestAuthentication{Mode: AuthModeDelegated}}),
		http.MethodPost, "/api/v1/accounts", nil,
	)
	writeOperationGateBusyWithUpgradeFailed(wDelegated, reqDelegated, gate, func() bool { return true })
	require.Equal(http.StatusServiceUnavailable, wDelegated.Code)
	var delegatedErr ErrorResponse
	require.NoError(json.Unmarshal(wDelegated.Body.Bytes(), &delegatedErr))
	assert.Equal("operation_in_progress", delegatedErr.Error)
	assert.Equal("another operation is running", delegatedErr.Message)
}
