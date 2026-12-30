package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
)

const (
	gmailReconnectPath   = "/api/v1/mail-sign-in/reconnect"
	mailSignInReturnPath = "/api/v1/mail-sign-in/callback"
)

type gmailReconnectRequest struct {
	SourceID int64 `json:"source_id" minimum:"1"`
}

type mailSignInCallbackRequest struct {
	State string `json:"state"`
	Code  string `json:"code" writeOnly:"true" doc:"Google's one-time code; empty when the user declined"`
}

// pendingSignIns holds the sign-ins waiting for Google's one-time code, by state.
type pendingSignIns struct {
	mu    sync.Mutex
	codes map[string]chan string
}

// add starts waiting for state's code. Call remove once the wait ends.
func (p *pendingSignIns) add(state string) (code <-chan string, remove func()) {
	received := make(chan string, 1)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.codes == nil {
		p.codes = make(map[string]chan string)
	}
	p.codes[state] = received
	return received, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.codes, state)
	}
}

// deliver hands a code to its sign-in once and reports whether one was waiting.
func (p *pendingSignIns) deliver(state, code string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	received, ok := p.codes[state]
	if ok {
		delete(p.codes, state)
		received <- code
	}
	return ok
}

func registerGmailReconnectRoutes(api huma.API) {
	registerAPIV1RawHumaNDJSONRouteWithRequest[gmailReconnectRequest, mailSignInEvent](api, "reconnectGmailSource", http.MethodPost, "/mail-sign-in/reconnect", "Sign in again to a Gmail source", withServer((*Server).handleReconnectGmail))
	registerAPIV1RawHumaJSONRouteWithRequest[mailSignInCallbackRequest, StatusMessageResponse](api, "completeMailSignIn", http.MethodPost, "/mail-sign-in/callback", "Return Google's code to a waiting sign-in", withServer((*Server).handleCompleteMailSignIn))
}

// handleReconnectGmail replaces a Gmail source's rejected or missing token,
// keeping its OAuth app and any scopes the saved token records.
func (s *Server) handleReconnectGmail(w http.ResponseWriter, r *http.Request) {
	var req gmailReconnectRequest
	if !decodeStrictSettingsJSON(w, r, &req) {
		return
	}
	st, ok := s.store.(agentGrantSourceResolver)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "store_unavailable", "Database not available")
		return
	}
	source, err := st.GetSourceByIDContext(r.Context(), req.SourceID)
	if err != nil && !errors.Is(err, store.ErrSourceNotFound) {
		apiwire.WriteError(w, http.StatusInternalServerError, "account_lookup_failed", "Could not read the account")
		return
	}
	if source == nil || source.SourceType != sourceTypeGmail || source.MergedIntoSourceID != 0 {
		apiwire.WriteError(w, http.StatusNotFound, "source_not_found", "Gmail account not found")
		return
	}
	_, cfg, err := s.readPersistedSettings()
	if err != nil {
		apiwire.WriteError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	app := source.OAuthApp.String
	if cfg.OAuth.ServiceAccountKeyFor(app) != "" {
		apiwire.WriteError(w, http.StatusConflict, "service_account", "This account uses a Google Workspace service account, which has no sign-in")
		return
	}
	credentials, err := cfg.OAuth.CredentialsFor(app)
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_client", err.Error())
		return
	}
	mgr, err := oauth.NewManagerWithCredentials(r.Context(), credentials, cfg.TokensDir(), cfg.OAuth.Tokens, s.logger, oauth.Scopes)
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_client", "Could not read the Google client: "+err.Error())
		return
	}
	if token, err := mgr.InspectToken(r.Context(), source.Identifier); err != nil || !token.Exists {
		// Only the token recorded whether the account was read-only, so ask for
		// no more than a sync needs.
		mgr = mgr.WithScopes(oauth.ScopesGmailReadonly)
	}
	redirect, direct, err := mgr.RedirectFor(r.Header.Get("Origin") + "/")
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "redirect_not_registered", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	flow, err := mgr.BeginWebAuthorization(ctx, source.Identifier, redirect)
	if err != nil {
		apiwire.WriteError(w, http.StatusInternalServerError, "sign_in_unavailable", err.Error())
		return
	}
	received, remove := s.mailSignIns.add(flow.State)
	defer remove()
	if !direct {
		stop, err := mgr.ServeLoopbackCallback(ctx, s.mailSignIns.deliver)
		if err != nil {
			// The user can still paste the address Google returned to.
			s.logger.Warn("Gmail sign-in can't receive Google's redirect", "error", err)
		} else {
			defer stop()
		}
	}
	writeEvent := newCLINDJSONEventWriter[mailSignInEvent](w)
	if err := writeEvent(mailSignInEvent{Type: "url", URL: flow.URL, Loopback: !direct}); err != nil {
		return
	}
	var code string
	select {
	case code = <-received:
		if code == "" {
			err = errors.New("Google sign-in was declined") //nolint:staticcheck // Shown to the user as written.
		} else {
			err = flow.Complete(ctx, flow.State, code)
		}
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		_ = writeEvent(mailSignInEvent{Type: "error", Error: gmailReconnectError(err)})
		return
	}
	_ = writeEvent(mailSignInEvent{Type: cliStreamEventTypeComplete})
}

func gmailReconnectError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "Sign-in expired. Try again."
	}
	if mismatch, ok := errors.AsType[*oauth.TokenMismatchError](err); ok {
		return fmt.Sprintf("You signed in as %s. Choose %s on Google's page.", mismatch.Actual, mismatch.Expected)
	}
	return err.Error()
}

// handleCompleteMailSignIn takes the code from the page Google returned to, or
// from its address when the browser couldn't load it.
func (s *Server) handleCompleteMailSignIn(w http.ResponseWriter, r *http.Request) {
	var req mailSignInCallbackRequest
	if !decodeStrictSettingsJSON(w, r, &req) {
		return
	}
	if !s.mailSignIns.deliver(req.State, req.Code) {
		apiwire.WriteError(w, http.StatusConflict, "sign_in_expired", "That address is from another sign-in. Open the sign-in page again.")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, StatusMessageResponse{Status: "ok", Message: "Sign-in received"})
}

// gmailSignInAdvice matches Gmail sync failures that only a new sign-in fixes.
// Sync history keeps only their text, and each tells CLI users to run add-account.
var gmailSignInAdvice = regexp.MustCompile(`'(msgvault )?add-account `)

// gmailNeedsSignIn reports whether a Gmail source's latest sync failed for want
// of a sign-in that hasn't happened since.
func (s *Server) gmailNeedsSignIn(source *store.Source, latest *store.SyncRun) bool {
	if source.SourceType != sourceTypeGmail || source.MergedIntoSourceID != 0 || source.HistoryOnly ||
		latest == nil || latest.Status != store.SyncStatusFailed || !gmailSignInAdvice.MatchString(latest.ErrorMessage.String) ||
		s.cfg.OAuth.ServiceAccountKeyFor(source.OAuthApp.String) != "" {
		return false
	}
	if s.cfg.OAuth.Tokens.Enabled() {
		return true // token commands don't say when a token was saved
	}
	token, err := os.Stat(oauth.TokenFilePath(s.cfg.TokensDir(), source.Identifier)) //nolint:gosec // TokenFilePath sanitizes the account name
	return err != nil || !token.ModTime().After(latest.CompletedAt.Time)
}
