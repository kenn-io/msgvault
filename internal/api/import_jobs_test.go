package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"go.kenn.io/msgvault/internal/api/idletrack"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/store"
	mailsync "go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/testutil"
)

type importJobTestStore struct {
	*mockStore

	mu         sync.Mutex
	sources    map[int64]*store.Source
	active     *store.SyncRun
	operations map[string]*store.SyncOperation
	entered    chan CLISyncRequest
	started    chan CLISyncRequest
	allowStart <-chan struct{}
	release    chan struct{}
	releaseMu  sync.Once
	runErr     error
	createErr  error
}

func newImportJobTestStore() *importJobTestStore {
	source := &store.Source{ID: 42, SourceType: "gmail", Identifier: "archive@example.com"}
	return &importJobTestStore{
		mockStore: &mockStore{sourcesByLookup: map[string][]*store.Source{
			"archive@example.com": {source},
		}},
		sources: map[int64]*store.Source{42: source}, operations: make(map[string]*store.SyncOperation),
		entered: make(chan CLISyncRequest, 1), started: make(chan CLISyncRequest, 1), release: make(chan struct{}),
	}
}

func (s *importJobTestStore) RunCLISync(ctx context.Context, req CLISyncRequest, _ func(CLISyncEvent) error) error {
	s.entered <- req
	if s.allowStart != nil {
		select {
		case <-s.allowStart:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	startedAt := time.Now().UTC()
	s.mu.Lock()
	op := s.operations[req.OperationID]
	op.Status = "running"
	op.StartedAt = sql.NullTime{Time: startedAt, Valid: true}
	op.Runs = []*store.SyncRun{{ID: 100, SourceID: req.SourceID, StartedAt: startedAt, Status: store.SyncStatusRunning}}
	s.mu.Unlock()
	s.started <- req
	select {
	case <-s.release:
	case <-ctx.Done():
		s.runErr = ctx.Err()
	}
	s.mu.Lock()
	op = s.operations[req.OperationID]
	finishedAt := time.Now().UTC()
	op.FinishedAt = sql.NullTime{Time: finishedAt, Valid: true}
	if s.runErr != nil {
		op.Status = "failed"
	} else {
		op.Status = "done"
		for _, run := range op.Runs {
			run.Status = store.SyncStatusCompleted
			run.CompletedAt = sql.NullTime{Time: finishedAt, Valid: true}
		}
	}
	s.mu.Unlock()
	return s.runErr
}

func (s *importJobTestStore) CreateSyncOperation(sourceID int64, id string) (*store.SyncOperation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.createErr != nil {
		return nil, s.createErr
	}
	if s.active != nil && s.active.SourceID == sourceID {
		return nil, store.ErrSyncAlreadyActive
	}
	createdAt := time.Now().UTC()
	op := &store.SyncOperation{
		ID: id, SourceID: sourceID, Status: "pending", CreatedAt: createdAt,
	}
	s.operations[id] = op
	clone := *op
	return &clone, nil
}

func TestImportJobCreationDoesNotWaitForWorkerStartup(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	st := newImportJobTestStore()
	allowStart := make(chan struct{})
	st.allowStart = allowStart
	t.Cleanup(func() {
		close(allowStart)
		st.finish()
	})
	srv := NewServer(&config.Config{}, st, nil, testLogger())
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/imports", strings.NewReader(`{"account":"archive@example.com"}`))
	req.Header.Set("Content-Type", applicationJSONMediaType)
	resp := httptest.NewRecorder()
	responseDone := make(chan struct{})
	go func() {
		srv.Router().ServeHTTP(resp, req)
		close(responseDone)
	}()

	<-st.entered
	select {
	case <-responseDone:
		assert.Equal(http.StatusAccepted, resp.Code, resp.Body.String())
		var result importJobTestResponse
		require.NoError(json.NewDecoder(resp.Body).Decode(&result))
		assert.Equal("pending", result.Status)
		assert.Nil(result.StartedAt)
	case <-time.After(time.Second):
		require.Fail("POST /imports waited for worker startup")
	}
}

func (s *importJobTestStore) GetSourceByID(id int64) (*store.Source, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	source := s.sources[id]
	if source == nil {
		return nil, store.ErrSourceNotFound
	}
	clone := *source
	return &clone, nil
}

func (s *importJobTestStore) GetActiveSync(sourceID int64) (*store.SyncRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil || s.active.SourceID != sourceID {
		return nil, store.ErrSyncRunNotFound
	}
	clone := *s.active
	return &clone, nil
}

func (s *importJobTestStore) GetSyncOperation(id string) (*store.SyncOperation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.operations[id]
	if op == nil {
		return nil, store.ErrSyncRunNotFound
	}
	clone := *op
	clone.Runs = make([]*store.SyncRun, len(op.Runs))
	for i, run := range op.Runs {
		runClone := *run
		clone.Runs[i] = &runClone
	}
	return &clone, nil
}

func (s *importJobTestStore) finish() { s.releaseMu.Do(func() { close(s.release) }) }

type importJobTestResponse struct {
	JobID      string            `json:"job_id"`
	Account    string            `json:"account"`
	Status     string            `json:"status"`
	Processed  int64             `json:"processed"`
	Added      int64             `json:"added"`
	Skipped    int64             `json:"skipped"`
	Error      string            `json:"error"`
	CreatedAt  time.Time         `json:"created_at"`
	StartedAt  *time.Time        `json:"started_at"`
	FinishedAt *time.Time        `json:"finished_at"`
	Summary    *ImportJobSummary `json:"summary"`
}

func submitImportJob(t *testing.T, srv *Server, body string) importJobTestResponse {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/imports", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", applicationJSONMediaType)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	require.Equal(t, http.StatusAccepted, resp.Code, resp.Body.String())
	var result importJobTestResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
	require.NotEmpty(t, result.JobID)
	return result
}

func getImportJob(t *testing.T, srv *Server, jobID string) (int, importJobTestResponse, string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/imports/"+jobID, nil)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	var result importJobTestResponse
	if resp.Code == http.StatusOK {
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
	}
	return resp.Code, result, resp.Body.String()
}

func TestImportJobUsesDurableSyncOperationForProgressAndSummary(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := newImportJobTestStore()
		srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, OperationGate: NewSerialOperationGate(), Logger: testLogger()})
		defer func() {
			st.finish()
			require.NoError(srv.Shutdown(t.Context()), "shutdown")
		}()

		created := submitImportJob(t, srv, `{"account":"archive@example.com","after":"2024-01-01","limit":25}`)
		assert.Equal("pending", created.Status)
		assert.False(created.CreatedAt.IsZero())
		assert.Nil(created.StartedAt)
		req := <-st.started
		assert.Equal(created.JobID, req.OperationID)
		assert.Equal("2024-01-01", req.After)
		assert.Equal(25, req.Limit)

		st.mu.Lock()
		op := st.operations[created.JobID]
		op.Runs[0].MessagesProcessed = 12
		op.Runs[0].MessagesAdded = 7
		op.Runs[0].MessagesUpdated = 2
		op.Runs = append(op.Runs, &store.SyncRun{
			ID: 101, SourceID: 42, StartedAt: time.Now().UTC(), Status: store.SyncStatusRunning,
			MessagesProcessed: 5, MessagesAdded: 2, MessagesUpdated: 1, ErrorsCount: 1,
		})
		st.mu.Unlock()

		code, running, body := getImportJob(t, srv, created.JobID)
		require.Equal(http.StatusOK, code, body)
		assert.Equal("running", running.Status)
		assert.Equal(int64(17), running.Processed)
		assert.Equal(int64(9), running.Added)
		assert.Equal(int64(5), running.Skipped)

		st.finish()
		synctest.Wait()
		_, result, _ := getImportJob(t, srv, created.JobID)
		assert.Equal("done", result.Status)
		require.NotNil(result.Summary)
		assert.Equal(ImportJobSummary{Processed: 17, Added: 9, Updated: 3, Skipped: 5, Errors: 1}, *result.Summary)

		pause := sql.NullString{Valid: true, String: store.SyncOperationPause}
		op.Runs = []*store.SyncRun{
			{Status: store.SyncStatusPaused, ErrorMessage: pause, MessagesProcessed: 100, MessagesAdded: 124, MessagesUpdated: 4, ErrorsCount: 3},
			{Status: store.SyncStatusPaused, ErrorMessage: pause, MessagesProcessed: 120, MessagesAdded: 159, ErrorsCount: 2},
			{MessagesProcessed: 110, MessagesAdded: 155, MessagesUpdated: 2, ErrorsCount: 1},
		}
		assert.Nil(syncRunStatus(op.Runs[0]).ErrorMessage)
		_, rescanned, _ := getImportJob(t, srv, created.JobID)
		assert.Equal(&ImportJobSummary{Processed: 163, Added: 159, Updated: 4, Errors: 1}, rescanned.Summary)

		// Gmail pauses for catch-up without retrying the recovery scan.
		op.Runs[2].Status = store.SyncStatusPaused
		op.Runs = append(op.Runs, &store.SyncRun{MessagesProcessed: 8, MessagesAdded: 3, MessagesUpdated: 1, ErrorsCount: 2})
		_, recovered, _ := getImportJob(t, srv, created.JobID)
		assert.Equal(&ImportJobSummary{Processed: 171, Added: 162, Updated: 5, Skipped: 4, Errors: 3}, recovered.Summary)
	})
}

func TestImportJobHoldsIdleWorkLeaseUntilWorkerFinishes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := newImportJobTestStore()
		fired := make(chan struct{}, 1)
		tracker := idletrack.New(time.Hour, func() { fired <- struct{}{} })
		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{}, Store: st, IdleTracker: tracker, Logger: testLogger(),
		})
		defer func() {
			st.finish()
			require.NoError(srv.Shutdown(t.Context()), "shutdown")
		}()

		submitImportJob(t, srv, `{"account":"archive@example.com"}`)
		<-st.started
		go tracker.Run(t.Context())
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		assert.Empty(fired, "running import must prevent idle shutdown")

		st.finish()
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		assert.NotEmpty(fired, "finished import must let the daemon idle out")
	})
}

func TestImportJobRejectsAccountWithActiveSync(t *testing.T) {
	t.Parallel()
	st := newImportJobTestStore()
	st.active = &store.SyncRun{ID: 7, SourceID: 42, Status: store.SyncStatusRunning}
	t.Cleanup(st.finish)
	srv := NewServer(&config.Config{}, st, nil, testLogger())
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/imports", strings.NewReader(`{"account":"archive@example.com"}`))
	req.Header.Set("Content-Type", applicationJSONMediaType)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	assert.Equal(t, http.StatusConflict, resp.Code, resp.Body.String())
	assert.Empty(t, st.started)
}

func TestImportJobReturnsConflictWhenSourceReservationFails(t *testing.T) {
	t.Parallel()
	st := newImportJobTestStore()
	st.createErr = store.ErrSyncAlreadyActive
	t.Cleanup(st.finish)
	srv := NewServer(&config.Config{}, st, nil, testLogger())
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/imports", strings.NewReader(`{"account":"archive@example.com"}`))
	req.Header.Set("Content-Type", applicationJSONMediaType)
	resp := httptest.NewRecorder()

	srv.Router().ServeHTTP(resp, req)

	assert.Equal(t, http.StatusConflict, resp.Code, resp.Body.String())
	assert.Empty(t, st.operations)
	assert.Empty(t, st.entered)
}

func TestImportJobRejectsQueryForIMAPSource(t *testing.T) {
	t.Parallel()
	st := newImportJobTestStore()
	st.sources[42].SourceType = "imap"
	srv := NewServer(&config.Config{}, st, nil, testLogger())
	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/imports",
		strings.NewReader(`{"account":"archive@example.com","query":"from:alice@example.com"}`),
	)
	req.Header.Set("Content-Type", applicationJSONMediaType)
	resp := httptest.NewRecorder()

	srv.Router().ServeHTTP(resp, req)

	assert.Equal(t, http.StatusUnprocessableEntity, resp.Code, resp.Body.String())
	assert.Empty(t, st.operations)
	assert.Empty(t, st.entered)
}

func TestImportJobTreatsLegacyEmptySourceTypeAsGmail(t *testing.T) {
	t.Parallel()
	st := newImportJobTestStore()
	st.sources[42].SourceType = ""
	t.Cleanup(st.finish)
	srv := NewServer(&config.Config{}, st, nil, testLogger())

	created := submitImportJob(t, srv, `{"account":"archive@example.com"}`)
	assert.Equal(t, "pending", created.Status)
	request := <-st.started
	assert.Equal(t, int64(42), request.SourceID)
}

func TestImportJobCreationHasNoOrdinaryRequestDeadline(t *testing.T) {
	t.Parallel()
	srv := NewServer(&config.Config{}, nil, nil, testLogger())
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })

	_, bounded := srv.requestTimeoutForPath(importJobsEndpointPath)
	assert.False(t, bounded)
}

func TestImportJobFailureIsSanitized(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := newImportJobTestStore()
		st.runErr = errors.New("oauth secret-value rejected")
		srv := NewServer(&config.Config{}, st, nil, testLogger())
		defer func() {
			st.finish()
			require.NoError(srv.Shutdown(t.Context()), "shutdown")
		}()

		created := submitImportJob(t, srv, `{"account":"archive@example.com"}`)
		st.finish()
		synctest.Wait()
		_, failed, _ := getImportJob(t, srv, created.JobID)
		assert.Equal("failed", failed.Status)
		assert.Equal("import failed", failed.Error)
		assert.NotContains(failed.Error, "secret-value")
	})
}

func TestImportJobReturnsBusyInsteadOfBuildingASecondQueue(t *testing.T) { //nolint:paralleltest // swaps the package-level operationGateWaitLimit
	st := newImportJobTestStore()
	gate := NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "another archive operation")
	require.True(t, ok)
	defer release()
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, OperationGate: gate, Logger: testLogger()})
	oldLimit := operationGateWaitLimit
	operationGateWaitLimit = 10 * time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = oldLimit })

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/imports", strings.NewReader(`{"account":"archive@example.com"}`))
	req.Header.Set("Content-Type", applicationJSONMediaType)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	assert.Equal(t, http.StatusServiceUnavailable, resp.Code, resp.Body.String())
}

func TestImportJobSelectsSourceID(t *testing.T) {
	t.Parallel()
	st := newImportJobTestStore()
	st.sources[43] = &store.Source{ID: 43, SourceType: "imap", Identifier: "imaps://archive%40example.com@imap.example.com:993", DisplayName: sql.NullString{String: "archive@example.com", Valid: true}}
	st.sourcesByLookup["archive@example.com"] = append(st.sourcesByLookup["archive@example.com"], st.sources[43])
	srv := NewServer(&config.Config{}, st, nil, testLogger())
	t.Cleanup(func() {
		st.releaseMu.Do(func() { close(st.release) })
		_ = srv.Shutdown(context.WithoutCancel(t.Context()))
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/imports", strings.NewReader(`{"account":"archive@example.com","source_id":43}`))
	req.Header.Set("Content-Type", applicationJSONMediaType)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	require.Equal(t, http.StatusAccepted, resp.Code, resp.Body.String())
	select {
	case run := <-st.started:
		assert.EqualValues(t, 43, run.SourceID)
	case <-t.Context().Done():
		require.FailNow(t, "import did not start")
	}
}

func TestImportJobRequestValidation(t *testing.T) {
	t.Parallel()
	st := newImportJobTestStore()
	srv := NewServer(&config.Config{}, st, nil, testLogger())
	tests := []struct {
		body, contentType string
		want              int
	}{
		{`{}`, "", http.StatusUnsupportedMediaType},
		{`{`, applicationJSONMediaType, http.StatusBadRequest},
		{`{}`, applicationJSONMediaType, http.StatusUnprocessableEntity},
		{`{"account":"archive@example.com","after":"yesterday"}`, applicationJSONMediaType, http.StatusUnprocessableEntity},
		{`{"account":"archive@example.com","before":"2024-02-30"}`, applicationJSONMediaType, http.StatusUnprocessableEntity},
		{`{"account":"archive@example.com","after":"2024-01-01","before":"2024-01-01"}`, applicationJSONMediaType, http.StatusUnprocessableEntity},
		{`{"account":"archive@example.com","after":"2024-02-01","before":"2024-01-01"}`, applicationJSONMediaType, http.StatusUnprocessableEntity},
		{`{"account":"missing@example.com"}`, applicationJSONMediaType, http.StatusNotFound},
	}
	for i, tt := range tests {
		t.Run(fmt.Sprintf("case-%d", i), func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/imports", strings.NewReader(tt.body))
			if tt.contentType != "" {
				req.Header.Set("Content-Type", tt.contentType)
			}
			resp := httptest.NewRecorder()
			srv.Router().ServeHTTP(resp, req)
			assert.Equal(t, tt.want, resp.Code, resp.Body.String())
		})
	}
}

func TestImportJobsRequireAuthentication(t *testing.T) {
	t.Parallel()
	st := newImportJobTestStore()
	t.Cleanup(st.finish)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIKey: "key"}}, st, nil, testLogger())
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/imports", strings.NewReader(`{"account":"archive@example.com"}`))
	req.Header.Set("Content-Type", applicationJSONMediaType)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	assert.Equal(t, http.StatusUnauthorized, resp.Code)
}

func TestGetImportJobReturnsNotFoundForUnknownID(t *testing.T) {
	t.Parallel()
	srv := NewServer(&config.Config{}, newImportJobTestStore(), nil, testLogger())
	code, _, body := getImportJob(t, srv, "missing")
	assert.Equal(t, http.StatusNotFound, code, body)
}

type pausedHistoryAPI struct {
	*gmail.MockAPI

	cancel context.CancelFunc
}

func (a *pausedHistoryAPI) GetProfile(ctx context.Context) (*gmail.Profile, error) {
	a.HistoryID++
	return a.MockAPI.GetProfile(ctx)
}

func (a *pausedHistoryAPI) ListHistory(ctx context.Context, id uint64, token string) (*gmail.HistoryResponse, error) {
	if token != "" {
		a.cancel()
		return nil, ctx.Err()
	}
	page, err := a.MockAPI.ListHistory(ctx, id, token)
	page.NextPageToken = "next"
	return page, err
}

func TestImportJobPausedGmailCatchup(t *testing.T) {
	t.Parallel()
	s := testutil.NewSQLiteTestStoreAt(t, t.TempDir()+"/archive.db")
	source, err := s.GetOrCreateSource("gmail", "test@example.com")
	require.NoError(t, err)
	opts := mailsync.DefaultOptions()
	opts.OperationID = "paused-history"
	_, err = s.CreateSyncOperation(source.ID, opts.OperationID)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	api := &pausedHistoryAPI{MockAPI: gmail.NewMockAPI(), cancel: cancel}
	api.MessagePages = [][]string{{"scan"}}
	for _, id := range []string{"scan", "later"} {
		api.AddMessage(id, []byte("Subject: "+id+"\r\n\r\nbody"), []string{"INBOX"})
	}
	api.HistoryRecords = []gmail.HistoryRecord{{
		MessagesAdded: []gmail.HistoryMessage{{Message: gmail.MessageID{ID: "later", ThreadID: "thread_later"}}},
		LabelsAdded:   []gmail.HistoryLabelChange{{Message: gmail.MessageID{ID: "scan", ThreadID: "thread_scan"}, LabelIDs: []string{"INBOX"}}},
	}}
	_, err = mailsync.New(api, s, opts).RecoverExpiredHistory(ctx, source)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, s.PauseSyncOperationRuns(t.Context(), opts.OperationID))
	op, err := s.GetSyncOperation(opts.OperationID)
	require.NoError(t, err)
	response, err := importJobResponse(s, op)
	require.NoError(t, err)
	assert.EqualValues(t, 2, response.Added)

	_, err = mailsync.New(api.MockAPI, s, opts).Full(t.Context(), source.Identifier)
	require.NoError(t, err)
	op, err = s.GetSyncOperation(opts.OperationID)
	require.NoError(t, err)
	op.Status = "done"
	response, err = importJobResponse(s, op)
	require.NoError(t, err)
	assert.EqualValues(t, 2, response.Added)
	assert.EqualValues(t, 3, response.Processed)
	assert.EqualValues(t, 1, response.Summary.Updated)
}
