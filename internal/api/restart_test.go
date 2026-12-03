package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestDaemonRestartCancelledDuringValidation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{}, 1)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{}, Logger: testLogger(),
		RestartFunc:  func(ctx context.Context) error { cancel(); return ctx.Err() },
		ShutdownFunc: func() { stopped <- struct{}{} },
	})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	srv.handleDaemonRestart(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/daemon/restart", nil))
	assert.Never(t, func() bool { return len(stopped) > 0 }, 100*time.Millisecond, 10*time.Millisecond)
}

func TestDaemonRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		restart         func(context.Context) error
		key             string
		status          int
		shutdown        bool
		missingShutdown bool
	}{
		{"unavailable", nil, testSessionAPIKey, http.StatusServiceUnavailable, false, false},
		{"missing shutdown", func(context.Context) error { return nil }, testSessionAPIKey, http.StatusServiceUnavailable, false, true},
		{"invalid config", func(context.Context) error { return errors.New("invalid configuration") }, testSessionAPIKey, http.StatusBadRequest, false, false},
		{"accepted", func(context.Context) error { return nil }, testSessionAPIKey, http.StatusAccepted, true, false},
		{"unauthorized", func(context.Context) error { return nil }, "", http.StatusUnauthorized, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stopped := make(chan struct{}, 1)
			shutdown := func() { stopped <- struct{}{} }
			if tc.missingShutdown {
				shutdown = nil
			}
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{Server: config.ServerConfig{APIKey: testSessionAPIKey}}, Logger: testLogger(),
				RestartFunc: tc.restart, ShutdownFunc: shutdown,
			})
			t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
			headers := http.Header{}
			if tc.key != "" {
				headers.Set("X-Api-Key", tc.key)
			}
			response := performSessionRequest(t, srv, http.MethodPost, "/api/v1/daemon/restart", nil, headers, false)
			assert.Equal(t, tc.status, response.Code, response.Body.String())
			if tc.shutdown {
				assert.Empty(t, response.Body.String())
				require.Eventually(t, func() bool { return len(stopped) > 0 }, 5*time.Second, 10*time.Millisecond)
			} else {
				assert.Never(t, func() bool { return len(stopped) > 0 }, 100*time.Millisecond, 10*time.Millisecond)
			}
		})
	}
}

func TestSettingsInstanceID(t *testing.T) {
	newServer := func() *Server {
		return NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: testSessionAPIKey}}, Logger: testLogger()})
	}
	first, second := newServer(), newServer()
	t.Cleanup(func() {
		require.NoError(t, first.Shutdown(context.WithoutCancel(t.Context())))
		require.NoError(t, second.Shutdown(context.WithoutCancel(t.Context())))
	})
	headers := http.Header{"X-Api-Key": []string{testSessionAPIKey}}
	read := func(srv *Server) string {
		response := performSessionRequest(t, srv, http.MethodGet, "/api/v1/settings", nil, headers, false)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var doc SettingsResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &doc))
		return doc.InstanceID
	}
	id := read(first)
	require.NotEmpty(t, id)
	assert.Equal(t, id, read(first))
	assert.NotEqual(t, id, read(second))
}
