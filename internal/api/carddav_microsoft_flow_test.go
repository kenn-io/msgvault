package api

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"golang.org/x/oauth2"
)

func TestMicrosoftCardDAVDeviceSignInAndSave(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	issuer := "https://login.microsoftonline.com/test-tenant/v2.0"
	claims := jwt.MapClaims{"iss": issuer, "aud": "00000000-0000-0000-0000-000000000001", "sub": "synthetic", "tid": "test-tenant", "email": "person@example.com", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix()}
	idToken := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	idToken.Header["kid"] = "test-key"
	signed, err := idToken.SignedString(key)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/common/oauth2/v2.0/devicecode":
			assert.NoError(t, r.ParseForm())
			assert.Equal(t, "00000000-0000-0000-0000-000000000001", r.Form.Get("client_id"))
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"device_code": "device", "user_code": "ABCD", "verification_uri": "https://login.example.com/device", "expires_in": 900, "interval": 1}))
		case "/common/oauth2/v2.0/token":
			assert.NoError(t, r.ParseForm())
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"access_token": "synthetic-access", "refresh_token": "synthetic-refresh", "token_type": "Bearer", "expires_in": 3600, "id_token": signed}))
		case "/test-tenant/v2.0/.well-known/openid-configuration":
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"issuer": issuer, "jwks_uri": issuer + "/keys"}))
		case "/test-tenant/v2.0/keys":
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"kty": "RSA", "kid": "test-key", "use": "sig", "alg": "RS256", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}}))
		case "/v1.0/me/contactFolders/contacts":
			assert.Equal(t, "Bearer synthetic-access", r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{"id":"root","displayName":"Contacts"}`))
		case "/v1.0/me/contactFolders/root/childFolders":
			assert.Equal(t, "Bearer synthetic-access", r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{"value":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	require.NoError(t, err)

	st := testutil.NewTestStore(t)
	// Sign-in waits at least a second before it polls, so the client side runs on
	// a fake clock. An idle connection would keep that clock from moving.
	server.Config.SetKeepAlivesEnabled(false)
	synctest.Test(t, func(t *testing.T) { testMicrosoftCardDAVSignInAndSave(t, st, target) })
}

func testMicrosoftCardDAVSignInAndSave(t *testing.T, st *store.Store, target *url.URL) {
	t.Helper()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = t.TempDir(), t.TempDir()
	require.NoError(t, cfg.Save())
	controller := &CardDAVController{cfg: cfg, store: st, microsoftGraphBaseURL: target.String() + "/v1.0"}
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
	t.Cleanup(func() {
		// Cleanup runs after the test context is canceled.
		assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context())))
	})
	snapshot, err := config.ReadConfigFile(cfg.ConfigFilePath())
	require.NoError(t, err)
	require.NoError(t, srv.saveMailClient(mailSignInRequest{Provider: "microsoft", ClientID: "00000000-0000-0000-0000-000000000001"}, cfg, snapshot.ETag))
	srv.importContext = context.WithValue(srv.importContext, oauth2.HTTPClient, &http.Client{Transport: peopleInferenceRewriteTransport{target: target}})
	request := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), method, "https://archive.example"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		srv.Router().ServeHTTP(rec, req)
		return rec
	}
	path := "/api/v1/carddav/microsoft/authorize"
	rec := request(http.MethodPost, path, `{"email":"person@example.com"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var response CardDAVMicrosoftAuthorizeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	assert.Equal(t, "ABCD", response.UserCode)
	require.Eventually(t, func() bool {
		status := request(http.MethodGet, path+"/"+response.State, "")
		return status.Code == http.StatusOK && strings.Contains(status.Body.String(), `"status":"authorized"`)
	}, 15*time.Second, 100*time.Millisecond)
	assert.FileExists(t, filepath.Join(cfg.TokensDir(), "mscontacts_person@example.com.json"))
	account := `{"provider":"microsoft","username":"person@example.com","enabled":true,"schedule":"0 2 * * *"}`
	for _, action := range []struct{ method, path string }{{http.MethodPost, "/api/v1/carddav/account/test"}, {http.MethodPut, "/api/v1/carddav/account"}} {
		result := request(action.method, action.path, account)
		require.Equal(t, http.StatusOK, result.Code, result.Body.String())
		assert.Contains(t, result.Body.String(), `"books":1`)
	}
}
