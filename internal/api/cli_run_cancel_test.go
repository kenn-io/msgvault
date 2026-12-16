package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestCLIRunCancel(t *testing.T) {
	started, cancelled, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Logger: testLogger(), OperationGate: NewSerialOperationGate(), Store: &mockStore{runFunc: func(ctx context.Context, req CLIRunRequest, _ func(CLIRunEvent) error) error {
		if req.RunID != "r1" {
			return nil
		}
		close(started)
		<-ctx.Done()
		close(cancelled)
		<-release
		return errors.New("interrupted")
	}}})
	defer func() { require.NoError(t, srv.Shutdown(t.Context())) }()
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()
	post := httptest.NewRecorder()
	go func() {
		defer close(finished)
		req := httptest.NewRequestWithContext(runCtx, http.MethodPost, "/api/v1/cli/run", strings.NewReader(`{"args":["import-mbox","--","a@example.com","a.mbox"],"run_id":"r1"}`))
		req.Header.Set("Content-Type", "application/json")
		srv.Router().ServeHTTP(post, req)
	}()
	select {
	case <-started:
	case <-finished:
		require.FailNow(t, "run exited before starting")
	case <-t.Context().Done():
		require.NoError(t, t.Context().Err())
	}
	duplicate := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", strings.NewReader(`{"args":["logs"],"run_id":"r1"}`))
	duplicate.Header.Set("Content-Type", "application/json")
	duplicateResponse := httptest.NewRecorder()
	srv.Router().ServeHTTP(duplicateResponse, duplicate)
	assert.Equal(t, http.StatusConflict, duplicateResponse.Code, duplicateResponse.Body.String())
	assert.Contains(t, duplicateResponse.Body.String(), "run_id_in_use")
	cancel := httptest.NewRecorder()
	srv.Router().ServeHTTP(cancel, httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/api/v1/cli/runs/r1", nil))
	require.Equal(t, http.StatusAccepted, cancel.Code, cancel.Body.String())
	select {
	case <-cancelled:
	case <-finished:
		require.FailNow(t, "run exited before cancellation")
	case <-t.Context().Done():
		require.NoError(t, t.Context().Err())
	}
	close(release)
	released = true
	select {
	case <-finished:
	case <-t.Context().Done():
		require.NoError(t, t.Context().Err())
	}
	missing := httptest.NewRecorder()
	srv.Router().ServeHTTP(missing, httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/api/v1/cli/runs/r1", nil))
	assert.Equal(t, http.StatusNotFound, missing.Code)
}
