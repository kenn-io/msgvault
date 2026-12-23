package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func TestWebAuthorizationExchangesPKCEAndPreservesExistingAccess(t *testing.T) {
	assertions := assert.New(t)
	required := require.New(t)
	const email = "person@example.com"
	mgr := setupTestManager(t, []string{ScopeCardDAV, ScopeUserinfoEmail})
	mgr.config.ClientID = "previous-client"
	required.NoError(mgr.saveToken(email, &oauth2.Token{AccessToken: "old", Expiry: time.Now().Add(time.Hour)}, []string{ScopeGmailReadonly}))
	mgr.config.ClientID = "synthetic-client"
	var challenge string
	exchanges := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/profile" {
			assertions.Equal("Bearer synthetic-access", r.Header.Get("Authorization"))
			_, _ = fmt.Fprintf(w, `{"email":%q}`, email)
			return
		}
		exchanges++
		if !assertions.NoError(r.ParseForm()) {
			return
		}
		assertions.Equal("one-time-code", r.Form.Get("code"))
		assertions.Equal("https://archive.example/", r.Form.Get("redirect_uri"))
		digest := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		assertions.Equal(challenge, base64.RawURLEncoding.EncodeToString(digest[:]))
		_, _ = fmt.Fprintf(w, `{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","token_type":"Bearer","expires_in":3600,"scope":%q}`, ScopeCardDAV+" "+ScopeUserinfoEmail+" "+ScopeGmailReadonly)
	}))
	t.Cleanup(server.Close)
	mgr.config.Endpoint = oauth2.Endpoint{AuthURL: "https://accounts.example/authorize", TokenURL: server.URL + "/token", AuthStyle: oauth2.AuthStyleInParams}
	mgr.profileURL = server.URL + "/profile"
	flow, err := mgr.BeginWebAuthorization(t.Context(), email, "https://archive.example/")
	required.NoError(err)
	u, err := url.Parse(flow.URL)
	required.NoError(err)
	challenge = u.Query().Get("code_challenge")
	assertions.NotEmpty(challenge)
	assertions.Equal("S256", u.Query().Get("code_challenge_method"))
	assertions.Equal(email, u.Query().Get("login_hint"))
	required.Error(flow.Complete(t.Context(), "wrong-state", "one-time-code"))
	assertions.Zero(exchanges)
	required.NoError(flow.Complete(t.Context(), flow.State, "one-time-code"))
	assertions.Equal(1, exchanges)
	token, err := mgr.loadTokenFile(t.Context(), email)
	required.NoError(err)
	assertions.Equal("synthetic-client", token.ClientID)
	assertions.Equal("synthetic-refresh", token.RefreshToken)
	assertions.ElementsMatch([]string{ScopeCardDAV, ScopeUserinfoEmail, ScopeGmailReadonly}, mgr.GrantedScopes(t.Context(), email))
}

func TestWebAuthorizationTokenProvenance(t *testing.T) {
	const email = "person@example.com"
	for _, tc := range []struct {
		name     string
		clientID string
		scopes   []string
	}{
		{name: "legacy token"},
		{name: "unknown client with recorded scopes", scopes: []string{ScopeGmailReadonly}},
		{name: "same client", clientID: "selected-client", scopes: []string{ScopeGmailReadonly}},
		{name: "different client", clientID: "other-client", scopes: []string{ScopeGmailReadonly}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertions := assert.New(t)
			required := require.New(t)
			mgr := setupTestManager(t, []string{ScopeCardDAV, ScopeUserinfoEmail})
			mgr.config.ClientID = tc.clientID
			required.NoError(mgr.saveToken(email, &oauth2.Token{AccessToken: "synthetic-token"}, tc.scopes))
			mgr.config.ClientID = "selected-client"
			mgr.config.Endpoint.AuthURL = "https://accounts.example/authorize"
			flow, err := mgr.BeginWebAuthorization(t.Context(), email, "https://archive.example/")
			required.NoError(err)
			u, err := url.Parse(flow.URL)
			required.NoError(err)
			want := append([]string{ScopeCardDAV, ScopeUserinfoEmail}, tc.scopes...)
			assertions.ElementsMatch(want, strings.Fields(u.Query().Get("scope")))
			token, err := mgr.loadTokenFile(t.Context(), email)
			required.NoError(err)
			assertions.Equal(tc.clientID, token.ClientID)
			assertions.Equal("synthetic-token", token.AccessToken)
		})
	}
}

func TestWebAuthorizationCannotOverwriteNewerAuthorization(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%v", existing), func(t *testing.T) {
			assertions := assert.New(t)
			required := require.New(t)
			const email = "person@example.com"
			oldScopes := []string{ScopeCardDAV, ScopeUserinfoEmail, ScopeGmailReadonly}
			newScopes := append(append([]string(nil), oldScopes...), ScopeCalendarReadonly)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/profile" {
					_, _ = fmt.Fprintf(w, `{"email":%q}`, email)
					return
				}
				if !assertions.NoError(r.ParseForm()) {
					return
				}
				scopes, prefix := oldScopes, "old"
				if r.Form.Get("code") == "new" {
					scopes, prefix = newScopes, "new"
				}
				_, _ = fmt.Fprintf(w, `{"access_token":%q,"refresh_token":%q,"token_type":"Bearer","expires_in":3600,"scope":%q}`,
					prefix+"-access", prefix+"-refresh", strings.Join(scopes, " "))
			}))
			t.Cleanup(server.Close)
			mgr := setupTestManager(t, oldScopes)
			mgr.config.Endpoint = oauth2.Endpoint{AuthURL: "https://accounts.example/authorize", TokenURL: server.URL, AuthStyle: oauth2.AuthStyleInParams}
			mgr.profileURL = server.URL + "/profile"
			if existing {
				required.NoError(mgr.saveToken(email, &oauth2.Token{AccessToken: "initial-access"}, []string{ScopeGmailReadonly}))
			}
			older, err := mgr.BeginWebAuthorization(t.Context(), email, "https://archive.example/")
			required.NoError(err)
			newer, err := mgr.WithScopes(newScopes).BeginWebAuthorization(t.Context(), email, "https://archive.example/")
			required.NoError(err)
			required.NoError(newer.Complete(t.Context(), newer.State, "new"))
			before, err := mgr.loadTokenFile(t.Context(), email)
			required.NoError(err)

			required.ErrorIs(older.Complete(t.Context(), older.State, "old"), ErrTokenChanged)
			after, err := mgr.loadTokenFile(t.Context(), email)
			required.NoError(err)
			assertions.Equal(before.snapshot, after.snapshot, "keep the newer token and its Calendar permission")
		})
	}
}

// Only an explicit provider answer rejects a sign-in; other failures may pass on retry.
func TestAuthorizationProviderErrorDefaultsToUnavailable(t *testing.T) {
	cause := errors.New("provider failure")
	rejected := &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{}}
	for _, tc := range []struct {
		name        string
		err         error
		response    *http.Response
		code        string
		unavailable bool
	}{
		{name: "rejected request", err: cause, response: rejected, code: "invalid_grant"},
		{name: "rejected status without code", err: cause, response: rejected},
		{name: "provider outage", err: cause, response: &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}}, unavailable: true},
		{name: "temporarily unavailable code", err: cause, response: rejected, code: "temporarily_unavailable", unavailable: true},
		{name: "unreadable reply", err: cause, unavailable: true},
		{name: "canceled", err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := authorizationProviderError(tc.err, tc.response, tc.code)
			_, unavailable := errors.AsType[*AuthorizationUnavailableError](got)
			assert.Equal(t, tc.unavailable, unavailable)
			assert.ErrorIs(t, got, tc.err)
		})
	}
}

// A profile reply without an identity, or a failed save after Google accepted
// the sign-in, is retryable rather than a rejected authorization.
func TestWebAuthorizationRetryableCallbackFailures(t *testing.T) {
	const email = "person@example.com"
	for _, tc := range []struct {
		name, profile       string
		breakSave, loopback bool
	}{
		{name: "profile without identity", profile: `{}`},
		{name: "save failure", profile: fmt.Sprintf(`{"email":%q}`, email), breakSave: true},
		{name: "loopback save failure", profile: fmt.Sprintf(`{"email":%q}`, email), breakSave: true, loopback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			required := require.New(t)
			mgr := setupTestManager(t, []string{ScopeCardDAV, ScopeUserinfoEmail})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/profile" {
					_, _ = fmt.Fprint(w, tc.profile)
					return
				}
				_, _ = fmt.Fprintf(w, `{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","token_type":"Bearer","expires_in":3600,"scope":%q}`, ScopeCardDAV+" "+ScopeUserinfoEmail)
			}))
			t.Cleanup(server.Close)
			mgr.config.Endpoint = oauth2.Endpoint{AuthURL: "https://accounts.example/authorize", TokenURL: server.URL + "/token", AuthStyle: oauth2.AuthStyleInParams}
			mgr.profileURL = server.URL + "/profile"
			// A directory where the token file belongs makes the save fail.
			breakSave := func() {
				if tc.breakSave {
					required.NoError(os.MkdirAll(mgr.TokenPath(email), 0700))
				}
			}
			var err error
			if tc.loopback {
				mgr.browserFlowFn = func(context.Context, string, bool) (*oauth2.Token, error) {
					breakSave()
					return &oauth2.Token{AccessToken: "synthetic-access", TokenType: "Bearer", Expiry: time.Now().Add(time.Hour)}, nil
				}
				err = mgr.AuthorizePreservingGrantedScopes(t.Context(), email)
			} else {
				flow, beginErr := mgr.BeginWebAuthorization(t.Context(), email, "https://archive.example/")
				required.NoError(beginErr)
				breakSave()
				err = flow.Complete(t.Context(), flow.State, "one-time-code")
			}
			_, unavailable := errors.AsType[*AuthorizationUnavailableError](err)
			required.True(unavailable, "%v", err)
		})
	}
}

func TestRedirectForReturnsToThePageOnlyWhenTheClientAcceptsIt(t *testing.T) {
	const callback = "http://localhost:8089/callback"
	for _, tc := range []struct {
		name, page string
		web        []string // nil for a Desktop client
		want       string
		direct     bool
		wantErr    string
	}{
		{name: "desktop client on this computer", page: "http://127.0.0.1:8080/", want: "http://127.0.0.1:8080/", direct: true},
		{name: "desktop client over plain HTTP", page: "http://archive.example:8080/", want: callback},
		{name: "desktop client over HTTPS", page: "https://archive.example/", want: callback},
		{name: "desktop client over loopback HTTPS", page: "https://localhost:8443/", want: callback},
		{name: "no page", page: "/", want: callback},
		{name: "web client lists the page", page: "https://archive.example/", web: []string{callback, "https://archive.example/"}, want: "https://archive.example/", direct: true},
		{name: "web client lists only the callback", page: "https://archive.example/", web: []string{callback}, want: callback},
		{name: "web client lists a plain HTTP page", page: "http://archive.example/", web: []string{"http://archive.example/"}, wantErr: "add " + callback},
		{name: "web client lists neither", page: "https://archive.example/", web: []string{"https://other.example/"}, wantErr: "add https://archive.example/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := setupTestManager(t, Scopes)
			mgr.webRedirectURIs = tc.web
			got, direct, err := mgr.RedirectFor(tc.page)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.direct, direct)
		})
	}
}

func TestServeLoopbackCallbackPassesOnGoogleAnswer(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	mgr := setupTestManager(t, Scopes)
	mgr.callbackAddress, mgr.callbackListener = address, listener
	var got [][2]string
	stop, err := mgr.ServeLoopbackCallback(t.Context(), func(state, code string) bool {
		got = append(got, [2]string{state, code})
		return state == "waiting"
	})
	require.NoError(t, err)
	status := func(query string) int {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+"/callback?"+query, nil)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode
	}
	assert.Equal(t, http.StatusBadRequest, status("state=finished&code=stale"), "an old page must not disturb the waiting sign-in")
	assert.Equal(t, http.StatusOK, status("state=waiting&code=one-time"))
	assert.Equal(t, http.StatusOK, status("state=waiting&error=access_denied"))
	stop()
	assert.Equal(t, [][2]string{{"finished", "stale"}, {"waiting", "one-time"}, {"waiting", ""}}, got)
	again, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", address)
	require.NoError(t, err, "stop releases the port")
	require.NoError(t, again.Close())
}
