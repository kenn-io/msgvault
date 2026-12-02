package oauth

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"golang.org/x/oauth2"
)

func setupTestManager(t *testing.T, scopes []string) *Manager {
	t.Helper()
	dir := t.TempDir()
	tokensDir := filepath.Join(dir, "tokens")
	require.NoError(t, os.MkdirAll(tokensDir, 0700))
	return &Manager{
		config:     &oauth2.Config{Scopes: scopes},
		tokensDir:  tokensDir,
		tokenStore: NewTokenStore(tokensDir, config.OAuthTokenCommands{}),
		logger:     slog.Default(),
	}
}

func writeTokenFile(t *testing.T, mgr *Manager, email string, token oauth2.Token, scopes []string) {
	t.Helper()
	tf := tokenFile{
		Token:  token,
		Scopes: scopes,
	}
	data, err := json.Marshal(tf)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(mgr.tokensDir, email+".json"), data, 0600))
}

func writeLegacyTokenFile(t *testing.T, mgr *Manager, email string, token oauth2.Token) {
	t.Helper()
	data, err := json.Marshal(token)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(mgr.tokensDir, email+".json"), data, 0600))
}

var testToken = oauth2.Token{AccessToken: "test", TokenType: "Bearer"}

func callbackAddressFor(t *testing.T, listener net.Listener) string {
	t.Helper()
	addr, ok := listener.Addr().(*net.TCPAddr)
	require.True(t, ok, "listener address must be TCP")
	return net.JoinHostPort("localhost", strconv.Itoa(addr.Port))
}

// assertNoSend is a test helper to assert that a channel remains empty.
// Uses a 100ms timeout to balance between flakiness on slow CI and detection
// of late asynchronous sends.
func assertNoSend[T any](t *testing.T, ch <-chan T, chanName string) {
	t.Helper()
	const noSendTimeout = 100 * time.Millisecond
	select {
	case v := <-ch:
		assert.Failf(t, "unexpected value", "unexpected value on %s: %v", chanName, v)
	case <-time.After(noSendTimeout): //nolint:kennlint // deadlinetest: absence check: callers assert nothing sends on the channel
		// expected: no value arrived
	}
}

func TestHasScope(t *testing.T) {
	mgr := setupTestManager(t, Scopes)

	writeTokenFile(t, mgr, "test@gmail.com", testToken, []string{
		"https://www.googleapis.com/auth/gmail.readonly",
		"https://www.googleapis.com/auth/gmail.modify",
	})

	// Has a scope that was saved
	assert.True(t, mgr.HasScope(t.Context(), "test@gmail.com", "https://www.googleapis.com/auth/gmail.readonly"),
		"expected HasScope to return true for gmail.readonly")

	// Does not have deletion scope
	assert.False(t, mgr.HasScope(t.Context(), "test@gmail.com", "https://mail.google.com/"),
		"expected HasScope to return false for mail.google.com")

	// Non-existent account
	assert.False(t, mgr.HasScope(t.Context(), "missing@gmail.com", "https://www.googleapis.com/auth/gmail.readonly"),
		"expected HasScope to return false for missing account")
}

func TestTokenFileScopesRoundTrip(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	mgr := setupTestManager(t, ScopesDeletion)

	token := &oauth2.Token{
		AccessToken:  "access",
		RefreshToken: "refresh",
		TokenType:    "Bearer",
	}

	require.NoError(mgr.saveToken("test@gmail.com", token, ScopesDeletion))

	// Load and verify scopes were saved
	tf, err := mgr.loadTokenFile(t.Context(), "test@gmail.com")
	require.NoError(err)

	require.Len(tf.Scopes, 1, "expected ScopesDeletion")
	assert.Equal("https://mail.google.com/", tf.Scopes[0], "scopes[0]")

	// The context-aware read retains token fields.
	loaded, err := mgr.loadTokenFile(t.Context(), "test@gmail.com")
	require.NoError(err)
	assert.Equal("access", loaded.AccessToken, "access token")
}

func TestSaveToken_OverwriteExisting(t *testing.T) {
	require := require.New(t)
	mgr := setupTestManager(t, Scopes)

	token1 := &oauth2.Token{
		AccessToken:  "first",
		RefreshToken: "refresh1",
		TokenType:    "Bearer",
	}
	require.NoError(mgr.saveToken("test@gmail.com", token1, Scopes))

	// Save again with a different access token — must overwrite (not fail).
	token2 := &oauth2.Token{
		AccessToken:  "second",
		RefreshToken: "refresh2",
		TokenType:    "Bearer",
	}
	require.NoError(mgr.saveToken("test@gmail.com", token2, Scopes),
		"second saveToken should overwrite existing file")

	loaded, err := mgr.loadTokenFile(t.Context(), "test@gmail.com")
	require.NoError(err)
	assert.Equal(t, "second", loaded.AccessToken, "access token after overwrite")
}

func TestHasScope_LegacyToken(t *testing.T) {
	mgr := setupTestManager(t, Scopes)

	writeLegacyTokenFile(t, mgr, "legacy@gmail.com", testToken)

	assert.False(t, mgr.HasScope(t.Context(), "legacy@gmail.com", "https://www.googleapis.com/auth/gmail.readonly"),
		"expected HasScope to return false for legacy token")
}

func TestHasScopeMetadata(t *testing.T) {
	mgr := setupTestManager(t, Scopes)

	writeTokenFile(t, mgr, "scoped@gmail.com", testToken, []string{
		"https://www.googleapis.com/auth/gmail.readonly",
	})
	writeLegacyTokenFile(t, mgr, "legacy@gmail.com", testToken)
	require.NoError(t, os.WriteFile(filepath.Join(mgr.tokensDir, "corrupt@gmail.com.json"), []byte("not json"), 0600))

	tests := []struct {
		name  string
		email string
		want  bool
	}{
		{"valid scoped token", "scoped@gmail.com", true},
		{"legacy token", "legacy@gmail.com", false},
		{"missing token", "missing@gmail.com", false},
		{"corrupt token file", "corrupt@gmail.com", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mgr.HasScopeMetadata(t.Context(), tt.email)
			assert.Equal(t, tt.want, got, "HasScopeMetadata(%q)", tt.email)
		})
	}
}

func TestShellQuote(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"/path/to/file", "'/path/to/file'"},
		{"/path with spaces/file", "'/path with spaces/file'"},
		{"/path/with'quote/file", "'/path/with'\\''quote/file'"},
		{"simple", "'simple'"},
		{"", "''"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := shellQuote(tt.input)
			assert.Equal(t, tt.want, got, "shellQuote(%q)", tt.input)
		})
	}
}

func TestSanitizeEmail(t *testing.T) {
	tests := []struct {
		email string
		want  string
	}{
		{"user@gmail.com", "user@gmail.com"},
		{"user/slash@gmail.com", "user_slash@gmail.com"},
		{"user\\backslash@gmail.com", "user_backslash@gmail.com"},
		{"user..dots@gmail.com", "user_dots@gmail.com"},
		{"../../../etc/passwd", "______etc_passwd"},
	}

	for _, tt := range tests {
		t.Run(tt.email, func(t *testing.T) {
			got := sanitizeEmail(tt.email)
			assert.Equal(t, tt.want, got, "sanitizeEmail(%q)", tt.email)
		})
	}
}

func TestTokenPath_SymlinkEscape(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	// This test verifies that symlinks inside tokensDir cannot be used
	// to write tokens outside the tokens directory.
	//
	// Attack scenario:
	// 1. Attacker creates symlink: tokensDir/evil.json -> /tmp/outside/evil.json
	// 2. saveToken("evil", ...) would follow the symlink and write outside tokensDir
	// 3. The fix should detect this and use a hash-based fallback path

	dir := t.TempDir()
	tokensDir := filepath.Join(dir, "tokens")
	outsideDir := filepath.Join(dir, "outside")

	require.NoError(os.MkdirAll(tokensDir, 0700))
	require.NoError(os.MkdirAll(outsideDir, 0700))

	// Create a symlink inside tokensDir that points outside
	symlinkPath := filepath.Join(tokensDir, "evil.json")
	outsideTarget := filepath.Join(outsideDir, "evil.json")
	if err := os.Symlink(outsideTarget, symlinkPath); err != nil {
		t.Skipf("cannot create symlink (may require admin on Windows): %v", err)
	}

	mgr := &Manager{
		config:     &oauth2.Config{Scopes: Scopes},
		tokensDir:  tokensDir,
		tokenStore: NewTokenStore(tokensDir, config.OAuthTokenCommands{}),
	}

	// Get the token path for "evil" - this should NOT return the symlink path
	// because following it would write outside tokensDir
	gotPath := mgr.tokenPath("evil")

	// The path should NOT be the symlink (which would write outside tokensDir)
	assert.NotEqual(symlinkPath, gotPath,
		"tokenPath returned symlink path %q, should use hash-based fallback to prevent escape", gotPath)

	// Verify the returned path is exactly the expected hash-based fallback
	expectedPath := filepath.Join(tokensDir, fmt.Sprintf("%x.json", sha256.Sum256([]byte("evil"))))
	assert.Equal(expectedPath, gotPath, "tokenPath should match hash-based fallback")
}

func TestHasPathPrefix(t *testing.T) {
	tests := []struct {
		name string
		path string
		dir  string
		want bool
	}{
		{"child path", "/a/b/c", "/a/b", true},
		{"exact match", "/a/b", "/a/b", true},
		{"prefix attack", "/a/b-evil/c", "/a/b", false},
		{"sibling", "/a/c", "/a/b", false},
		{"parent escape", "/a", "/a/b", false},
		{"root dir child", "/foo", "/", true},
		{"root dir exact", "/", "/", true},
		{"unrelated", "/x/y", "/a/b", false},
		{"dotdot prefix child", "/a/b/..backup", "/a/b", true},
	}

	// Add Windows drive-root cases when running on Windows.
	if runtime.GOOS == "windows" {
		vol := filepath.VolumeName(os.TempDir())
		root := vol + string(filepath.Separator)
		tests = append(tests,
			struct {
				name string
				path string
				dir  string
				want bool
			}{"windows drive root exact", root, root, true},
			struct {
				name string
				path string
				dir  string
				want bool
			}{"windows drive root child", root + "Users", root, true},
		)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := hasPathPrefix(tt.path, tt.dir)
			assert.Equal(t, tt.want, got, "hasPathPrefix(%q, %q)", tt.path, tt.dir)
		})
	}
}

func TestParseClientSecrets(t *testing.T) {
	// Valid Desktop application credentials
	validDesktop := `{
		"installed": {
			"client_id": "123.apps.googleusercontent.com",
			"client_secret": "secret",
			"auth_uri": "https://accounts.google.com/o/oauth2/auth",
			"token_uri": "https://oauth2.googleapis.com/token",
			"redirect_uris": ["http://localhost"]
		}
	}`

	// Valid Web application credentials
	validWeb := `{
		"web": {
			"client_id": "123.apps.googleusercontent.com",
			"client_secret": "secret",
			"auth_uri": "https://accounts.google.com/o/oauth2/auth",
			"token_uri": "https://oauth2.googleapis.com/token",
			"redirect_uris": ["http://localhost:8080/callback"]
		}
	}`

	// TV/device client (no redirect_uris in installed)
	tvClient := `{
		"installed": {
			"client_id": "123.apps.googleusercontent.com",
			"client_secret": "secret",
			"auth_uri": "https://accounts.google.com/o/oauth2/auth",
			"token_uri": "https://oauth2.googleapis.com/token"
		}
	}`

	// Web client missing redirect_uris
	webNoRedirects := `{
		"web": {
			"client_id": "123.apps.googleusercontent.com",
			"client_secret": "secret",
			"auth_uri": "https://accounts.google.com/o/oauth2/auth",
			"token_uri": "https://oauth2.googleapis.com/token"
		}
	}`

	// Malformed JSON
	malformedJSON := `{not valid json`

	tests := []struct {
		name    string
		data    string
		wantErr string
	}{
		{
			name:    "valid desktop client",
			data:    validDesktop,
			wantErr: "",
		},
		{
			name:    "valid web client",
			data:    validWeb,
			wantErr: "",
		},
		{
			name:    "TV/device client rejected",
			data:    tvClient,
			wantErr: "missing redirect_uris",
		},
		{
			name:    "web client without redirect_uris rejected",
			data:    webNoRedirects,
			wantErr: "missing redirect_uris",
		},
		{
			name:    "malformed JSON",
			data:    malformedJSON,
			wantErr: "invalid character",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := parseClientSecrets([]byte(tt.data), Scopes)
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}

func TestNewCallbackHandler(t *testing.T) {
	mgr := setupTestManager(t, Scopes)

	tests := []struct {
		name             string
		queryState       string
		expectedState    string
		queryCode        string
		wantStatusCode   int
		wantBodyContains string
		wantCode         string
		wantErr          string
	}{
		{
			name:             "success",
			queryState:       "valid-state",
			expectedState:    "valid-state",
			queryCode:        "auth-code-123",
			wantStatusCode:   http.StatusOK,
			wantBodyContains: "Authorization successful",
			wantCode:         "auth-code-123",
		},
		{
			name:             "state mismatch",
			queryState:       "wrong-state",
			expectedState:    "expected-state",
			queryCode:        "auth-code-123",
			wantStatusCode:   http.StatusOK,
			wantBodyContains: "state mismatch",
			wantErr:          "state mismatch: possible CSRF attack",
		},
		{
			name:             "missing code",
			queryState:       "valid-state",
			expectedState:    "valid-state",
			queryCode:        "",
			wantStatusCode:   http.StatusOK,
			wantBodyContains: "no authorization code",
			wantErr:          "no code in callback",
		},
		{
			name:             "empty state",
			queryState:       "",
			expectedState:    "expected-state",
			queryCode:        "auth-code-123",
			wantStatusCode:   http.StatusOK,
			wantBodyContains: "state mismatch",
			wantErr:          "state mismatch: possible CSRF attack",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			codeChan := make(chan string, 1)
			errChan := make(chan error, 1)

			handler := mgr.newCallbackHandler(tt.expectedState, codeChan, errChan)

			url := "/callback?state=" + tt.queryState
			if tt.queryCode != "" {
				url += "&code=" + tt.queryCode
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
			rec := httptest.NewRecorder()

			handler(rec, req)

			assert.Equal(tt.wantStatusCode, rec.Code, "status code")

			body := rec.Body.String()
			if tt.wantBodyContains != "" {
				assert.Contains(body, tt.wantBodyContains, "body")
			}

			// Check for expected code on success
			if tt.wantCode != "" {
				select {
				case code := <-codeChan:
					assert.Equal(tt.wantCode, code, "code")
				default:
					assert.Fail("expected code on codeChan, got nothing")
				}
			} else {
				assertNoSend(t, codeChan, "codeChan")
			}

			// Check for expected error
			if tt.wantErr != "" {
				select {
				case err := <-errChan:
					assert.Equal(tt.wantErr, err.Error(), "error")
				default:
					assert.Fail("expected error on errChan, got nothing")
				}
			} else {
				assertNoSend(t, errChan, "errChan")
			}
		})
	}
}

func TestBrowserFlowPresentsURLToHandler(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "localhost:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	mgr, err := NewManagerFromClientJSON([]byte(`{"installed":{"client_id":"client","client_secret":"secret","redirect_uris":["http://localhost"]}}`), t.TempDir(), config.OAuthTokenCommands{}, nil, Scopes)
	require.NoError(t, err)
	mgr.callbackAddress = callbackAddressFor(t, listener)
	mgr.callbackListener = listener
	wantErr := errors.New("stop after presenting URL")
	called := false
	mgr = mgr.WithAuthURLHandler(func(_ context.Context, _ string) error {
		called = true
		return wantErr
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = mgr.browserFlow(ctx, "person@example.com", true)
	assert.True(t, called)
	assert.ErrorIs(t, err, wantErr)
}

func TestBrowserFlowUsesFixedCallbackWithPKCE(t *testing.T) {
	for _, tc := range []struct {
		kind              string
		registersCallback bool
	}{
		{"installed", false},
		{"web", true},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			assertions := assert.New(t)
			required := require.New(t)
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "localhost:0")
			required.NoError(err)
			t.Cleanup(func() { _ = listener.Close() })
			callbackAddress := callbackAddressFor(t, listener)
			wantRedirectURI := "http://" + callbackAddress + "/callback"
			redirects := []string{"http://localhost"}
			if tc.registersCallback {
				redirects = []string{"https://archive.example/", wantRedirectURI}
			}
			redirectsJSON, err := json.Marshal(redirects)
			required.NoError(err)

			var exchanged url.Values
			tokenEndpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !assertions.NoError(r.ParseForm()) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				exchanged = r.Form
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"access_token":"synthetic-access","token_type":"Bearer","expires_in":3600}`)
			}))
			t.Cleanup(tokenEndpoint.Close)

			secretsPath := filepath.Join(t.TempDir(), "client.json")
			secrets := fmt.Sprintf(`{%q:{"client_id":"synthetic-client","client_secret":"synthetic-secret","redirect_uris":%s}}`, tc.kind, redirectsJSON)
			required.NoError(os.WriteFile(secretsPath, []byte(secrets), 0600))
			mgr, err := NewManagerWithCredentials(t.Context(), config.OAuthApp{ClientSecrets: secretsPath}, t.TempDir(), config.OAuthTokenCommands{}, nil, Scopes)
			required.NoError(err)
			mgr.callbackAddress = callbackAddress
			mgr.callbackListener = listener
			mgr.config.Endpoint = oauth2.Endpoint{
				AuthURL:   "https://accounts.example/authorize",
				TokenURL:  tokenEndpoint.URL,
				AuthStyle: oauth2.AuthStyleInParams,
			}

			readOutput, writeOutput, err := os.Pipe()
			required.NoError(err)
			oldStdout := os.Stdout
			os.Stdout = writeOutput
			t.Cleanup(func() {
				os.Stdout = oldStdout
				_ = writeOutput.Close()
				_ = readOutput.Close()
			})

			result := make(chan error, 1)
			go func() {
				_, flowErr := mgr.browserFlow(t.Context(), "person@example.com", false)
				result <- flowErr
			}()

			authorizationURL := make(chan string, 1)
			go func() {
				scanner := bufio.NewScanner(readOutput)
				for scanner.Scan() {
					line := strings.TrimSpace(scanner.Text())
					if strings.HasPrefix(line, "https://accounts.example/authorize?") {
						authorizationURL <- line
						return
					}
				}
			}()

			var rawURL string
			select {
			case rawURL = <-authorizationURL:
			case err := <-result:
				required.NoError(err)
			case <-time.After(5 * time.Second):
				required.FailNow("terminal authorization did not publish a callback URL")
			}

			authURL, err := url.Parse(rawURL)
			required.NoError(err)
			redirectURI := authURL.Query().Get("redirect_uri")
			redirect, err := url.Parse(redirectURI)
			required.NoError(err)
			assertions.Equal(wantRedirectURI, redirectURI)
			assertions.Equal("S256", authURL.Query().Get("code_challenge_method"))
			challenge := authURL.Query().Get("code_challenge")
			required.NotEmpty(challenge)

			callback := *redirect
			query := callback.Query()
			query.Set("state", authURL.Query().Get("state"))
			query.Set("code", "one-time-code")
			callback.RawQuery = query.Encode()
			response, err := http.Get(callback.String()) //nolint:noctx // callback is the loopback listener created by this test.
			required.NoError(err)
			_ = response.Body.Close()
			assertions.Equal(http.StatusOK, response.StatusCode)

			select {
			case err := <-result:
				required.NoError(err)
			case <-time.After(5 * time.Second):
				required.FailNow("terminal authorization did not exchange the callback code")
			}

			assertions.Equal("one-time-code", exchanged.Get("code"))
			assertions.Equal(redirectURI, exchanged.Get("redirect_uri"))
			verifier := exchanged.Get("code_verifier")
			required.NotEmpty(verifier)
			digest := sha256.Sum256([]byte(verifier))
			assertions.Equal(challenge, base64.RawURLEncoding.EncodeToString(digest[:]))
		})
	}
}

func TestBrowserFlowRejectsUnusableCallbackBeforePrintingURL(t *testing.T) {
	for _, tc := range []struct {
		name, kind, redirect, wantErr string
		occupyPort                    bool
	}{
		{"unregistered web callback", "web", "https://archive.example/", "register http://localhost:8089/callback", false},
		{"different loopback host", "web", "http://127.0.0.1:8089/callback", "register http://localhost:8089/callback", false},
		{"busy port", "installed", "http://localhost", "listen for OAuth callback", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			required := require.New(t)
			secretsPath := filepath.Join(t.TempDir(), "client.json")
			secrets := fmt.Sprintf(`{%q:{"client_id":"synthetic-client","redirect_uris":[%q]}}`, tc.kind, tc.redirect)
			required.NoError(os.WriteFile(secretsPath, []byte(secrets), 0600))
			mgr, err := NewManagerWithCredentials(t.Context(), config.OAuthApp{ClientSecrets: secretsPath}, t.TempDir(), config.OAuthTokenCommands{}, nil, Scopes)
			required.NoError(err)
			// The Web-client cases fail before listening and keep the production
			// callback, whose URL is the registration users are told to add.
			if tc.occupyPort {
				listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "localhost:0")
				required.NoError(err)
				t.Cleanup(func() { _ = listener.Close() })
				mgr.callbackAddress = callbackAddressFor(t, listener)
			}
			output, err := os.CreateTemp(t.TempDir(), "stdout")
			required.NoError(err)
			oldStdout := os.Stdout
			os.Stdout = output
			t.Cleanup(func() {
				os.Stdout = oldStdout
				_ = output.Close()
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err = mgr.AuthorizeManual(ctx, "person@example.com")
			required.ErrorContains(err, tc.wantErr)
			printed, err := os.ReadFile(output.Name())
			required.NoError(err)
			assert.Empty(t, string(printed))
		})
	}
}

// TestAuthorize_SavesUnderOriginalIdentifier exercises the real
// authorize() method end-to-end (with injected browserFlow and
// profile server) to verify the token is saved under the original
// user-supplied identifier, not the canonical email returned by
// the Gmail profile API.
//
// Regression: a previous version saved under canonicalEmail, which
// broke HasToken/TokenSource lookups elsewhere in the app.
func TestAuthorize_SavesUnderOriginalIdentifier(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	const canonicalEmail = "firstlast@gmail.com"

	// Mock Gmail profile endpoint returning the canonical address.
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w,
				`{"emailAddress": %q}`, canonicalEmail)
		}))
	defer srv.Close()

	fakeToken := &oauth2.Token{
		AccessToken: "test-access-token",
		TokenType:   "Bearer",
		Expiry:      time.Now().Add(time.Hour),
	}

	mgr := setupTestManager(t, Scopes)
	mgr.profileURL = srv.URL
	mgr.browserFlowFn = func(
		_ context.Context, _ string, _ bool,
	) (*oauth2.Token, error) {
		return fakeToken, nil
	}

	inputEmail := "first.last@gmail.com"
	require.NoError(mgr.Authorize(t.Context(), inputEmail), "Authorize")

	// Token must be loadable under the original identifier.
	loaded, err := mgr.loadTokenFile(t.Context(), inputEmail)
	require.NoError(err, "loadToken(%q)", inputEmail)
	assert.Equal("test-access-token", loaded.AccessToken, "access token")

	// Token must NOT exist under the canonical email.
	_, err = mgr.loadTokenFile(t.Context(), canonicalEmail)
	assert.Error(err, "token should NOT exist under canonical %q", canonicalEmail)
}

func TestAuthorize_CalendarOnlyUsesCalendarProfileID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Equal("Bearer calendar-token", r.Header.Get("Authorization"), "Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"id":"user@gmail.com"}`)
		}))
	defer srv.Close()

	mgr := setupTestManager(t, ScopesCalendar)
	mgr.profileURL = srv.URL
	mgr.browserFlowFn = func(
		_ context.Context, _ string, _ bool,
	) (*oauth2.Token, error) {
		return &oauth2.Token{
			AccessToken: "calendar-token",
			TokenType:   "Bearer",
			Expiry:      time.Now().Add(time.Hour),
		}, nil
	}

	require.NoError(mgr.Authorize(t.Context(), "user@gmail.com"), "Authorize")

	loaded, err := mgr.loadTokenFile(t.Context(), "user@gmail.com")
	require.NoError(err, "loadTokenFile")
	assert.Equal("calendar-token", loaded.AccessToken, "access token")
	assert.ElementsMatch(ScopesCalendar, loaded.Scopes, "saved scopes")
}

func TestAuthorize_SavesActualGrantedScopesFromTokenResponse(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"emailAddress":"user@gmail.com"}`)
		}))
	defer srv.Close()

	granted := append(append([]string{}, ScopesGmailCalendar...), "openid")
	mgr := setupTestManager(t, ScopesGmailCalendar)
	mgr.profileURL = srv.URL
	mgr.browserFlowFn = func(
		_ context.Context, _ string, _ bool,
	) (*oauth2.Token, error) {
		return (&oauth2.Token{
			AccessToken: "actual-scope-token",
			TokenType:   "Bearer",
			Expiry:      time.Now().Add(time.Hour),
		}).WithExtra(map[string]any{"scope": strings.Join(granted, " ")}), nil
	}

	require.NoError(mgr.Authorize(t.Context(), "user@gmail.com"), "Authorize")

	loaded, err := mgr.loadTokenFile(t.Context(), "user@gmail.com")
	require.NoError(err, "loadTokenFile")
	assert.Equal("actual-scope-token", loaded.AccessToken, "access token")
	assert.ElementsMatch(granted, loaded.Scopes, "saved scopes")
}

func TestAuthorize_RejectsMissingGrantedScopeWithoutOverwritingToken(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"emailAddress":"user@gmail.com"}`)
		}))
	defer srv.Close()

	mgr := setupTestManager(t, ScopesGmailCalendar)
	require.NoError(mgr.saveToken("user@gmail.com", &oauth2.Token{
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		TokenType:    "Bearer",
	}, Scopes), "seed existing token")
	mgr.profileURL = srv.URL
	mgr.browserFlowFn = func(
		_ context.Context, _ string, _ bool,
	) (*oauth2.Token, error) {
		return (&oauth2.Token{
			AccessToken:  "missing-calendar",
			RefreshToken: "new-refresh",
			TokenType:    "Bearer",
			Expiry:       time.Now().Add(time.Hour),
		}).WithExtra(map[string]any{"scope": strings.Join(Scopes, " ")}), nil
	}

	err := mgr.Authorize(t.Context(), "user@gmail.com")
	require.Error(err, "Authorize should reject a token missing calendar.readonly")
	require.ErrorContains(err, ScopeCalendarReadonly)

	loaded, loadErr := mgr.loadTokenFile(t.Context(), "user@gmail.com")
	require.NoError(loadErr, "loadTokenFile")
	assert.Equal("old-access", loaded.AccessToken, "existing token must not be overwritten")
	assert.ElementsMatch(Scopes, loaded.Scopes, "existing scopes must be preserved")
}

func TestAuthorizeManualPreservingGrantedScopesRejectsTokenMissingPreservedScope(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"emailAddress":"user@gmail.com"}`)
		}))
	defer srv.Close()

	existingScopes := append(append([]string{}, Scopes...), ScopeCalendarReadonly)
	mgr := setupTestManager(t, Scopes)
	require.NoError(mgr.saveToken("user@gmail.com", &oauth2.Token{
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		TokenType:    "Bearer",
	}, existingScopes), "seed existing token")
	mgr.profileURL = srv.URL
	mgr.browserFlowFn = func(
		_ context.Context, _ string, _ bool,
	) (*oauth2.Token, error) {
		return (&oauth2.Token{
			AccessToken:  "gmail-only",
			RefreshToken: "new-refresh",
			TokenType:    "Bearer",
			Expiry:       time.Now().Add(time.Hour),
		}).WithExtra(map[string]any{"scope": strings.Join(Scopes, " ")}), nil
	}

	err := mgr.AuthorizeManualPreservingGrantedScopes(t.Context(), "user@gmail.com")
	require.Error(err)
	require.ErrorContains(err, ScopeCalendarReadonly)

	loaded, loadErr := mgr.loadTokenFile(t.Context(), "user@gmail.com")
	require.NoError(loadErr, "loadTokenFile")
	assert.Equal("old-access", loaded.AccessToken, "existing token must not be overwritten")
	assert.ElementsMatch(existingScopes, loaded.Scopes, "existing scopes must be preserved")
}

// TestAuthorizePreservingGrantedScopesRejectsTokenMissingPreservedScope is the
// browser twin of the manual test above: the sync preflight uses the browser
// flow, and it must reject a re-consent that drops a previously granted scope
// so preserved grants (Calendar, permanent-delete) are never silently lost.
func TestAuthorizePreservingGrantedScopesRejectsTokenMissingPreservedScope(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"emailAddress":"user@gmail.com"}`)
		}))
	defer srv.Close()

	existingScopes := append(append([]string{}, Scopes...), ScopeCalendarReadonly)
	mgr := setupTestManager(t, Scopes)
	require.NoError(mgr.saveToken("user@gmail.com", &oauth2.Token{
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		TokenType:    "Bearer",
	}, existingScopes), "seed existing token")
	mgr.profileURL = srv.URL
	mgr.browserFlowFn = func(
		_ context.Context, _ string, _ bool,
	) (*oauth2.Token, error) {
		return (&oauth2.Token{
			AccessToken:  "gmail-only",
			RefreshToken: "new-refresh",
			TokenType:    "Bearer",
			Expiry:       time.Now().Add(time.Hour),
		}).WithExtra(map[string]any{"scope": strings.Join(Scopes, " ")}), nil
	}

	err := mgr.AuthorizePreservingGrantedScopes(t.Context(), "user@gmail.com")
	require.Error(err)
	require.ErrorContains(err, ScopeCalendarReadonly)

	loaded, loadErr := mgr.loadTokenFile(t.Context(), "user@gmail.com")
	require.NoError(loadErr, "loadTokenFile")
	assert.Equal("old-access", loaded.AccessToken, "existing token must not be overwritten")
	assert.ElementsMatch(existingScopes, loaded.Scopes, "existing scopes must be preserved")
}

func TestPreserveScopesForEquivalentGmailAddress(t *testing.T) {
	mgr := setupTestManager(t, Scopes)
	require.NoError(t, mgr.saveToken("reader@gmail.com", &oauth2.Token{AccessToken: "old", RefreshToken: "refresh"}, []string{ScopeCalendarReadonly}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"emailAddress":"reader@gmail.com"}`)
	}))
	defer srv.Close()
	mgr.profileURL = srv.URL
	mgr.browserFlowFn = func(context.Context, string, bool) (*oauth2.Token, error) {
		return (&oauth2.Token{AccessToken: "new", RefreshToken: "refresh"}).WithExtra(map[string]any{"scope": strings.Join(Scopes, " ")}), nil
	}
	err := mgr.AuthorizePreservingGrantedScopes(t.Context(), "r.eader@gmail.com")
	require.ErrorContains(t, err, ScopeCalendarReadonly)
}

// saveToken seeds OAuth fixtures without a pending authorization or refresh.
func (m *Manager) saveToken(email string, token *oauth2.Token, scopes []string) error {
	return m.saveTokenComparedContext(context.Background(), email, token, scopes, nil)
}

func TestTerminalAuthorizationCannotOverwriteNewerAuthorization(t *testing.T) {
	for _, mode := range []string{"browser", "manual", "preserve-browser", "preserve-manual"} {
		t.Run(mode, func(t *testing.T) {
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
				_, _ = fmt.Fprintf(w, `{"access_token":"new-access","refresh_token":"new-refresh","token_type":"Bearer","expires_in":3600,"scope":%q}`, strings.Join(newScopes, " "))
			}))
			t.Cleanup(server.Close)
			mgr := setupTestManager(t, oldScopes)
			mgr.config.Endpoint = oauth2.Endpoint{AuthURL: "https://accounts.example/authorize", TokenURL: server.URL, AuthStyle: oauth2.AuthStyleInParams}
			mgr.profileURL = server.URL + "/profile"
			required.NoError(mgr.saveToken(email, &oauth2.Token{AccessToken: "initial-access"}, []string{ScopeGmailReadonly}))
			newer, err := mgr.WithScopes(newScopes).BeginWebAuthorization(t.Context(), email, "https://archive.example/")
			required.NoError(err)
			// A browser wait lets another sign-in complete before the CLI returns.
			mgr.browserFlowFn = func(ctx context.Context, _ string, _ bool) (*oauth2.Token, error) {
				if err := newer.Complete(ctx, newer.State, "new"); err != nil {
					return nil, err
				}
				return (&oauth2.Token{AccessToken: "old-access", RefreshToken: "old-refresh"}).WithExtra(map[string]any{"scope": strings.Join(oldScopes, " ")}), nil
			}
			switch mode {
			case "browser":
				err = mgr.Authorize(t.Context(), email)
			case "manual":
				err = mgr.AuthorizeManual(t.Context(), email)
			case "preserve-browser":
				err = mgr.AuthorizePreservingGrantedScopes(t.Context(), email)
			case "preserve-manual":
				err = mgr.AuthorizeManualPreservingGrantedScopes(t.Context(), email)
			}
			required.ErrorIs(err, ErrTokenChanged)
			saved, err := mgr.loadTokenFile(t.Context(), email)
			required.NoError(err)
			assertions.Equal("new-refresh", saved.RefreshToken)
			assertions.ElementsMatch(newScopes, saved.Scopes)
		})
	}
}

// TestAuthorize_RejectsMismatch verifies that authorize() rejects
// tokens where the profile email is for a different account and
// does NOT persist a token file.
func TestAuthorize_RejectsMismatch(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w,
				`{"emailAddress": "wrong@gmail.com"}`)
		}))
	defer srv.Close()

	mgr := setupTestManager(t, Scopes)
	mgr.profileURL = srv.URL
	mgr.browserFlowFn = func(
		_ context.Context, _ string, _ bool,
	) (*oauth2.Token, error) {
		return &oauth2.Token{
			AccessToken: "test",
			TokenType:   "Bearer",
			Expiry:      time.Now().Add(time.Hour),
		}, nil
	}

	err := mgr.Authorize(t.Context(), "expected@gmail.com")
	require.Error(err, "expected error for mismatched email")

	var mismatch *TokenMismatchError
	require.ErrorAs(err, &mismatch,
		"expected TokenMismatchError, got %T: %v", err, err)
	assert.Equal("expected@gmail.com", mismatch.Expected, "Expected")
	assert.Equal("wrong@gmail.com", mismatch.Actual, "Actual")

	// No token should have been saved under either address.
	_, loadErr := mgr.loadTokenFile(t.Context(), "expected@gmail.com")
	require.Error(loadErr, "token should NOT be saved under expected address")
	_, loadErr = mgr.loadTokenFile(t.Context(), "wrong@gmail.com")
	assert.Error(loadErr, "token should NOT be saved under profile address")
}

// TestAuthorize_WorkspaceAliasMismatch verifies that a Workspace
// account where the profile returns a different local part on the
// same domain is rejected (we can't verify aliases without admin
// API access, so we reject to prevent token pollution).
func TestAuthorize_WorkspaceAliasMismatch(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w,
				`{"emailAddress": "primary@company.example"}`)
		}))
	defer srv.Close()

	mgr := setupTestManager(t, Scopes)
	mgr.profileURL = srv.URL
	mgr.browserFlowFn = func(
		_ context.Context, _ string, _ bool,
	) (*oauth2.Token, error) {
		return &oauth2.Token{
			AccessToken: "ws-token",
			TokenType:   "Bearer",
			Expiry:      time.Now().Add(time.Hour),
		}, nil
	}

	err := mgr.Authorize(t.Context(), "alias@company.example")
	require.Error(err, "expected error for Workspace alias mismatch")

	var mismatch *TokenMismatchError
	require.ErrorAs(err, &mismatch,
		"expected TokenMismatchError, got %T: %v", err, err)
	assert.Equal("primary@company.example", mismatch.Actual, "Actual")

	// No token should exist under either address.
	_, loadErr := mgr.loadTokenFile(t.Context(), "alias@company.example")
	require.Error(loadErr, "token should NOT be saved under alias address")
	_, loadErr = mgr.loadTokenFile(t.Context(), "primary@company.example")
	assert.Error(loadErr, "token should NOT be saved under primary address")
}

// TestAuthorize_CrossDomainReject verifies that entirely different
// domains are rejected even for Workspace accounts.
func TestAuthorize_CrossDomainReject(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w,
				`{"emailAddress": "user@other.com"}`)
		}))
	defer srv.Close()

	mgr := setupTestManager(t, Scopes)
	mgr.profileURL = srv.URL
	mgr.browserFlowFn = func(
		_ context.Context, _ string, _ bool,
	) (*oauth2.Token, error) {
		return &oauth2.Token{
			AccessToken: "test",
			TokenType:   "Bearer",
			Expiry:      time.Now().Add(time.Hour),
		}, nil
	}

	err := mgr.Authorize(t.Context(), "user@company.example")
	require.Error(t, err, "expected error for cross-domain mismatch")
	assert.ErrorContains(t, err, "token mismatch")
}

func TestSameGoogleAccount(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		expected  string
		canonical string
		want      bool
	}{
		{"exact match", "user@gmail.com", "user@gmail.com", true},
		{"case insensitive", "User@Gmail.Com", "user@gmail.com", true},
		{"dot insensitive", "first.last@gmail.com", "firstlast@gmail.com", true},
		{"plus address", "user+tag@gmail.com", "user@gmail.com", true},
		{"plus with dots", "f.oo+bar@gmail.com", "foo@gmail.com", true},
		{"plus googlemail", "user+x@googlemail.com", "user@gmail.com", true},
		{"googlemail alias", "user@googlemail.com", "user@gmail.com", true},
		{"different users", "alice@gmail.com", "bob@gmail.com", false},
		{"different domains", "user@example.com", "user@gmail.com", false},
		{"workspace exact", "user@company.example", "user@company.example", true},
		{"workspace different", "alice@company.example", "bob@company.example", false},
		{"gmail vs workspace", "user@gmail.com", "user@company.example", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := SameGoogleAccount(tt.expected, tt.canonical)
			assert.Equal(t, tt.want, got, "SameGoogleAccount(%q, %q)", tt.expected, tt.canonical)
		})
	}
}

func TestNormalizeGmailAddress(t *testing.T) {
	t.Parallel()

	tests := []struct {
		email string
		want  string
	}{
		{"user@gmail.com", "user@gmail.com"},
		{"User@Gmail.Com", "user@gmail.com"},
		{"first.last@gmail.com", "firstlast@gmail.com"},
		{"user@googlemail.com", "user@gmail.com"},
		{"f.i.r.s.t@googlemail.com", "first@gmail.com"},
		{"user+tag@gmail.com", "user@gmail.com"},
		{"user+@gmail.com", "user@gmail.com"},
		{"f.o.o+bar@googlemail.com", "foo@gmail.com"},
		{"user@example.com", ""},
		{"noatsign", ""},
	}

	for _, tt := range tests {
		t.Run(tt.email, func(t *testing.T) {
			t.Parallel()
			got := normalizeGmailAddress(tt.email)
			assert.Equal(t, tt.want, got, "normalizeGmailAddress(%q)", tt.email)
		})
	}
}

func TestValidateBrowserURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		url     string
		wantErr string
	}{
		{"http allowed", "http://localhost:8080/callback", ""},
		{"https allowed", "https://accounts.google.com/o/oauth2/auth", ""},
		{"HTTP uppercase allowed", "HTTP://example.com", ""},
		{"Https mixed case allowed", "Https://example.com", ""},
		{"HTTPS all caps allowed", "HTTPS://example.com", ""},
		{"file scheme rejected", "file:///etc/passwd", "only http and https are allowed"},
		{"javascript scheme rejected", "javascript:alert(1)", "only http and https are allowed"},
		{"custom scheme rejected", "myapp://callback", "only http and https are allowed"},
		{"ftp scheme rejected", "ftp://example.com/file", "only http and https are allowed"},
		{"empty scheme rejected", "://no-scheme", "invalid URL"},
		{"no scheme rejected", "example.com", "only http and https are allowed"},
		{"malformed URL", "://", "invalid URL"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateBrowserURL(tt.url)
			if tt.wantErr == "" {
				assert.NoError(t, err, "validateBrowserURL(%q)", tt.url)
			} else {
				assert.ErrorContains(t, err, tt.wantErr, "validateBrowserURL(%q)", tt.url)
			}
		})
	}
}

func TestForceRefreshDetectsRevokedRefreshTokenBehindValidAccessToken(t *testing.T) {
	for _, command := range []bool{false, true} {
		t.Run(fmt.Sprintf("command=%v", command), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			var tokenEndpointHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				tokenEndpointHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			}))
			defer srv.Close()

			mgr := setupTestManager(t, Scopes)
			if command {
				mgr, _ = commandManager(t)
			}
			mgr.config.Endpoint = oauth2.Endpoint{TokenURL: srv.URL}
			require.NoError(mgr.saveToken("test@gmail.com", &oauth2.Token{
				AccessToken:  "still-valid",
				TokenType:    "Bearer",
				RefreshToken: "revoked",
				Expiry:       time.Now().Add(time.Hour),
			}, Scopes))

			// TokenSource is satisfied by the unexpired cached access token and never
			// contacts the provider, so it cannot see that the refresh token is revoked.
			_, err := mgr.TokenSource(t.Context(), "test@gmail.com")
			require.NoError(err, "TokenSource should reuse the cached access token")
			require.Equal(int32(0), tokenEndpointHits.Load(), "TokenSource should not hit the token endpoint")

			err = mgr.ForceRefresh(t.Context(), "test@gmail.com")
			require.Error(err, "ForceRefresh should surface the revoked refresh token")
			var retrieveErr *oauth2.RetrieveError
			require.ErrorAs(err, &retrieveErr)
			assert.Equal("invalid_grant", retrieveErr.ErrorCode)
			assert.Positive(tokenEndpointHits.Load(), "ForceRefresh must redeem the refresh token")
			assert.True(mgr.HasToken(t.Context(), "test@gmail.com"))
		})
	}
}

func TestForceRefreshSavesRefreshedToken(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		assert.NoError(r.ParseForm())
		assert.Equal("refresh_token", r.FormValue("grant_type"))
		assert.Equal("refresh-1", r.FormValue("refresh_token"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"new-access","token_type":"Bearer","expires_in":3600}`))
	}))
	defer srv.Close()

	mgr := setupTestManager(t, Scopes)
	mgr.config.Endpoint = oauth2.Endpoint{TokenURL: srv.URL}
	writeTokenFile(t, mgr, "test@gmail.com", oauth2.Token{
		AccessToken:  "old-access",
		TokenType:    "Bearer",
		RefreshToken: "refresh-1",
		Expiry:       time.Now().Add(time.Hour),
	}, []string{"scope-a"})

	require.NoError(mgr.ForceRefresh(t.Context(), "test@gmail.com"))

	tf, err := mgr.loadTokenFile(t.Context(), "test@gmail.com")
	require.NoError(err)
	assert.Equal("new-access", tf.AccessToken, "refreshed access token should be saved")
	assert.Equal("refresh-1", tf.RefreshToken, "refresh token should be preserved")
	assert.Equal([]string{"scope-a"}, tf.Scopes, "stored scopes should be preserved")
}

func TestForceRefreshWithoutStoredToken(t *testing.T) {
	mgr := setupTestManager(t, Scopes)
	require.ErrorContains(t, mgr.ForceRefresh(t.Context(), "absent@gmail.com"),
		"no valid token for absent@gmail.com")
}

func TestForceRefreshWithoutRefreshToken(t *testing.T) {
	mgr := setupTestManager(t, Scopes)
	writeTokenFile(t, mgr, "test@gmail.com",
		oauth2.Token{AccessToken: "only-access", TokenType: "Bearer"}, Scopes)
	require.ErrorContains(t, mgr.ForceRefresh(t.Context(), "test@gmail.com"),
		"no refresh token")
}
