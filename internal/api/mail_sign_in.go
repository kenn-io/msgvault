package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/microsoft"
	"go.kenn.io/msgvault/internal/oauth"
)

type mailSignInRequest struct {
	Provider   string `json:"provider" enum:"gmail,microsoft"`
	Email      string `json:"email"`
	ClientJSON string `json:"client_json,omitempty"`
	ClientID   string `json:"client_id,omitempty"`
}
type mailSignInStatus struct {
	GoogleClient         bool   `json:"google_client"`
	MicrosoftClient      bool   `json:"microsoft_client"`
	MicrosoftRedirectURI string `json:"microsoft_redirect_uri"`
}
type mailSignInEvent struct {
	Type     string `json:"type"`
	URL      string `json:"url,omitempty"`
	Error    string `json:"error,omitempty"`
	Readonly bool   `json:"readonly,omitzero"`
}

var mailClientIDPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (s *Server) registerMailSignInRoutes(api huma.API) {
	get := rawAPIV1Operation("getMailSignIn", http.MethodGet, "/mail-sign-in", "Get mail sign-in settings")
	get.Responses = jsonResponsesFor[mailSignInStatus](api)
	addErrorResponses(api, get.Responses, http.StatusUnauthorized, http.StatusInternalServerError)
	registerRawHumaRoute(api, get, s.handleGetMailSignIn)
	registerAPIV1RawHumaNDJSONRouteWithRequest[mailSignInRequest, mailSignInEvent](api, "startMailSignIn", http.MethodPost, "/mail-sign-in", "Sign in to mail", s.handleStartMailSignIn)
}
func (s *Server) handleGetMailSignIn(w http.ResponseWriter, r *http.Request) {
	_, cfg, err := s.readPersistedSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	writeJSON(w, http.StatusOK, mailSignInStatus{GoogleClient: cfg.OAuth.ClientSecrets != "" || len(cfg.OAuth.ClientSecretsCommand) > 0, MicrosoftClient: cfg.Microsoft.ClientID != "", MicrosoftRedirectURI: cfg.Microsoft.EffectiveRedirectURI()})
}
func (s *Server) handleStartMailSignIn(w http.ResponseWriter, r *http.Request) {
	var req mailSignInRequest
	if !decodeStrictSettingsJSON(w, r, &req) {
		return
	}
	req.Email = strings.TrimSpace(req.Email)
	address, err := mail.ParseAddress(req.Email)
	if (req.Provider != "gmail" && req.Provider != "microsoft") || err != nil || address.Address != req.Email {
		writeError(w, http.StatusBadRequest, "bad_request", "Enter a valid email address and provider")
		return
	}
	snapshot, cfg, err := s.readPersistedSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	if (req.Provider == "gmail" && req.ClientJSON != "" && (cfg.OAuth.ClientSecrets != "" || len(cfg.OAuth.ClientSecretsCommand) > 0)) || (req.Provider == "microsoft" && req.ClientID != "" && cfg.Microsoft.ClientID != "") {
		writeError(w, http.StatusConflict, "client_configured", "A client is already configured")
		return
	}
	app := ""
	if req.Provider == "gmail" {
		jobStore, ok := s.store.(importJobStore)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "Mail sign-in is unavailable")
			return
		}
		sources, lookupErr := jobStore.GetSourcesByIdentifierOrDisplayName(req.Email)
		if lookupErr != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "Could not find the mail account")
			return
		}
		for _, source := range sources {
			if source.SourceType == "gmail" && strings.EqualFold(source.Identifier, req.Email) && source.OAuthApp.Valid {
				app = source.OAuthApp.String
				break
			}
		}
		if app != "" && req.ClientJSON != "" {
			writeError(w, http.StatusConflict, "client_configured", "A client is already configured")
			return
		}
	}
	var manager *oauth.Manager
	if req.Provider == "gmail" {
		if req.ClientJSON != "" {
			manager, err = oauth.NewManagerFromClientJSON([]byte(req.ClientJSON), cfg.TokensDir(), cfg.OAuth.Tokens, s.logger, oauth.Scopes)
		} else {
			var credentials config.OAuthApp
			credentials, err = cfg.OAuth.CredentialsFor(app)
			if err == nil {
				manager, err = oauth.NewManagerWithCredentials(r.Context(), credentials, cfg.TokensDir(), cfg.OAuth.Tokens, s.logger, oauth.Scopes)
			}
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_client", "Download the JSON of a Desktop app client.")
			return
		}
	} else {
		id := req.ClientID
		if id == "" {
			id = cfg.Microsoft.ClientID
		}
		if !mailClientIDPattern.MatchString(id) {
			writeError(w, http.StatusBadRequest, "bad_client_id", "Paste the Application (client) ID from Overview.")
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	writeEvent := newCLINDJSONEventWriter[mailSignInEvent](w)
	present := func(ctx context.Context, url string) error { return writeEvent(mailSignInEvent{Type: "url", URL: url}) }
	var commit func(func() error) error
	if req.ClientJSON != "" || req.ClientID != "" {
		commit = func(write func() error) error {
			return s.commitMailClient(ctx, req, cfg, snapshot, write)
		}
	}
	readonly := false
	if req.Provider == "gmail" {
		err = manager.WithAuthURLHandler(present).WithTokenCommit(commit).AuthorizePreservingGrantedScopes(ctx, req.Email)
		if err == nil {
			var info oauth.TokenInfo
			info, err = manager.InspectToken(ctx, req.Email)
			if err == nil {
				readonly = oauth.IsNarrowedGmailGrant(info.Scopes)
			}
		}
	} else {
		id := req.ClientID
		if id == "" {
			id = cfg.Microsoft.ClientID
		}
		err = microsoft.NewManager(id, cfg.Microsoft.EffectiveTenantID(), cfg.Microsoft.EffectiveRedirectURI(), cfg.TokensDir(), s.logger).WithAuthURLHandler(present).WithTokenCommit(commit).Authorize(ctx, req.Email)
	}
	if err != nil {
		_ = writeEvent(mailSignInEvent{Type: "error", Error: mailSignInError(err)})
		return
	}
	restart := commit != nil
	if restart {
		s.settingsPendingRestart.Store(true)
	}
	_ = writeEvent(mailSignInEvent{Type: "complete", Readonly: readonly})
}

func (s *Server) commitMailClient(ctx context.Context, req mailSignInRequest, cfg *config.Config, before config.ConfigFile, write func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	published, err := s.saveMailClient(req, cfg, before.ETag)
	if err != nil {
		return err
	}
	if err = write(); err == nil || errors.Is(err, atomicfile.ErrPublished) {
		return err
	}
	_, rollbackErr := config.RestoreConfigFile(cfg.ConfigFilePath(), published, before)
	if rollbackErr == nil && req.ClientJSON != "" {
		rollbackErr = os.Remove(filepath.Join(cfg.TokensDir(), "google_client_secret.json"))
	}
	return errors.Join(err, rollbackErr)
}

func (s *Server) saveMailClient(req mailSignInRequest, cfg *config.Config, etag string) (published config.ConfigFile, err error) {
	var edits []config.Edit
	if req.Provider == "gmail" && req.ClientJSON != "" {
		path := filepath.Join(cfg.TokensDir(), "google_client_secret.json")
		if err := os.MkdirAll(cfg.TokensDir(), 0700); err != nil {
			return published, err
		}
		var file *os.File
		file, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return published, err
		}
		if _, err = file.WriteString(req.ClientJSON); err != nil {
			_ = file.Close()
			_ = os.Remove(path)
			return published, err
		}
		if err = file.Close(); err != nil {
			_ = os.Remove(path)
			return published, err
		}
		defer func() {
			if err != nil {
				_ = os.Remove(path)
			}
		}()
		edits = []config.Edit{{Key: "oauth.client_secrets", Value: path}, {Key: "oauth.client_secrets_command", Remove: true}}
	} else if req.Provider == "microsoft" && req.ClientID != "" {
		edits = []config.Edit{{Key: "microsoft.client_id", Value: req.ClientID}}
	}
	return config.EditConfigFilePrivate(cfg.ConfigFilePath(), etag, edits)
}
func mailSignInError(err error) string {
	if mismatch, ok := errors.AsType[*oauth.TokenMismatchError](err); ok {
		return fmt.Sprintf("You signed in as %s; sign in as %s or change the address.", mismatch.Actual, mismatch.Expected)
	}
	if mismatch, ok := errors.AsType[*microsoft.TokenMismatchError](err); ok {
		return fmt.Sprintf("You signed in as %s; sign in as %s or change the address.", mismatch.Actual, mismatch.Expected)
	}
	if errors.Is(err, config.ErrConfigConflict) {
		return "Settings changed while you signed in; start again."
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Sign-in timed out; start again."
	}
	if errors.Is(err, syscall.EADDRINUSE) {
		return "Finish or close the other msgvault sign-in, then try again."
	}
	if errors.Is(err, oauth.ErrWebClientRedirect) {
		return "Create a Desktop app client, or add http://localhost:8089/callback to the Web client."
	}
	if errors.Is(err, oauth.ErrMissingScopes) {
		return "Sign-in needs all permissions; leave every permission checked and try again."
	}
	return err.Error()
}
