package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestDaemonRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		restart         func() error
		key             string
		status          int
		shutdown        bool
		missingShutdown bool
	}{
		{"unavailable", nil, testSessionAPIKey, http.StatusServiceUnavailable, false, false},
		{"missing shutdown", func() error { return nil }, testSessionAPIKey, http.StatusServiceUnavailable, false, true},
		{"invalid config", func() error { return errors.New("invalid configuration") }, testSessionAPIKey, http.StatusBadRequest, false, false},
		{"accepted", func() error { return nil }, testSessionAPIKey, http.StatusAccepted, true, false},
		{"unauthorized", func() error { return nil }, "", http.StatusUnauthorized, false, false},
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

func TestSettingsUnavailableAfterRestartAccepted(t *testing.T) {
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIKey: testSessionAPIKey}}, Logger: testLogger(),
		RestartFunc: func() error { return nil }, ShutdownFunc: func() {},
	})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	headers := http.Header{"X-Api-Key": []string{testSessionAPIKey}}
	response := performSessionRequest(t, srv, http.MethodPost, "/api/v1/daemon/restart", nil, headers, false)
	require.Equal(t, http.StatusAccepted, response.Code)
	response = performSessionRequest(t, srv, http.MethodGet, "/api/v1/settings", nil, headers, false)
	assert.Equal(t, http.StatusServiceUnavailable, response.Code)
}

func TestShutdownReportsActiveHTTPHandler(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Logger: testLogger()})
	httpServer := httptest.NewUnstartedServer(srv.trackHandlers(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})))
	httpServer.Start()
	defer httpServer.Close()
	srv.server = httpServer.Config
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, httpServer.URL, nil)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-started
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	httpServer.Config.RegisterOnShutdown(cancel)
	err = srv.Shutdown(expiredOnCancelContext{ctx})
	close(release)
	<-done
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

type expiredOnCancelContext struct{ context.Context }

func (c expiredOnCancelContext) Err() error {
	if c.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

func TestShutdownWaitsForImportsPastHTTPDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Logger: testLogger()})
		release := make(chan struct{})
		srv.importWG.Go(func() { <-release })
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		done := make(chan error, 1)
		go func() { done <- srv.ShutdownWithDrain(ctx, t.Context()) }()
		synctest.Wait()
		select {
		case err := <-done:
			close(release)
			require.FailNow(t, "shutdown returned before import finished", "%v", err)
		default:
		}
		close(release)
		require.NoError(t, <-done)
	})
}

func TestShutdownReportsImportDrainDeadline(t *testing.T) {
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Logger: testLogger()})
	release := make(chan struct{})
	srv.importWG.Go(func() { <-release })
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	err := srv.ShutdownWithDrain(ctx, ctx)
	close(release)
	srv.importWG.Wait()
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestShutdownWaitsForHandlerAfterClosingConnection(t *testing.T) {
	started := make(chan struct{})
	exited := make(chan struct{})
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Logger: testLogger()})
	httpServer := httptest.NewUnstartedServer(srv.trackHandlers(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(exited)
	})))
	httpServer.Start()
	defer httpServer.Close()
	srv.server = httpServer.Config
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, httpServer.URL, nil)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-started
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	httpServer.Config.RegisterOnShutdown(cancel)
	drainCtx, drainCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer drainCancel()
	err = srv.ShutdownWithDrain(expiredOnCancelContext{ctx}, drainCtx)
	require.NoError(t, err)
	select {
	case <-exited:
	default:
		assert.Fail(t, "handler still running")
	}
	<-done
}
