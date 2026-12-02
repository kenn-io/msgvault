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
	"go.kenn.io/msgvault/internal/daemonclient"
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
	Email    string `json:"email,omitempty"`
	URL      string `json:"url,omitempty"`
	Error    string `json:"error,omitempty"`
	Readonly bool   `json:"readonly,omitzero"`
}

var mailClientIDPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (s *Server) registerMailSignInRoutes(api huma.API) {
	get := rawAPIV1Operation("getMailSignIn", http.MethodGet, "/mail-sign-in", "Get mail sign-in settings")
	get.Parameters = append(get.Parameters, queryStringParam("provider", "Mail provider", false), queryStringParam("email", "Account email", false))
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
	status := mailSignInStatus{GoogleServiceAccount: cfg.OAuth.ServiceAccountKeyFor("") != "", GoogleClient: cfg.OAuth.ServiceAccountKeyFor("") != "" || cfg.OAuth.ClientSecrets != "" || len(cfg.OAuth.ClientSecretsCommand) > 0, MicrosoftClient: cfg.Microsoft.ClientID != "", MicrosoftRedirectURI: cfg.Microsoft.EffectiveRedirectURI()}
	provider, email := r.URL.Query().Get("provider"), strings.TrimSpace(r.URL.Query().Get("email"))
	if email != "" && (provider == sourceTypeGmail || provider == "microsoft") {
		app, _, lookupErr := s.mailAccountApp(provider, email)
		if lookupErr != nil {
			writeError(w, http.StatusInternalServerError, "account_lookup_failed", lookupErr.Error())
			return
		}
		if app != "" {
			if provider == sourceTypeGmail {
				_, err = cfg.OAuth.CredentialsFor(app)
				status.GoogleServiceAccount = cfg.OAuth.ServiceAccountKeyFor(app) != ""
				status.GoogleClient = status.GoogleServiceAccount || err == nil
			} else {
				var ms config.MicrosoftConfig
				ms, _, err = microsoft.MailApp(cfg, app)
				status.MicrosoftClient = err == nil
				if err == nil {
					status.MicrosoftRedirectURI = ms.EffectiveRedirectURI()
				}
			}
		}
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
	if (req.Provider == "gmail" && req.ClientJSON != "" && (cfg.OAuth.ServiceAccountKeyFor("") != "" || cfg.OAuth.ClientSecrets != "" || len(cfg.OAuth.ClientSecretsCommand) > 0)) || (req.Provider == "microsoft" && req.ClientID != "" && cfg.Microsoft.ClientID != "") {
		writeError(w, http.StatusConflict, "client_configured", "A client is already configured")
		return
	}
	app, canonicalEmail, err := s.mailAccountApp(req.Provider, req.Email)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "account_lookup_failed", err.Error())
		return
	}
	req.Email = canonicalEmail
	if app != "" && (req.ClientJSON != "" || req.ClientID != "") {
		writeError(w, http.StatusConflict, "client_configured", "A client is already configured")
		return
	}
	if req.Provider == "gmail" && cfg.OAuth.ServiceAccountKeyFor(app) != "" {
		// Registration validates the delegated account before creating the source.
		_ = newCLINDJSONEventWriter[mailSignInEvent](w)(mailSignInEvent{Type: cliStreamEventTypeComplete, Email: req.Email})
		return
	}
	msApp, tokenDir, err := microsoft.MailApp(cfg, appIfMicrosoft(req.Provider, app))
	if err != nil && req.Provider == "microsoft" {
		writeError(w, http.StatusBadRequest, "bad_client_id", err.Error())
		return
	}

	if req.Provider == "gmail" && req.ClientJSON != "" {
		if _, statErr := os.Stat(filepath.Join(cfg.TokensDir(), "google_client_secret.json")); statErr == nil {
			writeError(w, http.StatusConflict, "client_file_exists", "Remove or move the existing google_client_secret.json in the tokens directory, then try again.")
			return
		} else if !errors.Is(statErr, os.ErrNotExist) {
			writeError(w, http.StatusInternalServerError, "client_file_unavailable", "Could not check the Google client file")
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
			id = msApp.ClientID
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
			id = msApp.ClientID
		}
		err = microsoft.NewManager(id, msApp.EffectiveTenantID(), msApp.EffectiveRedirectURI(), tokenDir, s.logger).WithAuthURLHandler(present).WithTokenCommit(commit).Authorize(ctx, req.Email)
	}
	if err != nil {
		_ = writeEvent(mailSignInEvent{Type: "error", Error: mailSignInError(err)})
		return
	}
	_ = writeEvent(mailSignInEvent{Type: cliStreamEventTypeComplete, Readonly: readonly, Email: req.Email})
}

func appIfMicrosoft(provider, app string) string {
	if provider == "microsoft" {
		return app
	}
	return ""
}

func (s *Server) mailAccountApp(provider, email string) (string, string, error) {
	if provider == "gmail" {
		st, ok := s.store.(importJobStore)
		if !ok {
			return "", "", errors.New("mail sign-in is unavailable")
		}
		sources, err := st.GetSourcesByIdentifierOrDisplayName(email)
		if err != nil {
			return "", "", err
		}
		var match *store.Source
		ambiguous, retired := false, false
		for _, source := range sources {
			if source.SourceType != sourceTypeGmail || !strings.EqualFold(source.Identifier, email) {
				continue
			}
			if source.MergedIntoSourceID != 0 {
				retired = true
				continue
			}
			if source.Identifier == email {
				return source.OAuthApp.String, source.Identifier, nil
			}
			ambiguous = match != nil
			match = source
		}
		if ambiguous {
			return "", "", fmt.Errorf("multiple Gmail mail sources match %s", email)
		}
		if match != nil {
			return match.OAuthApp.String, match.Identifier, nil
		}
		if retired {
			return "", "", fmt.Errorf("gmail source for %s: %w", email, store.ErrSourceRetired)
		}
		return "", email, nil
	}
	lister, ok := s.store.(interface {
		ListSources(filter string) ([]*store.Source, error)
	})
	if !ok {
		return "", "", errors.New("mail sign-in is unavailable")
	}
	sources, err := lister.ListSources("imap")
	if err != nil {
		return "", "", err
	}
	accounts := make([]daemonclient.CLIAccount, 0, len(sources))
	for _, source := range sources {
		account := daemonclient.CLIAccount{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier, OAuthApp: source.OAuthApp.String, MergedIntoSourceID: source.MergedIntoSourceID}
		if source.SyncConfig.Valid {
			if cfg, err := imapclient.ConfigFromJSON(source.SyncConfig.String); err == nil {
				account.AuthMethod = string(cfg.EffectiveAuthMethod())
			}
		}
		accounts = append(accounts, account)
	}
	account, unknown, err := microsoft.SelectMailAccount(accounts, email, false)
	if err != nil {
		return "", "", err
	}
	if unknown {
		return "", "", errors.New("cannot determine the IMAP authentication method")
	}
	if account != nil {
		parsed, err := imapclient.ParseIdentifier(account.Identifier)
		if err != nil {
			return "", "", err
		}
		return account.OAuthApp, parsed.Username, nil
	}
	return "", email, nil
}

func (s *Server) commitMailClient(ctx context.Context, req mailSignInRequest, cfg *config.Config, before config.ConfigFile, write func() error) error {
	// Account registration saves the whole config; keep it outside this transaction.
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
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
	if rollbackErr == nil && req.Provider == sourceTypeGmail && req.ClientJSON != "" {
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
	return config.EditConfigFilePrivate(cfg.ConfigFilePath(), etag, edits)
}
func mailSignInError(err error) string {
	if errors.Is(err, os.ErrExist) {
		return "Remove or move the existing google_client_secret.json in the tokens directory, then try again."
	}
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
	// Windows returns WSAEADDRINUSE instead of syscall.EADDRINUSE.
	const windowsAddressInUse = syscall.Errno(10048)
	if errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, windowsAddressInUse) {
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
