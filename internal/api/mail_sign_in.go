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
	imapclient "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/microsoft"
	"go.kenn.io/msgvault/internal/microsoftmail"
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
	get.Parameters = []*huma.Param{queryStringParam("email", "Microsoft mailbox address", false)}
	get.Responses = jsonResponsesFor[mailSignInStatus](api)
	addErrorResponses(api, get.Responses, http.StatusBadRequest, http.StatusUnauthorized, http.StatusInternalServerError)
	registerRawHumaRoute(api, get, s.handleGetMailSignIn)
	registerAPIV1RawHumaNDJSONRouteWithRequest[mailSignInRequest, mailSignInEvent](api, "startMailSignIn", http.MethodPost, "/mail-sign-in", "Sign in to mail", s.handleStartMailSignIn)
}
func (s *Server) handleGetMailSignIn(w http.ResponseWriter, r *http.Request) {
	_, cfg, err := s.readPersistedSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	app := cfg.Microsoft
	if email := strings.TrimSpace(r.URL.Query().Get("email")); email != "" {
		app, _, _, err = s.microsoftMailSignInApp(cfg, email)
		if err != nil {
			writeError(w, http.StatusBadRequest, "account_lookup_failed", err.Error())
			return
		}
	}
	status := mailSignInStatus{GoogleServiceAccount: cfg.OAuth.ServiceAccountKeyFor("") != "", GoogleClient: cfg.OAuth.ServiceAccountKeyFor("") != "" || cfg.OAuth.ClientSecrets != "" || len(cfg.OAuth.ClientSecretsCommand) > 0, MicrosoftClient: app.ClientID != "", MicrosoftRedirectURI: app.EffectiveRedirectURI()}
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
	if req.Provider == sourceTypeGmail {
		if err := s.checkGmailAccount(req.Email); err != nil {
			writeMailAccountError(w, err)
			return
		}
	}
	app, tokenDir := cfg.Microsoft, cfg.TokensDir()
	if req.Provider == "microsoft" {
		app, tokenDir, req.Email, err = s.microsoftMailSignInApp(cfg, req.Email)
		if tokenDir != cfg.TokensDir() && req.ClientID != "" && strings.EqualFold(req.ClientID, app.ClientID) {
			req.ClientID = ""
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "account_lookup_failed", err.Error())
			return
		}
	}
	if (req.Provider == sourceTypeGmail && req.ClientJSON != "" && (cfg.OAuth.ServiceAccountKeyFor("") != "" || cfg.OAuth.ClientSecrets != "" || len(cfg.OAuth.ClientSecretsCommand) > 0)) || (req.Provider == "microsoft" && req.ClientID != "" && app.ClientID != "") {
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
	clientID := cmp.Or(req.ClientID, app.ClientID)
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
			message := "Download the JSON of a Desktop app client."
			if req.ClientJSON == "" {
				message = "Could not read the saved Google client file. Repair it on the server computer."
				if len(cfg.OAuth.ClientSecretsCommand) > 0 {
					message = "Could not read Google client credentials: " + err.Error() + ". Repair the credential command on the server computer."
				} else if errors.Is(err, os.ErrNotExist) {
					message = "The saved Google client file is missing. Restore it on the server computer."
				}
			}
			writeError(w, http.StatusBadRequest, "bad_client", message)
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
	saveClient := func() error {
		s.cfgMu.Lock()
		defer s.cfgMu.Unlock()
		return s.saveMailClient(req, cfg, snapshot.ETag)
	}
	if req.Provider == sourceTypeGmail {
		if req.ClientJSON != "" {
			manager = manager.WithBeforeTokenSave(saveClient)
		}
		err = manager.WithAuthURLHandler(present).AuthorizePreservingGrantedScopes(ctx, req.Email)
	} else {
		manager := microsoft.NewManager(clientID, app.EffectiveTenantID(), app.EffectiveRedirectURI(), tokenDir, s.logger)
		if req.ClientID != "" {
			manager = manager.WithBeforeTokenSave(saveClient)
		}
		err = manager.WithAuthURLHandler(present).Authorize(ctx, req.Email)
	}
	readonly := false
	if err == nil && req.Provider == sourceTypeGmail {
		var info oauth.TokenInfo
		info, err = manager.InspectToken(ctx, req.Email)
		if err == nil {
			readonly = oauth.IsNarrowedGmailGrant(info.Scopes)
		}
	}
	if err != nil {
		_ = writeEvent(mailSignInEvent{Type: "error", Error: err.Error()})
		return
	}
	_ = writeEvent(mailSignInEvent{Type: cliStreamEventTypeComplete, Readonly: readonly})
}

func (s *Server) microsoftMailSignInApp(cfg *config.Config, email string) (config.MicrosoftConfig, string, string, error) {
	st, ok := s.store.(interface {
		ListSources(sourceType string) ([]*store.Source, error)
	})
	if !ok {
		return config.MicrosoftConfig{}, "", "", errors.New("mail sign-in is unavailable")
	}
	sources, err := st.ListSources("imap")
	if err != nil {
		return config.MicrosoftConfig{}, "", "", err
	}
	account, unknown, err := microsoftmail.SelectAccount(microsoftmail.Accounts(sources), email, false)
	if err != nil {
		return config.MicrosoftConfig{}, "", "", err
	}
	if unknown {
		return config.MicrosoftConfig{}, "", "", errors.New("cannot determine the IMAP authentication method")
	}
	name := ""
	if account != nil {
		name = account.OAuthApp
		parsed, parseErr := imapclient.ParseIdentifier(account.Identifier)
		if parseErr != nil {
			return config.MicrosoftConfig{}, "", "", parseErr
		}
		email = parsed.Username
	}
	app, dir, err := microsoftmail.App(cfg, name)
	return app, dir, email, err
}

func writeMailAccountError(w http.ResponseWriter, err error) {
	if errors.Is(err, errMailAlreadyAdded) {
		writeError(w, http.StatusConflict, "already_added", "This mail account is already added. Use a different address.")
		return
	}
	writeError(w, http.StatusInternalServerError, "account_lookup_failed", err.Error())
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

func (s *Server) saveMailClient(req mailSignInRequest, cfg *config.Config, etag string) (err error) {
	var edits []config.Edit
	if req.Provider == sourceTypeGmail && req.ClientJSON != "" {
		path := filepath.Join(cfg.TokensDir(), "google_client_secret.json")
		if err := os.MkdirAll(cfg.TokensDir(), 0700); err != nil {
			return err
		}
		var file *os.File
		file, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		if _, err = file.WriteString(req.ClientJSON); err != nil {
			_ = file.Close()
			_ = os.Remove(path)
			return err
		}
		if err = file.Close(); err != nil {
			_ = os.Remove(path)
			return err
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
	_, err = config.EditConfigFilePrivate(cfg.ConfigFilePath(), etag, edits)
	return err
}
