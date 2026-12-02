package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/microsoft"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
)

type mailSignInRequest struct {
	Provider   string `json:"provider" enum:"gmail,microsoft"`
	Email      string `json:"email"`
	ClientJSON string `json:"client_json,omitempty"`
	ClientID   string `json:"client_id,omitempty"`
}
type mailSignInStatus struct {
	GoogleClient         bool   `json:"google_client"`
	GoogleServiceAccount bool   `json:"google_service_account"`
	MicrosoftClient      bool   `json:"microsoft_client"`
	MicrosoftRedirectURI string `json:"microsoft_redirect_uri"`
}
type mailSignInEvent struct {
	Type     string `json:"type"`
	URL      string `json:"url,omitempty"`
	Error    string `json:"error,omitempty"`
	Readonly bool   `json:"readonly,omitzero"`
}

var errMailAlreadyAdded = errors.New("mail account already added")

var mailClientIDPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (s *Server) registerMailSignInRoutes(api huma.API) {
	get := rawAPIV1Operation("getMailSignIn", http.MethodGet, "/mail-sign-in", "Get mail sign-in settings")
	get.Parameters = append(get.Parameters, queryStringParam("provider", "Mail provider", false), queryStringParam("email", "Account email", false))
	get.Responses = jsonResponsesFor[mailSignInStatus](api)
	addErrorResponses(api, get.Responses, http.StatusUnauthorized, http.StatusConflict, http.StatusInternalServerError)
	registerRawHumaRoute(api, get, s.handleGetMailSignIn)
	registerAPIV1RawHumaNDJSONRouteWithRequest[mailSignInRequest, mailSignInEvent](api, "startMailSignIn", http.MethodPost, "/mail-sign-in", "Sign in to mail", s.handleStartMailSignIn)
}
func (s *Server) handleGetMailSignIn(w http.ResponseWriter, r *http.Request) {
	_, cfg, err := s.readPersistedSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	status := mailSignInStatus{GoogleServiceAccount: cfg.OAuth.ServiceAccountKeyFor("") != "", GoogleClient: cfg.OAuth.ServiceAccountKeyFor("") != "" || cfg.OAuth.ClientSecrets != "" || len(cfg.OAuth.ClientSecretsCommand) > 0, MicrosoftClient: cfg.Microsoft.ClientID != "", MicrosoftRedirectURI: cfg.Microsoft.EffectiveRedirectURI()}
	if err := s.checkMailAccount(r.Context(), r.URL.Query().Get("provider"), strings.TrimSpace(r.URL.Query().Get("email"))); err != nil {
		writeMailAccountError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}
func (s *Server) handleStartMailSignIn(w http.ResponseWriter, r *http.Request) {
	var req mailSignInRequest
	if !decodeStrictSettingsJSON(w, r, &req) {
		return
	}
	req.Email = strings.TrimSpace(req.Email)
	address, err := mail.ParseAddress(req.Email)
	if (req.Provider != sourceTypeGmail && req.Provider != "microsoft") || err != nil || address.Address != req.Email || (req.Provider == "microsoft" && req.ClientJSON != "") || (req.Provider == sourceTypeGmail && req.ClientID != "") {
		writeError(w, http.StatusBadRequest, "bad_request", "Enter a valid email address and provider")
		return
	}
	snapshot, cfg, err := s.readPersistedSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	if err := s.checkMailAccount(r.Context(), req.Provider, req.Email); err != nil {
		writeMailAccountError(w, err)
		return
	}
	if (req.Provider == sourceTypeGmail && req.ClientJSON != "" && (cfg.OAuth.ServiceAccountKeyFor("") != "" || cfg.OAuth.ClientSecrets != "" || len(cfg.OAuth.ClientSecretsCommand) > 0)) || (req.Provider == "microsoft" && req.ClientID != "" && cfg.Microsoft.ClientID != "") {
		writeError(w, http.StatusConflict, "client_configured", "A client is already configured")
		return
	}
	if req.Provider == sourceTypeGmail && req.ClientJSON != "" {
		if _, statErr := os.Stat(filepath.Join(cfg.TokensDir(), "google_client_secret.json")); statErr == nil {
			writeError(w, http.StatusConflict, "client_file_exists", "Remove or move the existing google_client_secret.json in the tokens directory, then try again.")
			return
		} else if !errors.Is(statErr, os.ErrNotExist) {
			writeError(w, http.StatusInternalServerError, "client_file_unavailable", "Could not check the Google client file")
			return
		}
	}
	var manager *oauth.Manager
	clientID := cmp.Or(req.ClientID, cfg.Microsoft.ClientID)
	if req.Provider == sourceTypeGmail {
		if req.ClientJSON != "" {
			manager, err = oauth.NewManagerFromClientJSON([]byte(req.ClientJSON), cfg.TokensDir(), cfg.OAuth.Tokens, s.logger, oauth.Scopes)
		} else {
			var credentials config.OAuthApp
			credentials, err = cfg.OAuth.CredentialsFor("")
			if err == nil {
				manager, err = oauth.NewManagerWithCredentials(r.Context(), credentials, cfg.TokensDir(), cfg.OAuth.Tokens, s.logger, oauth.Scopes)
			}
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_client", "Download the JSON of a Desktop app client.")
			return
		}
		info, inspectErr := manager.InspectToken(r.Context(), req.Email)
		if inspectErr != nil {
			writeError(w, http.StatusInternalServerError, "token_lookup_failed", inspectErr.Error())
			return
		}
		if !info.Exists || info.DifferentClient {
			aliases, aliasErr := manager.SameClientEquivalentTokenEmails(r.Context(), req.Email)
			if aliasErr != nil {
				writeError(w, http.StatusInternalServerError, "token_lookup_failed", aliasErr.Error())
				return
			}
			if len(aliases) > 0 {
				writeError(w, http.StatusConflict, "account_alias", fmt.Sprintf("This Google account is already saved as %s. Enter that address.", aliases[0]))
				return
			}
		}
	} else if !mailClientIDPattern.MatchString(clientID) {
		writeError(w, http.StatusBadRequest, "bad_client_id", "Paste the Application (client) ID from Overview.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	writeEvent := newCLINDJSONEventWriter[mailSignInEvent](w)
	present := func(ctx context.Context, url string) error { return writeEvent(mailSignInEvent{Type: "url", URL: url}) }
	var published config.ConfigFile
	saveClient := func() error {
		s.cfgMu.Lock()
		defer s.cfgMu.Unlock()
		var saveErr error
		published, saveErr = s.saveMailClient(req, cfg, snapshot.ETag)
		return saveErr
	}
	if req.Provider == sourceTypeGmail {
		if req.ClientJSON != "" {
			manager = manager.WithBeforeTokenSave(saveClient)
		}
		err = manager.WithAuthURLHandler(present).AuthorizePreservingGrantedScopes(ctx, req.Email)
	} else {
		manager := microsoft.NewManager(clientID, cfg.Microsoft.EffectiveTenantID(), cfg.Microsoft.EffectiveRedirectURI(), cfg.TokensDir(), s.logger)
		if req.ClientID != "" {
			manager = manager.WithBeforeTokenSave(saveClient)
		}
		err = manager.WithAuthURLHandler(present).Authorize(ctx, req.Email)
	}
	tokenSaved := err == nil
	readonly := false
	if err == nil && req.Provider == sourceTypeGmail {
		var info oauth.TokenInfo
		info, err = manager.InspectToken(ctx, req.Email)
		if err == nil {
			readonly = oauth.IsNarrowedGmailGrant(info.Scopes)
		}
	}
	if err != nil {
		if !tokenSaved && published.Exists {
			s.cfgMu.Lock()
			_, restoreErr := config.RestoreConfigFile(cfg.ConfigFilePath(), published, snapshot)
			clientPath := filepath.Join(cfg.TokensDir(), "google_client_secret.json")
			if restoreErr == nil && req.Provider == sourceTypeGmail && cfg.OAuth.ClientSecrets != clientPath {
				restoreErr = os.Remove(clientPath)
			}
			s.cfgMu.Unlock()
			err = errors.Join(err, restoreErr)
		}
		_ = writeEvent(mailSignInEvent{Type: "error", Error: err.Error()})
		return
	}
	_ = writeEvent(mailSignInEvent{Type: cliStreamEventTypeComplete, Readonly: readonly})
}

func writeMailAccountError(w http.ResponseWriter, err error) {
	if errors.Is(err, errMailAlreadyAdded) {
		writeError(w, http.StatusConflict, "already_added", "This mail account is already added. Use a different address.")
		return
	}
	writeError(w, http.StatusInternalServerError, "account_lookup_failed", err.Error())
}

func (s *Server) checkMailAccount(ctx context.Context, provider, email string) error {
	if email == "" {
		return nil
	}
	if provider == sourceTypeGmail {
		return s.checkGmailAccount(email)
	}
	if provider != "microsoft" {
		return nil
	}
	lister, ok := s.store.(interface {
		ListSourcesContext(ctx context.Context, sourceType string) ([]*store.Source, error)
	})
	if !ok {
		return errors.New("mail sign-in is unavailable")
	}
	sources, err := lister.ListSourcesContext(ctx, "")
	if err != nil {
		return err
	}
	for _, source := range sources {
		if (source.SourceType == "imap" && microsoft.MatchesIMAPMailbox(source.Identifier, email)) || (source.SourceType == "msmail" && strings.EqualFold(source.Identifier, email)) {
			return errMailAlreadyAdded
		}
	}
	return nil
}

func (s *Server) checkGmailAccount(email string) error {
	st, ok := s.store.(importJobStore)
	if !ok {
		return errors.New("mail sign-in is unavailable")
	}
	sources, err := st.GetSourcesByIdentifierOrDisplayName(email)
	if err != nil {
		return err
	}
	for _, source := range sources {
		if source.SourceType == sourceTypeGmail && strings.EqualFold(source.Identifier, email) {
			return errMailAlreadyAdded
		}
	}
	return nil
}

func (s *Server) saveMailClient(req mailSignInRequest, cfg *config.Config, etag string) (published config.ConfigFile, err error) {
	var edits []config.Edit
	if req.Provider == sourceTypeGmail && req.ClientJSON != "" {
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
				snapshot, readErr := config.ReadConfigFile(cfg.ConfigFilePath())
				if readErr == nil {
					current, loadErr := config.LoadConfigFile(snapshot, "")
					if loadErr == nil && current.OAuth.ClientSecrets != path {
						_ = os.Remove(path)
					}
				}
			}
		}()
		edits = []config.Edit{{Key: "oauth.client_secrets", Value: path}, {Key: "oauth.client_secrets_command", Remove: true}}
	} else if req.Provider == "microsoft" && req.ClientID != "" {
		edits = []config.Edit{{Key: "microsoft.client_id", Value: req.ClientID}}
	}
	published, err = config.EditConfigFilePrivate(cfg.ConfigFilePath(), etag, edits)
	return published, err
}
