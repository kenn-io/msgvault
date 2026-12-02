package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/microsoft"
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
	start := func() CardDAVMicrosoftAuthorizeResponse {
		rec := request(http.MethodPost, "/api/v1/carddav/microsoft/authorize", `{"email":"person@example.com"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var result CardDAVMicrosoftAuthorizeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		assert.Equal(t, "ABCD", result.UserCode)
		return result
	}
	first := start()
	rec := request(http.MethodGet, "/api/v1/carddav/microsoft/authorize/"+first.State, "")
	assert.Contains(t, rec.Body.String(), `"status":"pending"`)
	second := start()
	<-cancelled
	assert.NotEqual(t, first.State, second.State)
	assert.Equal(t, http.StatusNotFound, request(http.MethodGet, "/api/v1/carddav/microsoft/authorize/"+first.State, "").Code)
	assert.Equal(t, http.StatusOK, request(http.MethodDelete, "/api/v1/carddav/microsoft/authorize/"+second.State, "").Code)
	<-cancelled
	assert.Equal(t, http.StatusBadRequest, request(http.MethodPost, "/api/v1/carddav/microsoft/authorize", `{"email":"invalid"}`).Code)
	cfg.Microsoft.ClientID = ""
	assert.Equal(t, http.StatusBadRequest, request(http.MethodPost, "/api/v1/carddav/microsoft/authorize", `{"email":"person@example.com"}`).Code)
}

func TestMicrosoftCardDAVAuthorizationResult(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "authorized", want: "authorized"},
		{name: "mismatch", err: &microsoft.TokenMismatchError{Expected: "person@example.com", Actual: "other@example.com"}, want: "failed"},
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
				return controller.microsoftAuthorization.status.Status == tc.want
			}, time.Second, time.Millisecond)
			req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://archive.example/api/v1/carddav/microsoft/authorize/"+response.State, nil)
			rec = httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			assert.Contains(t, rec.Body.String(), `"status":"`+tc.want+`"`)
			assert.NotContains(t, rec.Body.String(), "authorize-microsoft")
		})
	}
}
