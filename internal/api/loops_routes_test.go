package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/scheduler"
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
	owed := storetest.PersistOpenLoops(f, time.Now().UTC())
	server := api.NewServerWithOptions(api.ServerOptions{Config: config.NewDefaultConfig(), Store: f.Store, Scheduler: scheduler.New(nil), Logger: slog.New(slog.DiscardHandler)})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		require.NoError(t, server.Shutdown(ctx))
	})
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

func (l *loopFixture) list(t *testing.T, query string) api.LoopListResponse {
	t.Helper()
	w := l.do(t, http.MethodGet, "/api/v1/loops"+query, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	var out api.LoopListResponse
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

func TestListLoopsContinuesAcrossEqualWaitTimes(t *testing.T) {
	l := newLoopFixture(t)
	at := time.Now().UTC().Add(-48 * time.Hour)
	for _, thread := range []string{"first", "second"} {
		l.f.PersistEmail(storetest.EmailSpec{Thread: thread, From: "lee@example.test", To: []string{storetest.OwnerAddress}, Body: "Can you send the draft?", SentAt: at})
	}
	person, _, err := l.f.Store.CreatePersonFromParticipant(l.f.EnsureParticipant("lee@example.test", "", "example.test"))
	require.NoError(t, err)
	query := fmt.Sprintf("?person_id=%d&limit=1", person.ID)
	first := l.list(t, query)
	require.Len(t, first.Items, 1)
	require.NotEmpty(t, first.NextCursor)
	second := l.list(t, query+"&cursor="+url.QueryEscape(first.NextCursor))
	require.Len(t, second.Items, 1)
	assert.Equal(t, first.Items[0].OwedSinceAt, second.Items[0].OwedSinceAt)
	assert.Less(t, first.Items[0].AnchorMessageID, second.Items[0].AnchorMessageID)
	assert.False(t, second.Truncated)
	assert.Empty(t, second.NextCursor)
}

func TestListLoopsRejectsBadQuery(t *testing.T) {
	l := newLoopFixture(t)
	for _, query := range []string{"?limit=0", "?limit=201", "?person_id=0", "?person_id=x", "?limit=1&limit=2", "?person_id=%ZZ", "?limit=%ZZ", "?cursor=bad,1", "?cursor=2026-01-01T00:00:00Z,0", "?cursor=2026-01-01T00:00:00Z,1&cursor=x"} {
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
	var decision api.LoopDecisionResponse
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
			server := api.NewServerWithOptions(api.ServerOptions{Config: config.NewDefaultConfig(), Store: f.Store, Scheduler: scheduler.New(nil), Logger: slog.New(slog.DiscardHandler)})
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
