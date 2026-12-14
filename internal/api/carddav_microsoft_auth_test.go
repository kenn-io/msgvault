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
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/microsoft"
	"golang.org/x/oauth2"
)

func TestMicrosoftCardDAVAuthorization(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = t.TempDir(), t.TempDir()
	cfg.Microsoft.ClientID = "synthetic-client"
	cancelled := make(chan string, 16)
	started := make(chan context.Context, 1)
	controller := &CardDAVController{cfg: cfg}
	controller.microsoftAuthorize = func(ctx context.Context, email string, present func(string, string, time.Time)) error {
		started <- ctx
		present("https://login.example.com/device", "ABCD", time.Now().Add(time.Minute))
		<-ctx.Done()
		cancelled <- email
		return ctx.Err()
	}
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
	t.Cleanup(func() {
		// Cleanup runs after the test context is canceled.
		assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context())))
	})
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), method, "https://archive.example"+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		return rec
	}
	assert.Equal(t, http.StatusBadRequest, request(http.MethodPost, "/api/v1/carddav/microsoft/authorize", `{"email":"invalid"}`).Code)
	cfg.Microsoft.ClientID = ""
	require.NoError(t, cfg.Save())
	rec := request(http.MethodPost, "/api/v1/carddav/microsoft/authorize", `{"email":"person@example.com"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "Set [microsoft].client_id in your configuration.")
	cfg.Microsoft.ClientID = "synthetic-client"
	require.NoError(t, cfg.Save())
	start := func(email string) (CardDAVMicrosoftAuthorizeResponse, context.Context) {
		rec := request(http.MethodPost, "/api/v1/carddav/microsoft/authorize", `{"email":"`+email+`"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var result CardDAVMicrosoftAuthorizeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		assert.Equal(t, "ABCD", result.UserCode)
		return result, <-started
	}
	first, firstContext := start("first@example.com")
	rec = request(http.MethodGet, "/api/v1/carddav/microsoft/authorize/"+first.State, "")
	assert.Contains(t, rec.Body.String(), `"status":"pending"`)
	second, secondContext := start("second@example.com")
	assert.NotEqual(t, first.State, second.State)
	require.NoError(t, firstContext.Err())
	require.Equal(t, http.StatusOK, request(http.MethodGet, "/api/v1/carddav/microsoft/authorize/"+first.State, "").Code)
	assert.Equal(t, http.StatusOK, request(http.MethodDelete, "/api/v1/carddav/microsoft/authorize/"+second.State, "").Code)
	assert.Equal(t, "second@example.com", <-cancelled)
	require.ErrorIs(t, secondContext.Err(), context.Canceled)
	require.NoError(t, firstContext.Err())
	rec = request(http.MethodGet, "/api/v1/carddav/microsoft/authorize/"+first.State, "")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"status":"pending"`)
	assert.Equal(t, http.StatusOK, request(http.MethodDelete, "/api/v1/carddav/microsoft/authorize/"+first.State, "").Code)
	assert.Equal(t, "first@example.com", <-cancelled)
	path := "/api/v1/carddav/microsoft/authorize"
	var states []string
	for range 16 {
		result, _ := start("person@example.com")
		states = append(states, result.State)
	}
	for _, state := range states {
		assert.Equal(t, http.StatusOK, request(http.MethodGet, path+"/"+state, "").Code)
	}
	assert.Equal(t, http.StatusServiceUnavailable, request(http.MethodPost, path, `{"email":"person@example.com"}`).Code)
	assert.Equal(t, http.StatusOK, request(http.MethodDelete, path+"/"+states[0], "").Code)
	assert.Equal(t, "person@example.com", <-cancelled)
	start("person@example.com")
	require.NoError(t, srv.Shutdown(t.Context()))
	for range 16 {
		select {
		case <-cancelled:
		case <-time.After(time.Second):
			require.FailNow(t, "sign-in did not stop on shutdown")
		}
	}
}

func TestMicrosoftCardDAVAuthorizationResult(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		want    string
		message string
	}{
		{name: "mismatch", err: fmt.Errorf("%w; run 'msgvault carddav authorize-microsoft person@example.com' again", &microsoft.TokenMismatchError{Expected: "person@example.com", Actual: "other@example.com"}), want: "failed", message: "account does not match"},
		{name: "denied", err: &oauth2.RetrieveError{ErrorCode: "access_denied"}, want: "failed", message: "accept the requested permissions"},
		{name: "declined", err: &oauth2.RetrieveError{ErrorCode: "authorization_declined"}, want: "failed", message: "accept the requested permissions"},
		{name: "expired", err: &oauth2.RetrieveError{ErrorCode: "expired_token"}, want: "failed", message: "sign-in expired"},
		{name: "device expiry", err: microsoft.ErrDeviceCodeExpired, want: "failed", message: "sign-in expired"},
		{name: "deadline", err: context.DeadlineExceeded, want: "failed", message: "sign-in expired"},
		{name: "provider error", err: errors.New("synthetic provider failure"), want: "failed", message: "Microsoft sign-in failed"},
		{name: "storage", err: &os.PathError{Op: "write", Path: "/private/path", Err: os.ErrPermission}, want: "failed", message: "daemon's data directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.NewDefaultConfig()
			cfg.HomeDir, cfg.Data.DataDir = t.TempDir(), t.TempDir()
			cfg.Microsoft.ClientID = "synthetic-client"
			require.NoError(t, cfg.Save())
			finish := make(chan struct{})
			controller := &CardDAVController{cfg: cfg}
			controller.microsoftAuthorize = func(ctx context.Context, email string, present func(string, string, time.Time)) error {
				present("https://login.example.com/device", "ABCD", time.Now().Add(time.Minute))
				select {
				case <-finish:
					return tc.err
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
			t.Cleanup(func() {
				// Cleanup runs after the test context is canceled.
				assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context())))
			})
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://archive.example/api/v1/carddav/microsoft/authorize", strings.NewReader(`{"email":"person@example.com"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var response CardDAVMicrosoftAuthorizeResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
			close(finish)
			require.Eventually(t, func() bool {
				controller.microsoftAuthMu.Lock()
				defer controller.microsoftAuthMu.Unlock()
				return controller.microsoftAuthorizations[response.State].status.Status == tc.want
			}, time.Second, time.Millisecond)
			req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://archive.example/api/v1/carddav/microsoft/authorize/"+response.State, nil)
			rec = httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			assert.Contains(t, rec.Body.String(), `"status":"`+tc.want+`"`)
			if tc.message != "" {
				assert.Contains(t, rec.Body.String(), tc.message)
			}
			assert.NotContains(t, rec.Body.String(), "/private/path")
			assert.NotContains(t, rec.Body.String(), "authorize-microsoft")
			assert.NotContains(t, rec.Body.String(), "synthetic provider failure")
		})
	}
	t.Run("start failure", func(t *testing.T) {
		cfg := config.NewDefaultConfig()
		cfg.HomeDir, cfg.Data.DataDir = t.TempDir(), t.TempDir()
		cfg.Microsoft.ClientID = "synthetic-client"
		require.NoError(t, cfg.Save())
		var logs bytes.Buffer
		controller := &CardDAVController{cfg: cfg}
		controller.microsoftAuthorize = func(_ context.Context, _ string, _ func(string, string, time.Time)) error {
			return errors.New("synthetic provider failure")
		}
		srv := &Server{cardDAV: controller, importContext: t.Context(), logger: slog.New(slog.NewTextHandler(&logs, nil))}
		t.Cleanup(func() {
			// Cleanup runs after the test context is canceled.
			assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context())))
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(`{"email":"person@example.com"}`))
		rec := httptest.NewRecorder()
		srv.handleMicrosoftCardDAVAuthorize(rec, req)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.Contains(t, rec.Body.String(), `"error":"oauth_unavailable"`)
		assert.Empty(t, controller.microsoftAuthorizations)
		assert.Contains(t, logs.String(), "synthetic provider failure")
		assert.NotContains(t, rec.Body.String(), "synthetic provider failure")
	})
}

func TestMicrosoftCardDAVAuthorizationShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.NewDefaultConfig()
		cfg.HomeDir, cfg.Data.DataDir = t.TempDir(), t.TempDir()
		cfg.Microsoft.ClientID = "synthetic-client"
		require.NoError(t, cfg.Save())
		ctx, cancel := context.WithCancel(t.Context())
		release := make(chan struct{})
		exited := make(chan struct{})
		controller := &CardDAVController{cfg: cfg}
		controller.microsoftAuthorize = func(ctx context.Context, _ string, present func(string, string, time.Time)) error {
			present("https://login.example.com/device", "ABCD", time.Now().Add(time.Minute))
			<-ctx.Done()
			<-release
			close(exited)
			return ctx.Err()
		}
		srv := &Server{cardDAV: controller, importContext: ctx, cancelImports: cancel, logger: testLogger()}
		request := func() *httptest.ResponseRecorder {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(`{"email":"person@example.com"}`))
			rec := httptest.NewRecorder()
			srv.handleMicrosoftCardDAVAuthorize(rec, req)
			return rec
		}
		require.Equal(t, http.StatusOK, request().Code)
		shutdown := make(chan error, 1)
		go func() { shutdown <- srv.Shutdown(t.Context()) }()
		synctest.Wait()
		returned := false
		select {
		case err := <-shutdown:
			returned = true
			assert.Fail(t, "shutdown returned before authorization exited", "%v", err)
		default:
		}
		close(release)
		if !returned {
			require.NoError(t, <-shutdown)
		}
		select {
		case <-exited:
		default:
			assert.Fail(t, "authorization still running after shutdown")
		}
		assert.Equal(t, http.StatusServiceUnavailable, request().Code)
		assert.Len(t, controller.microsoftAuthorizations, 1)
	})
}

func TestMicrosoftCardDAVAuthorizationRetainsResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.NewDefaultConfig()
		cfg.HomeDir, cfg.Data.DataDir = t.TempDir(), t.TempDir()
		cfg.Microsoft.ClientID = "synthetic-client"
		require.NoError(t, cfg.Save())
		t.Cleanup(func() {
			synctest.Wait()
		})
		finish := make(chan error)
		controller := &CardDAVController{cfg: cfg}
		controller.microsoftAuthorize = func(ctx context.Context, email string, present func(string, string, time.Time)) error {
			present("https://login.example.com/device", "ABCD", time.Now().Add(10*time.Minute))
			select {
			case err := <-finish:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		srv := &Server{cardDAV: controller, importContext: t.Context(), logger: testLogger()}
		request := func(method, state string) *httptest.ResponseRecorder {
			req := httptest.NewRequestWithContext(t.Context(), method, "/", strings.NewReader(`{"email":"person@example.com"}`))
			req.SetPathValue("state", state)
			rec := httptest.NewRecorder()
			if method == http.MethodPost {
				srv.handleMicrosoftCardDAVAuthorize(rec, req)
			} else {
				srv.handleMicrosoftCardDAVAuthorization(rec, req)
			}
			return rec
		}
		var states []string
		for i := range 17 {
			rec := request(http.MethodPost, "")
			if !assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String()) {
				continue
			}
			var response CardDAVMicrosoftAuthorizeResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
			states = append(states, response.State)
			if i%2 == 0 {
				finish <- nil
			} else {
				finish <- &oauth2.RetrieveError{ErrorCode: "access_denied"}
			}
			synctest.Wait()
		}
		pendingRec := request(http.MethodPost, "")
		var pending CardDAVMicrosoftAuthorizeResponse
		require.NoError(t, json.Unmarshal(pendingRec.Body.Bytes(), &pending))
		synctest.Sleep(10*time.Minute - time.Second)
		for i, state := range states {
			rec := request(http.MethodGet, state)
			if !assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String()) {
				continue
			}
			if i%2 == 0 {
				assert.Contains(t, rec.Body.String(), `"status":"authorized"`)
			} else {
				assert.Contains(t, rec.Body.String(), `"status":"failed"`)
			}
			if i > 1 {
				assert.Equal(t, http.StatusOK, request(http.MethodDelete, state).Code)
				assert.Equal(t, http.StatusNotFound, request(http.MethodGet, state).Code)
			}
		}
		synctest.Sleep(2 * time.Second)
		require.NotEmpty(t, states)
		assert.Equal(t, http.StatusOK, request(http.MethodGet, states[0]).Code)
		assert.Contains(t, request(http.MethodGet, states[1]).Body.String(), `"status":"failed"`)
		assert.Contains(t, request(http.MethodGet, pending.State).Body.String(), `"status":"pending"`)
		finish <- context.DeadlineExceeded
		synctest.Wait()
		synctest.Sleep(time.Minute)
		assert.Equal(t, http.StatusNotFound, request(http.MethodGet, states[0]).Code)
	})
}
