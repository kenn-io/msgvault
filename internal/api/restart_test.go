package api

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestDaemonRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		restart  func() error
		key      string
		status   int
		shutdown bool
	}{
		{"unavailable", nil, testSessionAPIKey, http.StatusServiceUnavailable, false},
		{"invalid config", func() error { return errors.New("invalid configuration") }, testSessionAPIKey, http.StatusBadRequest, false},
		{"accepted", func() error { return nil }, testSessionAPIKey, http.StatusAccepted, true},
		{"unauthorized", func() error { return nil }, "", http.StatusUnauthorized, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stopped := make(chan struct{}, 1)
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{Server: config.ServerConfig{APIKey: testSessionAPIKey}}, Logger: testLogger(),
				RestartFunc: tc.restart, ShutdownFunc: func() { stopped <- struct{}{} },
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
				assert.Empty(t, stopped)
			}
		})
	}
}

func TestDaemonRestartWithoutShutdown(t *testing.T) {
	t.Parallel()
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIKey: testSessionAPIKey}}, Logger: testLogger(),
		RestartFunc: func() error { return nil },
	})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	headers := http.Header{"X-Api-Key": {testSessionAPIKey}}
	response := performSessionRequest(t, srv, http.MethodPost, "/api/v1/daemon/restart", nil, headers, false)
	assert.Equal(t, http.StatusServiceUnavailable, response.Code)
}
