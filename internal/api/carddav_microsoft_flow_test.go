package api

import (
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/testutil"
)

type microsoftTestTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (tr microsoftTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "login.microsoftonline.com" && req.URL.Host != "graph.microsoft.com" {
		return tr.base.RoundTrip(req)
	}
	clone := req.Clone(req.Context())
	clone.URL.Scheme, clone.URL.Host = tr.target.Scheme, tr.target.Host
	return tr.base.RoundTrip(clone)
}

func TestMicrosoftCardDAVDeviceSignInAndSave(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	issuer := "https://login.microsoftonline.com/test-tenant/v2.0"
	claims := jwt.MapClaims{"iss": issuer, "aud": "synthetic-client", "sub": "synthetic", "tid": "test-tenant", "email": "person@example.com", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix()}
	idToken := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	idToken.Header["kid"] = "test-key"
	signed, err := idToken.SignedString(key)
	require.NoError(t, err)
	claims["email"] = "second@example.com"
	secondToken := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	secondToken.Header["kid"] = "test-key"
	secondSigned, err := secondToken.SignedString(key)
	require.NoError(t, err)
	var mode atomic.Int32
	var devices atomic.Int32
	polling := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/common/oauth2/v2.0/devicecode":
			device := "device"
			if mode.Load() == 3 && devices.Add(1) == 2 {
				device = "second-device"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"device_code": device, "user_code": "ABCD", "verification_uri": "https://microsoft.com/devicelogin", "expires_in": 900, "interval": 1})
		case "/common/oauth2/v2.0/token":
			assert.NoError(t, r.ParseForm())
			if mode.Load() == 1 || mode.Load() == 2 {
				w.WriteHeader(http.StatusBadRequest)
				if mode.Load() == 1 {
					_, _ = w.Write([]byte(`{"error":"access_denied"}`))
				} else {
					select {
					case polling <- struct{}{}:
					default:
					}
					select {
					case <-r.Context().Done():
						canceled <- struct{}{}
					case <-time.After(15 * time.Second):
					}
				}
				return
			}
			token := signed
			if r.FormValue("device_code") == "second-device" {
				token = secondSigned
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "synthetic-access", "refresh_token": "synthetic-refresh", "token_type": "Bearer", "expires_in": 3600, "id_token": token})
		case "/test-tenant/v2.0/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuer, "jwks_uri": issuer + "/keys"})
		case "/test-tenant/v2.0/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"kty": "RSA", "kid": "test-key", "use": "sig", "alg": "RS256", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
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
	original := http.DefaultTransport
	http.DefaultTransport = microsoftTestTransport{target: target, base: original}
	t.Cleanup(func() { http.DefaultTransport = original })

	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = t.TempDir(), t.TempDir()
	cfg.Microsoft.ClientID = "synthetic-client"
	controller := &CardDAVController{cfg: cfg, store: testutil.NewTestStore(t)}
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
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
	assert.Equal(t, http.StatusOK, request(http.MethodDelete, path+"/"+response.State, "").Code)

	mode.Store(1)
	rec = request(http.MethodPost, path, `{"email":"failure@example.com"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	require.Eventually(t, func() bool {
		status := request(http.MethodGet, path+"/"+response.State, "")
		return status.Code == http.StatusOK && strings.Contains(status.Body.String(), `"status":"failed"`)
	}, 15*time.Second, 100*time.Millisecond)
	assert.NoFileExists(t, filepath.Join(cfg.TokensDir(), "mscontacts_failure@example.com.json"))
	assert.Equal(t, http.StatusOK, request(http.MethodDelete, path+"/"+response.State, "").Code)

	mode.Store(2)
	rec = request(http.MethodPost, path, `{"email":"cancel@example.com"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	select {
	case <-polling:
	case <-time.After(15 * time.Second):
		require.FailNow(t, "Microsoft token endpoint was not called")
	}
	require.Equal(t, http.StatusOK, request(http.MethodDelete, path+"/"+response.State, "").Code)
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "active Microsoft token request was not canceled")
	}
	assert.NoFileExists(t, filepath.Join(cfg.TokensDir(), "mscontacts_cancel@example.com.json"))

	mode.Store(3)
	started := time.Now()
	var states []string
	for _, email := range []string{"person@example.com", "second@example.com"} {
		rec = request(http.MethodPost, path, `{"email":"`+email+`"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		states = append(states, response.State)
	}
	for _, state := range states {
		require.Eventually(t, func() bool {
			status := request(http.MethodGet, path+"/"+state, "")
			return status.Code == http.StatusOK && strings.Contains(status.Body.String(), `"status":"authorized"`)
		}, 15*time.Second, 250*time.Millisecond)
		assert.Equal(t, http.StatusOK, request(http.MethodDelete, path+"/"+state, "").Code)
	}
	t.Logf("two account sign-ins completed in %s", time.Since(started))
	assert.FileExists(t, filepath.Join(cfg.TokensDir(), "mscontacts_second@example.com.json"))
}
