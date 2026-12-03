package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/microsoft"
	"go.kenn.io/msgvault/internal/oauth"
)

func TestContactsUseMailClientsSavedAfterStartup(t *testing.T) {
	for _, provider := range []string{"gmail", "microsoft"} {
		t.Run(provider, func(t *testing.T) {
			cfg := config.NewDefaultConfig()
			cfg.HomeDir, cfg.Data.DataDir = t.TempDir(), t.TempDir()
			require.NoError(t, cfg.Save())
			controller := &CardDAVController{cfg: cfg}
			srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
			snapshot, err := config.ReadConfigFile(cfg.ConfigFilePath())
			require.NoError(t, err)
			req := mailSignInRequest{Provider: provider}
			if provider == "gmail" {
				req.ClientJSON = `{"web":{"client_id":"synthetic-client","client_secret":"synthetic-secret","auth_uri":"https://accounts.example/authorize","token_uri":"https://accounts.example/token","redirect_uris":["https://archive.example/"]}}`
			} else {
				req.ClientID = "00000000-0000-0000-0000-000000000001"
			}
			require.NoError(t, srv.saveMailClient(req, cfg, snapshot.ETag))
			if provider == "gmail" {
				snapshot, err = config.ReadConfigFile(cfg.ConfigFilePath())
				require.NoError(t, err)
				pending, err := cfg.ReloadConfigFile(snapshot)
				require.NoError(t, err)
				pending.OAuth.Tokens = config.OAuthTokenCommands{
					ReadCommand: []string{"/nonexistent-command"}, WriteCommand: []string{"/nonexistent-command"},
					DeleteCommand: []string{"/nonexistent-command"}, ListCommand: []string{"/nonexistent-command"},
				}
				require.NoError(t, pending.Save())
				request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://archive.example/api/v1/carddav/google/authorize", strings.NewReader(`{"email":"person@example.com","redirect_uri":"https://archive.example/"}`))
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Origin", "https://archive.example")
				response := httptest.NewRecorder()
				srv.Router().ServeHTTP(response, request)
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				assert.Contains(t, response.Body.String(), "synthetic-client")
				token := fmt.Sprintf(`{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","client_id":"synthetic-client","scopes":[%q]}`, oauth.ScopeCardDAV)
				require.NoError(t, oauth.NewTokenStore(cfg.TokensDir(), config.OAuthTokenCommands{}).Write(t.Context(), "person@example.com", []byte(token)))
				_, err = controller.googleOAuthManager(t.Context(), carddav.Credential{Username: "person@example.com"})
				require.NoError(t, err)
			} else {
				manager := microsoft.NewGraphContactsManager(req.ClientID, "common", "", cfg.TokensDir(), testLogger())
				token, err := json.Marshal(map[string]any{"access_token": "synthetic-access", "scopes": microsoft.GraphContactsScopes()})
				require.NoError(t, err)
				require.NoError(t, os.MkdirAll(cfg.TokensDir(), 0700))
				require.NoError(t, os.WriteFile(manager.TokenPath("person@example.com"), token, 0600))
				_, err = controller.microsoftContactsManager("person@example.com")
				require.NoError(t, err)
			}
		})
	}
}
