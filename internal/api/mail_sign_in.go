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
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/config"
	imapclient "go.kenn.io/msgvault/internal/imap"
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
	// Loopback marks a sign-in URL that returns to this computer's loopback
	// callback, which a browser on another computer can't load.
	Loopback bool `json:"loopback,omitzero"`
}

var errMailAlreadyAdded = errors.New("mail account already added")

var mailClientIDPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func registerMailSignInRoutes(api huma.API) {
	get := rawAPIV1Operation("getMailSignIn", http.MethodGet, "/mail-sign-in", "Get mail sign-in settings")
	get.Responses = apiwire.JSONResponsesFor[mailSignInStatus](api)
	apiwire.AddErrorResponses(api, get.Responses, http.StatusBadRequest, http.StatusUnauthorized, http.StatusInternalServerError)
	apiwire.RegisterRawRoute(api, get, withServer((*Server).handleGetMailSignIn))
	registerAPIV1RawHumaNDJSONRouteWithRequest[mailSignInRequest, mailSignInEvent](api, "startMailSignIn", http.MethodPost, "/mail-sign-in", "Sign in to mail", withServer((*Server).handleStartMailSignIn))
}
func (s *Server) handleGetMailSignIn(w http.ResponseWriter, r *http.Request) {
	_, cfg, err := s.readPersistedSettings()
	if err != nil {
		apiwire.WriteError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	status := mailSignInStatus{GoogleServiceAccount: cfg.OAuth.ServiceAccountKeyFor("") != "", GoogleClient: cfg.OAuth.ServiceAccountKeyFor("") != "" || cfg.OAuth.ClientSecrets != "" || len(cfg.OAuth.ClientSecretsCommand) > 0, MicrosoftClient: cfg.Microsoft.ClientID != "", MicrosoftRedirectURI: cfg.Microsoft.EffectiveRedirectURI()}
	apiwire.WriteJSON(w, http.StatusOK, status)
}
func (s *Server) handleStartMailSignIn(w http.ResponseWriter, r *http.Request) {
	var req mailSignInRequest
	if !decodeStrictSettingsJSON(w, r, &req) {
		return
	}
	req.Email = strings.TrimSpace(req.Email)
	address, err := mail.ParseAddress(req.Email)
	if (req.Provider != sourceTypeGmail && req.Provider != "microsoft") || err != nil || address.Address != req.Email || (req.Provider == "microsoft" && req.ClientJSON != "") || (req.Provider == sourceTypeGmail && req.ClientID != "") {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Enter a valid email address and provider")
		return
	}
	snapshot, cfg, err := s.readPersistedSettings()
	if err != nil {
		apiwire.WriteError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	if req.Provider == sourceTypeGmail {
		if err := s.checkGmailAccount(req.Email); err != nil {
			writeMailAccountError(w, err)
			return
		}
	}
	if req.Provider == "microsoft" {
		if err := s.checkMicrosoftAccount(req.Email); err != nil {
			if errors.Is(err, errMailAlreadyAdded) {
				apiwire.WriteError(w, http.StatusConflict, "already_added", "This Microsoft account is already added. Use msgvault add-o365 to reauthorize it.")
			} else {
				writeMailAccountError(w, err)
			}
			return
		}
	}
	app := cfg.Microsoft
	if (req.Provider == sourceTypeGmail && req.ClientJSON != "" && (cfg.OAuth.ServiceAccountKeyFor("") != "" || cfg.OAuth.ClientSecrets != "" || len(cfg.OAuth.ClientSecretsCommand) > 0)) || (req.Provider == "microsoft" && req.ClientID != "" && app.ClientID != "") {
		apiwire.WriteError(w, http.StatusConflict, "client_configured", "A client is already configured")
		return
	}
	if req.Provider == sourceTypeGmail && req.ClientJSON != "" {
		if _, statErr := os.Stat(filepath.Join(cfg.TokensDir(), "google_client_secret.json")); statErr == nil {
			apiwire.WriteError(w, http.StatusConflict, "client_file_exists", "Remove or move the existing google_client_secret.json in the tokens directory, then try again.")
			return
		} else if !errors.Is(statErr, os.ErrNotExist) {
			apiwire.WriteError(w, http.StatusInternalServerError, "client_file_unavailable", "Could not check the Google client file")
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
			apiwire.WriteError(w, http.StatusBadRequest, "bad_client", message)
			return
		}
		info, inspectErr := manager.InspectToken(r.Context(), req.Email)
		if inspectErr != nil {
			apiwire.WriteError(w, http.StatusInternalServerError, "token_lookup_failed", inspectErr.Error())
			return
		}
		if !info.Exists || info.DifferentClient {
			aliases, aliasErr := manager.SameClientEquivalentTokenEmails(r.Context(), req.Email)
			if aliasErr != nil {
				apiwire.WriteError(w, http.StatusInternalServerError, "token_lookup_failed", aliasErr.Error())
				return
			}
			if len(aliases) > 0 {
				apiwire.WriteError(w, http.StatusConflict, "account_alias", fmt.Sprintf("This Google account is already saved as %s. Enter that address.", aliases[0]))
				return
			}
		}
	} else if !mailClientIDPattern.MatchString(clientID) {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_client_id", "Paste the Application (client) ID from Overview.")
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
		manager := microsoft.NewManager(clientID, app.EffectiveTenantID(), app.EffectiveRedirectURI(), cfg.TokensDir(), s.logger)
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

func (s *Server) checkMicrosoftAccount(email string) error {
	st, ok := s.store.(interface {
		ListSources(sourceType string) ([]*store.Source, error)
	})
	if !ok {
		return errors.New("mail sign-in is unavailable")
	}
	for _, sourceType := range []string{"imap", "msmail"} {
		sources, err := st.ListSources(sourceType)
		if err != nil {
			return err
		}
		for _, source := range sources {
			if source.SourceType == "msmail" && strings.EqualFold(source.Identifier, email) {
				return errMailAlreadyAdded
			}
			if source.SourceType == "imap" {
				parsed, err := imapclient.ParseIdentifier(source.Identifier)
				if err == nil && strings.EqualFold(parsed.Username, email) && (strings.EqualFold(parsed.Host, "outlook.office365.com") || strings.EqualFold(parsed.Host, "outlook.office.com")) {
					return errMailAlreadyAdded
				}
			}
		}
	}
	return nil
}

func writeMailAccountError(w http.ResponseWriter, err error) {
	if errors.Is(err, errMailAlreadyAdded) {
		apiwire.WriteError(w, http.StatusConflict, "already_added", "This mail account is already added. Use a different address.")
		return
	}
	apiwire.WriteError(w, http.StatusInternalServerError, "account_lookup_failed", err.Error())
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
