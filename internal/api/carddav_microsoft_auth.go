package api

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/mail"
	"os"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/microsoft"
	"golang.org/x/oauth2"
)

type CardDAVMicrosoftAuthorizeRequest struct {
	Email string `json:"email"`
}
type CardDAVMicrosoftAuthorizeResponse struct {
	State           string    `json:"state"`
	VerificationURI string    `json:"verification_uri"`
	UserCode        string    `json:"user_code"`
	ExpiresAt       time.Time `json:"expires_at"`
}
type CardDAVMicrosoftAuthorizationStatus struct {
	Status  string `json:"status" enum:"pending,authorized,failed"`
	Message string `json:"message,omitempty"`
}
type cardDAVMicrosoftAuthorization struct {
	expires time.Time
	cancel  context.CancelFunc
	status  CardDAVMicrosoftAuthorizationStatus
}

func (s *Server) handleMicrosoftCardDAVAuthorize(w http.ResponseWriter, r *http.Request) {
	c := s.cardDAV
	if c == nil || c.cfg == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_unavailable", "CardDAV settings are unavailable")
		return
	}
	var req CardDAVMicrosoftAuthorizeRequest
	if !decodeCardDAV(w, r, &req) {
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	address, err := mail.ParseAddress(req.Email)
	if err != nil || address.Address != req.Email {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Provide a valid account email")
		return
	}
	cfg := c.cfg.ReloadMailClients()
	if cfg.Microsoft.ClientID == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "oauth_not_configured", "Set [microsoft].client_id in your configuration.")
		return
	}
	state := rand.Text()
	ctx, cancel := context.WithTimeout(s.importContext, 15*time.Minute)
	pending := &cardDAVMicrosoftAuthorization{expires: time.Now().Add(15 * time.Minute), cancel: cancel, status: CardDAVMicrosoftAuthorizationStatus{Status: "pending"}}
	c.microsoftAuthMu.Lock()
	if c.microsoftAuthorizations == nil {
		c.microsoftAuthorizations = make(map[string]*cardDAVMicrosoftAuthorization)
	}
	active := 0
	for key, old := range c.microsoftAuthorizations {
		if old.status.Status != "pending" && time.Now().After(old.expires) {
			delete(c.microsoftAuthorizations, key)
		} else if old.status.Status == "pending" {
			active++
		}
	}
	if active >= 16 {
		c.microsoftAuthMu.Unlock()
		cancel()
		apiwire.WriteError(w, http.StatusServiceUnavailable, "oauth_busy", "Too many pending sign-ins. Wait fifteen minutes and try again")
		return
	}
	c.microsoftAuthorizations[state] = pending
	c.microsoftAuthMu.Unlock()
	ready := make(chan CardDAVMicrosoftAuthorizeResponse, 1)
	done := make(chan error, 1)
	mgr := microsoft.NewGraphContactsManager(cfg.Microsoft.ClientID, cfg.Microsoft.EffectiveTenantID(), cfg.Microsoft.EffectiveRedirectURI(), cfg.TokensDir(), s.logger)
	present := func(uri, code string, expiry time.Time) {
		c.microsoftAuthMu.Lock()
		pending.expires = expiry
		c.microsoftAuthMu.Unlock()
		ready <- CardDAVMicrosoftAuthorizeResponse{State: state, VerificationURI: uri, UserCode: code, ExpiresAt: expiry}
	}
	mgr.UseDeviceCodePresenter(present)
	if !s.startImportTask(func() {
		authorize := mgr.Authorize
		if c.microsoftAuthorize != nil {
			authorize = func(ctx context.Context, email string) error { return c.microsoftAuthorize(ctx, email, present) }
		}
		err := authorize(ctx, req.Email)
		if err != nil && !errors.Is(err, context.Canceled) {
			s.logger.Warn("Microsoft contacts sign-in failed", "error", err)
		}
		c.microsoftAuthMu.Lock()
		if c.microsoftAuthorizations[state] == pending {
			pending.expires = pending.expires.Add(time.Minute)
			if err == nil {
				pending.status = CardDAVMicrosoftAuthorizationStatus{Status: "authorized"}
			} else {
				pending.status = CardDAVMicrosoftAuthorizationStatus{Status: "failed", Message: microsoftCardDAVAuthorizationError(err)}
			}
		}
		c.microsoftAuthMu.Unlock()
		done <- err
		cancel()
	}) {
		cancel()
		c.microsoftAuthMu.Lock()
		delete(c.microsoftAuthorizations, state)
		c.microsoftAuthMu.Unlock()
		apiwire.WriteError(w, http.StatusServiceUnavailable, "oauth_unavailable", "Unable to start Microsoft sign-in")
		return
	}
	select {
	case response := <-ready:
		apiwire.WriteJSON(w, http.StatusOK, response)
	case <-done:
		c.microsoftAuthMu.Lock()
		delete(c.microsoftAuthorizations, state)
		c.microsoftAuthMu.Unlock()
		apiwire.WriteError(w, http.StatusServiceUnavailable, "oauth_unavailable", "Unable to start Microsoft sign-in")
	case <-r.Context().Done():
		cancel()
		c.microsoftAuthMu.Lock()
		delete(c.microsoftAuthorizations, state)
		c.microsoftAuthMu.Unlock()
	}
}

func microsoftCardDAVAuthorizationError(err error) string {
	if _, ok := errors.AsType[*microsoft.TokenMismatchError](err); ok {
		return "The Microsoft account does not match this email. Sign in with the account that owns it."
	}
	if oauthErr, ok := errors.AsType[*oauth2.RetrieveError](err); ok && (oauthErr.ErrorCode == "access_denied" || oauthErr.ErrorCode == "authorization_declined") {
		return "Microsoft denied access. Sign in again and accept the requested permissions, or ask your administrator to approve the app."
	}
	if _, ok := errors.AsType[*os.PathError](err); ok {
		return "Unable to save the Microsoft sign-in. Check the permissions and free space of the daemon's data directory."
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, microsoft.ErrDeviceCodeExpired) {
		return "Microsoft sign-in expired. Connect again."
	}
	if oauthErr, ok := errors.AsType[*oauth2.RetrieveError](err); ok && oauthErr.ErrorCode == "expired_token" {
		return "Microsoft sign-in expired. Connect again."
	}
	return "Microsoft sign-in failed. Try again."
}

func (s *Server) handleMicrosoftCardDAVAuthorization(w http.ResponseWriter, r *http.Request) {
	c := s.cardDAV
	if c == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_unavailable", "CardDAV settings are unavailable")
		return
	}
	c.microsoftAuthMu.Lock()
	defer c.microsoftAuthMu.Unlock()
	state := r.PathValue("state")
	pending := c.microsoftAuthorizations[state]
	if pending == nil || (pending.status.Status != "pending" && time.Now().After(pending.expires)) {
		apiwire.WriteError(w, http.StatusNotFound, "oauth_expired", "Microsoft sign-in expired or was cancelled")
		return
	}
	if r.Method == http.MethodDelete {
		pending.cancel()
		delete(c.microsoftAuthorizations, state)
		apiwire.WriteJSON(w, http.StatusOK, StatusMessageResponse{Status: "ok", Message: "Microsoft sign-in cancelled"})
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, pending.status)
}

func registerMicrosoftCardDAVAuthorization(api huma.API) {
	registerCardDAVJSONRouteWithRequest[CardDAVMicrosoftAuthorizeRequest, CardDAVMicrosoftAuthorizeResponse](api, "beginMicrosoftCardDAVAuthorization", http.MethodPost, "/carddav/microsoft/authorize", "Start Microsoft Contacts authorization", withServer((*Server).handleMicrosoftCardDAVAuthorize), http.StatusBadRequest, http.StatusServiceUnavailable)
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		op := rawAPIV1Operation("getMicrosoftCardDAVAuthorization", method, "/carddav/microsoft/authorize/{state}", "Get Microsoft Contacts authorization")
		if method == http.MethodDelete {
			op.OperationID = "cancelMicrosoftCardDAVAuthorization"
			op.Summary = "Cancel Microsoft Contacts authorization"
			op.Responses = apiwire.JSONResponsesFor[StatusMessageResponse](api)
		} else {
			op.Responses = apiwire.JSONResponsesFor[CardDAVMicrosoftAuthorizationStatus](api)
		}
		op.Parameters = append(op.Parameters, &huma.Param{Name: "state", In: apiwire.PathKey, Required: true, Schema: &huma.Schema{Type: huma.TypeString}})
		apiwire.AddErrorResponses(api, op.Responses, http.StatusNotFound, http.StatusServiceUnavailable)
		apiwire.RegisterRawRoute(api, op, withServer((*Server).handleMicrosoftCardDAVAuthorization))
	}
}
