package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type loopFixture struct {
	f      *storetest.Fixture
	router http.Handler
	owed   int64
}

func newLoopFixture(t *testing.T) *loopFixture {
	t.Helper()
	f := storetest.New(t)
	now := time.Now().UTC()
	const owner, alex, sam = storetest.OwnerAddress, "alex@example.test", "sam@example.test"
	f.PersistEmail(storetest.EmailSpec{Thread: "owed", From: owner, To: []string{alex}, Body: "Hello", SentAt: now.Add(-10 * 24 * time.Hour)})
	owed := f.PersistEmail(storetest.EmailSpec{Thread: "owed", From: alex, To: []string{owner}, Subject: "Contract draft", Body: "Can you send the contract?", SentAt: now.Add(-5 * 24 * time.Hour)})
	f.PersistEmail(storetest.EmailSpec{Thread: "asked", From: owner, To: []string{sam}, Subject: "Lunch Friday?", Body: "Are you free?", SentAt: now.Add(-20 * 24 * time.Hour)})
	server := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: f.Store, Scheduler: newMockScheduler(), Logger: testLogger()})
	return &loopFixture{f: f, router: server.Router(), owed: owed}
}

func (l *loopFixture) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	l.router.ServeHTTP(w, req)
	return w
}

func (l *loopFixture) list(t *testing.T, query string) LoopListResponse {
	t.Helper()
	w := l.do(t, http.MethodGet, "/api/v1/loops"+query, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	var out LoopListResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	return out
}

func TestListLoopsFilters(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	l := newLoopFixture(t)
	alex := l.f.EnsureParticipant("alex@example.test", "", "example.test")
	person, _, err := l.f.Store.CreatePersonFromParticipant(alex)
	require.NoError(err)

	out := l.list(t, "")
	require.Len(out.Items, 2)
	assert.False(out.Truncated)

	byPerson := l.list(t, fmt.Sprintf("?person_id=%d", person.ID))
	require.Len(byPerson.Items, 1)
	assert.Equal(l.owed, byPerson.Items[0].AnchorMessageID)
	assert.Equal("email", byPerson.Items[0].Channel)
	assert.Equal("Contract draft", byPerson.Items[0].Summary)
	assert.Equal("alex@example.test", byPerson.Items[0].Counterparty.Address)

	truncated := l.list(t, "?limit=1")
	assert.Len(truncated.Items, 1)
	assert.True(truncated.Truncated)
}

func TestListLoopsAnswersWhileGateBusyWithoutWritingEvidence(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	l := newLoopFixture(t)
	gate := NewSerialOperationGate()
	srv := NewServerWithOptions(ServerOptions{
		Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:         l.f.Store,
		Scheduler:     newMockScheduler(),
		Logger:        testLogger(),
		OperationGate: gate,
	})
	evidence := func() int {
		var count int
		require.NoError(l.f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM loop_message_evidence`).Scan(&count))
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
	response := list(http.MethodGet)
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var afterGate LoopListResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &afterGate))
	assert.Equal(whileBusy.Items, afterGate.Items, "skipping evidence writes does not change the answer")
	assert.Positive(evidence(), "the list stores evidence after the gate is released")
}

func TestListLoopsHeldDuringBackupFreezeWithoutWritingEvidence(t *testing.T) { //nolint:paralleltest // swaps the package-level operationGateWaitLimit
	assert := assert.New(t)
	require := require.New(t)
	oldLimit := operationGateWaitLimit
	operationGateWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = oldLimit })

	l := newLoopFixture(t)
	srv := NewServerWithOptions(ServerOptions{
		Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:         l.f.Store,
		Scheduler:     newMockScheduler(),
		Logger:        testLogger(),
		OperationGate: NewSerialOperationGate(),
	})
	evidence := func() int {
		var count int
		require.NoError(l.f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM loop_message_evidence`).Scan(&count))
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
		var errResp ErrorResponse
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

func TestListLoopsRejectsBadQuery(t *testing.T) {
	l := newLoopFixture(t)
	for _, query := range []string{"?limit=0", "?limit=201", "?person_id=0", "?person_id=x", "?limit=1&limit=2", "?person_id=%ZZ", "?limit=%ZZ"} {
		t.Run(query, func(t *testing.T) {
			assert := assert.New(t)
			assert.Equal(http.StatusBadRequest, l.do(t, http.MethodGet, "/api/v1/loops"+query, "").Code)
		})
	}
}

func TestLoopSnoozeReturnsDecisionAndNoStore(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	l := newLoopFixture(t)

	w := l.do(t, http.MethodPost, fmt.Sprintf("/api/v1/loops/%d/snooze", l.owed), fmt.Sprintf(`{"until":%q}`, time.Now().Add(48*time.Hour).Format(time.RFC3339)))
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	assert.Equal("no-store", w.Header().Get("Cache-Control"))
	var decision LoopDecisionResponse
	require.NoError(json.Unmarshal(w.Body.Bytes(), &decision))
	assert.Equal("snoozed", decision.State)
}

func TestLoopActionsRejectNonAnchorsAndBadInput(t *testing.T) {
	assert := assert.New(t)
	l := newLoopFixture(t)
	for _, tt := range []struct {
		name, path, body string
		want             int
	}{
		{"non-numeric id", "/api/v1/loops/abc/done", "", http.StatusBadRequest},
		{"snooze in the past", fmt.Sprintf("/api/v1/loops/%d/snooze", l.owed), `{"until":"2020-01-01T00:00:00Z"}`, http.StatusBadRequest},
		{"snooze without until", fmt.Sprintf("/api/v1/loops/%d/snooze", l.owed), `{}`, http.StatusBadRequest},
		{"snooze with unknown field", fmt.Sprintf("/api/v1/loops/%d/snooze", l.owed), `{"until":"2999-01-01T00:00:00Z","x":1}`, http.StatusBadRequest},
		{"zero question", fmt.Sprintf("/api/v1/loops/%d/done?question_message_ids=0", l.owed), "", http.StatusBadRequest},
		{"non-numeric question", fmt.Sprintf("/api/v1/loops/%d/done?question_message_ids=abc", l.owed), "", http.StatusBadRequest},
		{"question outside the loop", fmt.Sprintf("/api/v1/loops/%d/done?question_message_ids=%d,%d", l.owed, l.owed, l.owed-1), "", http.StatusNotFound},
		{"anchor left out of the listed questions", fmt.Sprintf("/api/v1/loops/%d/done?question_message_ids=%d", l.owed, l.owed+1), "", http.StatusBadRequest},
		{"reopen ignores question_message_ids", fmt.Sprintf("/api/v1/loops/%d/reopen?question_message_ids=abc", l.owed), "", http.StatusNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(tt.want, l.do(t, http.MethodPost, tt.path, tt.body).Code)
		})
	}

	w := l.do(t, http.MethodPost, fmt.Sprintf("/api/v1/loops/%d/done", l.owed-1), "")
	assert.Equal(http.StatusNotFound, w.Code, "a message that anchors nothing")
	assert.Contains(w.Body.String(), "loop_not_found")
}

func TestLoopRoutesUnavailableWithoutStoreCapability(t *testing.T) {
	assert := assert.New(t)
	srv := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: &mockStore{}, Scheduler: newMockScheduler(), Logger: testLogger()})
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/loops", nil))
	assert.Equal(http.StatusServiceUnavailable, w.Code)
}

func TestLoopActionsRetryAfterIncompleteEvidence(t *testing.T) {
	// serial: changes the package global listEvidenceBudget.
	const budget = 5
	t.Cleanup(loops.OverrideListEvidenceBudgetForTest(budget))
	for _, action := range []string{"done", "snooze"} {
		t.Run(action, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			now := time.Now().UTC()
			storetest.PersistLoopOriginalReadFixture(f, budget+1, now)
			var anchor, conversationID int64
			require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT id, conversation_id FROM messages WHERE subject = 'Can you send the contract?'`).Scan(&anchor, &conversationID))
			_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET conversation_id = ?`), conversationID)
			require.NoError(err)
			server := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: f.Store, Scheduler: newMockScheduler(), Logger: testLogger()})
			fixture := &loopFixture{f: f, router: server.Router()}
			body := ""
			if action == "snooze" {
				body = fmt.Sprintf(`{"until":%q}`, now.Add(24*time.Hour).Format(time.RFC3339))
			}
			path := fmt.Sprintf("/api/v1/loops/%d/%s", anchor, action)
			first := fixture.do(t, http.MethodPost, path, body)
			assert.Equal(http.StatusServiceUnavailable, first.Code, first.Body.String())
			assert.Equal("1", first.Header().Get("Retry-After"))
			assert.Contains(first.Body.String(), `"loop_scan_incomplete"`)
			second := fixture.do(t, http.MethodPost, path, body)
			require.Equal(http.StatusOK, second.Code, second.Body.String())
		})
	}
}

func TestLoopActionsCoverOnlyTheListedQuestions(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	l := newLoopFixture(t)
	now := time.Now().UTC()
	ask := func(body string, age time.Duration) int64 {
		return l.f.PersistEmail(storetest.EmailSpec{Thread: "owed", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Body: body, SentAt: now.Add(-age)})
	}
	deck := ask("And the deck?", 2*24*time.Hour)
	var questions []string
	for _, item := range l.list(t, "").Items {
		if item.AnchorMessageID == l.owed {
			assert.Equal([]int64{l.owed, deck}, item.QuestionMessageIDs, "the list names the questions it covers")
			for _, id := range item.QuestionMessageIDs {
				questions = append(questions, strconv.FormatInt(id, 10))
			}
		}
	}
	require.Len(questions, 2)
	backfilled := ask("Did the invoice go out?", 3*24*time.Hour)

	w := l.do(t, http.MethodPost, fmt.Sprintf("/api/v1/loops/%d/done?question_message_ids=%s", l.owed, strings.Join(questions, ",")), "")
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	var anchors []int64
	for _, item := range l.list(t, "").Items {
		anchors = append(anchors, item.AnchorMessageID)
	}
	assert.Contains(anchors, backfilled, "a question imported between listed ones stays open")
}

func TestLoopReopenReturnsQuestionToList(t *testing.T) {
	for _, tt := range []struct{ action, body string }{
		{"done", ""},
		{"snooze", fmt.Sprintf(`{"until":%q}`, time.Now().Add(48*time.Hour).Format(time.RFC3339))},
	} {
		t.Run(tt.action, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			l := newLoopFixture(t)
			decided := l.do(t, http.MethodPost, fmt.Sprintf("/api/v1/loops/%d/%s", l.owed, tt.action), tt.body)
			require.Equal(http.StatusOK, decided.Code, decided.Body.String())
			for _, item := range l.list(t, "").Items {
				require.NotEqual(l.owed, item.AnchorMessageID)
			}

			reopened := l.do(t, http.MethodPost, fmt.Sprintf("/api/v1/loops/%d/reopen", l.owed), "")
			require.Equal(http.StatusOK, reopened.Code, reopened.Body.String())
			var anchors []int64
			for _, item := range l.list(t, "").Items {
				anchors = append(anchors, item.AnchorMessageID)
			}
			assert.Contains(anchors, l.owed)
		})
	}
}

func TestLoopReopenLeavesOtherDecisions(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	l := newLoopFixture(t)
	open := l.list(t, "").Items
	require.Len(open, 2)
	for _, item := range open {
		w := l.do(t, http.MethodPost, fmt.Sprintf("/api/v1/loops/%d/done", item.AnchorMessageID), "")
		require.Equal(http.StatusOK, w.Code, w.Body.String())
	}

	w := l.do(t, http.MethodPost, fmt.Sprintf("/api/v1/loops/%d/reopen", l.owed), "")
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	listed := l.list(t, "").Items
	require.Len(listed, 1)
	assert.Equal(l.owed, listed[0].AnchorMessageID)
}

func TestLoopReopenWithoutDecisionIsNotFound(t *testing.T) {
	assert := assert.New(t)
	l := newLoopFixture(t)
	w := l.do(t, http.MethodPost, fmt.Sprintf("/api/v1/loops/%d/reopen", l.owed), "")
	assert.Equal(http.StatusNotFound, w.Code)
	assert.Contains(w.Body.String(), `"error":"loop_decision_not_found"`)
}

type pausedLoopStore struct {
	MessageStore
	loops.Store

	reads     atomic.Int64
	pauseAt   int64
	paused    chan struct{}
	resume    chan struct{}
	completed chan struct{}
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
	signals, attachment, unreadable, err := s.Store.LoopOriginalEvidenceContext(ctx, id)
	if n == s.pauseAt && s.completed != nil {
		close(s.completed)
	}
	return signals, attachment, unreadable, err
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

func TestLoopBackfillStopsWhenServerShutsDown(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	now := time.Now().UTC()
	first := f.PersistEmail(storetest.EmailSpec{Thread: "first", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Body: "Can you send it?", SentAt: now.Add(-5 * 24 * time.Hour)})
	second := f.PersistEmail(storetest.EmailSpec{Thread: "second", From: "sam@example.test", To: []string{storetest.OwnerAddress}, Body: "Can you review it?", SentAt: now.Add(-4 * 24 * time.Hour)})
	st := &pausedLoopStore{MessageStore: f.Store, Store: f.Store, pauseAt: 2, paused: make(chan struct{}), resume: make(chan struct{}), completed: make(chan struct{})}
	gate := NewSerialOperationGate()
	server := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: st, Scheduler: newMockScheduler(), Logger: testLogger(), OperationGate: gate})
	t.Cleanup(func() { shutdownLoopServer(t, server) })
	server.startLoopEvidence(st, 0)
	awaitLoopSignal(t, st.paused)
	release, ok := gate.BeginWorkContext(t.Context())
	require.True(ok)
	close(st.resume)
	awaitLoopSignal(t, st.completed)
	shutdownLoopServer(t, server)
	release()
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

func TestListLoopsBehindSourcesEmpty(t *testing.T) {
	f := storetest.New(t)
	old := time.Now().UTC().Truncate(time.Second).Add(-72 * time.Hour)
	recordLoopSync(t, f.Store, f.Source.ID, "full", old)
	srv := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: f.Store, Scheduler: newMockScheduler(), Logger: testLogger()})
	l := loopFixture{f: f, router: srv.Router()}
	out := l.list(t, "")
	assert.Empty(t, out.Items)
	require.Len(t, out.BehindSources, 1)
	assert.Equal(t, LoopBehindSource{SourceID: f.Source.ID, SourceType: "gmail", Identifier: f.Source.Identifier, LastSyncedAt: &old, Hint: fmt.Sprintf("Run 'msgvault sync-full --source-id %d'.", f.Source.ID)}, out.BehindSources[0])
}

func recordLoopSync(t *testing.T, st *store.Store, sourceID int64, kind string, at time.Time) {
	t.Helper()
	ctx := t.Context()
	id, err := st.StartSyncContext(ctx, sourceID, kind)
	require.NoError(t, err)
	if at.IsZero() {
		require.NoError(t, st.FailSyncContext(ctx, id, "offline"))
		return
	}
	require.NoError(t, st.CompleteSyncContext(ctx, id, ""))
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE sync_runs SET completed_at = ? WHERE id = ?"), at, id)
	require.NoError(t, err)
}

func TestListLoopsBehindSources(t *testing.T) {
	l := newLoopFixture(t)
	st := l.f.Store
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	old, recent := now.Add(-72*time.Hour), now.Add(-time.Hour)
	recordLoopSync(t, st, l.f.Source.ID, "full", recent)
	assert.Equal(t, []LoopBehindSource{}, l.list(t, "").BehindSources)
	cfg := config.NewDefaultConfig()
	cfg.WhatsAppApple = []config.WhatsAppAppleSource{
		{Enabled: true, Phone: "+12025550103", Schedule: "0 * * * *"},
		{Enabled: true, Phone: "+12025550104"},
	}
	cfg.SynctechSMS.Sources = []config.SynctechSMSSource{{Enabled: true, OwnerPhone: "+12025550101"}}
	l.router = NewServerWithOptions(ServerOptions{Config: cfg, Store: st, Scheduler: newMockScheduler(), Logger: testLogger()}).Router()
	const web = "Check msgvault's Sources page."
	var want []LoopBehindSource
	for _, tc := range []struct {
		kind, identifier, run string
		last                  time.Time
		hint                  string
	}{
		{"", "legacy@example.test", "", time.Time{}, "sync-full"},
		{"gmail", "old@example.test", "full", old, "sync"},
		{"imap", "failed@example.test", "failed", time.Time{}, "sync-full"},
		{"slack", "work", "", time.Time{}, web},
		{"beeper", "chat", "poll", old, web},
		{"whatsapp", "apple", "whatsapp_apple_import", old, web},
		{"whatsapp", "bridge", "whatsapp_matrix_bridge", time.Time{}, web},
		{"synctech_sms", "+12025550101", "", time.Time{}, web},
		{"synctech_sms", "+12025550102", "", time.Time{}, ""},
		{"whatsapp", "android", "whatsapp_import", old, ""},
		{"whatsapp", "text", "full", old, ""},
		{"whatsapp", "+12025550103", "whatsapp_import", time.Time{}, web},
		{"whatsapp", "+12025550104", "whatsapp_import", recent, web},
		{"gmail", "import@example.test", "import-emlx", old, ""},
		{"mbox", "export", "", time.Time{}, ""},
		{"beeper", "history", "", time.Time{}, ""},
		{"gmail", "merged@example.test", "", time.Time{}, ""},
		{"gcal", "calendar", "", time.Time{}, ""},
		{"granola", "meeting", "", time.Time{}, ""},
		{"discord", "guild", "", time.Time{}, ""},
	} {
		src, err := st.GetOrCreateSourceContext(ctx, tc.kind, tc.identifier)
		require.NoError(t, err)
		if tc.run != "" {
			recordLoopSync(t, st, src.ID, tc.run, tc.last)
		}
		switch tc.identifier {
		case "old@example.test":
			require.NoError(t, st.UpdateSourceSyncCursor(src.ID, "42"))
			recordLoopSync(t, st, src.ID, "incremental", time.Time{})
		case "chat":
			recordLoopSync(t, st, src.ID, "beeper_media", recent)
		case "history":
			history := true
			_, err = st.UpdateSourceSettingsContext(ctx, src.ID, store.SourceSettingsUpdate{HistoryOnly: &history})
			require.NoError(t, err)
		case "merged@example.test":
			_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: src.ID, IntoSourceID: l.f.Source.ID})
			require.NoError(t, err)
		}
		if tc.hint == "" {
			continue
		}
		item := LoopBehindSource{SourceID: src.ID, SourceType: tc.kind, Identifier: tc.identifier, Hint: tc.hint}
		if tc.identifier == "legacy@example.test" {
			item.SourceType = "gmail"
		}
		if tc.hint != web {
			item.Hint = fmt.Sprintf("Run 'msgvault %s --source-id %d'.", tc.hint, src.ID)
		}
		if !tc.last.IsZero() && tc.run != "whatsapp_import" {
			item.LastSyncedAt = &tc.last
		}
		want = append(want, item)
	}
	out := l.list(t, "")
	assert.Len(t, out.Items, 2)
	assert.ElementsMatch(t, want, out.BehindSources)
	empty := l.list(t, "?person_id=999999")
	assert.Empty(t, empty.Items)
	assert.ElementsMatch(t, want, empty.BehindSources)
}
