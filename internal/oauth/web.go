package oauth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/httpretry"
	"golang.org/x/oauth2"
)

// AuthorizationUnavailableError identifies an OAuth provider failure that a
// fresh authorization attempt may retry without changing the submitted data.
type AuthorizationUnavailableError struct {
	Cause      error
	RetryAfter time.Duration
}

func (e *AuthorizationUnavailableError) Error() string { return e.Cause.Error() }
func (e *AuthorizationUnavailableError) Unwrap() error { return e.Cause }

func authorizationProviderError(err error, response *http.Response, errorCode string) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	var retryAfter time.Duration
	if response != nil {
		if value := strings.TrimSpace(response.Header.Get("Retry-After")); value != "" {
			retryAfter = httpretry.RetryAfter(value, 0, time.Hour)
		}
		status := response.StatusCode
		if retryAfter > 0 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500 {
			return &AuthorizationUnavailableError{Cause: err, RetryAfter: retryAfter}
		}
	}
	if errorCode == "temporarily_unavailable" || errorCode == "server_error" {
		return &AuthorizationUnavailableError{Cause: err, RetryAfter: retryAfter}
	}
	// Only an explicit provider answer rejects the sign-in; anything else may pass on retry.
	if errorCode != "" || (response != nil && response.StatusCode >= 400) {
		return err
	}
	return &AuthorizationUnavailableError{Cause: err}
}

// WebAuthorization retains the verifier and expected account on the daemon
// while the user's browser visits the authorization server.
type WebAuthorization struct {
	URL      string
	State    string
	manager  *Manager
	email    string
	verifier string
	expected *tokenFile
}

// webRedirect reports whether Google accepts redirectURI as a callback, and
// whether it is a loopback address.
func webRedirect(redirectURI string) (loopback, ok bool) {
	u, err := url.Parse(redirectURI)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false, false
	}
	loopback = u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"
	return loopback, u.Scheme == "https" || (u.Scheme == "http" && loopback)
}

// RedirectFor chooses where Google returns a sign-in started from the Web UI
// whose root URL is page. Google returns to the page when the OAuth client
// accepts it: a Web application client must list it, and a Desktop client
// accepts any loopback HTTP address. Otherwise direct is false and Google
// returns to the loopback callback, which only a browser on this computer can
// load.
func (m *Manager) RedirectFor(page string) (redirectURI string, direct bool, err error) {
	loopback, ok := webRedirect(page)
	desktop := m.webRedirectURIs == nil
	if ok && (slices.Contains(m.webRedirectURIs, page) || desktop && loopback && strings.HasPrefix(page, "http:")) {
		return page, true, nil
	}
	_, callback := m.terminalCallback()
	if !desktop && !slices.Contains(m.webRedirectURIs, callback) {
		if !ok {
			page = callback
		}
		return "", false, fmt.Errorf("this Google client doesn't accept msgvault's address. In Google Cloud, add %s to the client's authorized redirect URIs, then replace its saved client file", page)
	}
	return callback, false, nil
}

// ServeLoopbackCallback answers the loopback callback until stop is called. It
// passes each state and code to deliver, which reports whether that sign-in
// was still waiting. A declined sign-in has an empty code.
func (m *Manager) ServeLoopbackCallback(ctx context.Context, deliver func(state, code string) bool) (stop func(), err error) {
	listener := m.callbackListener
	if listener == nil {
		address, _ := m.terminalCallback()
		listener, err = (&net.ListenConfig{}).Listen(ctx, "tcp", address)
		if err != nil {
			return nil, fmt.Errorf("listen for OAuth callback: %w", err)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc(callbackPath, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if !deliver(query.Get("state"), query.Get("code")) {
			http.Error(w, "This sign-in expired. Start it again in msgvault.", http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprint(w, "Return to msgvault to finish. You can close this window.")
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			m.logger.Warn("OAuth callback listener stopped", "error", err)
		}
	}()
	return func() {
		// Let the browser receive its answer even when the sign-in was canceled.
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
		}
		<-done
	}, nil
}

// BeginWebAuthorization builds an authorization-code request with PKCE. The
// caller owns expiration and one-time consumption of the returned flow.
func (m *Manager) BeginWebAuthorization(ctx context.Context, email, redirectURI string) (*WebAuthorization, error) {
	if _, ok := webRedirect(redirectURI); !ok {
		return nil, errors.New("OAuth callback requires HTTPS or a loopback HTTP address")
	}
	scoped, expected, err := m.prepareAuthorizationContext(ctx, email, true)
	if err != nil {
		return nil, &AuthorizationUnavailableError{Cause: err}
	}
	scoped.config.RedirectURL = redirectURI
	flow := &WebAuthorization{State: "msgvault-oauth-" + oauth2.GenerateVerifier(), manager: scoped, email: email, verifier: oauth2.GenerateVerifier(), expected: expected}
	flow.URL = scoped.config.AuthCodeURL(flow.State, oauth2.AccessTypeOffline, oauth2.ApprovalForce,
		oauth2.SetAuthURLParam("login_hint", email), oauth2.S256ChallengeOption(flow.verifier))
	return flow, nil
}

// Complete exchanges a one-time code and applies the same account and scope
// verification as terminal authorization before publishing the token.
func (f *WebAuthorization) Complete(ctx context.Context, state, code string) error {
	if state != f.State || code == "" {
		return errors.New("invalid OAuth callback")
	}
	token, err := f.manager.config.Exchange(withRefreshHTTPClient(ctx), code, oauth2.VerifierOption(f.verifier))
	if err != nil {
		var response *http.Response
		var errorCode string
		if retrieveErr, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
			response = retrieveErr.Response
			errorCode = retrieveErr.ErrorCode
		}
		return fmt.Errorf("exchange Google authorization code: %w", authorizationProviderError(err, response, errorCode))
	}
	scopes, err := f.manager.verifyToken(ctx, f.email, token)
	if err != nil {
		return err
	}
	err = f.manager.saveTokenComparedContext(ctx, f.email, token, scopes, f.expected)
	if err != nil && !errors.Is(err, ErrTokenChanged) {
		return &AuthorizationUnavailableError{Cause: err}
	}
	return err
}
