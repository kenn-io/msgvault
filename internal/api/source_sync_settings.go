package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
)

const sourceSyncSettingsRoute = "/sources/{source_id}/sync-settings"
const sourceSyncSettingsIDParam = "source_id"
const sourceTypeIMAP = "imap"

type MailSyncSettings struct {
	Schedule       string    `json:"schedule"`
	Enabled        bool      `json:"enabled"`
	SkipSpamTrash  *bool     `json:"skip_spam_trash,omitempty"`
	SkipFolders    *[]string `json:"skip_folders,omitempty"`
	PendingRestart bool      `json:"pending_restart"`
	NextSyncAt     *string   `json:"next_sync_at,omitempty"`
	SharedSchedule []string  `json:"shared_schedule,omitempty"`
}

type MailSyncUpdate struct {
	Schedule      *string   `json:"schedule,omitempty"`
	Enabled       *bool     `json:"enabled,omitempty"`
	SkipSpamTrash *bool     `json:"skip_spam_trash,omitempty"`
	SkipFolders   *[]string `json:"skip_folders,omitempty"`
}

func isMailSyncSource(sourceType string) bool {
	switch sourceType {
	case sourceTypeGmail, sourceTypeIMAP, "msmail":
		return true
	default:
		return false
	}
}

type scheduleSourceResolver interface {
	GetSourcesByIdentifierOrDisplayNameContext(ctx context.Context, query string) ([]*store.Source, error)
}

func registerSourceSyncSettingsRoutes(api huma.API) {
	for _, spec := range []struct{ id, method string }{{"getSourceSyncSettings", http.MethodGet}, {"putSourceSyncSettings", http.MethodPut}} {
		op := rawAPIV1Operation(spec.id, spec.method, sourceSyncSettingsRoute, "Read or update mail account sync settings")
		op.Parameters = append(op.Parameters, &huma.Param{Name: sourceSyncSettingsIDParam, In: apiwire.PathKey, Required: true, Schema: &huma.Schema{Type: huma.TypeInteger}})
		if spec.method == http.MethodPut {
			op.Parameters = append(op.Parameters, &huma.Param{Name: apiwire.IfMatchHeaderName, In: apiwire.HeaderParamLocation, Required: true, Schema: &huma.Schema{Type: huma.TypeString}})
			op.RequestBody = apiwire.JSONRequestBodyFor[MailSyncUpdate](api)
		}
		op.Responses = apiwire.JSONResponsesFor[MailSyncSettings](api)
		for _, status := range []int{400, 404, 409, 412, 422, 428} {
			op.Responses[apiwire.HTTPStatusKey(status)] = apiwire.ErrorResponseFor(api)
		}
		addSettingsETagHeader(op.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
		apiwire.RegisterRawRoute(api, op, withServer((*Server).handleSourceSyncSettings))
	}
}

func (s *Server) handleSourceSyncSettings(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue(sourceSyncSettingsIDParam), 10, 64)
	if err != nil || id <= 0 {
		apiwire.WriteError(w, 400, "invalid_source_id", "Source ID must be a positive integer")
		return
	}
	st, ok := s.store.(agentGrantSourceResolver)
	if !ok {
		apiwire.WriteError(w, 503, "store_unavailable", "Database not available")
		return
	}
	source, err := st.GetSourceByIDContext(r.Context(), id)
	if errors.Is(err, store.ErrSourceNotFound) {
		apiwire.WriteError(w, 404, "source_not_found", "Source not found")
		return
	}
	if err != nil {
		apiwire.WriteError(w, 500, "internal_error", "Failed to retrieve source")
		return
	}
	if source.MergedIntoSourceID != 0 {
		apiwire.WriteError(w, 404, "source_not_found", "Source not found")
		return
	}
	if !isMailSyncSource(source.SourceType) {
		apiwire.WriteError(w, 400, "source_not_mail", "Source is not a mail account")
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
		if (source.SourceType != sourceTypeIMAP && request.SkipFolders != nil) || (source.SourceType != "gmail" && request.SkipSpamTrash != nil) {
			apiwire.WriteError(w, 400, "invalid_field", "Field does not apply to this account")
			return
		}
		if (request.Schedule == nil) != (request.Enabled == nil) {
			apiwire.WriteError(w, 400, "invalid_field", "Schedule and enabled must be supplied together")
			return
		}
		if request.Enabled != nil && *request.Enabled && scheduler.ValidateCronExpr(*request.Schedule) != nil {
			apiwire.WriteError(w, 422, "validation_failed", "Enter a valid schedule")
			return
		}
	}
	snapshot, cfg, err := s.readPersistedSettings()
	if err != nil {
		apiwire.WriteError(w, 500, "settings_read_failed", "Could not read settings")
		return
	}
	resolver, ok := s.store.(scheduleSourceResolver)
	if !ok {
		apiwire.WriteError(w, 503, "store_unavailable", "Database not available")
		return
	}
	var account config.AccountSchedule
	label := source.Identifier
	var shared []string
	var ruleLabels, scheduleLabels []string
	var disabledScheduleLabels []string
	var disabledScheduleMatches []*store.Source
	var fallback *config.AccountSchedule
	var fallbackMatches []*store.Source
	sharedNames := func(matches []*store.Source) {
		for _, match := range matches {
			if match.SourceType != source.SourceType {
				name := map[string]string{"gmail": "Gmail", sourceTypeIMAP: "IMAP", "msmail": "Microsoft mail", "teams": "Teams", "discord": "Discord"}[match.SourceType]
				if !slices.Contains(shared, name) {
					shared = append(shared, name)
				}
			}
		}
	}
	for _, entry := range cfg.Accounts {
		matches, lookupErr := resolver.GetSourcesByIdentifierOrDisplayNameContext(r.Context(), entry.Email)
		if lookupErr != nil {
			apiwire.WriteError(w, 500, "internal_error", "Failed to resolve schedule")
			return
		}
		matches, _ = scheduler.SelectSyncSources(matches, entry.Email)
		if !slices.ContainsFunc(matches, func(match *store.Source) bool { return match.ID == source.ID }) {
			continue
		}
		if entry.GmailSkipSpamTrash {
			account.GmailSkipSpamTrash = true
			ruleLabels = append(ruleLabels, entry.Email)
		}
		if fallback == nil || entry.Schedule != "" || fallback.Schedule == "" {
			fallback = &entry
			fallbackMatches = matches
		}
		if entry.Enabled && entry.Schedule != "" {
			scheduleLabels = append(scheduleLabels, entry.Email)
			label = entry.Email
			account.Schedule, account.Enabled = entry.Schedule, entry.Enabled
			sharedNames(matches)
		} else if entry.Schedule != "" {
			disabledScheduleLabels = append(disabledScheduleLabels, entry.Email)
			disabledScheduleMatches = append(disabledScheduleMatches, matches...)
		}
	}
	if account.Schedule == "" {
		if fallback != nil {
			label = fallback.Email
			account.Schedule, account.Enabled = fallback.Schedule, fallback.Enabled
			sharedNames(fallbackMatches)
		} else {
			matches, lookupErr := resolver.GetSourcesByIdentifierOrDisplayNameContext(r.Context(), label)
			if lookupErr != nil {
				apiwire.WriteError(w, 500, "internal_error", "Failed to resolve schedule")
				return
			}
			matches, _ = scheduler.SelectSyncSources(matches, label)
			sharedNames(matches)
		}
	}
	if r.Method == http.MethodPut {
		if (fallback == nil && request.Enabled != nil && *request.Enabled) || (len(ruleLabels) == 0 && request.SkipSpamTrash != nil && *request.SkipSpamTrash) {
			matches, lookupErr := resolver.GetSourcesByIdentifierOrDisplayNameContext(r.Context(), source.Identifier)
			if lookupErr != nil {
				apiwire.WriteError(w, 500, "internal_error", "Failed to resolve schedule")
				return
			}
			matches, _ = scheduler.SelectSyncSources(matches, source.Identifier)
			if !slices.ContainsFunc(matches, func(match *store.Source) bool { return match.ID == source.ID }) {
				apiwire.WriteError(w, 409, "ambiguous_source", "Account identifier matches another source")
				return
			}
		}
		schedule, enabled := account.Schedule, account.Enabled
		restoreSchedules := request.Enabled != nil && *request.Enabled && len(scheduleLabels) == 0 && len(disabledScheduleLabels) > 0
		if restoreSchedules {
			scheduleLabels = disabledScheduleLabels
			sharedNames(disabledScheduleMatches)
		}
		if request.Schedule != nil {
			enabled = *request.Enabled
			if enabled {
				schedule = *request.Schedule
			}
		}
		written, err := config.EditMailAccountSync(s.cfg.ConfigFilePath(), ifMatch, source.Identifier, config.MailAccountSync{ScheduleLabel: label, ScheduleLabels: scheduleLabels, RestoreSchedules: restoreSchedules, RuleLabels: ruleLabels, Schedule: schedule, Enabled: enabled, KeepSchedule: request.Schedule == nil || (fallback == nil && !enabled), SkipSpamTrash: request.SkipSpamTrash, SkipFolders: request.SkipFolders})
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
		account.Schedule, account.Enabled = schedule, enabled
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
	response := MailSyncSettings{Schedule: account.Schedule, Enabled: account.Enabled, PendingRestart: s.settingsPendingRestart.Load(), SharedSchedule: shared}
	if source.SourceType == "gmail" {
		response.SkipSpamTrash = &account.GmailSkipSpamTrash
	}
	if source.SourceType == sourceTypeIMAP {
		folders := cfg.Sync.IMAPSkipFolders[source.Identifier]
		if folders == nil {
			folders = []string{}
		}
		response.SkipFolders = &folders
	}
	if s.scheduler != nil {
		for _, status := range s.scheduler.Status() {
			if status.Email == label && !status.NextRun.IsZero() {
				response.NextSyncAt = nullableTimePtr(status.NextRun)
				break
			}
		}
	}
	w.Header().Set(apiwire.ETagHeaderName, snapshot.ETag)
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, response)
}
