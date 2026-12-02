package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/microsoft"
	"go.kenn.io/msgvault/internal/oauth"
)

func TestCardDAVReadersUseSavedMailClients(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(t.TempDir(), "custom.toml")
	require.NoError(t, os.WriteFile(path, nil, 0600))
	cfg, err := config.Load(path, home)
	require.NoError(t, err)
	controller := &CardDAVController{cfg: cfg}
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
	secretPath := filepath.Join(home, "client.json")
	require.NoError(t, os.WriteFile(secretPath, []byte(`{"web":{"client_id":"new-google","client_secret":"secret","auth_uri":"https://example.com/auth","token_uri":"https://example.com/token","redirect_uris":["https://archive.example/"]}}`), 0600))
	require.NoError(t, os.WriteFile(path, []byte("[oauth]\nclient_secrets = '"+secretPath+"'\n[microsoft]\nclient_id = '00000000-0000-0000-0000-000000000002'\n"), 0600))
	t.Run("Google authorization", func(t *testing.T) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://archive.example/api/v1/carddav/google/authorize", strings.NewReader(`{"email":"reader@example.com","redirect_uri":"https://archive.example/"}`))
		req.Header.Set("Origin", "https://archive.example")
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, req)
		assert.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
		assert.Contains(t, resp.Body.String(), "new-google")
	})
	t.Run("Google contacts", func(t *testing.T) {
		token, err := json.Marshal(map[string]any{"access_token": "synthetic", "client_id": "new-google", "scopes": []string{oauth.ScopeCardDAV}})
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(cfg.TokensDir(), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(cfg.TokensDir(), "reader@example.com.json"), token, 0600))
		_, err = controller.googleOAuthManager(t.Context(), carddav.Credential{Username: "reader@example.com"})
		assert.NoError(t, err)
	})

	t.Run("Microsoft contacts", func(t *testing.T) {
		manager := microsoft.NewGraphContactsManager("00000000-0000-0000-0000-000000000002", "common", "http://localhost:8089/callback/microsoft", cfg.TokensDir(), testLogger())
		token, err := json.Marshal(map[string]any{"access_token": "synthetic", "scopes": microsoft.GraphContactsScopes()})
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(cfg.TokensDir(), 0700))
		require.NoError(t, os.WriteFile(manager.TokenPath("reader@example.com"), token, 0600))
		_, err = controller.microsoftContactsManager("reader@example.com")
		assert.NoError(t, err)
	})
}
