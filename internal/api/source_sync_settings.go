package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
)

const sourceSyncSettingsRoute = "/sources/{source_id}/sync-settings"

type MailSyncSettings struct {
	Schedule       string    `json:"schedule"`
	Enabled        bool      `json:"enabled"`
	SkipSpamTrash  *bool     `json:"skip_spam_trash,omitempty"`
	SkipFolders    *[]string `json:"skip_folders,omitempty"`
	PendingRestart bool      `json:"pending_restart"`
	NextSyncAt     *string   `json:"next_sync_at,omitempty"`
}

type MailSyncUpdate struct {
	Schedule      string    `json:"schedule"`
	Enabled       bool      `json:"enabled"`
	SkipSpamTrash *bool     `json:"skip_spam_trash,omitempty"`
	SkipFolders   *[]string `json:"skip_folders,omitempty"`
}

type mailSyncStore interface {
	GetSourceByIDContext(context.Context, int64) (*store.Source, error)
	GetSourcesByIdentifierOrDisplayNameContext(context.Context, string) ([]*store.Source, error)
}

func isMailSyncSource(sourceType string) bool {
	switch sourceType {
	case "", sourceTypeGmail, "imap", "msmail":
		return true
	default:
		return false
	}
}

func sameMailSyncAccount(left, right *store.Source) bool {
	if left.ID == right.ID {
		return true
	}
	gmail := func(sourceType string) bool { return sourceType == "" || sourceType == sourceTypeGmail }
	return gmail(left.SourceType) && gmail(right.SourceType) && strings.EqualFold(left.Identifier, right.Identifier)
}

func resolveScheduledAccounts(ctx context.Context, st mailSyncStore, selector string) ([]*store.Source, error) {
	matches, err := st.GetSourcesByIdentifierOrDisplayNameContext(ctx, selector)
	if err != nil {
		return nil, err
	}
	var accounts []*store.Source
	for _, match := range matches {
		if match.MergedIntoSourceID != 0 || !(isMailSyncSource(match.SourceType) || match.SourceType == "teams" || (match.SourceType == "discord" && match.Identifier == selector)) {
			continue
		}
		duplicate := false
		for _, account := range accounts {
			if sameMailSyncAccount(account, match) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			accounts = append(accounts, match)
		}
	}
	return accounts, nil
}

func (s *Server) registerSourceSyncSettingsRoutes(api huma.API) {
	for _, spec := range []struct{ id, method string }{{"getSourceSyncSettings", http.MethodGet}, {"putSourceSyncSettings", http.MethodPut}} {
		op := rawAPIV1Operation(spec.id, spec.method, sourceSyncSettingsRoute, "Read or update mail account sync settings")
		op.Parameters = append(op.Parameters, &huma.Param{Name: "source_id", In: pathKey, Required: true, Schema: &huma.Schema{Type: huma.TypeInteger}})
		if spec.method == http.MethodPut {
			op.Parameters = append(op.Parameters, &huma.Param{Name: ifMatchHeaderName, In: headerParamLocation, Required: true, Schema: &huma.Schema{Type: huma.TypeString}})
			op.RequestBody = jsonRequestBodyFor[MailSyncUpdate](api)
		}
		op.Responses = jsonResponsesFor[MailSyncSettings](api)
		for _, status := range []int{400, 404, 409, 412, 422, 428} {
			op.Responses[httpStatusKey(status)] = errorResponseFor(api)
		}
		addSettingsETagHeader(op.Responses[httpStatusKey(http.StatusOK)])
		registerRawHumaRoute(api, op, s.handleSourceSyncSettings)
	}
}

func (s *Server) handleSourceSyncSettings(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("source_id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, 400, "invalid_source_id", "Source ID must be a positive integer")
		return
	}
	st, ok := s.store.(mailSyncStore)
	if !ok {
		writeError(w, 503, "store_unavailable", "Database not available")
		return
	}
	source, err := st.GetSourceByIDContext(r.Context(), id)
	if errors.Is(err, store.ErrSourceNotFound) {
		writeError(w, 404, "source_not_found", "Source not found")
		return
	}
	if err != nil {
		writeError(w, 500, "internal_error", "Failed to retrieve source")
		return
	}
	if source.MergedIntoSourceID != 0 {
		writeError(w, 404, "source_not_found", "Source not found")
		return
	}
	if !isMailSyncSource(source.SourceType) {
		writeError(w, 400, "source_not_mail", "Source is not a mail account")
		return
	}
	var request MailSyncUpdate
	var ifMatch string
	if r.Method == http.MethodPut {
		ifMatch, ok = requiredSingleIfMatch(w, r)
		if !ok {
			return
		}
		if !decodeStrictSettingsJSON(w, r, &request) {
			return
		}
		if (source.SourceType != "imap" && request.SkipFolders != nil) || (source.SourceType != "" && source.SourceType != "gmail" && request.SkipSpamTrash != nil) {
			writeError(w, 400, "invalid_field", "Field does not apply to this account")
			return
		}
		if request.Enabled && scheduler.ValidateCronExpr(request.Schedule) != nil {
			writeError(w, 422, "validation_failed", "Enter a valid schedule")
			return
		}
	}
	snapshot, cfg, err := s.readPersistedSettings()
	if err != nil {
		writeError(w, 500, "settings_read_failed", "Could not read settings")
		return
	}
	selector := source.Identifier
	var account config.AccountSchedule
	found := false
	for _, entry := range cfg.Accounts {
		matches, err := resolveScheduledAccounts(r.Context(), st, entry.Email)
		if err != nil {
			writeError(w, 500, "internal_error", "Failed to resolve account")
			return
		}
		contains := false
		for _, match := range matches {
			contains = contains || sameMailSyncAccount(match, source)
		}
		if !contains {
			continue
		}
		if len(matches) != 1 || found {
			writeError(w, 409, "ambiguous_account", "Account selector matches multiple sources")
			return
		}
		found, account, selector = true, entry, entry.Email
	}
	if r.Method == http.MethodPut {
		if ifMatch != snapshot.ETag {
			writeError(w, 412, "settings_conflict", "Settings changed elsewhere")
			return
		}
		if !request.Enabled {
			request.Schedule = account.Schedule
		}
		if !found && (request.Enabled || request.Schedule != "" || (request.SkipSpamTrash != nil && *request.SkipSpamTrash)) {
			candidates := []string{source.Identifier}
			if source.DisplayName.Valid && source.DisplayName.String != "" {
				candidates = append(candidates, source.DisplayName.String)
			}
			if source.Alias != "" {
				candidates = append(candidates, source.Alias)
			}
			unique := false
			for _, candidate := range candidates {
				matches, err := resolveScheduledAccounts(r.Context(), st, candidate)
				if err != nil {
					writeError(w, 500, "internal_error", "Failed to resolve account")
					return
				}
				selected := len(matches) == 1 && sameMailSyncAccount(matches[0], source)
				if selected {
					selector, unique = candidate, true
					break
				}
			}
			if !unique {
				writeError(w, 409, "ambiguous_account", "Account selector matches multiple sources")
				return
			}
		}
		written, err := config.EditMailAccountSync(s.cfg.ConfigFilePath(), ifMatch, selector, source.Identifier, config.MailAccountSync{Schedule: request.Schedule, Enabled: request.Enabled, SkipSpamTrash: request.SkipSpamTrash, SkipFolders: request.SkipFolders})
		if err != nil {
			if errors.Is(err, config.ErrConfigChanged) {
				s.settingsPendingRestart.Store(true)
			}
			s.writeSettingsConfigError(w, err)
			return
		}
		if written.ETag != snapshot.ETag {
			s.settingsPendingRestart.Store(true)
		}
		snapshot = written
		account.Schedule, account.Enabled = request.Schedule, request.Enabled
		if request.SkipSpamTrash != nil {
			account.GmailSkipSpamTrash = *request.SkipSpamTrash
		}
		if request.SkipFolders != nil {
			if cfg.Sync.IMAPSkipFolders == nil {
				cfg.Sync.IMAPSkipFolders = make(map[string][]string)
			}
			cfg.Sync.IMAPSkipFolders[source.Identifier] = *request.SkipFolders
		}
	}
	response := MailSyncSettings{Schedule: account.Schedule, Enabled: account.Enabled, PendingRestart: s.settingsPendingRestart.Load()}
	if source.SourceType == "" || source.SourceType == "gmail" {
		response.SkipSpamTrash = &account.GmailSkipSpamTrash
	}
	if source.SourceType == "imap" {
		folders := cfg.Sync.IMAPSkipFolders[source.Identifier]
		if folders == nil {
			folders = []string{}
		}
		response.SkipFolders = &folders
	}
	if s.scheduler != nil {
		for _, status := range s.scheduler.Status() {
			if status.Email == selector && !status.NextRun.IsZero() {
				response.NextSyncAt = nullableTimePtr(status.NextRun)
				break
			}
		}
	}
	w.Header().Set(etagHeaderName, snapshot.ETag)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, response)
}
