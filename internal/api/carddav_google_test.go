package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/mscontacts"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"golang.org/x/oauth2"
)

func savedGoogleCardDAVFixture(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	secrets := filepath.Join(dir, "client.json")
	require.NoError(t, os.WriteFile(secrets, []byte(`{"web":{"client_id":"synthetic-client","client_secret":"synthetic-secret","redirect_uris":["https://archive.example/"]}}`), 0600))
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = dir, dir
	cfg.OAuth.ClientSecrets = secrets
	cfg.CardDAV = config.CardDAVConfig{Provider: "google", BaseURL: carddav.GoogleDiscoveryURL, Username: "person@example.com", Enabled: true}
	require.NoError(t, cfg.Save())
	st := testutil.NewTestStore(t)
	_, _, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
		PrincipalURL: "https://www.googleapis.com/principal/", HomeURL: "https://www.googleapis.com/contacts/",
	})
	require.NoError(t, err)
	require.NoError(t, carddav.SaveCredential(cfg.TokensDir(), carddav.Credential{
		Google: true, BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username, ConnectionGeneration: 1,
	}))
	return cfg, st
}

func TestGoogleCardDAVRuntimeRecoversAfterCLIAuthorization(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	required := require.New(t)
	cfg, st := savedGoogleCardDAVFixture(t)
	controller, err := NewCardDAVController(cfg, st, testLogger())
	required.NoError(err)
	service := controller.Current()
	assertions.NotNil(service, "missing OAuth tokens must not prevent constructing the runtime")
	status, err := controller.Status(t.Context(), "")
	required.NoError(err)
	assertions.Equal("google_authorization_required", status.RepairReason)
	assertions.False(status.CredentialConfigured)
	assertions.False(controller.passwordConfigured(t.Context(), cfg.CardDAV.BaseURL, cfg.CardDAV.Username))

	// A matching mail authorization becomes reusable after daemon startup.
	sharedPath := filepath.Join(cfg.TokensDir(), cfg.CardDAV.Username+".json")
	token := fmt.Sprintf(`{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","client_id":"synthetic-client","scopes":[%q]}`, oauth.ScopeCardDAV)
	required.NoError(os.WriteFile(sharedPath, []byte(token), 0600))
	status, err = controller.Status(t.Context(), "")
	required.NoError(err)
	assertions.Empty(status.RepairReason)
	assertions.True(status.Available)
	assertions.True(status.CredentialConfigured)
	assertions.Same(service, controller.Current())

	// Mail switches clients, so CLI Contacts authorization now uses its own directory.
	required.NoError(os.WriteFile(sharedPath, []byte(strings.ReplaceAll(token, "synthetic-client", "mail-client")), 0600))
	status, err = controller.Status(t.Context(), "")
	required.NoError(err)
	assertions.Equal("google_authorization_required", status.RepairReason)
	mgr, err := carddav.NewGoogleOAuthManagerWithCredentials(t.Context(), config.OAuthApp{ClientSecrets: cfg.OAuth.ClientSecrets}, cfg.TokensDir(), config.OAuthTokenCommands{}, "", cfg.CardDAV.Username, testLogger())
	required.NoError(err)
	required.NoError(os.MkdirAll(filepath.Dir(mgr.TokenPath(cfg.CardDAV.Username)), 0700))
	required.NoError(os.WriteFile(mgr.TokenPath(cfg.CardDAV.Username), []byte(token), 0600))
	status, err = controller.Status(t.Context(), "")
	required.NoError(err)
	assertions.Empty(status.RepairReason)
	assertions.True(status.Available)
	assertions.True(status.CredentialConfigured)
	assertions.Same(service, controller.Current())
}

func TestGoogleOAuthManagerClassifiesTokenInspectionFailure(t *testing.T) {
	assertions := assert.New(t)
	required := require.New(t)
	cfg, _ := savedGoogleCardDAVFixture(t)
	commands := config.OAuthTokenCommands(testutil.SecretStoreFixture(t))
	commands.ReadCommand = testutil.SecretCommand(t, "fail")
	cfg.OAuth.Tokens = commands
	controller := &CardDAVController{cfg: cfg}

	_, err := controller.googleOAuthManager(t.Context(), carddav.Credential{Username: cfg.CardDAV.Username})
	required.Error(err)
	required.ErrorIs(err, carddav.ErrGoogleTokenUnavailable)
	required.NotErrorIs(err, carddav.ErrGoogleAuthorizationRequired)
	var statusErr *carddav.StatusError
	required.ErrorAs(err, &statusErr)
	assertions.Equal(http.StatusBadGateway, statusErr.StatusCode)
}

func TestGoogleOAuthManagerRequiresAuthorizationForMalformedFileToken(t *testing.T) {
	assertions := assert.New(t)
	required := require.New(t)
	cfg, _ := savedGoogleCardDAVFixture(t)
	mgr, err := carddav.NewGoogleOAuthManagerWithCredentials(
		t.Context(), config.OAuthApp{ClientSecrets: cfg.OAuth.ClientSecrets}, cfg.TokensDir(),
		config.OAuthTokenCommands{}, "", cfg.CardDAV.Username, nil,
	)
	required.NoError(err)
	required.NoError(os.MkdirAll(filepath.Dir(mgr.TokenPath(cfg.CardDAV.Username)), 0700))
	required.NoError(os.WriteFile(mgr.TokenPath(cfg.CardDAV.Username), []byte("{"), 0600))
	controller := &CardDAVController{cfg: cfg}

	_, err = controller.googleOAuthManager(t.Context(), carddav.Credential{Username: cfg.CardDAV.Username})
	required.ErrorIs(err, carddav.ErrGoogleAuthorizationRequired)
	assertions.NotErrorIs(err, carddav.ErrGoogleTokenUnavailable)
}

func TestGoogleOAuthManagerUsesSelectedTokenSnapshot(t *testing.T) {
	required := require.New(t)
	cfg, _ := savedGoogleCardDAVFixture(t)
	commands := config.OAuthTokenCommands(testutil.SecretStoreFixture(t))
	commands.ReadCommand = testutil.SecretCommand(t, "read-once")
	cfg.OAuth.Tokens = commands
	token := fmt.Sprintf(`{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","client_id":"synthetic-client","scopes":[%q]}`, oauth.ScopeCardDAV)
	required.NoError(oauth.NewTokenStore(cfg.TokensDir(), commands).Write(t.Context(), cfg.CardDAV.Username, []byte(token)))
	controller := &CardDAVController{cfg: cfg}

	mgr, err := controller.googleOAuthManager(t.Context(), carddav.Credential{Username: cfg.CardDAV.Username})
	required.NoError(err)
	required.NotNil(mgr)
}

// A refresh that Google accepts but the secret store cannot save is a storage
// failure; asking the user to sign in again would not fix it.
func TestGoogleCardDAVRefreshSaveFailureIsUnavailable(t *testing.T) {
	required := require.New(t)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"fresh-access","token_type":"Bearer","expires_in":3600}`)
	}))
	t.Cleanup(endpoint.Close)
	cfg, _ := savedGoogleCardDAVFixture(t)
	secrets := fmt.Sprintf(`{"web":{"client_id":"synthetic-client","client_secret":"synthetic-secret","token_uri":%q,"redirect_uris":["https://archive.example/"]}}`, endpoint.URL)
	required.NoError(os.WriteFile(cfg.OAuth.ClientSecrets, []byte(secrets), 0600))
	commands := config.OAuthTokenCommands(testutil.SecretStoreFixture(t))
	token := fmt.Sprintf(`{"access_token":"expired-access","refresh_token":"synthetic-refresh","expiry":"2000-01-01T00:00:00Z","client_id":"synthetic-client","scopes":[%q]}`, oauth.ScopeCardDAV)
	required.NoError(oauth.NewTokenStore(cfg.TokensDir(), commands).Write(t.Context(), cfg.CardDAV.Username, []byte(token)))
	commands.WriteCommand = testutil.SecretCommand(t, "fail")
	cfg.OAuth.Tokens = commands
	controller := &CardDAVController{cfg: cfg}

	_, err := controller.googleBearerToken(t.Context(), carddav.Credential{Username: cfg.CardDAV.Username})
	required.ErrorIs(err, carddav.ErrGoogleTokenUnavailable)
	required.NotErrorIs(err, carddav.ErrGoogleAuthorizationRequired)
	var statusErr *carddav.StatusError
	required.ErrorAs(err, &statusErr)
	required.Equal(http.StatusBadGateway, statusErr.StatusCode)
}

// A locked secret store is not a missing authorization: status says the
// credential is unavailable and the schedule stays so a later run can retry.
func TestGoogleCardDAVTokenStoreFailureKeepsScheduleAndStatus(t *testing.T) {
	assertions := assert.New(t)
	required := require.New(t)
	cfg, st := savedGoogleCardDAVFixture(t)
	commands := config.OAuthTokenCommands(testutil.SecretStoreFixture(t))
	commands.ReadCommand = testutil.SecretCommand(t, "fail")
	cfg.OAuth.Tokens = commands
	controller, err := NewCardDAVController(cfg, st, testLogger())
	required.NoError(err)
	status, err := controller.Status(t.Context(), "")
	required.NoError(err)
	assertions.Equal("credential_unavailable", status.RepairReason)
	var scheduled CardDAVOperations
	controller.SetScheduleReconciler(func(_ config.CardDAVConfig, service CardDAVOperations) error {
		scheduled = service
		return nil
	})
	required.NoError(controller.ReconcileSchedule(t.Context()))
	assertions.NotNil(scheduled)

	// The same holds when the client secrets command is the part that fails.
	cfg.OAuth.Tokens = config.OAuthTokenCommands{}
	cfg.OAuth.ClientSecrets, cfg.OAuth.ClientSecretsCommand = "", testutil.SecretCommand(t, "fail")
	required.NoError(cfg.Save())
	status, err = controller.Status(t.Context(), "")
	required.NoError(err)
	assertions.Equal("credential_unavailable", status.RepairReason)
	scheduled = nil
	required.NoError(controller.ReconcileSchedule(t.Context()))
	assertions.NotNil(scheduled)
}

// Sign-in stays the answer when a new grant or a settings fix is what helps.
func TestGoogleCardDAVKnownFailuresStillNeedAPerson(t *testing.T) {
	t.Run("expired token without refresh token", func(t *testing.T) {
		required := require.New(t)
		cfg, _ := savedGoogleCardDAVFixture(t)
		token := fmt.Sprintf(`{"access_token":"expired-access","expiry":"2000-01-01T00:00:00Z","client_id":"synthetic-client","scopes":[%q]}`, oauth.ScopeCardDAV)
		required.NoError(os.WriteFile(filepath.Join(cfg.TokensDir(), cfg.CardDAV.Username+".json"), []byte(token), 0600))
		controller := &CardDAVController{cfg: cfg}
		_, err := controller.googleBearerToken(t.Context(), carddav.Credential{Username: cfg.CardDAV.Username})
		required.ErrorIs(err, carddav.ErrGoogleAuthorizationRequired)
		required.NotErrorIs(err, carddav.ErrGoogleTokenUnavailable)
	})
	t.Run("missing client secrets file", func(t *testing.T) {
		assertions := assert.New(t)
		required := require.New(t)
		cfg, st := savedGoogleCardDAVFixture(t)
		required.NoError(os.Remove(cfg.OAuth.ClientSecrets))
		controller, err := NewCardDAVController(cfg, st, testLogger())
		required.NoError(err)
		status, err := controller.Status(t.Context(), "")
		required.NoError(err)
		assertions.Equal("google_authorization_required", status.RepairReason)
		srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://archive.example/api/v1/carddav/google/authorize", strings.NewReader(`{"email":"person@example.com","redirect_uri":"https://archive.example/"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", "https://archive.example")
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)
		assertions.Equal(http.StatusBadRequest, response.Code, response.Body.String())
		assertions.Contains(response.Body.String(), `"error":"oauth_not_configured"`)
	})
}

func TestGoogleCardDAVAuthorizeClassifiesTokenInspectionFailure(t *testing.T) {
	assertions := assert.New(t)
	required := require.New(t)
	cfg, st := savedGoogleCardDAVFixture(t)
	required.NoError(os.WriteFile(cfg.OAuth.ClientSecrets, []byte(`{"web":{"client_id":"synthetic-client","client_secret":"synthetic-secret","auth_uri":"https://accounts.example/authorize","token_uri":"https://accounts.example/token","redirect_uris":["https://archive.example/"]}}`), 0600))
	clientSecrets := cfg.OAuth.ClientSecrets
	commands := config.OAuthTokenCommands(testutil.SecretStoreFixture(t))
	commands.ReadCommand = testutil.SecretCommand(t, "fail")
	cfg.OAuth.Tokens = commands
	controller, err := NewCardDAVController(cfg, st, testLogger())
	required.NoError(err)
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://archive.example/api/v1/carddav/google/authorize", strings.NewReader(`{"email":"person@example.com","redirect_uri":"https://archive.example/"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://archive.example")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)

	assertions.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
	assertions.Contains(response.Body.String(), `"error":"oauth_unavailable"`)
	assertions.NotContains(response.Body.String(), "example-private")

	// A failing client secrets command is the same storage outage.
	cfg.OAuth.Tokens = config.OAuthTokenCommands{}
	cfg.OAuth.ClientSecrets, cfg.OAuth.ClientSecretsCommand = "", testutil.SecretCommand(t, "fail")
	required.NoError(cfg.Save())
	request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://archive.example/api/v1/carddav/google/authorize", strings.NewReader(`{"email":"person@example.com","redirect_uri":"https://archive.example/"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://archive.example")
	response = httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)
	assertions.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
	assertions.Contains(response.Body.String(), `"error":"oauth_unavailable"`)

	// A store that answers the first read but fails when sign-in rereads it is the same outage.
	commands.ReadCommand = testutil.SecretCommand(t, "read-once")
	cfg.OAuth.Tokens = commands
	cfg.OAuth.ClientSecrets, cfg.OAuth.ClientSecretsCommand = clientSecrets, nil
	required.NoError(cfg.Save())
	token := fmt.Sprintf(`{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","client_id":"synthetic-client","scopes":[%q]}`, oauth.ScopeCardDAV)
	required.NoError(oauth.NewTokenStore(cfg.TokensDir(), commands).Write(t.Context(), "person@example.com", []byte(token)))
	request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://archive.example/api/v1/carddav/google/authorize", strings.NewReader(`{"email":"person@example.com","redirect_uri":"https://archive.example/"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://archive.example")
	response = httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)
	assertions.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
	assertions.Contains(response.Body.String(), `"error":"oauth_unavailable"`)
}

func TestGoogleCardDAVScheduleSaveDoesNotRequireAuthorization(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	required := require.New(t)
	cfg, st := savedGoogleCardDAVFixture(t)
	controller := &CardDAVController{cfg: cfg, store: st, service: &controlledCardDAVCandidate{}}
	response, err := controller.Save(t.Context(), CardDAVAccountRequest{
		Provider: "google", Username: cfg.CardDAV.Username, Enabled: new(true), Schedule: "0 3 * * *",
	})
	required.NoError(err)
	assertions.Equal("0 3 * * *", response.Schedule)
	persisted, err := config.Load(cfg.ConfigFilePath(), cfg.HomeDir)
	required.NoError(err)
	assertions.Equal("0 3 * * *", persisted.CardDAV.Schedule)
}

func TestGoogleCardDAVRefreshFailuresReachAPIAndSyncHistory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, retryAfter, wantRetryAfter, apiCode, runCode string
		status, apiStatus                                        int
		truncatedBody                                            bool
		closeEndpoint                                            bool
	}{
		{name: "invalid client", status: 401, body: `{"error":"invalid_client"}`, apiStatus: 502, apiCode: "google_authorization_required", runCode: "google_authorization_required"},
		{name: "revoked", status: 400, body: `{"error":"invalid_grant"}`, apiStatus: 502, apiCode: "google_authorization_required", runCode: "google_authorization_required"},
		{name: "unavailable", status: 503, body: `{"error":"server_error"}`, apiStatus: 502, apiCode: "carddav_upstream_failed", runCode: "upstream_failed"},
		{name: "rate limited", status: 429, body: `{}`, wantRetryAfter: "1", apiStatus: 503, apiCode: "carddav_retry_after", runCode: "retry_after"},
		{name: "request timeout", status: 408, body: `{}`, apiStatus: 502, apiCode: "carddav_upstream_failed", runCode: "upstream_failed"},
		{name: "request timeout with retry delay", status: 408, body: `{}`, retryAfter: "17", wantRetryAfter: "17", apiStatus: 503, apiCode: "carddav_retry_after", runCode: "retry_after"},
		{name: "provider temporarily unavailable", status: 400, body: `{"error":"temporarily_unavailable"}`, apiStatus: 502, apiCode: "carddav_upstream_failed", runCode: "upstream_failed"},
		{name: "connection refused", closeEndpoint: true, apiStatus: 502, apiCode: "carddav_upstream_failed", runCode: "upstream_failed"},
		{name: "truncated response", status: 200, body: "{", truncatedBody: true, apiStatus: 502, apiCode: "carddav_upstream_failed", runCode: "upstream_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertions := assert.New(t)
			required := require.New(t)
			tokenRequests := 0
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !assertions.NoError(r.ParseForm()) {
					return
				}
				tokenRequests++
				assertions.Equal("refresh_token", r.Form.Get("grant_type"))
				w.Header().Set("Content-Type", "application/json")
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				if tc.truncatedBody {
					w.Header().Set("Content-Length", "100")
				}
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(endpoint.Close)
			if tc.closeEndpoint {
				endpoint.Close()
			}
			cfg, st := savedGoogleCardDAVFixture(t)
			secrets := fmt.Sprintf(`{"web":{"client_id":"synthetic-client","client_secret":"synthetic-secret","token_uri":%q,"redirect_uris":["https://archive.example/"]}}`, endpoint.URL)
			required.NoError(os.WriteFile(cfg.OAuth.ClientSecrets, []byte(secrets), 0600))
			token := fmt.Sprintf(`{"access_token":"expired-access","refresh_token":"synthetic-refresh","expiry":"2000-01-01T00:00:00Z","client_id":"synthetic-client","scopes":[%q]}`, oauth.ScopeCardDAV)
			required.NoError(os.WriteFile(filepath.Join(cfg.TokensDir(), cfg.CardDAV.Username+".json"), []byte(token), 0600))
			controller, err := NewCardDAVController(cfg, st, testLogger())
			required.NoError(err)
			credential, err := carddav.LoadCredential(cfg.TokensDir())
			required.NoError(err)
			// Only the external endpoints differ from production. The token
			// callback, OAuth refresh, sync, and error projections are real.
			origin := mustURL(t, "https://203.0.113.9")
			_, _, err = st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
				BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
				PrincipalURL: origin.String() + "/principal/", HomeURL: origin.String() + "/books/",
				Books: []store.CardDAVDiscoveredBook{
					{CanonicalURL: origin.String() + "/books/contacts/", CanCreate: new(true)},
					{CanonicalURL: origin.String() + "/books/other/", CanCreate: new(true)},
				},
			})
			required.NoError(err)
			davDials := 0
			client, err := carddav.NewClient(carddav.ClientOptions{
				CredentialOrigin: origin,
				BearerToken:      func(ctx context.Context) (string, error) { return controller.googleBearerToken(ctx, credential) },
				DialContext: func(context.Context, string, string) (net.Conn, error) {
					davDials++
					return nil, errors.New("unexpected DAV connection")
				},
			})
			required.NoError(err)
			_, syncErr := carddav.NewGoogleService(st, client).Sync(t.Context(), carddav.SyncOptions{Trigger: store.CardDAVSyncTriggerScheduled})
			required.Error(syncErr)
			if !tc.closeEndpoint {
				// x/oauth2 may try both endpoint authentication styles. Two
				// requests are one bounded Token call, not one call per book.
				assertions.Equal(2, tokenRequests, "token failures are account-wide")
			}
			assertions.Zero(davDials)
			runs, err := st.ListCardDAVSyncRunsContext(t.Context(), 1, nil, store.AllCardDAVAccounts)
			required.NoError(err)
			required.Len(runs, 1)
			assertions.Equal(tc.runCode, runs[0].ErrorCode)
			publicRun := cardDAVRunResponse(&runs[0])
			assertions.Equal(tc.runCode, publicRun.ErrorCode)
			if tc.runCode == "google_authorization_required" {
				assertions.Contains(syncErr.Error(), "client settings")
				assertions.Contains(publicRun.ErrorMessage, "client settings")
			}
			srv := &Server{cardDAV: controller}
			response := httptest.NewRecorder()
			srv.writeCardDAVOperationError(response, syncErr, "CardDAV sync failed")
			assertions.Equal(tc.apiStatus, response.Code)
			assertions.Contains(response.Body.String(), tc.apiCode)
			assertions.Equal(tc.wantRetryAfter, response.Header().Get("Retry-After"))
		})
	}
}

func TestCardDAVAccountSelection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		request      CardDAVAccountRequest
		baseURL      string
		wantUsername string
		matches      config.CardDAVConfig
		// otherProvider is a config of another provider, which the credential
		// must not match.
		otherProvider *config.CardDAVConfig
		// refusesOAuthApp: an OAuth app is a Google setting.
		refusesOAuthApp bool
	}{
		{
			request: CardDAVAccountRequest{Provider: "google", Username: "person@example.com", OAuthApp: "contacts", Enabled: new(true)},
			baseURL: carddav.GoogleDiscoveryURL,
			matches: config.CardDAVConfig{Provider: "google", OAuthApp: "contacts"},
		},
		{
			request:         CardDAVAccountRequest{Provider: "microsoft", Username: "Person@Example.com", Enabled: new(true)},
			baseURL:         mscontacts.GraphBaseURL,
			wantUsername:    "person@example.com",
			matches:         config.CardDAVConfig{Provider: "microsoft"},
			otherProvider:   &config.CardDAVConfig{Provider: "google"},
			refusesOAuthApp: true,
		},
	} {
		t.Run(tc.request.Provider, func(t *testing.T) {
			t.Parallel()
			assertions := assert.New(t)
			required := require.New(t)
			req := normalizeCardDAVAccountRequest(tc.request)
			required.NoError(validateCardDAVAccountRequest(req))
			assertions.Equal(tc.baseURL, req.BaseURL)
			if tc.wantUsername != "" {
				assertions.Equal(tc.wantUsername, req.Username)
			}
			controller := &CardDAVController{}
			credential, err := controller.credentialForRequest(t.Context(), req)
			required.NoError(err)
			assertions.Equal(tc.request.Provider == "google", credential.Google)
			assertions.Equal(tc.request.Provider == "microsoft", credential.Microsoft)
			assertions.Empty(credential.Password)
			assertions.Equal(tc.request.OAuthApp, credential.OAuthApp)
			credential.ConnectionGeneration = 1
			dir := t.TempDir()
			required.NoError(carddav.SaveCredential(dir, credential))
			saved, err := carddav.LoadCredential(dir)
			required.NoError(err)
			assertions.True(cardDAVCredentialMatchesConfig(saved, tc.matches))
			if tc.otherProvider != nil {
				assertions.False(cardDAVCredentialMatchesConfig(saved, *tc.otherProvider))
			}
			assertions.False(cardDAVCredentialMatchesConfig(saved, config.CardDAVConfig{}))

			req.Password = "synthetic-password"
			required.Error(validateCardDAVAccountRequest(req))
			if tc.refusesOAuthApp {
				req.Password, req.OAuthApp = "", "contacts"
				required.Error(validateCardDAVAccountRequest(req), "an OAuth app is a Google setting")
			}
		})
	}
}

func TestCardDAVGoogleAuthorizationConsumedOnceAndExpires(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	required := require.New(t)
	flow := &oauth.WebAuthorization{State: "synthetic-state"}
	controller := &CardDAVController{googleAuthorizations: map[string]cardDAVGoogleAuthorization{
		flow.State: {flow: flow, expires: time.Now().Add(time.Minute)},
		"expired":  {flow: flow, expires: time.Now().Add(-time.Minute)},
	}}
	got, err := controller.takeGoogleAuthorization(flow.State)
	required.NoError(err)
	assertions.Same(flow, got)
	_, err = controller.takeGoogleAuthorization(flow.State)
	required.Error(err)
	_, err = controller.takeGoogleAuthorization("expired")
	required.Error(err)
}

// Only the external Google exchange and profile lookup are simulated. The
// router, operation gate, authorization state, and token persistence are real.
type googleAuthorizationTransport func(*http.Request) (*http.Response, error)

func (f googleAuthorizationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestGoogleAuthorizationCompletesWhileArchiveGateHeld(t *testing.T) { //nolint:paralleltest // swaps the package-level operationGateWaitLimit
	assertions := assert.New(t)
	required := require.New(t)
	oldLimit := operationGateWaitLimit
	operationGateWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = oldLimit })
	gate := NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "archive operation")
	required.True(ok)
	defer release()
	cfg, st := savedGoogleCardDAVFixture(t)
	cfg.CardDAV.Schedule = "0 3 * * *"
	secrets := cfg.OAuth.ClientSecrets
	required.NoError(os.WriteFile(secrets, []byte(`{"web":{"client_id":"synthetic-client","client_secret":"synthetic-secret","auth_uri":"https://accounts.example/authorize","token_uri":"https://accounts.example/token","redirect_uris":["https://archive.example/"]}}`), 0600))
	mailToken := []byte(`{"access_token":"mail-access","refresh_token":"mail-refresh","client_id":"other-mail-client","scopes":["https://www.googleapis.com/auth/gmail.readonly"]}`)
	mailPath := filepath.Join(cfg.TokensDir(), "person@example.com.json")
	required.NoError(os.WriteFile(mailPath, mailToken, 0600))
	controller, err := NewCardDAVController(cfg, st, testLogger())
	required.NoError(err)
	reconciled := 0
	controller.SetScheduleReconciler(func(settings config.CardDAVConfig, service CardDAVOperations) error {
		reconciled++
		assertions.Equal(cfg.CardDAV, settings)
		assertions.Same(controller.Current(), service, "authorization must make the existing runtime eligible for scheduling")
		return nil
	})
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), OperationGate: gate, CardDAV: controller})
	provider := &http.Client{Transport: googleAuthorizationTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.String() {
		case "https://accounts.example/token":
			body = fmt.Sprintf(`{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","token_type":"Bearer","expires_in":3600,"scope":%q}`, oauth.ScopeCardDAV+" "+oauth.ScopeUserinfoEmail)
		case "https://www.googleapis.com/oauth2/v2/userinfo":
			assertions.Equal("Bearer synthetic-access", r.Header.Get("Authorization"))
			body = `{"email":"person@example.com"}`
		default:
			return nil, fmt.Errorf("unexpected OAuth request: %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	begin := func() CardDAVGoogleAuthorizeResponse {
		start := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://archive.example/api/v1/carddav/google/authorize", strings.NewReader(`{"email":"person@example.com","redirect_uri":"https://archive.example/"}`))
		start.Header.Set("Content-Type", "application/json")
		start.Header.Set("Origin", "https://archive.example")
		started := httptest.NewRecorder()
		srv.Router().ServeHTTP(started, start)
		required.Equal(http.StatusOK, started.Code, started.Body.String())
		var flow CardDAVGoogleAuthorizeResponse
		required.NoError(json.Unmarshal(started.Body.Bytes(), &flow))
		return flow
	}
	older := begin()
	flow := begin()
	callback := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://archive.example/api/v1/carddav/google/callback", strings.NewReader(fmt.Sprintf(`{"state":%q,"code":"synthetic-code"}`, flow.State)))
	callback.Header.Set("Content-Type", "application/json")
	callback = callback.WithContext(context.WithValue(callback.Context(), oauth2.HTTPClient, provider))
	completed := httptest.NewRecorder()
	srv.Router().ServeHTTP(completed, callback)
	required.Equal(http.StatusOK, completed.Code, completed.Body.String())
	assertions.Equal(1, reconciled, "successful authorization must reconcile the schedule without an account save")
	mgr, err := carddav.NewGoogleOAuthManagerWithCredentials(t.Context(), config.OAuthApp{ClientSecrets: secrets}, cfg.TokensDir(), config.OAuthTokenCommands{}, "", "person@example.com", testLogger())
	required.NoError(err)
	assertions.True(mgr.TokenMatchesClient(t.Context(), "person@example.com"))
	assertions.True(mgr.HasScope(t.Context(), "person@example.com", oauth.ScopeCardDAV))
	saved, err := os.ReadFile(mgr.TokenPath("person@example.com"))
	required.NoError(err)
	callback = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://archive.example/api/v1/carddav/google/callback", strings.NewReader(fmt.Sprintf(`{"state":%q,"code":"synthetic-code"}`, older.State)))
	callback.Header.Set("Content-Type", "application/json")
	callback = callback.WithContext(context.WithValue(callback.Context(), oauth2.HTTPClient, provider))
	stale := httptest.NewRecorder()
	srv.Router().ServeHTTP(stale, callback)
	required.Equal(http.StatusBadRequest, stale.Code, stale.Body.String())
	assertions.Contains(stale.Body.String(), `"error":"oauth_changed"`)
	assertions.Contains(stale.Body.String(), "start sign-in again")
	assertions.Equal(1, reconciled, "failed authorization must not reconcile the schedule")
	afterStale, err := os.ReadFile(mgr.TokenPath("person@example.com"))
	required.NoError(err)
	assertions.Equal(saved, afterStale)
	holder, _, held := gate.Holder()
	assertions.True(held)
	assertions.Equal("archive operation", holder)
	unchangedMail, err := os.ReadFile(mailPath)
	required.NoError(err)
	assertions.Equal(mailToken, unchangedMail)
}

func TestGoogleAuthorizationCallbackReportsTransientProviderFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		failure    string
		retryAfter string
	}{
		{name: "token exchange", failure: "token", retryAfter: "17"},
		{name: "profile verification", failure: "profile", retryAfter: "23"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertions := assert.New(t)
			required := require.New(t)
			cfg, st := savedGoogleCardDAVFixture(t)
			required.NoError(os.WriteFile(cfg.OAuth.ClientSecrets, []byte(`{"web":{"client_id":"synthetic-client","client_secret":"synthetic-secret","auth_uri":"https://accounts.example/authorize","token_uri":"https://accounts.example/token","redirect_uris":["https://archive.example/"]}}`), 0600))
			controller, err := NewCardDAVController(cfg, st, testLogger())
			required.NoError(err)
			srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
			provider := &http.Client{Transport: googleAuthorizationTransport(func(r *http.Request) (*http.Response, error) {
				header := http.Header{"Content-Type": {"application/json"}}
				var status int
				var body string
				switch r.URL.String() {
				case "https://accounts.example/token":
					if tc.failure == "token" {
						status = http.StatusServiceUnavailable
						header.Set("Retry-After", tc.retryAfter)
						body = `{"error":"server_error"}`
					} else {
						status = http.StatusOK
						body = fmt.Sprintf(`{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","token_type":"Bearer","expires_in":3600,"scope":%q}`, oauth.ScopeCardDAV+" "+oauth.ScopeUserinfoEmail)
					}
				case "https://www.googleapis.com/oauth2/v2/userinfo":
					status = http.StatusServiceUnavailable
					header.Set("Retry-After", tc.retryAfter)
					body = `{"error":"temporarily unavailable"}`
				default:
					return nil, fmt.Errorf("unexpected OAuth request: %s", r.URL)
				}
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}

			start := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://archive.example/api/v1/carddav/google/authorize", strings.NewReader(`{"email":"person@example.com","redirect_uri":"https://archive.example/"}`))
			start.Header.Set("Content-Type", "application/json")
			start.Header.Set("Origin", "https://archive.example")
			started := httptest.NewRecorder()
			srv.Router().ServeHTTP(started, start)
			required.Equal(http.StatusOK, started.Code, started.Body.String())
			var flow CardDAVGoogleAuthorizeResponse
			required.NoError(json.Unmarshal(started.Body.Bytes(), &flow))

			callback := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://archive.example/api/v1/carddav/google/callback", strings.NewReader(fmt.Sprintf(`{"state":%q,"code":"synthetic-code"}`, flow.State)))
			callback.Header.Set("Content-Type", "application/json")
			callback = callback.WithContext(context.WithValue(callback.Context(), oauth2.HTTPClient, provider))
			response := httptest.NewRecorder()
			srv.Router().ServeHTTP(response, callback)

			assertions.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
			assertions.Equal(tc.retryAfter, response.Header().Get("Retry-After"))
			assertions.Contains(response.Body.String(), `"error":"oauth_unavailable"`)
		})
	}
}

func TestGoogleTokenFailureKeepsPendingWrite(t *testing.T) {
	t.Parallel()
	err := googleCardDAVTokenError(&net.OpError{Op: "dial", Err: errors.New("connection refused")})
	require.ErrorIs(t, err, carddav.ErrWriteNotSent)
	require.ErrorIs(t, err, carddav.ErrGoogleTokenUnavailable)
	err = googleCardDAVTokenError(&oauth2.RetrieveError{Response: &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}}})
	require.ErrorIs(t, err, carddav.ErrWriteNotSent, "a token endpoint failure sends no contacts write")
}

func TestGoogleCardDAVInvalidClientWithoutResponseRequiresRepair(t *testing.T) {
	err := googleCardDAVTokenError(&oauth2.RetrieveError{ErrorCode: "invalid_client"})
	require.ErrorIs(t, err, carddav.ErrGoogleAuthorizationRequired)
	assert.NotErrorIs(t, err, carddav.ErrGoogleTokenUnavailable)
}

// A page served from a reserved .invalid host cannot be an OAuth callback, so
// the daemon's loopback listener takes Google's redirect instead.
func TestGoogleCardDAVSignInFromUnreachablePage(t *testing.T) { //nolint:paralleltest // binds the fixed loopback callback port and swaps operationGateWaitLimit
	oldLimit := operationGateWaitLimit
	operationGateWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = oldLimit })
	for _, tc := range []struct {
		name, email, scopes, wantError string
		cancel, profileUnavailable     bool
		webClient, tokenSaveFails      bool
	}{
		{name: "authorized", email: "person@example.com", scopes: oauth.ScopeCardDAV + " " + oauth.ScopeUserinfoEmail},
		{name: "cancel releases listener", cancel: true},
		{name: "wrong account", email: "other@example.com", scopes: oauth.ScopeCardDAV + " " + oauth.ScopeUserinfoEmail, wantError: "Google authorization failed. Select the requested account and grant all requested permissions, then try again"},
		{name: "missing scope", email: "person@example.com", scopes: oauth.ScopeUserinfoEmail, wantError: "Google authorization failed. Select the requested account and grant all requested permissions, then try again"},
		{name: "web client without loopback redirect", webClient: true, wantError: "Google sign-in could not start. Make sure http://localhost:8089/callback is free on the computer running msgvault and, for a Web application client, registered as a redirect URI."},
		{name: "token save fails", email: "person@example.com", scopes: oauth.ScopeCardDAV + " " + oauth.ScopeUserinfoEmail, tokenSaveFails: true, wantError: "Google authorization is temporarily unavailable. Start sign-in again to retry"},
		{name: "provider unavailable", email: "person@example.com", scopes: oauth.ScopeCardDAV + " " + oauth.ScopeUserinfoEmail, profileUnavailable: true, wantError: "Google authorization is temporarily unavailable. Start sign-in again to retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertions := assert.New(t)
			required := require.New(t)
			gate := NewSerialOperationGate()
			release, ok := gate.BeginLabeledWorkContext(t.Context(), "archive operation")
			required.True(ok)
			defer release()
			cfg, st := savedGoogleCardDAVFixture(t)
			cfg.CardDAV.Schedule = "0 3 * * *"
			clientKind := "installed"
			if tc.webClient {
				clientKind = "web"
			}
			required.NoError(os.WriteFile(cfg.OAuth.ClientSecrets, fmt.Appendf(nil, `{%q:{"client_id":"synthetic-client","client_secret":"synthetic-secret","auth_uri":"https://accounts.example/authorize","token_uri":"https://accounts.example/token","redirect_uris":["http://localhost"]}}`, clientKind), 0600))
			controller, err := NewCardDAVController(cfg, st, testLogger())
			required.NoError(err)
			reconciled := 0
			controller.SetScheduleReconciler(func(config.CardDAVConfig, CardDAVOperations) error {
				reconciled++
				return nil
			})
			srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), OperationGate: gate, CardDAV: controller})
			provider := &http.Client{Transport: googleAuthorizationTransport(func(r *http.Request) (*http.Response, error) {
				status := http.StatusOK
				var body string
				switch r.URL.String() {
				case "https://accounts.example/token":
					body = fmt.Sprintf(`{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","token_type":"Bearer","expires_in":3600,"scope":%q}`, tc.scopes)
				case "https://www.googleapis.com/oauth2/v2/userinfo":
					body = fmt.Sprintf(`{"email":%q}`, tc.email)
					if tc.profileUnavailable {
						status, body = http.StatusServiceUnavailable, `{"error":"temporarily unavailable"}`
					}
				default:
					return nil, fmt.Errorf("unexpected OAuth request: %s", r.URL)
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				srv.Router().ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), oauth2.HTTPClient, provider)))
			}))
			t.Cleanup(server.Close)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			start, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v1/carddav/google/sign-in", strings.NewReader(`{"email":"person@example.com"}`))
			required.NoError(err)
			start.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(start)
			required.NoError(err)
			defer func() { assertions.NoError(resp.Body.Close()) }()
			required.Equal(http.StatusOK, resp.StatusCode)
			decoder := json.NewDecoder(resp.Body)
			var event mailSignInEvent
			required.NoError(decoder.Decode(&event))
			if tc.webClient {
				assertions.Equal(mailSignInEvent{Type: "error", Error: tc.wantError}, event)
				assertions.Equal(0, reconciled)
				return
			}
			required.Equal("url", event.Type, event.Error)
			authURL, err := url.Parse(event.URL)
			required.NoError(err)
			assertions.Equal("http://localhost:8089/callback", authURL.Query().Get("redirect_uri"))
			if tc.cancel {
				cancel()
				required.Eventually(func() bool {
					listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "localhost:8089")
					if err != nil {
						return false
					}
					_ = listener.Close()
					return true
				}, 10*time.Second, 10*time.Millisecond)
				return
			}
			if tc.tokenSaveFails {
				required.NoError(os.Chmod(cfg.TokensDir(), 0500))
				t.Cleanup(func() { assertions.NoError(os.Chmod(cfg.TokensDir(), 0700)) })
			}
			callback, err := url.Parse(authURL.Query().Get("redirect_uri"))
			required.NoError(err)
			callback.RawQuery = url.Values{"state": {authURL.Query().Get("state")}, "code": {"synthetic-code"}}.Encode()
			callbackReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, callback.String(), nil)
			required.NoError(err)
			callbackResp, err := http.DefaultClient.Do(callbackReq)
			required.NoError(err)
			required.NoError(callbackResp.Body.Close())
			required.Equal(http.StatusOK, callbackResp.StatusCode)
			event = mailSignInEvent{}
			required.NoError(decoder.Decode(&event))
			mgr, err := carddav.NewGoogleOAuthManagerWithCredentials(t.Context(), config.OAuthApp{ClientSecrets: cfg.OAuth.ClientSecrets}, cfg.TokensDir(), config.OAuthTokenCommands{}, "", "person@example.com", testLogger())
			required.NoError(err)
			if tc.wantError != "" {
				assertions.Equal("error", event.Type)
				assertions.Equal(tc.wantError, event.Error)
				assertions.False(mgr.HasScope(t.Context(), "person@example.com", oauth.ScopeCardDAV))
				assertions.Equal(0, reconciled)
				return
			}
			assertions.Equal(cliStreamEventTypeComplete, event.Type, event.Error)
			assertions.True(mgr.TokenMatchesClient(t.Context(), "person@example.com"))
			assertions.True(mgr.HasScope(t.Context(), "person@example.com", oauth.ScopeCardDAV))
			assertions.Equal(1, reconciled)
			holder, _, held := gate.Holder()
			assertions.True(held)
			assertions.Equal("archive operation", holder)
		})
	}
}
