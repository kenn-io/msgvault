package api

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/msgvault/internal/api/apiwire"
)

const (
	sessionPath       = "/api/session"
	sessionLoginPath  = "/api/session/login"
	sessionCookieName = "msgvault_session"
)

// AuthMode describes why the current request may access protected API routes.
type AuthMode string

const (
	AuthModeLoopback AuthMode = "loopback"
	AuthModeAPIKey   AuthMode = "api_key"
	AuthModeSession  AuthMode = "session"
	AuthModeRequired AuthMode = "required"
	// AuthModeCaller marks an operation admitted by the library handler's caller.
	AuthModeCaller AuthMode = "caller"
	// AuthModeDelegated marks a caller authenticated by a restricted agent grant. Never an owner mode: see apiRequestAuthorized.
	AuthModeDelegated AuthMode = "delegated"
	// AuthModeRemoteClient marks a read-only [[server.remote_clients]] key. Never an owner mode.
	AuthModeRemoteClient AuthMode = "remote_client"
)

// SessionLoginRequest exchanges the active daemon API key for an in-memory
// browser session.
type SessionLoginRequest struct {
	APIKey string `json:"api_key"`
}

// SessionStatus reports the request's effective authentication mode. The CSRF
// token is returned only for a valid browser session so mutation middleware
// can enforce session-bound requests without exposing it to other auth modes.
type SessionStatus struct {
	AuthMode         AuthMode `json:"auth_mode" enum:"loopback,api_key,session,required,delegated,caller"`
	CSRFToken        string   `json:"csrf_token,omitempty"`
	HTTPS            bool     `json:"https"`
	PlainHTTPWarning bool     `json:"plain_http_warning"`
}

func registerSessionRoutes(api huma.API) {
	login := huma.Operation{
		OperationID: "loginSession",
		Method:      http.MethodPost,
		Path:        sessionLoginPath,
		Tags:        []string{"Session"},
		Summary:     "Create an in-memory browser session",
		Errors:      []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusInternalServerError},
		RequestBody: apiwire.JSONRequestBodyFor[SessionLoginRequest](api),
		Responses:   apiwire.JSONResponsesFor[SessionStatus](api),
	}
	apiwire.RegisterRawRoute(api, login, withServer((*Server).handleSessionLogin))

	bootstrap := huma.Operation{
		OperationID: "getSession",
		Method:      http.MethodGet,
		Path:        sessionPath,
		Tags:        []string{"Session"},
		Summary:     "Get browser authentication status",
		Responses:   apiwire.JSONResponsesFor[SessionStatus](api),
	}
	apiwire.RegisterRawRoute(api, bootstrap, withServer((*Server).handleSessionBootstrap))

	logout := huma.Operation{
		OperationID: "logoutSession",
		Method:      http.MethodDelete,
		Path:        sessionPath,
		Tags:        []string{"Session"},
		Summary:     "Delete the current browser session",
		Errors:      []int{http.StatusTooManyRequests},
		Responses: map[string]*huma.Response{
			apiwire.HTTPStatusKey(http.StatusNoContent):       {Description: http.StatusText(http.StatusNoContent)},
			apiwire.HTTPStatusKey(http.StatusTooManyRequests): apiwire.ErrorResponseFor(api),
			"default": apiwire.ErrorResponseFor(api),
		},
	}
	apiwire.RegisterRawRoute(api, logout, withServer((*Server).handleSessionLogout))
}

func (s *Server) handleSessionLogin(w http.ResponseWriter, r *http.Request) {
	var input SessionLoginRequest
	decoder := jsontext.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20), json.RejectUnknownMembers(true))

	if err := json.UnmarshalDecode(decoder, &input); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid session login request")
		return
	}
	if !apiwire.RequireSingleJSONValue(w, decoder, "bad_request") {
		return
	}
	if s.cfg.Server.AuthenticationKey() == "" || !constantTimeAPIKeyEqual(input.APIKey, s.cfg.Server.AuthenticationKey()) {
		apiwire.WriteError(w, http.StatusUnauthorized, "unauthorized", "Invalid API key")
		return
	}

	id, session, err := s.sessions.create()
	if err != nil {
		s.logger.Error("create browser session", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Could not create browser session")
		return
	}
	https := requestUsesHTTPS(r)
	// Secure follows the verified connection scheme; plain HTTP support is an
	// explicit deployment mode surfaced by PlainHTTPWarning.

	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure follows the verified request scheme; plain HTTP is an explicit supported mode.
		Name:     sessionCookieName,
		Value:    id,
		Path:     "/",
		Expires:  session.ExpiresAt,
		MaxAge:   max(1, int(s.sessions.ttl/time.Second)),
		HttpOnly: true,
		Secure:   https,
		SameSite: http.SameSiteStrictMode,
	})
	apiwire.WriteJSON(w, http.StatusOK, sessionStatus(AuthModeSession, session.CSRFToken, https))
}

func (s *Server) handleSessionBootstrap(w http.ResponseWriter, r *http.Request) {
	auth := s.requestAuthentication(r)
	csrfToken := ""
	if auth.Mode == AuthModeSession {
		csrfToken = auth.Session.CSRFToken
	}
	apiwire.WriteJSON(w, http.StatusOK, sessionStatus(auth.Mode, csrfToken, requestUsesHTTPS(r)))
}

func (s *Server) handleSessionLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		s.sessions.delete(cookie.Value)
	}

	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure follows the verified request scheme; plain HTTP is an explicit supported mode.
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(1, 0),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   requestUsesHTTPS(r),
		SameSite: http.SameSiteStrictMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

func sessionStatus(mode AuthMode, csrfToken string, https bool) SessionStatus {
	return SessionStatus{
		AuthMode:         mode,
		CSRFToken:        csrfToken,
		HTTPS:            https,
		PlainHTTPWarning: !https,
	}
}

func requestUsesHTTPS(r *http.Request) bool {
	if security, ok := securityFromRequest(r); ok {
		return security.scheme == schemeHTTPS
	}
	return r.TLS != nil
}
