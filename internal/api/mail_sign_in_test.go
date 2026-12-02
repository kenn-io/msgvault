package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
	"golang.org/x/oauth2"
)

type microsoftMailSignInStore struct {
	*mockStore

	sources []*store.Source
}

func (s *microsoftMailSignInStore) ListSources(string) ([]*store.Source, error) {
	return s.sources, nil
}

func TestMicrosoftMailSignInUsesSavedApp(t *testing.T) {
	for _, tc := range []struct{ name, client string }{
		{"saved app", ""},
		{"entered matching client", `,"client_id":"00000000-0000-0000-0000-000000000002"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := "[microsoft.apps.work]\nclient_id = '00000000-0000-0000-0000-000000000002'\ntenant_id = 'work-tenant'\n"
			srv, _ := newSettingsTestServer(t, settings)
			srv.store = &microsoftMailSignInStore{mockStore: &mockStore{}, sources: []*store.Source{{
				SourceType: "imap", Identifier: "imaps://reader%40example.com@outlook.office365.com:993", OAuthApp: sql.NullString{String: "work", Valid: true},
				SyncConfig: sql.NullString{String: `{"host":"outlook.office365.com","port":993,"tls":true,"username":"reader@example.com","auth_method":"xoauth2"}`, Valid: true},
			}}}
			_, cfg, err := srv.readPersistedSettings()
			require.NoError(t, err)
			_, dir, err := srv.microsoftMailSignInApp(cfg, &mailSignInRequest{Email: "reader@example.com"})
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(cfg.TokensDir(), "microsoft-apps", "90d5b0a26955772ebda61cd86cef90ec4f0a4efd29b8a7099df640bc94a8cc0a"), dir)
			server := httptest.NewServer(srv.Router())
			t.Cleanup(server.Close)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v1/mail-sign-in", strings.NewReader(`{"provider":"microsoft","email":"reader@example.com"`+tc.client+`}`))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { assert.NoError(t, resp.Body.Close()) }()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var event mailSignInEvent
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&event))
			require.Equal(t, "url", event.Type, event.Error)
			authURL, err := url.Parse(event.URL)
			require.NoError(t, err)
			assert.Equal(t, "00000000-0000-0000-0000-000000000002", authURL.Query().Get("client_id"))
			assert.Contains(t, authURL.Path, "/work-tenant/")
		})
	}
}

func TestMailSignInPreservesReferencedClient(t *testing.T) {
	for _, tc := range []struct {
		name       string
		referenced bool
	}{{"referenced file kept", true}, {"unreferenced file removed", false}} {
		t.Run(tc.name, func(t *testing.T) {
			srv, path := newSettingsTestServer(t, "")
			srv.cfg.Data.DataDir = t.TempDir()
			snapshot, err := config.ReadConfigFile(path)
			require.NoError(t, err)
			clientPath := filepath.Join(srv.cfg.TokensDir(), "google_client_secret.json")
			edits := []config.Edit{{Key: "web.theme", Value: "dark"}}
			if tc.referenced {
				edits = []config.Edit{{Key: "oauth.client_secrets", Value: clientPath}}
			}
			_, err = config.EditConfigFilePrivate(path, snapshot.ETag, edits)
			require.NoError(t, err)
			secret := `{"installed":{"client_id":"client","client_secret":"secret","redirect_uris":["http://localhost"]}}`
			err = srv.saveMailClient(mailSignInRequest{Provider: "gmail", ClientJSON: secret}, srv.cfg, snapshot.ETag)
			require.ErrorIs(t, err, config.ErrConfigConflict)
			contents, err := os.ReadFile(clientPath)
			if tc.referenced {
				require.NoError(t, err)
				assert.Equal(t, secret, string(contents))
			} else {
				assert.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

type mailProfileTransport struct {
	providerURL *url.URL
}

func (t mailProfileTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "gmail.googleapis.com" {
		clone := req.Clone(req.Context())
		target := *req.URL
		target.Scheme, target.Host, target.Path = t.providerURL.Scheme, t.providerURL.Host, "/profile"
		clone.URL = &target
		clone.Host = target.Host
		return http.DefaultTransport.RoundTrip(clone)
	}
	return http.DefaultTransport.RoundTrip(req)
}

func TestMailSignInProviderCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, actualEmail                             string
		mismatch, changed, calendar, cancel, readonly bool
	}{
		{name: "new client", actualEmail: "reader@example.com"},
		{name: "cancel releases listener", actualEmail: "reader@example.com", cancel: true},
		{name: "existing calendar grant", actualEmail: "reader@example.com", calendar: true},
		{name: "existing readonly grant", actualEmail: "reader@example.com", readonly: true},
		{name: "wrong account", actualEmail: "other@example.com", mismatch: true},
		{name: "config edited mid sign-in", actualEmail: "reader@example.com", changed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scopes := strings.Join(oauth.Scopes, " ")
			if tc.calendar {
				scopes += " " + oauth.ScopeCalendarReadonly
			}
			if tc.readonly {
				scopes = oauth.ScopeGmailReadonly
			}
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/token":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "test-access", "refresh_token": "test-refresh", "token_type": "Bearer", "expires_in": 3600, "scope": scopes})
				case "/profile":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]string{"emailAddress": tc.actualEmail})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(provider.Close)
			providerURL, err := url.Parse(provider.URL)
			require.NoError(t, err)
			settings := ""
			srv, path := newSettingsTestServer(t, settings)
			srv.store = newImportJobTestStore()
			_, cfg, err := srv.readPersistedSettings()
			require.NoError(t, err)
			if tc.changed {
				old := []byte(`{"access_token":"old","refresh_token":"old-refresh","token_type":"Bearer","client_id":"old-client"}`)
				require.NoError(t, oauth.NewTokenStore(cfg.TokensDir(), config.OAuthTokenCommands{}).Write(t.Context(), "reader@example.com", old))
			}
			if tc.readonly {
				old := []byte(`{"access_token":"old","refresh_token":"old-refresh","token_type":"Bearer","client_id":"client","scopes":["https://www.googleapis.com/auth/gmail.readonly"]}`)
				require.NoError(t, oauth.NewTokenStore(cfg.TokensDir(), config.OAuthTokenCommands{}).Write(t.Context(), "reader@example.com", old))
			}
			if tc.calendar {
				old := []byte(`{"access_token":"old","refresh_token":"old-refresh","token_type":"Bearer","client_id":"client","scopes":["https://www.googleapis.com/auth/calendar.readonly"]}`)
				require.NoError(t, oauth.NewTokenStore(cfg.TokensDir(), config.OAuthTokenCommands{}).Write(t.Context(), "reader@example.com", old))
			}
			clientJSON, err := json.Marshal(map[string]any{"installed": map[string]any{"client_id": "client", "client_secret": "secret", "auth_uri": provider.URL + "/auth", "token_uri": provider.URL + "/token", "redirect_uris": []string{"http://localhost"}}})
			require.NoError(t, err)
			request := mailSignInRequest{Provider: "gmail", Email: "reader@example.com", ClientJSON: string(clientJSON)}
			body, err := json.Marshal(request)
			require.NoError(t, err)
			providerClient := &http.Client{Transport: mailProfileTransport{providerURL: providerURL}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := context.WithValue(r.Context(), oauth2.HTTPClient, providerClient)
				srv.Router().ServeHTTP(w, r.WithContext(ctx))
			}))
			t.Cleanup(server.Close)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v1/mail-sign-in", bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { assert.NoError(t, resp.Body.Close()) }()
			decoder := json.NewDecoder(resp.Body)
			var event mailSignInEvent
			require.NoError(t, decoder.Decode(&event))
			require.Equal(t, "url", event.Type, event.Error)
			if tc.cancel {
				cancel()
				require.Eventually(t, func() bool {
					listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "localhost:8089")
					if err != nil {
						return false
					}
					_ = listener.Close()
					return true
				}, 10*time.Second, 10*time.Millisecond)
				return
			}
			authURL, err := url.Parse(event.URL)
			require.NoError(t, err)
			if tc.calendar {
				assert.Contains(t, strings.Fields(authURL.Query().Get("scope")), oauth.ScopeCalendarReadonly)
			}
			if tc.changed {
				require.NoError(t, os.WriteFile(path, []byte("[web]\ntheme = 'dark'\n"), 0600))
			}
			callback, err := url.Parse(authURL.Query().Get("redirect_uri"))
			require.NoError(t, err)
			query := callback.Query()
			query.Set("state", authURL.Query().Get("state"))
			query.Set("code", "test-code")
			callback.RawQuery = query.Encode()
			callbackReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, callback.String(), nil)
			require.NoError(t, err)
			callbackResp, err := http.DefaultClient.Do(callbackReq)
			require.NoError(t, err)
			_ = callbackResp.Body.Close()
			require.Equal(t, http.StatusOK, callbackResp.StatusCode)
			event = mailSignInEvent{}
			require.NoError(t, decoder.Decode(&event))
			if tc.readonly {
				assert.True(t, event.Readonly)
			}
			if tc.changed {
				assert.Equal(t, "error", event.Type)
				assert.NotEmpty(t, event.Error)
				got, err := oauth.NewTokenStore(cfg.TokensDir(), config.OAuthTokenCommands{}).Read(t.Context(), "reader@example.com")
				require.NoError(t, err)
				var token map[string]any
				require.NoError(t, json.Unmarshal(got, &token))
				assert.Equal(t, "old-client", token["client_id"])
				assert.Equal(t, "old-refresh", token["refresh_token"])
				return
			}
			if tc.mismatch {
				assert.Equal(t, "error", event.Type)
				saved, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Empty(t, saved)
				return
			}
			assert.Equal(t, cliStreamEventTypeComplete, event.Type, event.Error)
			saved, err := config.Load(path, "")
			require.NoError(t, err)
			clientPath := filepath.Join(cfg.TokensDir(), "google_client_secret.json")
			assert.Equal(t, clientPath, saved.OAuth.ClientSecrets)
			clientData, err := os.ReadFile(clientPath)
			require.NoError(t, err)
			assert.JSONEq(t, string(clientJSON), string(clientData))
			info, err := os.Stat(clientPath)
			require.NoError(t, err)
			if runtime.GOOS != "windows" {
				assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
			}
			_, err = os.ReadFile(oauth.TokenFilePath(cfg.TokensDir(), "reader@example.com"))
			require.NoError(t, err)
		})
	}
}

func TestMailSignInPreConsentLookup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		merged int64
	}{{"unmerged", 0}, {"merged source", 9}} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newSettingsTestServer(t, "")
			st := newImportJobTestStore()
			st.sourcesByLookup["reader@example.com"] = []*store.Source{{SourceType: "gmail", Identifier: "Reader@example.com", MergedIntoSourceID: tc.merged}}
			srv.store = st
			response := performSettingsRequest(t, srv, http.MethodPost, "/api/v1/mail-sign-in", []byte(`{"provider":"gmail","email":"reader@example.com"}`), "", "")
			assert.Equal(t, http.StatusConflict, response.Code)
			assert.Contains(t, response.Body.String(), "already_added")
		})
	}
}

func TestMailSignInStatusServiceAccount(t *testing.T) {
	srv, _ := newSettingsTestServer(t, "[oauth]\nservice_account_key = 'service.json'\n")
	status := performSettingsRequest(t, srv, http.MethodGet, "/api/v1/mail-sign-in", nil, "", "")
	require.Equal(t, http.StatusOK, status.Code)
	var result mailSignInStatus
	require.NoError(t, json.Unmarshal(status.Body.Bytes(), &result))
	assert.True(t, result.GoogleClient)
	assert.True(t, result.GoogleServiceAccount)
}

func TestMailSignInRefusedBeforeConsent(t *testing.T) {
	t.Run("wrong provider", func(t *testing.T) {
		srv, _ := newSettingsTestServer(t, "")
		for _, body := range []string{
			`{"provider":"microsoft","email":"reader@example.com","client_id":"00000000-0000-0000-0000-000000000001","client_json":"{}"}`,
			`{"provider":"gmail","email":"reader@example.com","client_json":"{}","client_id":"unexpected"}`,
		} {
			resp := performSettingsRequest(t, srv, http.MethodPost, "/api/v1/mail-sign-in", []byte(body), "", "")
			assert.Equal(t, http.StatusBadRequest, resp.Code, resp.Body.String())
		}
	})
	t.Run("configured client", func(t *testing.T) {
		srv, _ := newSettingsTestServer(t, "[oauth]\nclient_secrets = 'existing.json'\n")
		srv.store = newImportJobTestStore()
		resp := performSettingsRequest(t, srv, http.MethodPost, "/api/v1/mail-sign-in", []byte(`{"provider":"gmail","email":"reader@example.com","client_json":"{}"}`), "", "")
		assert.Equal(t, http.StatusConflict, resp.Code)
		assert.Contains(t, resp.Body.String(), "client_configured")
	})
	t.Run("existing client file", func(t *testing.T) {
		srv, _ := newSettingsTestServer(t, "")
		srv.store = newImportJobTestStore()
		_, cfg, err := srv.readPersistedSettings()
		require.NoError(t, err)
		path := filepath.Join(cfg.TokensDir(), "google_client_secret.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, []byte("existing"), 0600))
		body := []byte(`{"provider":"gmail","email":"reader@example.com","client_json":"{\"installed\":{\"client_id\":\"client\",\"client_secret\":\"secret\",\"auth_uri\":\"https://example.com/auth\",\"token_uri\":\"https://example.com/token\",\"redirect_uris\":[\"http://localhost\"]}}"}`)
		server := httptest.NewServer(srv.Router())
		defer server.Close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v1/mail-sign-in", bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { assert.NoError(t, resp.Body.Close()) }()
		require.Equal(t, http.StatusConflict, resp.StatusCode)
		var event map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&event))
		assert.Contains(t, event["message"], "google_client_secret.json")
		cancel()
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, "existing", string(data))
	})
}

func TestMailSignInRejectsSavedGmailAlias(t *testing.T) {
	srv, _ := newSettingsTestServer(t, "")
	srv.store = newImportJobTestStore()
	_, cfg, err := srv.readPersistedSettings()
	require.NoError(t, err)
	tokens := oauth.NewTokenStore(cfg.TokensDir(), config.OAuthTokenCommands{})
	old := []byte(`{"access_token":"old","refresh_token":"old-refresh","client_id":"client","scopes":["https://www.googleapis.com/auth/gmail.readonly"]}`)
	require.NoError(t, tokens.Write(t.Context(), "r.eader@gmail.com", old))
	body := []byte(`{"provider":"gmail","email":"reader@gmail.com","client_json":"{\"installed\":{\"client_id\":\"client\",\"client_secret\":\"secret\",\"redirect_uris\":[\"http://localhost\"]}}"}`)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/mail-sign-in", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	require.Equal(t, http.StatusConflict, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), "r.eader@gmail.com")
	_, err = tokens.Read(t.Context(), "reader@gmail.com")
	require.ErrorIs(t, err, os.ErrNotExist)
	got, err := tokens.Read(t.Context(), "r.eader@gmail.com")
	require.NoError(t, err)
	assert.Equal(t, old, got)
	_, err = os.Stat(filepath.Join(cfg.TokensDir(), "google_client_secret.json"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestMailSignInClientCredentialErrors(t *testing.T) {
	for _, tc := range []struct {
		name, settings, body, message string
	}{
		{"uploaded JSON", "", `{"provider":"gmail","email":"reader@example.com","client_json":"{}"}`, "Download the JSON"},
		{"missing file", "[oauth]\nclient_secrets = '/missing/client.json'\n", `{"provider":"gmail","email":"reader@example.com"}`, "saved Google client file is missing"},
		{"command failure", "[oauth]\nclient_secrets_command = ['/missing/credential-command']\n", `{"provider":"gmail","email":"reader@example.com"}`, "credential command on the server computer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newSettingsTestServer(t, tc.settings)
			srv.store = newImportJobTestStore()
			resp := performSettingsRequest(t, srv, http.MethodPost, "/api/v1/mail-sign-in", []byte(tc.body), "", "")
			assert.Equal(t, http.StatusBadRequest, resp.Code, resp.Body.String())
			assert.Contains(t, resp.Body.String(), tc.message)
			assert.NotContains(t, resp.Body.String(), "/missing/")
		})
	}
}
