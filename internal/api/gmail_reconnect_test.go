package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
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
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"golang.org/x/oauth2"
)

const reconnectAccount = "reader@example.com"

// gmailReconnect is a daemon with one Gmail source, bound to the named OAuth
// app "work", and a fake Google that signs in as actual.
type gmailReconnect struct {
	srv       *Server
	url       string
	tokensDir string
	source    *store.Source
	actual    string
	exchanged url.Values
}

func newGmailReconnect(t *testing.T, clientKind string, redirectURIs ...string) *gmailReconnect {
	t.Helper()
	lockGoogleCallbackPort(t)
	fixture := &gmailReconnect{actual: reconnectAccount}
	google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/profile" {
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"emailAddress": fixture.actual}))
			return
		}
		assert.NoError(t, r.ParseForm())
		fixture.exchanged = r.Form
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"access_token": "new-access", "refresh_token": "new-refresh", "token_type": "Bearer", "expires_in": 3600, "scope": oauth.ScopeGmailReadonly + " " + oauth.ScopeCalendarReadonly}))
	}))
	t.Cleanup(google.Close)
	googleURL, err := url.Parse(google.URL)
	require.NoError(t, err)
	client, err := json.Marshal(map[string]any{clientKind: map[string]any{"client_id": "work-client", "client_secret": "secret", "auth_uri": google.URL + "/auth", "token_uri": google.URL + "/token", "redirect_uris": redirectURIs}})
	require.NoError(t, err)
	clientPath := filepath.Join(t.TempDir(), "work.json")
	require.NoError(t, os.WriteFile(clientPath, client, 0o600))

	fixture.srv, _ = newSettingsTestServer(t, "[server]\napi_key = 'test-key'\n[oauth.apps.work]\nclient_secrets = '"+clientPath+"'\n")
	st := testutil.NewTestStore(t)
	fixture.source, err = st.GetOrCreateSource("gmail", reconnectAccount)
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceOAuthApp(t.Context(), fixture.source.ID, sql.NullString{String: "work", Valid: true}))
	fixture.srv.store = st
	fixture.tokensDir = fixture.srv.cfg.TokensDir()
	// The grant was narrowed to read-only and later gained Calendar.
	fixture.saveToken(t, `{"access_token":"old","refresh_token":"revoked","token_type":"Bearer","client_id":"work-client","scopes":["`+oauth.ScopeGmailReadonly+`","`+oauth.ScopeCalendarReadonly+`"]}`)

	transport := &http.Client{Transport: mailProfileTransport{providerURL: googleURL}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.srv.Router().ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), oauth2.HTTPClient, transport)))
	}))
	t.Cleanup(server.Close)
	fixture.url = server.URL
	return fixture
}

func (f *gmailReconnect) saveToken(t *testing.T, token string) {
	t.Helper()
	require.NoError(t, oauth.NewTokenStore(f.tokensDir, config.OAuthTokenCommands{}).Write(t.Context(), reconnectAccount, []byte(token)))
}

func (f *gmailReconnect) savedToken(t *testing.T) (refresh string, scopes []string) {
	t.Helper()
	data, err := os.ReadFile(oauth.TokenFilePath(f.tokensDir, reconnectAccount))
	require.NoError(t, err)
	var token struct {
		RefreshToken string   `json:"refresh_token"`
		Scopes       []string `json:"scopes"`
	}
	require.NoError(t, json.Unmarshal(data, &token))
	return token.RefreshToken, token.Scopes
}

func (f *gmailReconnect) request(t *testing.T, path, origin string, body any) *http.Request {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.url+path, bytes.NewReader(data))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", "test-key")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	return req
}

// post returns the status of a request that isn't a sign-in stream.
func (f *gmailReconnect) post(t *testing.T, path, origin string, body any) int {
	t.Helper()
	resp, err := http.DefaultClient.Do(f.request(t, path, origin, body))
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

// begin starts a reconnect and returns its stream after the sign-in URL.
func (f *gmailReconnect) begin(t *testing.T, origin string) (*json.Decoder, mailSignInEvent, url.Values) {
	t.Helper()
	resp, err := http.DefaultClient.Do(f.request(t, gmailReconnectPath, origin, gmailReconnectRequest{SourceID: f.source.ID}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	stream := json.NewDecoder(resp.Body)
	var event mailSignInEvent
	require.NoError(t, stream.Decode(&event))
	require.Equal(t, "url", event.Type, event.Error)
	page, err := url.Parse(event.URL)
	require.NoError(t, err)
	return stream, event, page.Query()
}

func TestGmailReconnectFinishesFromAPastedAddress(t *testing.T) {
	f := newGmailReconnect(t, "installed", "http://localhost")
	stream, event, google := f.begin(t, "http://archive.example:8080")
	assert.True(t, event.Loopback)
	assert.Equal(t, "http://localhost:8089/callback", google.Get("redirect_uri"))
	assert.Equal(t, "work-client", google.Get("client_id"))
	assert.Equal(t, reconnectAccount, google.Get("login_hint"))
	assert.ElementsMatch(t, []string{oauth.ScopeGmailReadonly, oauth.ScopeCalendarReadonly}, strings.Fields(google.Get("scope")), "keeps the grant, and doesn't widen a read-only one")

	stale := mailSignInCallbackRequest{State: "msgvault-oauth-other", Code: "one-time"}
	assert.Equal(t, http.StatusConflict, f.post(t, mailSignInReturnPath, "", stale))
	callback := mailSignInCallbackRequest{State: google.Get("state"), Code: "one-time"}
	assert.Equal(t, http.StatusOK, f.post(t, mailSignInReturnPath, "", callback))
	assert.Equal(t, http.StatusConflict, f.post(t, mailSignInReturnPath, "", callback), "a code works once")

	event = mailSignInEvent{}
	require.NoError(t, stream.Decode(&event))
	assert.Equal(t, mailSignInEvent{Type: "complete"}, event)
	assert.Equal(t, "one-time", f.exchanged.Get("code"))
	assert.NotEmpty(t, f.exchanged.Get("code_verifier"))
	refresh, scopes := f.savedToken(t)
	assert.Equal(t, "new-refresh", refresh)
	assert.ElementsMatch(t, []string{oauth.ScopeGmailReadonly, oauth.ScopeCalendarReadonly}, scopes)
}

func TestGmailReconnectAsksForReadAccessWithoutASavedGrant(t *testing.T) {
	for _, tc := range []struct{ name, token string }{{"missing token", ""}, {"malformed token", "{"}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGmailReconnect(t, "web", "https://archive.example/")
			if tc.token == "" {
				require.NoError(t, os.Remove(oauth.TokenFilePath(f.tokensDir, reconnectAccount)))
			} else {
				f.saveToken(t, tc.token)
			}
			_, _, google := f.begin(t, "https://archive.example")
			assert.Equal(t, oauth.ScopeGmailReadonly, google.Get("scope"))
		})
	}
}

func TestGmailReconnectReturnsToARegisteredPage(t *testing.T) {
	f := newGmailReconnect(t, "web", "https://archive.example/")
	_, event, google := f.begin(t, "https://archive.example")
	assert.False(t, event.Loopback)
	assert.Equal(t, "https://archive.example/", google.Get("redirect_uri"))
}

func TestGmailReconnectKeepsTheTokenWhenSignInFails(t *testing.T) {
	for _, tc := range []struct{ name, actual, code, want string }{
		{"other account", "other@example.com", "one-time", "You signed in as other@example.com. Choose reader@example.com on Google's page."},
		{"declined", reconnectAccount, "", "Google sign-in was declined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGmailReconnect(t, "web", "https://archive.example/")
			f.actual = tc.actual
			stream, _, google := f.begin(t, "https://archive.example")
			require.Equal(t, http.StatusOK, f.post(t, mailSignInReturnPath, "", mailSignInCallbackRequest{State: google.Get("state"), Code: tc.code}))
			var event mailSignInEvent
			require.NoError(t, stream.Decode(&event))
			assert.Equal(t, mailSignInEvent{Type: "error", Error: tc.want}, event)
			refresh, _ := f.savedToken(t)
			assert.Equal(t, "revoked", refresh)
		})
	}
}

func TestGmailReconnectRefusesSourcesWithoutASignIn(t *testing.T) {
	f := newGmailReconnect(t, "web", "https://other.example/")
	status := f.post(t, gmailReconnectPath, "https://archive.example", gmailReconnectRequest{SourceID: f.source.ID})
	assert.Equal(t, http.StatusBadRequest, status, "Google would refuse an unregistered address")
	status = f.post(t, gmailReconnectPath, "", gmailReconnectRequest{SourceID: f.source.ID + 100})
	assert.Equal(t, http.StatusNotFound, status)

	st, ok := f.srv.store.(*store.Store)
	require.True(t, ok)
	imap, err := st.GetOrCreateSource("imap", "imaps://reader@imap.example.com:993")
	require.NoError(t, err)
	status = f.post(t, gmailReconnectPath, "", gmailReconnectRequest{SourceID: imap.ID})
	assert.Equal(t, http.StatusNotFound, status)
}

func TestSourceStatusNeedsSignInUntilANewTokenIsSaved(t *testing.T) {
	srv, _ := newSettingsTestServer(t, "")
	st := testutil.NewTestStore(t)
	srv.store = st
	source, err := st.GetOrCreateSource("gmail", reconnectAccount)
	require.NoError(t, err)
	tokenPath := oauth.TokenFilePath(srv.cfg.TokensDir(), reconnectAccount)
	require.NoError(t, oauth.NewTokenStore(srv.cfg.TokensDir(), config.OAuthTokenCommands{}).Write(t.Context(), reconnectAccount, []byte(`{}`)))
	savedAt := func(at time.Time) { require.NoError(t, os.Chtimes(tokenPath, at, at)) }
	savedAt(time.Now().Add(-time.Hour))

	require.NoError(t, st.RecordNotStartedSync(t.Context(), source.ID, "get token source: dial tcp: i/o timeout"))
	assert.False(t, sourceStatusFor(t, srv).NeedsSignIn, "a network failure doesn't need a sign-in")

	// What a CLI sync leaves in history; the daemon's own text is covered in cmd.
	require.NoError(t, st.RecordNotStartedSync(t.Context(), source.ID, "token for reader@example.com is expired or revoked; re-authorize with 'msgvault add-account reader@example.com --force'"))
	assert.True(t, sourceStatusFor(t, srv).NeedsSignIn)

	savedAt(time.Now().Add(time.Hour))
	assert.False(t, sourceStatusFor(t, srv).NeedsSignIn, "a token saved after the failure answers it")
	require.NoError(t, os.Remove(tokenPath))
	assert.True(t, sourceStatusFor(t, srv).NeedsSignIn)
}
