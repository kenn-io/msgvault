package api

import (
	"context"
	"errors"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/oauth"
)

type CardDAVGoogleAuthorizeRequest struct {
	Connection  string `json:"connection,omitempty"`
	Email       string `json:"email"`
	OAuthApp    string `json:"oauth_app,omitempty"`
	RedirectURI string `json:"redirect_uri"`
}

type CardDAVGoogleAuthorizeResponse struct {
	Connection string `json:"connection,omitempty"`
	URL        string `json:"url"`
	State      string `json:"state"`
}

type CardDAVGoogleCallbackRequest struct {
	State string `json:"state"`
	Code  string `json:"code" writeOnly:"true"`
}

type cardDAVGoogleAuthorization struct {
	connection string
	email      string
	oauthApp   string
	flow       *oauth.WebAuthorization
	expires    time.Time
}

// CardDAVGoogleSignInRequest starts a Google Contacts sign-in that returns to
// the daemon's loopback callback instead of the Web UI.
type CardDAVGoogleSignInRequest struct {
	Connection string `json:"connection,omitempty"`
	Email      string `json:"email"`
	OAuthApp   string `json:"oauth_app,omitempty"`
}

// googleContactsManager checks the connection, account, and OAuth app of a
// Contacts sign-in and returns the manager that authorizes it, or writes the
// error response. Callers check that CardDAV settings are available.
func (s *Server) googleContactsManager(w http.ResponseWriter, r *http.Request, req CardDAVGoogleSignInRequest) (CardDAVGoogleSignInRequest, *oauth.Manager, bool) {
	if req.Connection == "" {
		req.Connection = config.DefaultCardDAVConnection
	}
	if err := config.ValidateCardDAVConnectionName(req.Connection); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid connection selector")
		return req, nil, false
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if address, err := mail.ParseAddress(req.Email); err != nil || address.Address != req.Email {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Provide a Google account email")
		return req, nil, false
	}
	cfg := s.cardDAV.cfg.ReloadMailClients()
	secrets, err := cfg.OAuth.CredentialsFor(req.OAuthApp)
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "oauth_not_configured", "Configure the selected Google OAuth app's client_secrets before connecting")
		return req, nil, false
	}
	mgr, err := carddav.NewGoogleOAuthManagerWithCredentials(r.Context(), secrets, cfg.TokensDir(), cfg.OAuth.Tokens, req.OAuthApp, req.Email, s.logger)
	if err != nil {
		if r.Context().Err() != nil {
			return req, nil, false
		}
		if errors.Is(err, oauth.ErrClientConfig) {
			apiwire.WriteError(w, http.StatusBadRequest, "oauth_not_configured", "Unable to load the selected Google OAuth app")
			return req, nil, false
		}
		writeGoogleSignInUnavailable(w, 0)
		return req, nil, false
	}
	return req, mgr, true
}

func (s *Server) handleGoogleCardDAVAuthorize(w http.ResponseWriter, r *http.Request) {
	if s.cardDAV == nil || s.cardDAV.cfg == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_unavailable", "CardDAV settings are unavailable")
		return
	}
	var req CardDAVGoogleAuthorizeRequest
	if !decodeCardDAV(w, r, &req) {
		return
	}
	redirect, err := url.Parse(req.RedirectURI)
	if err != nil || redirect.Scheme+"://"+redirect.Host != r.Header.Get("Origin") || redirect.Path != "/" || redirect.RawQuery != "" {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Provide this Web UI's root URL as the OAuth callback")
		return
	}
	signIn, mgr, ok := s.googleContactsManager(w, r, CardDAVGoogleSignInRequest{Connection: req.Connection, Email: req.Email, OAuthApp: req.OAuthApp})
	if !ok {
		return
	}
	req.Connection, req.Email = signIn.Connection, signIn.Email
	flow, err := mgr.BeginWebAuthorization(r.Context(), req.Email, req.RedirectURI)
	if r.Context().Err() != nil {
		return
	}
	if unavailable, ok := errors.AsType[*oauth.AuthorizationUnavailableError](err); ok {
		writeGoogleSignInUnavailable(w, unavailable.RetryAfter)
		return
	}
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "oauth_configuration", err.Error())
		return
	}
	c := s.cardDAV
	c.googleAuthMu.Lock()
	defer c.googleAuthMu.Unlock()
	if r.Context().Err() != nil {
		return
	}
	if c.googleAuthorizations == nil {
		c.googleAuthorizations = make(map[string]cardDAVGoogleAuthorization)
	}
	for state, pending := range c.googleAuthorizations {
		if time.Now().After(pending.expires) {
			delete(c.googleAuthorizations, state)
		}
	}
	if len(c.googleAuthorizations) >= 16 {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "oauth_busy", "Too many pending sign-ins. Wait ten minutes and try again")
		return
	}
	c.googleAuthorizations[flow.State] = cardDAVGoogleAuthorization{connection: req.Connection, email: req.Email, oauthApp: req.OAuthApp, flow: flow, expires: time.Now().Add(10 * time.Minute)}
	apiwire.WriteJSON(w, http.StatusOK, CardDAVGoogleAuthorizeResponse{Connection: req.Connection, URL: flow.URL, State: flow.State})
}

// handleGoogleCardDAVSignIn streams the consent URL, then the result, so the
// page can hand sign-in to the system browser when it cannot be a callback.
func (s *Server) handleGoogleCardDAVSignIn(w http.ResponseWriter, r *http.Request) {
	if s.cardDAV == nil || s.cardDAV.cfg == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_unavailable", "CardDAV settings are unavailable")
		return
	}
	var req CardDAVGoogleSignInRequest
	if !decodeCardDAV(w, r, &req) {
		return
	}
	req, mgr, ok := s.googleContactsManager(w, r, req)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	writeEvent := newCLINDJSONEventWriter[mailSignInEvent](w)
	presented := false
	present := func(ctx context.Context, url string) error {
		presented = true
		return writeEvent(mailSignInEvent{Type: "url", URL: url})
	}
	var message string
	switch err := mgr.WithAuthURLHandler(present).AuthorizePreservingGrantedScopes(ctx, req.Email); {
	case errors.Is(err, context.DeadlineExceeded):
		message = "Google sign-in expired. Connect again."
	case errors.Is(err, oauth.ErrTokenChanged):
		message = oauth.ErrTokenChanged.Error()
	case errors.As(err, new(*oauth.AuthorizationUnavailableError)):
		message = "Google authorization is temporarily unavailable. Start sign-in again to retry"
	case err != nil && !presented:
		s.logger.Warn("Google Contacts sign-in could not start", "error", err)
		message = "Google sign-in could not start. Make sure http://localhost:8089/callback is free on the computer running msgvault and, for a Web application client, registered as a redirect URI."
	case err != nil:
		s.logger.Warn("Google Contacts sign-in failed", "error", err)
		message = "Google authorization failed. Select the requested account and grant all requested permissions, then try again"
	default:
		if err := s.cardDAV.reconcileGoogleSchedules(r.Context(), cardDAVGoogleAuthorization{connection: req.Connection, email: req.Email, oauthApp: req.OAuthApp}); err != nil {
			s.logger.Error("reconcile CardDAV schedule after Google authorization", "error", err)
			message = "Google Contacts authorized, but scheduling failed. Save the CardDAV account to retry"
		}
	}
	if message != "" {
		_ = writeEvent(mailSignInEvent{Type: "error", Error: message})
		return
	}
	_ = writeEvent(mailSignInEvent{Type: cliStreamEventTypeComplete})
}

func (c *CardDAVController) takeGoogleAuthorization(state string) (*oauth.WebAuthorization, error) {
	entry, err := c.takeGoogleAuthorizationEntry(state)
	return entry.flow, err
}

func (c *CardDAVController) takeGoogleAuthorizationEntry(state string) (cardDAVGoogleAuthorization, error) {
	root := c.root()
	root.googleAuthMu.Lock()
	defer root.googleAuthMu.Unlock()
	pending, ok := root.googleAuthorizations[state]
	delete(root.googleAuthorizations, state)
	if !ok || time.Now().After(pending.expires) {
		return cardDAVGoogleAuthorization{}, errors.New("sign-in for Google Contacts expired or was already used; connect again")
	}
	return pending, nil
}

func (s *Server) handleGoogleCardDAVCallback(w http.ResponseWriter, r *http.Request) {
	if s.cardDAV == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_unavailable", "CardDAV settings are unavailable")
		return
	}
	var req CardDAVGoogleCallbackRequest
	if !decodeCardDAV(w, r, &req) {
		return
	}
	entry, err := s.cardDAV.takeGoogleAuthorizationEntry(req.State)
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "oauth_expired", err.Error())
		return
	}
	if err := entry.flow.Complete(r.Context(), req.State, req.Code); err != nil {
		if unavailable, ok := errors.AsType[*oauth.AuthorizationUnavailableError](err); ok {
			writeGoogleSignInUnavailable(w, unavailable.RetryAfter)
			return
		}
		if errors.Is(err, oauth.ErrTokenChanged) {
			apiwire.WriteError(w, http.StatusBadRequest, "oauth_changed", oauth.ErrTokenChanged.Error())
			return
		}
		apiwire.WriteError(w, http.StatusBadRequest, "oauth_failed", "Google authorization failed. Select the requested account and grant all requested permissions, then try again")
		return
	}
	if err := s.cardDAV.reconcileGoogleSchedules(r.Context(), entry); err != nil {
		s.logger.Error("reconcile CardDAV schedule after Google authorization", "error", err)
		apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_schedule_failed", "Google Contacts authorized, but scheduling failed. Save the CardDAV account to retry")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, StatusMessageResponse{Status: "ok", Message: "Google Contacts authorized"})
}

func writeGoogleSignInUnavailable(w http.ResponseWriter, retryAfter time.Duration) {
	if retryAfter > 0 {
		seconds := max(int64(1), int64((retryAfter+time.Second-1)/time.Second))
		w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	}
	apiwire.WriteError(w, http.StatusServiceUnavailable, "oauth_unavailable", "Google authorization is temporarily unavailable. Start sign-in again to retry")
}
