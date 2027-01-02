package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestListLoopsAnswersWhileGateBusyWithoutWritingEvidence(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	storetest.PersistOpenLoops(f, time.Now().UTC())
	gate := NewSerialOperationGate()
	srv := NewServerWithOptions(ServerOptions{
		Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:         f.Store,
		Scheduler:     newMockScheduler(),
		Logger:        testLogger(),
		OperationGate: gate,
	})
	t.Cleanup(func() { shutdownLoopServer(t, srv) })
	evidence := func() int {
		var count int
		require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM loop_message_evidence`).Scan(&count))
		return count
	}
	list := func(method string) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(t.Context(), method, "/api/v1/loops", nil)
		request.RemoteAddr = "127.0.0.1:54321"
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)
		return response
	}

	releaseGate, ok := gate.BeginLabeledWorkContext(t.Context(), "msgvault sync")
	require.True(ok)
	t.Cleanup(releaseGate)
	var whileBusy LoopListResponse
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		response := list(method)
		require.Equal(http.StatusOK, response.Code, response.Body.String())
		if method == http.MethodGet {
			require.NoError(json.Unmarshal(response.Body.Bytes(), &whileBusy))
		}
		assert.Zero(evidence(), method+" must not write evidence while another operation holds the gate")
	}
	require.NotEmpty(whileBusy.Items, "a busy gate still answers from messages")

	releaseGate()
	// The busy requests queued a background fill, which now takes the gate for
	// each write. A list racing it may find the gate busy and save nothing.
	srv.importWG.Wait()
	// Keep the next list from starting a fill that could save rows for it.
	srv.importsClosed = true
	// Drop what the fill saved, so only the next list can save evidence.
	_, err := f.Store.DB().ExecContext(t.Context(), `DELETE FROM loop_message_evidence`)
	require.NoError(err)
	response := list(http.MethodGet)
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var afterGate LoopListResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &afterGate))
	assert.Equal(whileBusy.Items, afterGate.Items, "skipping evidence writes does not change the answer")
	var saved int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM loop_message_evidence WHERE facts IS NOT NULL`).Scan(&saved))
	assert.Positive(saved, "the list stores evidence after the gate is released")
}

func TestListLoopsHeldDuringBackupFreezeWithoutWritingEvidence(t *testing.T) { //nolint:paralleltest // swaps the package-level operationGateWaitLimit
	assert := assert.New(t)
	require := require.New(t)
	oldLimit := operationGateWaitLimit
	operationGateWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = oldLimit })

	f := storetest.New(t)
	storetest.PersistOpenLoops(f, time.Now().UTC())
	srv := NewServerWithOptions(ServerOptions{
		Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:         f.Store,
		Scheduler:     newMockScheduler(),
		Logger:        testLogger(),
		OperationGate: NewSerialOperationGate(),
	})
	t.Cleanup(func() { shutdownLoopServer(t, srv) })
	evidence := func() int {
		var count int
		require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM loop_message_evidence`).Scan(&count))
		return count
	}
	list := func(method string) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(t.Context(), method, "/api/v1/loops", nil)
		request.RemoteAddr = "127.0.0.1:54321"
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)
		return response
	}

	token := beginBackupFreeze(t, srv)
	t.Cleanup(func() {
		ended := httptest.NewRecorder()
		srv.Router().ServeHTTP(ended, endBackupFreeze(t, token))
	})
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		response := list(method)
		require.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
		var errResp apiwire.ErrorResponse
		require.NoError(json.Unmarshal(response.Body.Bytes(), &errResp))
		assert.Equal("operation_in_progress", errResp.Error)
		assert.Contains(errResp.Message, "backup freeze")
		assert.Zero(evidence(), method+" must not write evidence while a backup freeze holds API reads")
	}

	ended := httptest.NewRecorder()
	srv.Router().ServeHTTP(ended, endBackupFreeze(t, token))
	require.Equal(http.StatusOK, ended.Code, ended.Body.String())
	response := list(http.MethodGet)
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var thawed LoopListResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &thawed))
	require.NotEmpty(thawed.Items)
	assert.Positive(evidence(), "the list resumes and stores evidence after the backup freeze ends")
}

func TestLoopRoutesUnavailableWithoutStoreCapability(t *testing.T) {
	assert := assert.New(t)
	srv := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: &mockStore{}, Scheduler: newMockScheduler(), Logger: testLogger()})
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/loops", nil))
	assert.Equal(http.StatusServiceUnavailable, w.Code)
}

type pausedLoopStore struct {
	MessageStore
	loops.Store

	reads   atomic.Int64
	pauseAt int64
	paused  chan struct{}
	resume  chan struct{}
}

func (s *pausedLoopStore) LoopOriginalEvidenceContext(ctx context.Context, id int64) (mime.AutomationSignals, bool, bool, error) {
	n := s.reads.Add(1)
	if n == s.pauseAt {
		close(s.paused)
		select {
		case <-s.resume:
		case <-ctx.Done():
			return mime.AutomationSignals{}, false, false, ctx.Err()
		}
	}
	return s.Store.LoopOriginalEvidenceContext(ctx, id)
}

func shutdownLoopServer(t *testing.T, s *Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
	defer cancel()
	require.NoError(t, s.Shutdown(ctx))
}

func awaitLoopSignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for loop worker")
	}
}

func TestIncompleteListsContinueEachQueuedScope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	// serial: changes the package global listEvidenceBudget.
	const budget = 5
	t.Cleanup(loops.OverrideListEvidenceBudgetForTest(budget))
	f := storetest.New(t)
	now := time.Now().UTC()
	storetest.PersistLoopOriginalReadFixture(f, budget+1, now)
	st := &pausedLoopStore{MessageStore: f.Store, Store: f.Store, pauseAt: budget + 1, paused: make(chan struct{}), resume: make(chan struct{})}
	server := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: st, Scheduler: newMockScheduler(), Logger: testLogger()})
	t.Cleanup(func() { shutdownLoopServer(t, server) })
	list := func(ctx context.Context, path string) LoopListResponse {
		w := httptest.NewRecorder()
		server.Router().ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var result LoopListResponse
		require.NoError(json.Unmarshal(w.Body.Bytes(), &result))
		return result
	}
	ctx, cancel := context.WithCancel(t.Context())
	require.True(list(ctx, "/api/v1/loops").CoverageIncomplete)
	cancel()
	awaitLoopSignal(t, st.paused)
	var first int64
	for i := range budget + 1 {
		body := "Thanks!"
		if i == 0 {
			body = "Can you send the contract?"
		}
		id := f.PersistEmail(storetest.EmailSpec{Thread: fmt.Sprintf("older-%d", i), From: "sam@example.test", To: []string{storetest.OwnerAddress}, Body: body, SentAt: now.Add(-30 * 24 * time.Hour)})
		if i == 0 {
			first = id
		}
	}
	participant := f.EnsureParticipant("sam@example.test", "", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipant(participant)
	require.NoError(err)
	personPath := fmt.Sprintf("/api/v1/loops?person_id=%d", person.ID)
	require.True(list(t.Context(), personPath).CoverageIncomplete)
	close(st.resume)
	require.Eventually(func() bool {
		server.importMu.Lock()
		defer server.importMu.Unlock()
		return !server.loopEvidenceRunning
	}, 20*time.Second, 10*time.Millisecond)
	reads := st.reads.Load()
	personResult := list(t.Context(), personPath)
	assert.False(personResult.CoverageIncomplete)
	require.Len(personResult.Items, 1)
	assert.Equal(first, personResult.Items[0].AnchorMessageID)
	all := list(t.Context(), "/api/v1/loops")
	assert.False(all.CoverageIncomplete)
	assert.Equal(reads, st.reads.Load())
}

// savedLoopEvidence answers every evidence lookup without an archive.
type savedLoopEvidence struct{ loops.Store }

func (savedLoopEvidence) LoopMessageEvidenceContext(context.Context, int64, int) (store.LoopMessageEvidence, string, bool, error) {
	return store.LoopMessageEvidence{}, "", true, nil
}

func TestLoopBackfillTakesTurnsOnTheGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		gate := NewSerialOperationGate()
		fill := &gatedLoopEvidence{Store: savedLoopEvidence{}, gate: gate, background: true}
		next := func() bool {
			_, _, _, err := fill.LoopMessageEvidenceContext(t.Context(), 1, 1)
			require.NoError(t, err)
			_, _, held := gate.Holder()
			return held
		}
		assert.True(next(), "other background work must not get in after every message")
		time.Sleep(loopEvidenceTurn)
		assert.False(next(), "a turn must end")
		assert.True(next(), "the fill must get another turn")
		fill.endTurn()
		_, _, held := gate.Holder()
		assert.False(held, "a finished fill must not keep the gate")
	})
}

func TestLoopBackfillStopsWhenServerShutsDown(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	now := time.Now().UTC()
	first := f.PersistEmail(storetest.EmailSpec{Thread: "first", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Body: "Can you send it?", SentAt: now.Add(-5 * 24 * time.Hour)})
	second := f.PersistEmail(storetest.EmailSpec{Thread: "second", From: "sam@example.test", To: []string{storetest.OwnerAddress}, Body: "Can you review it?", SentAt: now.Add(-4 * 24 * time.Hour)})
	st := &pausedLoopStore{MessageStore: f.Store, Store: f.Store, pauseAt: 1, paused: make(chan struct{}), resume: make(chan struct{})}
	gate := NewSerialOperationGate()
	server := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: st, Scheduler: newMockScheduler(), Logger: testLogger(), OperationGate: gate})
	t.Cleanup(func() { shutdownLoopServer(t, server) })
	server.startLoopEvidence(st, 0)
	awaitLoopSignal(t, st.paused)
	// The fill keeps the gate between messages, but not from a waiting request.
	granted := make(chan struct{})
	var release func()
	go func() {
		release, _ = gate.BeginRequestWorkContext(t.Context(), "")
		close(granted)
	}()
	require.Eventually(gate.HasRequestWaiters, 10*time.Second, time.Millisecond)
	close(st.resume)
	awaitLoopSignal(t, granted)
	shutdownLoopServer(t, server)
	release()
	assert.EqualValues(1, st.reads.Load())
	reads := st.reads.Load()
	next := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: st, Scheduler: newMockScheduler(), Logger: testLogger()})
	t.Cleanup(func() { shutdownLoopServer(t, next) })
	w := httptest.NewRecorder()
	next.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/loops", nil))
	require.Equal(http.StatusOK, w.Code)
	var result LoopListResponse
	require.NoError(json.Unmarshal(w.Body.Bytes(), &result))
	require.Len(result.Items, 2)
	assert.Equal(first, result.Items[0].AnchorMessageID)
	assert.Equal(second, result.Items[1].AnchorMessageID)
	assert.Equal(reads+1, st.reads.Load())
}
