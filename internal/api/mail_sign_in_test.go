package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
	"golang.org/x/oauth2"
)

func TestMailSignInSavesClientAndRejectsChangedSettings(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "save", true: "changed"}[changed], func(t *testing.T) {
			srv, path := newSettingsTestServer(t, "")
			srv.cfg.Data.DataDir = t.TempDir()
			snapshot, err := config.ReadConfigFile(path)
			require.NoError(t, err)
			if changed {
				require.NoError(t, os.WriteFile(path, []byte("[microsoft]\nclient_id = 'new'\n"), 0600))
			}
			secret := `{"installed":{"client_id":"client","client_secret":"secret","redirect_uris":["http://localhost"]}}`
			_, err = srv.saveMailClient(mailSignInRequest{Provider: "gmail", ClientJSON: secret}, srv.cfg, snapshot.ETag)
			clientPath := filepath.Join(srv.cfg.TokensDir(), "google_client_secret.json")
			if changed {
				require.ErrorIs(t, err, config.ErrConfigConflict)
				_, err = os.Stat(clientPath)
				require.ErrorIs(t, err, os.ErrNotExist)
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Contains(t, string(data), "client_id = 'new'")
				return
			}
			require.NoError(t, err)
			data, err := os.ReadFile(clientPath)
			require.NoError(t, err)
			assert.Equal(t, secret, string(data))
			info, err := os.Stat(clientPath)
			require.NoError(t, err)
			if runtime.GOOS != "windows" {
				assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
			}
			saved, err := config.Load(path, "")
			require.NoError(t, err)
			assert.Equal(t, clientPath, saved.OAuth.ClientSecrets)
		})
	}
}

func TestMailSignInRestoresSettingsWhenTokenWriteFails(t *testing.T) {
	for _, provider := range []string{"gmail", "microsoft"} {
		t.Run(provider, func(t *testing.T) {
			srv, path := newSettingsTestServer(t, "[web]\ntheme = 'dark'\n")
			snapshot, cfg, err := srv.readPersistedSettings()
			require.NoError(t, err)
			req := mailSignInRequest{Provider: provider}
			if provider == "gmail" {
				req.ClientJSON = `{"installed":{"client_id":"client"}}`
			} else {
				req.ClientID = "00000000-0000-0000-0000-000000000001"
			}
			writeErr := errors.New("token write failed")
			err = srv.commitMailClient(t.Context(), req, cfg, snapshot, func() error { return writeErr })
			require.ErrorIs(t, err, writeErr)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, string(snapshot.Content), string(data))
			if provider == "gmail" {
				_, err = os.Stat(filepath.Join(cfg.TokensDir(), "google_client_secret.json"))
				assert.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

func TestMailSignInRejectsOtherProviderClient(t *testing.T) {
	srv, _ := newSettingsTestServer(t, "")
	for _, body := range []string{
		`{"provider":"microsoft","email":"reader@example.com","client_id":"00000000-0000-0000-0000-000000000001","client_json":"{}"}`,
		`{"provider":"gmail","email":"reader@example.com","client_json":"{}","client_id":"unexpected"}`,
	} {
		resp := performSettingsRequest(t, srv, http.MethodPost, "/api/v1/mail-sign-in", []byte(body), "", "")
		assert.Equal(t, http.StatusBadRequest, resp.Code, resp.Body.String())
	}
}

func TestMailSignInMicrosoftFailureKeepsGoogleClient(t *testing.T) {
	srv, _ := newSettingsTestServer(t, "")
	snapshot, cfg, err := srv.readPersistedSettings()
	require.NoError(t, err)
	path := filepath.Join(cfg.TokensDir(), "google_client_secret.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	require.NoError(t, os.WriteFile(path, []byte("existing"), 0600))
	writeErr := errors.New("token write failed")
	err = srv.commitMailClient(t.Context(), mailSignInRequest{Provider: "microsoft", ClientID: "00000000-0000-0000-0000-000000000001", ClientJSON: "unexpected"}, cfg, snapshot, func() error { return writeErr })
	require.ErrorIs(t, err, writeErr)
	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "existing", string(contents))
}

func TestMailSignInFailedEditKeepsReferencedClient(t *testing.T) {
	srv, path := newSettingsTestServer(t, "")
	_, cfg, err := srv.readPersistedSettings()
	require.NoError(t, err)
	clientPath := filepath.Join(cfg.TokensDir(), "google_client_secret.json")
	snapshot, err := config.ReadConfigFile(path)
	require.NoError(t, err)
	_, err = config.EditConfigFilePrivate(path, snapshot.ETag, []config.Edit{{Key: "oauth.client_secrets", Value: clientPath}})
	require.NoError(t, err)
	_, err = srv.saveMailClient(mailSignInRequest{Provider: "gmail", ClientJSON: "client"}, cfg, snapshot.ETag)
	require.ErrorIs(t, err, config.ErrConfigConflict)
	contents, err := os.ReadFile(clientPath)
	require.NoError(t, err)
	assert.Equal(t, "client", string(contents))
}

func TestMailSignInSelectsLiveExactGmailAccount(t *testing.T) {
	srv, _ := newSettingsTestServer(t, "")
	st := newImportJobTestStore()
	st.sourcesByLookup["reader@example.com"] = []*store.Source{
		{SourceType: "gmail", Identifier: "reader@example.com", MergedIntoSourceID: 9, OAuthApp: sql.NullString{String: "old", Valid: true}},
		{SourceType: "gmail", Identifier: "Reader@example.com", OAuthApp: sql.NullString{String: "alternate", Valid: true}},
		{SourceType: "gmail", Identifier: "READER@example.com", OAuthApp: sql.NullString{String: "another", Valid: true}},
		{SourceType: "gmail", Identifier: "reader@example.com", OAuthApp: sql.NullString{String: "live", Valid: true}},
	}
	srv.store = st
	app, email, err := srv.mailAccountApp("gmail", "reader@example.com")
	require.NoError(t, err)
	assert.Equal(t, "live", app)
	assert.Equal(t, "reader@example.com", email)
}

func TestMailSignInRejectsAmbiguousGmailAccounts(t *testing.T) {
	srv, _ := newSettingsTestServer(t, "")
	st := newImportJobTestStore()
	st.sourcesByLookup["reader@example.com"] = []*store.Source{
		{SourceType: "gmail", Identifier: "Reader@example.com", OAuthApp: sql.NullString{String: "first", Valid: true}},
		{SourceType: "gmail", Identifier: "READER@example.com", OAuthApp: sql.NullString{String: "second", Valid: true}},
	}
	srv.store = st
	response := performSettingsRequest(t, srv, http.MethodPost, "/api/v1/mail-sign-in", []byte(`{"provider":"gmail","email":"reader@example.com"}`), "", "")
	assert.Equal(t, http.StatusInternalServerError, response.Code)
	assert.Contains(t, response.Body.String(), "multiple")
}

func TestMailSignInRejectsRetiredOnlyGmailAccount(t *testing.T) {
	srv, _ := newSettingsTestServer(t, "[oauth]\nclient_secrets = 'existing.json'\n")
	st := newImportJobTestStore()
	st.sourcesByLookup["reader@example.com"] = []*store.Source{{SourceType: "gmail", Identifier: "reader@example.com", MergedIntoSourceID: 9}}
	srv.store = st
	_, _, err := srv.mailAccountApp("gmail", "reader@example.com")
	require.ErrorIs(t, err, store.ErrSourceRetired)
	response := performSettingsRequest(t, srv, http.MethodPost, "/api/v1/mail-sign-in", []byte(`{"provider":"gmail","email":"reader@example.com"}`), "", "")
	assert.Equal(t, http.StatusInternalServerError, response.Code)
	assert.Contains(t, response.Body.String(), "retired")
}
func TestMailSignInRejectsConfiguredClient(t *testing.T) {
	srv, _ := newSettingsTestServer(t, "[oauth]\nclient_secrets = 'existing.json'\n")
	resp := performSettingsRequest(t, srv, http.MethodPost, "/api/v1/mail-sign-in", []byte(`{"provider":"gmail","email":"reader@example.com","client_json":"{}"}`), "", "")
	assert.Equal(t, http.StatusConflict, resp.Code, resp.Body.String())
}

func TestMailSignInCancelReleasesListener(t *testing.T) {
	assert.Contains(t, mailSignInError(syscall.Errno(10048)), "other msgvault sign-in")
	srv, _ := newSettingsTestServer(t, "")
	srv.store = newImportJobTestStore()
	srv.cfg.Data.DataDir = t.TempDir()
	server := httptest.NewServer(srv.Router())
	t.Cleanup(server.Close)
	body := `{"provider":"gmail","email":"reader@example.com","client_json":"{\"installed\":{\"client_id\":\"client\",\"client_secret\":\"secret\",\"auth_uri\":\"https://example.com/auth\",\"token_uri\":\"https://example.com/token\",\"redirect_uris\":[\"http://localhost\"]}}"}`
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v1/mail-sign-in", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { assert.NoError(t, resp.Body.Close()) }()
	var event mailSignInEvent
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&event))
	require.Equal(t, "url", event.Type, event.Error)
	other := performSettingsRequest(t, srv, http.MethodPost, "/api/v1/mail-sign-in", []byte(body), "", "")
	require.NoError(t, json.Unmarshal(other.Body.Bytes(), &event))
	assert.Equal(t, "error", event.Type)
	assert.Contains(t, event.Error, "other msgvault sign-in")
	cancel()
	require.Eventually(t, func() bool {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "localhost:8089")
		if err != nil {
			return false
		}
		_ = listener.Close()
		return true
	}, 10*time.Second, 10*time.Millisecond)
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
		name, actualEmail                  string
		readonly, mismatch, named, changed bool
	}{
		{name: "new client", actualEmail: "reader@example.com"},
		{name: "named client", actualEmail: "reader@example.com", named: true},
		{name: "wrong account", actualEmail: "other@example.com", mismatch: true},
		{name: "config edited mid sign-in", actualEmail: "reader@example.com", changed: true},
		{name: "read-only grant", actualEmail: "reader@example.com", readonly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scopes := strings.Join(oauth.Scopes, " ")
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
			srv, path := newSettingsTestServer(t, "")
			srv.store = newImportJobTestStore()
			_, cfg, err := srv.readPersistedSettings()
			require.NoError(t, err)
			var old []byte
			if tc.readonly || tc.changed {
				old = []byte(`{"access_token":"old","token_type":"Bearer","scopes":["https://www.googleapis.com/auth/gmail.readonly"],"client_id":"client"}`)
				if tc.changed {
					old = []byte(`{"access_token":"old","refresh_token":"old-refresh","token_type":"Bearer","client_id":"old-client"}`)
				}
				require.NoError(t, oauth.NewTokenStore(cfg.TokensDir(), config.OAuthTokenCommands{}).Write(t.Context(), "reader@example.com", old))
			}
			clientJSON, err := json.Marshal(map[string]any{"installed": map[string]any{"client_id": "client", "client_secret": "secret", "auth_uri": provider.URL + "/auth", "token_uri": provider.URL + "/token", "redirect_uris": []string{"http://localhost"}}})
			require.NoError(t, err)
			request := mailSignInRequest{Provider: "gmail", Email: "reader@example.com", ClientJSON: string(clientJSON)}
			if tc.named {
				clientJSON = bytes.Replace(clientJSON, []byte(`"client_id":"client"`), []byte(`"client_id":"work-client"`), 1)
				secretPath := filepath.Join(t.TempDir(), "work.json")
				require.NoError(t, os.WriteFile(secretPath, clientJSON, 0600))
				require.NoError(t, os.WriteFile(path, []byte("[oauth.apps.work-client]\nclient_secrets = '"+secretPath+"'\n"), 0600))
				st := newImportJobTestStore()
				st.sourcesByLookup["reader@example.com"] = []*store.Source{{SourceType: "gmail", Identifier: "Reader@example.com", OAuthApp: sql.NullString{String: "work-client", Valid: true}}}
				srv.store = st
				request.ClientJSON = ""
			}
			body, err := json.Marshal(request)
			require.NoError(t, err)
			providerClient := &http.Client{Transport: mailProfileTransport{providerURL: providerURL}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := context.WithValue(r.Context(), oauth2.HTTPClient, providerClient)
				srv.Router().ServeHTTP(w, r.WithContext(ctx))
			}))
			t.Cleanup(server.Close)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/mail-sign-in", bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { assert.NoError(t, resp.Body.Close()) }()
			decoder := json.NewDecoder(resp.Body)
			var event mailSignInEvent
			require.NoError(t, decoder.Decode(&event))
			require.Equal(t, "url", event.Type, event.Error)
			authURL, err := url.Parse(event.URL)
			require.NoError(t, err)
			if tc.named {
				assert.Equal(t, "work-client", authURL.Query().Get("client_id"))
				assert.Equal(t, "Reader@example.com", authURL.Query().Get("login_hint"))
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
			if tc.changed {
				assert.Equal(t, "error", event.Type)
				assert.Equal(t, "Settings changed while you signed in; start again.", event.Error)
				got, err := oauth.NewTokenStore(cfg.TokensDir(), config.OAuthTokenCommands{}).Read(t.Context(), "reader@example.com")
				require.NoError(t, err)
				assert.Equal(t, old, got)
				return
			}
			if tc.mismatch {
				assert.Equal(t, "error", event.Type)
				assert.Contains(t, event.Error, "You signed in as other@example.com")
				_, err := os.Stat(oauth.TokenFilePath(cfg.TokensDir(), "reader@example.com"))
				require.ErrorIs(t, err, os.ErrNotExist)
				saved, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Empty(t, saved)
				return
			}
			assert.Equal(t, cliStreamEventTypeComplete, event.Type, event.Error)
			assert.False(t, srv.settingsPendingRestart.Load())
			assert.Equal(t, tc.readonly, event.Readonly)
			if tc.named {
				assert.Equal(t, "Reader@example.com", event.Email)
			}
			saved, err := config.Load(path, "")
			require.NoError(t, err)
			if tc.named {
				assert.Empty(t, saved.OAuth.ClientSecrets)
			} else {
				assert.NotEmpty(t, saved.OAuth.ClientSecrets)
			}
			tokenEmail := "reader@example.com"
			if tc.named {
				tokenEmail = "Reader@example.com"
			}
			token, err := os.ReadFile(oauth.TokenFilePath(cfg.TokensDir(), tokenEmail))
			require.NoError(t, err)
			if tc.named {
				assert.Contains(t, string(token), "work-client")
			}
		})
	}
}
func TestMailSignInRejectsClientForNamedAccount(t *testing.T) {
	srv, _ := newSettingsTestServer(t, "")
	st := newImportJobTestStore()
	st.sourcesByLookup["reader@example.com"] = []*store.Source{{SourceType: "gmail", Identifier: "Reader@example.com", OAuthApp: sql.NullString{String: "work-client", Valid: true}}}
	srv.store = st
	resp := performSettingsRequest(t, srv, http.MethodPost, "/api/v1/mail-sign-in", []byte(`{"provider":"gmail","email":"reader@example.com","client_json":"{}"}`), "", "")
	assert.Equal(t, http.StatusConflict, resp.Code)
	assert.Contains(t, resp.Body.String(), "client_configured")
}

type mailAccountTestStore struct {
	*importJobTestStore

	sources []*store.Source
}

func (s *mailAccountTestStore) ListSources(string) ([]*store.Source, error) { return s.sources, nil }

func TestMailSignInNamedMicrosoftAccount(t *testing.T) {
	srv, _ := newSettingsTestServer(t, "[microsoft]\nclient_id = '00000000-0000-0000-0000-000000000001'\n[microsoft.apps.work]\nclient_id = '00000000-0000-0000-0000-000000000002'\nredirect_uri = 'http://localhost:18089/callback/microsoft'\n")
	srv.store = &mailAccountTestStore{importJobTestStore: newImportJobTestStore(), sources: []*store.Source{{SourceType: "imap", Identifier: "imaps://Reader%40example.com@outlook.office365.com:993", SyncConfig: sql.NullString{String: `{"auth_method":"xoauth2"}`, Valid: true}, OAuthApp: sql.NullString{String: "work", Valid: true}}}}
	status := performSettingsRequest(t, srv, http.MethodGet, "/api/v1/mail-sign-in?provider=microsoft&email=reader%40example.com", nil, "", "")
	require.Equal(t, http.StatusOK, status.Code, status.Body.String())
	assert.Contains(t, status.Body.String(), "18089")
	server := httptest.NewServer(srv.Router())
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v1/mail-sign-in", strings.NewReader(`{"provider":"microsoft","email":"reader@example.com"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { assert.NoError(t, resp.Body.Close()) }()
	var event mailSignInEvent
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&event))
	require.Equal(t, "url", event.Type, event.Error)
	authURL, err := url.Parse(event.URL)
	require.NoError(t, err)
	assert.Equal(t, "00000000-0000-0000-0000-000000000002", authURL.Query().Get("client_id"))
	assert.Equal(t, "Reader@example.com", authURL.Query().Get("login_hint"))
	assert.Contains(t, authURL.Query().Get("redirect_uri"), "18089")
}

func TestMailSignInStatusFindsNamedGmailClient(t *testing.T) {
	srv, _ := newSettingsTestServer(t, "[oauth.apps.work]\nclient_secrets = 'work.json'\n")
	st := newImportJobTestStore()
	st.sourcesByLookup["reader@example.com"] = []*store.Source{{SourceType: "gmail", Identifier: "Reader@example.com", OAuthApp: sql.NullString{String: "work", Valid: true}}}
	srv.store = st
	response := performSettingsRequest(t, srv, http.MethodGet, "/api/v1/mail-sign-in?provider=gmail&email=reader%40example.com", nil, "", "")
	require.Equal(t, http.StatusOK, response.Code)
	var status mailSignInStatus
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &status))
	assert.True(t, status.GoogleClient)
}

func TestMailSignInServiceAccount(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "named"}[named], func(t *testing.T) {
			settings := "[oauth]\nservice_account_key = 'service.json'\n"
			if named {
				settings = "[oauth.apps.work]\nservice_account_key = 'service.json'\n"
			}
			srv, _ := newSettingsTestServer(t, settings)
			st := newImportJobTestStore()
			if named {
				st.sourcesByLookup["reader@example.com"] = []*store.Source{{SourceType: "gmail", Identifier: "Reader@example.com", OAuthApp: sql.NullString{String: "work", Valid: true}}}
			}
			srv.store = st
			status := performSettingsRequest(t, srv, http.MethodGet, "/api/v1/mail-sign-in?provider=gmail&email=reader%40example.com", nil, "", "")
			require.Equal(t, http.StatusOK, status.Code)
			var result mailSignInStatus
			require.NoError(t, json.Unmarshal(status.Body.Bytes(), &result))
			assert.True(t, result.GoogleClient)
			assert.True(t, result.GoogleServiceAccount)
			response := performSettingsRequest(t, srv, http.MethodPost, "/api/v1/mail-sign-in", []byte(`{"provider":"gmail","email":"reader@example.com"}`), "", "")
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var event mailSignInEvent
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &event))
			assert.Equal(t, cliStreamEventTypeComplete, event.Type)
			assert.Equal(t, map[bool]string{false: "reader@example.com", true: "Reader@example.com"}[named], event.Email)
		})
	}
}

func TestMailSignInRefusesExistingClientFileBeforeConsent(t *testing.T) {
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
}
