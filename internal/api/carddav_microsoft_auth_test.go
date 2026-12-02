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
	cfg.Microsoft.ClientID = "synthetic-client"
	cancelled := make(chan string, 16)
	started := make(chan context.Context, 1)
	controller := &CardDAVController{cfg: cfg}
	controller.microsoftAuthorize = func(ctx context.Context, email string, present func(string, string, time.Time)) error {
		started <- ctx
		present("https://microsoft.com/devicelogin", "ABCD", time.Now().Add(time.Minute))
		<-ctx.Done()
		cancelled <- email
		return ctx.Err()
	}
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), method, "https://archive.example"+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		return rec
	}
	start := func(email string) (CardDAVMicrosoftAuthorizeResponse, context.Context) {
		rec := request(http.MethodPost, "/api/v1/carddav/microsoft/authorize", `{"email":"`+email+`"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var result CardDAVMicrosoftAuthorizeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		assert.Equal(t, "ABCD", result.UserCode)
		return result, <-started
	}
	first, firstContext := start("first@example.com")
	rec := request(http.MethodGet, "/api/v1/carddav/microsoft/authorize/"+first.State, "")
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
	assert.Equal(t, http.StatusBadRequest, request(http.MethodPost, "/api/v1/carddav/microsoft/authorize", `{"email":"invalid"}`).Code)
	cfg.Microsoft.ClientID = ""
	assert.Equal(t, http.StatusBadRequest, request(http.MethodPost, "/api/v1/carddav/microsoft/authorize", `{"email":"person@example.com"}`).Code)
}

func TestMicrosoftCardDAVAuthorizationResult(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		want    string
		message string
	}{
		{name: "authorized", want: "authorized"},
		{name: "mismatch", err: &microsoft.TokenMismatchError{Expected: "person@example.com", Actual: "other@example.com"}, want: "failed", message: "account does not match"},
		{name: "denied", err: &oauth2.RetrieveError{ErrorCode: "authorization_declined"}, want: "failed", message: "accept the requested permissions"},
		{name: "expired", err: &oauth2.RetrieveError{ErrorCode: "expired_token"}, want: "failed", message: "sign-in expired"},
		{name: "device expiry", err: microsoft.ErrDeviceCodeExpired, want: "failed", message: "sign-in expired"},
		{name: "deadline", err: context.DeadlineExceeded, want: "failed", message: "sign-in expired"},
		{name: "storage", err: &os.PathError{Op: "write", Path: "/private/path", Err: os.ErrPermission}, want: "failed", message: "daemon's data directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.NewDefaultConfig()
			cfg.Microsoft.ClientID = "synthetic-client"
			finish := make(chan struct{})
			controller := &CardDAVController{cfg: cfg}
			controller.microsoftAuthorize = func(ctx context.Context, email string, present func(string, string, time.Time)) error {
				present("https://microsoft.com/devicelogin", "ABCD", time.Now().Add(time.Minute))
				<-finish
				return tc.err
			}
			srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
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
		})
	}
}

func TestMicrosoftCardDAVAuthorizationRetainsResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.NewDefaultConfig()
		cfg.Microsoft.ClientID = "synthetic-client"
		finish := make(chan error)
		controller := &CardDAVController{cfg: cfg}
		controller.microsoftAuthorize = func(ctx context.Context, email string, present func(string, string, time.Time)) error {
			present("https://microsoft.com/devicelogin", "ABCD", time.Now().Add(10*time.Minute))
			return <-finish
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
				assert.Contains(t, rec.Body.String(), "accept the requested permissions")
			}
			if i > 0 {
				assert.Equal(t, http.StatusOK, request(http.MethodDelete, state).Code)
				assert.Equal(t, http.StatusNotFound, request(http.MethodGet, state).Code)
			}
		}
		synctest.Sleep(2 * time.Second)
		require.NotEmpty(t, states)
		assert.Equal(t, http.StatusOK, request(http.MethodGet, states[0]).Code)
		synctest.Sleep(time.Minute)
		assert.Equal(t, http.StatusNotFound, request(http.MethodGet, states[0]).Code)
	})
}

func TestMicrosoftCardDAVAuthorizationCompletesNearExpiry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status string
	}{
		{name: "authorized", status: "authorized"},
		{name: "failed", err: &oauth2.RetrieveError{ErrorCode: "access_denied"}, status: "failed"},
		{name: "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := config.NewDefaultConfig()
				cfg.Microsoft.ClientID = "synthetic-client"
				finish := make(chan error)
				controller := &CardDAVController{cfg: cfg}
				controller.microsoftAuthorize = func(ctx context.Context, email string, present func(string, string, time.Time)) error {
					present("https://microsoft.com/devicelogin", "ABCD", time.Now().Add(time.Minute))
					return <-finish
				}
				srv := &Server{cardDAV: controller, importContext: t.Context(), logger: testLogger()}
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(`{"email":"person@example.com"}`))
				rec := httptest.NewRecorder()
				srv.handleMicrosoftCardDAVAuthorize(rec, req)
				require.Equal(t, http.StatusOK, rec.Code)
				var response CardDAVMicrosoftAuthorizeResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
				synctest.Sleep(59 * time.Second)
				if tc.status != "" {
					finish <- tc.err
					synctest.Wait()
				}
				synctest.Sleep(2 * time.Second)
				req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
				req.SetPathValue("state", response.State)
				rec = httptest.NewRecorder()
				srv.handleMicrosoftCardDAVAuthorization(rec, req)
				if tc.status == "" {
					assert.Equal(t, http.StatusOK, rec.Code)
					assert.Contains(t, rec.Body.String(), `"status":"pending"`)
					finish <- context.DeadlineExceeded
					return
				}
				require.Equal(t, http.StatusOK, rec.Code)
				assert.Contains(t, rec.Body.String(), `"status":"`+tc.status+`"`)
			})
		})
	}
}

func TestMicrosoftCardDAVAuthorizationLogsFailure(t *testing.T) {
	for _, presentCode := range []bool{false, true} {
		t.Run(fmt.Sprint(presentCode), func(t *testing.T) {
			cfg := config.NewDefaultConfig()
			cfg.Microsoft.ClientID = "synthetic-client"
			var logs bytes.Buffer
			finish := make(chan struct{})
			controller := &CardDAVController{cfg: cfg}
			controller.microsoftAuthorize = func(_ context.Context, _ string, present func(string, string, time.Time)) error {
				if presentCode {
					present("https://microsoft.com/devicelogin", "ABCD", time.Now().Add(time.Minute))
					<-finish
				}
				return errors.New("synthetic provider failure")
			}
			srv := &Server{cardDAV: controller, importContext: t.Context(), logger: slog.New(slog.NewTextHandler(&logs, nil))}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(`{"email":"person@example.com"}`))
			rec := httptest.NewRecorder()
			srv.handleMicrosoftCardDAVAuthorize(rec, req)
			if presentCode {
				close(finish)
				var response CardDAVMicrosoftAuthorizeResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
				require.Eventually(t, func() bool {
					controller.microsoftAuthMu.Lock()
					defer controller.microsoftAuthMu.Unlock()
					return controller.microsoftAuthorizations[response.State].status.Status == "failed"
				}, time.Second, time.Millisecond)
			}
			assert.Contains(t, logs.String(), "synthetic provider failure")
			assert.NotContains(t, rec.Body.String(), "synthetic provider failure")
		})
	}
}
