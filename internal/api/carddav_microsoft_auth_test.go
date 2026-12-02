package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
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
	cancelled := make(chan struct{}, 2)
	controller := &CardDAVController{cfg: cfg}
	controller.microsoftAuthorize = func(ctx context.Context, email string, present func(string, string, time.Time)) error {
		present("https://microsoft.com/devicelogin", "ABCD", time.Now().Add(time.Minute))
		<-ctx.Done()
		cancelled <- struct{}{}
		return ctx.Err()
	}
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), method, "https://archive.example"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		return rec
	}
	start := func(email string) CardDAVMicrosoftAuthorizeResponse {
		rec := request(http.MethodPost, "/api/v1/carddav/microsoft/authorize", `{"email":"`+email+`"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var result CardDAVMicrosoftAuthorizeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		assert.Equal(t, "ABCD", result.UserCode)
		return result
	}
	first := start("first@example.com")
	rec := request(http.MethodGet, "/api/v1/carddav/microsoft/authorize/"+first.State, "")
	assert.Contains(t, rec.Body.String(), `"status":"pending"`)
	second := start("second@example.com")
	assert.NotEqual(t, first.State, second.State)
	require.Equal(t, http.StatusOK, request(http.MethodGet, "/api/v1/carddav/microsoft/authorize/"+first.State, "").Code)
	assert.Equal(t, http.StatusOK, request(http.MethodDelete, "/api/v1/carddav/microsoft/authorize/"+second.State, "").Code)
	<-cancelled
	assert.Equal(t, http.StatusOK, request(http.MethodGet, "/api/v1/carddav/microsoft/authorize/"+first.State, "").Code)
	assert.Equal(t, http.StatusOK, request(http.MethodDelete, "/api/v1/carddav/microsoft/authorize/"+first.State, "").Code)
	<-cancelled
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
		{name: "denied", err: &oauth2.RetrieveError{ErrorCode: "access_denied"}, want: "failed", message: "accept the requested permissions"},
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
			controller.microsoftAuthMu.Lock()
			expires := controller.microsoftAuthorizations[response.State].expires
			controller.microsoftAuthMu.Unlock()
			assert.WithinDuration(t, time.Now().Add(time.Minute), expires, 5*time.Second)
			req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://archive.example/api/v1/carddav/microsoft/authorize/"+response.State, nil)
			rec = httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			assert.Contains(t, rec.Body.String(), `"status":"`+tc.want+`"`)
			assert.Contains(t, rec.Body.String(), tc.message)
			assert.NotContains(t, rec.Body.String(), "/private/path")
			assert.NotContains(t, rec.Body.String(), "authorize-microsoft")
		})
	}
}

func TestMicrosoftCardDAVAuthorizationStopsOnShutdown(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Microsoft.ClientID = "synthetic-client"
	stopped := make(chan struct{})
	controller := &CardDAVController{cfg: cfg}
	controller.microsoftAuthorize = func(ctx context.Context, email string, present func(string, string, time.Time)) error {
		present("https://microsoft.com/devicelogin", "ABCD", time.Now().Add(time.Minute))
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	}
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/carddav/microsoft/authorize", strings.NewReader(`{"email":"person@example.com"}`))
	rec := httptest.NewRecorder()
	srv.handleMicrosoftCardDAVAuthorize(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, srv.Shutdown(t.Context()))
	assert.Eventually(t, func() bool {
		select {
		case <-stopped:
			return true
		default:
			return false
		}
	}, time.Second, time.Millisecond)
}

func TestMicrosoftCardDAVAuthorizationsCompleteIndependently(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Microsoft.ClientID = "synthetic-client"
	finish := make(chan struct{})
	controller := &CardDAVController{cfg: cfg}
	controller.microsoftAuthorize = func(ctx context.Context, email string, present func(string, string, time.Time)) error {
		present("https://microsoft.com/devicelogin", "ABCD", time.Now().Add(time.Minute))
		select {
		case <-finish:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), method, "https://archive.example"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		srv.Router().ServeHTTP(rec, req)
		return rec
	}
	var states []string
	for _, email := range []string{"first@example.com", "second@example.com"} {
		rec := request(http.MethodPost, "/api/v1/carddav/microsoft/authorize", `{"email":"`+email+`"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var response CardDAVMicrosoftAuthorizeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		states = append(states, response.State)
	}
	close(finish)
	for _, state := range states {
		path := "/api/v1/carddav/microsoft/authorize/" + state
		require.Eventually(t, func() bool {
			rec := request(http.MethodGet, path, "")
			return rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), `"status":"authorized"`)
		}, time.Second, time.Millisecond)
		assert.Equal(t, http.StatusOK, request(http.MethodDelete, path, "").Code)
	}
}

func TestMicrosoftCardDAVAuthorizationCapacity(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Microsoft.ClientID = "synthetic-client"
	controller := &CardDAVController{cfg: cfg}
	controller.microsoftAuthorize = func(ctx context.Context, email string, present func(string, string, time.Time)) error {
		present("https://microsoft.com/devicelogin", "ABCD", time.Now().Add(time.Minute))
		<-ctx.Done()
		return ctx.Err()
	}
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), method, "https://archive.example"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if method == http.MethodPost {
			srv.handleMicrosoftCardDAVAuthorize(rec, req)
		} else {
			req.SetPathValue("state", path[strings.LastIndex(path, "/")+1:])
			srv.handleMicrosoftCardDAVAuthorization(rec, req)
		}
		return rec
	}
	path := "/api/v1/carddav/microsoft/authorize"
	body := `{"email":"person@example.com"}`
	var states []string
	for range 16 {
		rec := request(http.MethodPost, path, body)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var response CardDAVMicrosoftAuthorizeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		states = append(states, response.State)
	}
	for _, state := range states {
		assert.Equal(t, http.StatusOK, request(http.MethodGet, path+"/"+state, "").Code)
	}
	assert.Equal(t, http.StatusServiceUnavailable, request(http.MethodPost, path, body).Code)
	assert.Equal(t, http.StatusOK, request(http.MethodDelete, path+"/"+states[0], "").Code)
	rec := request(http.MethodPost, path, body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var response CardDAVMicrosoftAuthorizeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	assert.Equal(t, http.StatusOK, request(http.MethodDelete, path+"/"+response.State, "").Code)
	for _, state := range states[1:] {
		assert.Equal(t, http.StatusOK, request(http.MethodDelete, path+"/"+state, "").Code)
	}
}
