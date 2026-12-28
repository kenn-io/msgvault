package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/taskclient"
	"go.kenn.io/msgvault/internal/tasklinks"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type taskLinkMessageStore struct {
	*mockStore

	message *APIMessage
	err     error
}

func (s *taskLinkMessageStore) GetMessage(id int64) (*APIMessage, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.message == nil || s.message.ID != id {
		return nil, store.ErrMessageNotFound
	}
	return s.message, nil
}

func (s *taskLinkMessageStore) GetMessageContext(_ context.Context, id int64) (*APIMessage, error) {
	return s.GetMessage(id)
}

type fakeTaskLinkOperations struct {
	createKeys  []string
	creates     []taskclient.TaskCreate
	identities  []tasklinks.MessageIdentity
	lookup      tasklinks.LookupResult
	search      []tasklinks.TaskSummary
	searchQuery string
	truncated   bool
	err         error
}

func (f *fakeTaskLinkOperations) Create(_ context.Context, key string, create taskclient.TaskCreate, identity tasklinks.MessageIdentity, addedAt time.Time) (taskclient.Task, error) {
	f.createKeys = append(f.createKeys, key)
	f.identities = append(f.identities, identity)
	create.Metadata = tasklinks.MetadataWithLink(create.Metadata, tasklinks.NewMailLink(identity, addedAt))
	f.creates = append(f.creates, create)
	return taskclient.Task{ID: "task-1", Project: "project", Title: create.Title, Revision: "r1"}, f.err
}
func (f *fakeTaskLinkOperations) Link(_ context.Context, _ string, identity tasklinks.MessageIdentity, _ time.Time) (taskclient.Task, error) {
	f.identities = append(f.identities, identity)
	return taskclient.Task{ID: "task-1", Project: "project", Title: "Linked", Revision: "r1"}, f.err
}
func (f *fakeTaskLinkOperations) Unlink(_ context.Context, _ string, identity tasklinks.MessageIdentity) (taskclient.Task, error) {
	f.identities = append(f.identities, identity)
	return taskclient.Task{ID: "task-1", Project: "project", Title: "Linked", Revision: "r2"}, f.err
}
func (f *fakeTaskLinkOperations) Lookup(_ context.Context, identity tasklinks.MessageIdentity) tasklinks.LookupResult {
	f.identities = append(f.identities, identity)
	return f.lookup
}
func (f *fakeTaskLinkOperations) Search(_ context.Context, query string) ([]tasklinks.TaskSummary, bool, error) {
	f.searchQuery = query
	return f.search, f.truncated, f.err
}

func emailMessage(messageType string) *APIMessage {
	return &APIMessage{ID: 42, SourceID: 3, SourceMessageID: "source-42", ConversationID: 7,
		Subject: "Synthetic subject", From: "sender@example.com", SentAt: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC), MessageType: messageType}
}

func taskLinkServer(t *testing.T, messageType string, operations TaskLinkOperations) *Server {
	t.Helper()
	return taskLinkServerWithStore(t, &taskLinkMessageStore{mockStore: &mockStore{}, message: emailMessage(messageType)}, testLogger(), operations)
}

func taskLinkServerWithStore(t *testing.T, messageStore MessageStore, logger *slog.Logger, operations TaskLinkOperations) *Server {
	t.Helper()
	return NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "test-key"}},
		Store: messageStore, Logger: logger, TaskLinkOperations: operations,
		TaskIdentityResolver: func(_ context.Context, message *APIMessage) (tasklinks.MessageIdentity, error) {
			return tasklinks.MessageIdentity{ArchiveUID: "archive-a", ArchiveRevision: "1", MessageID: message.ID, ConversationID: message.ConversationID,
				Subject: message.Subject, From: message.From, SentAt: message.SentAt, SourceType: "gmail",
				SourceIdentifier: "archive@example.com", SourceMessageID: message.SourceMessageID}, nil
		},
	})
}

func TestCreateTaskForEmailDerivesStableServerIdempotency(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	ops := &fakeTaskLinkOperations{}
	srv := taskLinkServer(t, "email", ops)
	body := []byte(`{"title":"Follow up","description":"Synthetic notes","priority":"high","labels":["mail","follow-up"],"added_at":"2026-07-19T01:02:03Z"}`)
	for range 2 {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/messages/42/tasks", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", "test-key")
		req.Header.Set("X-Request-ID", "browser-request-1")
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, req)
		require.Equal(http.StatusCreated, resp.Code, resp.Body.String())
		assert.NotContains(resp.Body.String(), "archive-a")
	}
	require.Len(ops.createKeys, 2)
	assert.Equal(ops.createKeys[0], ops.createKeys[1])
	assert.NotEqual("browser-request-1", ops.createKeys[0])
	require.Len(ops.creates, 2)
	assert.Equal(ops.creates[0], ops.creates[1], "a browser retry must send the identical external create payload")
	links := tasklinks.MailLinks(ops.creates[0].Metadata)
	require.Len(links, 1)
	assert.Equal("2026-07-19T01:02:03Z", links[0].AddedAt)
	assert.Equal("high", ops.creates[0].Priority)
	assert.Equal([]string{"mail", "follow-up"}, ops.creates[0].Labels)
}

func TestCreateTaskRequiresBrowserRequestID(t *testing.T) {
	t.Parallel()
	srv := taskLinkServer(t, "email", &fakeTaskLinkOperations{})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/messages/42/tasks", bytes.NewReader([]byte(`{"title":"Follow up","added_at":"2026-07-19T01:02:03Z"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", "test-key")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	assert.Equal(t, http.StatusBadRequest, resp.Code, resp.Body.String())
}

func TestCreateTaskOpenAPIRequiresBrowserRequestID(t *testing.T) {
	t.Parallel()
	doc := OpenAPIDocument()
	operation := doc.Paths["/api/v1/messages/{id}/tasks"].Post
	require.NotNil(t, operation)
	for _, parameter := range operation.Parameters {
		if parameter.Name == "X-Request-Id" {
			assert.True(t, parameter.Required)
			return
		}
	}
	require.Fail(t, "X-Request-Id parameter missing from task create contract")
}

func TestCreateTaskRejectsOversizedAndTrailingJSONBodies(t *testing.T) {
	t.Parallel()
	srv := taskLinkServer(t, "email", &fakeTaskLinkOperations{})
	for _, tc := range []struct {
		name string
		body []byte
		want int
	}{
		{name: "oversized", body: append([]byte(`{"title":"`), append(bytes.Repeat([]byte("x"), MaxTaskLinkRequestBytes), []byte(`","added_at":"2026-07-19T01:02:03Z"}`)...)...), want: http.StatusRequestEntityTooLarge},
		{name: "trailing object", body: []byte(`{"title":"Follow up","added_at":"2026-07-19T01:02:03Z"} {}`), want: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/messages/42/tasks", bytes.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Key", "test-key")
			req.Header.Set("X-Request-ID", "browser-request-1")
			resp := httptest.NewRecorder()
			srv.Router().ServeHTTP(resp, req)
			assert.Equal(t, tc.want, resp.Code, resp.Body.String())
		})
	}
}

func TestTaskLinkAPIsTreatLegacyBlankMessageTypeAsEmail(t *testing.T) {
	t.Parallel()
	srv := taskLinkServer(t, "", &fakeTaskLinkOperations{})
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{method: http.MethodGet, path: "/api/v1/messages/42/tasks", want: http.StatusOK},
		{method: http.MethodPost, path: "/api/v1/messages/42/tasks", body: `{"task_id":"task-1","added_at":"2026-07-19T01:02:03Z"}`, want: http.StatusCreated},
		{method: http.MethodDelete, path: "/api/v1/messages/42/tasks/task-1", want: http.StatusOK},
	} {
		req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", "test-key")
		req.Header.Set("X-Request-ID", "browser-request-1")
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, req)
		assert.Equal(t, tc.want, resp.Code, resp.Body.String())
	}
}

type cancelTaskArchiveIdentity struct {
	MessageStore
	CtxMessageStore
	SourceStatusStore

	cancel context.CancelFunc
}

func (s *cancelTaskArchiveIdentity) ArchiveUIDContext(ctx context.Context) (string, error) {
	s.cancel()
	return "archive-a", ctx.Err()
}

func TestTaskMessageLookupErrorClassification(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		storeErr  error
		wantCode  int
		wantError string
	}{
		{name: "wrapped not found", storeErr: fmt.Errorf("message 42: %w", store.ErrMessageNotFound), wantCode: http.StatusNotFound, wantError: "not_found"},
		{name: "deadline exceeded", storeErr: context.DeadlineExceeded, wantCode: http.StatusServiceUnavailable, wantError: "query_timeout"},
		{name: "canceled", storeErr: context.Canceled, wantCode: http.StatusServiceUnavailable, wantError: "query_canceled"},
		{name: "storage failure", storeErr: errors.New("disk I/O error"), wantCode: http.StatusInternalServerError, wantError: "internal_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			buf := &bytes.Buffer{}
			logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			srv := taskLinkServerWithStore(t, &taskLinkMessageStore{mockStore: &mockStore{}, err: tc.storeErr}, logger, &fakeTaskLinkOperations{})
			for _, endpoint := range []struct{ method, path, body string }{
				{http.MethodGet, "/api/v1/messages/42/tasks", ""},
				{http.MethodPost, "/api/v1/messages/42/tasks", `{"task_id":"task-1","added_at":"2026-07-19T01:02:03Z"}`},
				{http.MethodDelete, "/api/v1/messages/42/tasks/task-1", ""},
			} {
				req := httptest.NewRequestWithContext(t.Context(), endpoint.method, endpoint.path, strings.NewReader(endpoint.body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Api-Key", "test-key")
				req.Header.Set("X-Request-ID", "browser-request-1")
				resp := httptest.NewRecorder()
				srv.Router().ServeHTTP(resp, req)
				assert.Equal(tc.wantCode, resp.Code, resp.Body.String())
				var got apiwire.ErrorResponse
				require.NoError(json.Unmarshal(resp.Body.Bytes(), &got))
				assert.Equal(tc.wantError, got.Error)
			}
			if tc.wantCode == http.StatusInternalServerError {
				logLine := findJSONLogLine(t, buf.String(), "failed to load message for task links")
				assert.Equal("disk I/O error", logLine["error"])
			}
		})
	}
}

func TestTaskMessageIdentityUsesArchiveContext(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	id := f.CreateMessage("task-identity-email")
	ops := &fakeTaskLinkOperations{}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: f.Store, Logger: testLogger(), TaskLinkOperations: ops})
	path := fmt.Sprintf("/api/v1/messages/%d/tasks", id)
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	require.Len(ops.identities, 1)
	identity := ops.identities[0]
	assert.Equal("1", identity.ArchiveRevision)
	assert.Equal(id, identity.MessageID)
	assert.Equal("gmail", identity.SourceType)
	assert.Equal("test@example.com", identity.SourceIdentifier)
	assert.Equal("task-identity-email", identity.SourceMessageID)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv = NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: &cancelTaskArchiveIdentity{MessageStore: f.Store, CtxMessageStore: f.Store, SourceStatusStore: f.Store, cancel: cancel}, Logger: testLogger(), TaskLinkOperations: ops})
	response = httptest.NewRecorder()
	srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
	require.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
	assert.Contains(response.Body.String(), `"error":"identity_unavailable"`)
}

func TestTaskLinkAPIsRejectNonEmailConcreteRows(t *testing.T) {
	t.Parallel()
	srv := taskLinkServer(t, "imessage", &fakeTaskLinkOperations{})
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/messages/42/tasks"},
		{http.MethodPost, "/api/v1/messages/42/tasks"},
		{http.MethodDelete, "/api/v1/messages/42/tasks/task-1"},
	} {
		req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, bytes.NewReader([]byte(`{"task_id":"task-1","title":"Synthetic"}`)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", "test-key")
		req.Header.Set("X-Request-ID", "browser-request-1")
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, req)
		assert.Equal(t, http.StatusUnprocessableEntity, resp.Code, resp.Body.String())
	}
}

func TestTaskLookupAlwaysReturnsIndexAuthorityFields(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	now := time.Date(2026, 7, 19, 1, 0, 0, 0, time.UTC)
	ops := &fakeTaskLinkOperations{lookup: tasklinks.LookupResult{IndexStatus: tasklinks.IndexStatus{
		State: tasklinks.StatePartial, Complete: false, LastScan: now, RemoteRevision: "remote-1", Reason: tasklinks.ReasonSafetyLimit},
		Tasks: []tasklinks.TaskSummary{{ID: "task-1", Title: "Linked task"}}}}
	srv := taskLinkServer(t, "email", ops)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/42/tasks", nil)
	req.Header.Set("X-Api-Key", "test-key")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var got TaskLinkLookupResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &got))
	assert.False(got.Complete)
	assert.Equal(tasklinks.StatePartial, got.State)
	assert.Equal("remote-1", got.RemoteRevision)
	assert.Equal(tasklinks.ReasonSafetyLimit, got.Reason)
	assert.Equal(now, got.LastScan)
	require.Len(t, got.Tasks, 1)
	assert.Equal("archive-a", got.OutboundMetadata.ArchiveUID)
	assert.Equal(int64(42), got.OutboundMetadata.MessageID)
	assert.Equal(int64(7), got.OutboundMetadata.ConversationID)
	assert.Equal("Synthetic subject", got.OutboundMetadata.Subject)
	assert.Equal("sender@example.com", got.OutboundMetadata.From)
	assert.Equal("gmail", got.OutboundMetadata.SourceType)
	assert.Equal("archive@example.com", got.OutboundMetadata.SourceIdentifier)
	assert.Equal("source-42", got.OutboundMetadata.SourceMessageID)
}

func TestTaskLookupDisclosesExactSanitizedOutboundMetadata(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	identity := tasklinks.MessageIdentity{
		ArchiveUID: "  archive\x00-" + strings.Repeat("a", tasklinks.MaxSnapshotFieldBytes),
		MessageID:  42, ConversationID: 7,
		Subject:          "  subject\x00-" + strings.Repeat("s", tasklinks.MaxSnapshotFieldBytes),
		From:             "  sender\x00-" + strings.Repeat("f", tasklinks.MaxSnapshotFieldBytes),
		SentAt:           time.Date(2026, 7, 19, 1, 2, 3, 0, time.FixedZone("offset", -5*60*60)),
		SourceType:       "  gmail\x00-" + strings.Repeat("t", tasklinks.MaxSnapshotFieldBytes),
		SourceIdentifier: "  archive@example.com\x00-" + strings.Repeat("i", tasklinks.MaxSnapshotFieldBytes),
		SourceMessageID:  "  source-42\x00-" + strings.Repeat("m", tasklinks.MaxSnapshotFieldBytes),
	}
	want := tasklinks.NewMailLink(identity, time.Time{})

	got := taskLinkLookupResponse(identity, tasklinks.LookupResult{}).OutboundMetadata

	assert.Equal(want.ArchiveUID, got.ArchiveUID)
	assert.Equal(want.MessageID, got.MessageID)
	assert.Equal(want.ConversationID, got.ConversationID)
	assert.Equal(want.Subject, got.Subject)
	assert.Equal(want.From, got.From)
	assert.Equal(want.SentAt, got.SentAt)
	assert.Equal(want.SourceType, got.SourceType)
	assert.Equal(want.SourceIdentifier, got.SourceIdentifier)
	assert.Equal(want.SourceMessageID, got.SourceMessageID)
	assert.NotContains(got.Subject, "\x00")
	assert.LessOrEqual(len(got.Subject), tasklinks.MaxSnapshotFieldBytes)
}

func TestTaskSearchReturnsConfiguredProjectResults(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	ops := &fakeTaskLinkOperations{truncated: true, search: []tasklinks.TaskSummary{{ID: "task-1", Title: "Synthetic result", Revision: "r1"}}}
	srv := taskLinkServer(t, "email", ops)
	for _, tc := range []struct{ query, want string }{{"", ""}, {"?q=+Synthetic+", "Synthetic"}} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/integrations/tasks/search"+tc.query, nil)
		req.Header.Set("X-Api-Key", "test-key")
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, req)
		require.Equal(http.StatusOK, resp.Code, resp.Body.String())
		assert.Equal(tc.want, ops.searchQuery)
		var got TaskSearchResponse
		require.NoError(json.Unmarshal(resp.Body.Bytes(), &got))
		assert.Equal(ops.search, got.Tasks)
		assert.True(got.Truncated)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/integrations/tasks/search?q="+strings.Repeat("x", 257), nil)
	req.Header.Set("X-Api-Key", "test-key")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	assert.Equal(http.StatusBadRequest, resp.Code)
}

func TestTaskLinkSecondConflictIsSurfaced(t *testing.T) {
	t.Parallel()
	ops := &fakeTaskLinkOperations{err: taskclient.ErrConflict}
	srv := taskLinkServer(t, "email", ops)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/messages/42/tasks", bytes.NewReader([]byte(`{"task_id":"task-1","added_at":"2026-07-19T01:02:03Z"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", "test-key")
	req.Header.Set("X-Request-ID", "browser-request-1")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	assert.Equal(t, http.StatusConflict, resp.Code, resp.Body.String())
}

func TestTaskLinkRequestRejectedIsSurfacedAsClientError(t *testing.T) {
	t.Parallel()
	ops := &fakeTaskLinkOperations{err: taskclient.ErrRequestRejected}
	srv := taskLinkServer(t, "email", ops)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/messages/42/tasks", bytes.NewReader([]byte(`{"task_id":"task-1","added_at":"2026-07-19T01:02:03Z"}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", "test-key")
	req.Header.Set("X-Request-ID", "browser-request-1")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	require.Equal(t, http.StatusUnprocessableEntity, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), "task_request_rejected")
}
