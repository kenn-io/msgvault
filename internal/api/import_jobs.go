package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
)

const (
	importJobsEndpointPath = "/api/v1/imports"
	maxImportRequestBytes  = 16 << 10
)

var (
	errImportAmbiguousSource = errors.New("import account is ambiguous")
	errImportUnsyncable      = errors.New("import account is not syncable")
)

type ImportJobRequest struct {
	Account  string `json:"account" minLength:"1"`
	SourceID int64  `json:"source_id,omitzero" minimum:"1"`
	After    string `json:"after,omitempty" pattern:"^[0-9]{4}-[0-9]{2}-[0-9]{2}$"`
	Before   string `json:"before,omitempty" pattern:"^[0-9]{4}-[0-9]{2}-[0-9]{2}$"`
	Limit    int    `json:"limit,omitzero" minimum:"0"`
	Query    string `json:"query,omitempty" doc:"Gmail search query; not supported for IMAP sources"`
	NoResume bool   `json:"noresume,omitzero"`
}

type ImportJobSummary struct {
	Processed int64 `json:"processed"`
	Added     int64 `json:"added"`
	Updated   int64 `json:"updated"`
	Skipped   int64 `json:"skipped"`
	Errors    int64 `json:"errors"`
}

func (s *ImportJobSummary) add(processed, added, updated, failures int64) {
	s.Processed += processed
	s.Added += added
	s.Updated += updated
	s.Skipped += max(0, processed-added-updated)
	s.Errors += failures
}

type ImportJobResponse struct {
	JobID      string            `json:"job_id"`
	Account    string            `json:"account"`
	Status     string            `json:"status" enum:"pending,running,done,failed"`
	Processed  int64             `json:"processed"`
	Added      int64             `json:"added"`
	Skipped    int64             `json:"skipped"`
	Error      string            `json:"error,omitempty"`
	CreatedAt  time.Time         `json:"created_at"`
	StartedAt  *time.Time        `json:"started_at"`
	FinishedAt *time.Time        `json:"finished_at"`
	Summary    *ImportJobSummary `json:"summary,omitzero" nullable:"false"`
}

type importJobStore interface {
	GetSourcesByIdentifierOrDisplayName(query string) ([]*store.Source, error)
	GetSourceByID(id int64) (*store.Source, error)
	CreateSyncOperation(sourceID int64, operationID string) (*store.SyncOperation, error)
	GetSyncOperation(operationID string) (*store.SyncOperation, error)
}

func registerImportJobRoutes(api huma.API) {
	createOp := rawAPIV1Operation("createImportJob", http.MethodPost, "/imports", "Start a bounded historical import")
	createOp.RequestBody = apiwire.JSONRequestBodyFor[ImportJobRequest](api)
	createOp.Responses = apiwire.JSONResponsesFor[ImportJobResponse](api, http.StatusAccepted)
	apiwire.AddErrorResponses(api, createOp.Responses,
		http.StatusBadRequest, http.StatusConflict, http.StatusNotFound,
		http.StatusRequestEntityTooLarge, http.StatusUnauthorized,
		http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity,
		http.StatusInternalServerError, http.StatusServiceUnavailable,
	)
	apiwire.RegisterRawRoute(api, createOp, withServer((*Server).handleCreateImportJob))

	getOp := rawAPIV1Operation("getImportJob", http.MethodGet, "/imports/{job_id}", "Get historical import status")
	getOp.Responses = apiwire.JSONResponsesFor[ImportJobResponse](api)
	apiwire.AddErrorResponses(api, getOp.Responses, http.StatusNotFound, http.StatusUnauthorized)
	apiwire.RegisterRawRoute(api, getOp, withServer((*Server).handleGetImportJob))
}

func (s *Server) handleCreateImportJob(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeImportJobRequest(w, r)
	if !ok {
		return
	}
	runner, runnerOK := s.store.(CLISyncRunner)
	jobStore, storeOK := s.store.(importJobStore)
	if !runnerOK || !storeOK {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "Historical imports are unavailable")
		return
	}
	sources, err := jobStore.GetSourcesByIdentifierOrDisplayName(req.Account)
	if err != nil {
		s.logger.Error("failed to resolve historical import account", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to resolve import account")
		return
	}
	if req.SourceID != 0 {
		filtered := sources[:0]
		for _, source := range sources {
			if source.ID == req.SourceID {
				filtered = append(filtered, source)
			}
		}
		sources = filtered
	}
	source, err := resolveExactImportSource(sources, req.Account)
	switch {
	case errors.Is(err, errImportAmbiguousSource):
		apiwire.WriteError(w, http.StatusConflict, "ambiguous_account", "Import account matches multiple syncable sources")
		return
	case errors.Is(err, errImportUnsyncable):
		apiwire.WriteError(w, http.StatusUnprocessableEntity, "account_not_syncable", "Import account must be a Gmail or IMAP source")
		return
	case err != nil || source == nil:
		apiwire.WriteError(w, http.StatusNotFound, "not_found", "Import account not found")
		return
	}
	if source.SourceType == "imap" && req.Query != "" {
		apiwire.WriteError(w, http.StatusUnprocessableEntity, "validation_failed", "query is not supported for IMAP imports")
		return
	}

	release, acquired := func() (func(), bool) {
		if s.operationGate == nil {
			return func() {}, true
		}
		return beginGateWorkBounded(r.Context(), s.operationGate, "msgvault historical import")
	}()
	if !acquired {
		writeOperationGateBusy(w, r, s.operationGate)
		return
	}
	jobID, err := newImportJobID()
	if err != nil {
		release()
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to create import job")
		return
	}
	finishIdleWork, idleAcquired := s.idleTracker.BeginWorkContext(r.Context())
	if !idleAcquired {
		release()
		apiwire.WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "Historical imports are unavailable")
		return
	}
	runReq := CLISyncRequest{
		Full: true, SourceID: source.ID, SourceIDSet: true,
		Query: req.Query, NoResume: req.NoResume, Before: req.Before,
		After: req.After, Limit: req.Limit, OperationID: jobID,
	}
	s.importMu.Lock()
	if s.importsClosed {
		s.importMu.Unlock()
		finishIdleWork()
		release()
		apiwire.WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "Historical imports are unavailable")
		return
	}
	s.importWG.Add(1)
	s.importMu.Unlock()
	op, err := jobStore.CreateSyncOperation(source.ID, jobID)
	if err != nil {
		s.importWG.Done()
		finishIdleWork()
		release()
		if errors.Is(err, store.ErrSyncAlreadyActive) {
			apiwire.WriteError(w, http.StatusConflict, "sync_already_active", "Import account already has an active sync")
			return
		}
		s.logger.Error("failed to persist historical import", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to create import job")
		return
	}
	go func() {
		defer s.importWG.Done()
		defer finishIdleWork()
		defer func() {
			if release != nil {
				release()
			}
		}()
		if gate, ok := s.operationGate.(LabeledOperationGate); ok {
			runReq.YieldGate = func() bool {
				release()
				var acquired bool
				release, acquired = gate.BeginLabeledWorkContext(s.importContext, "msgvault historical import")
				return acquired
			}
		}
		err := runner.RunCLISync(s.importContext, runReq, func(CLISyncEvent) error { return nil })
		if err != nil {
			s.logger.Error("historical import failed", "job_id", jobID, "error", err)
		}
	}()

	response, err := importJobResponse(jobStore, op)
	if err != nil {
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to read import job")
		return
	}
	apiwire.WriteJSON(w, http.StatusAccepted, response)
}

func decodeImportJobRequest(w http.ResponseWriter, r *http.Request) (ImportJobRequest, bool) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != apiwire.JSONMediaType {
		apiwire.WriteError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return ImportJobRequest{}, false
	}
	var req ImportJobRequest
	decoder := jsontext.NewDecoder(http.MaxBytesReader(w, r.Body, maxImportRequestBytes), json.RejectUnknownMembers(true))

	if err := json.UnmarshalDecode(decoder, &req); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			apiwire.WriteError(w, http.StatusRequestEntityTooLarge, "request_too_large", "Import request exceeds 16 KiB")
			return ImportJobRequest{}, false
		}
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid import request JSON")
		return ImportJobRequest{}, false
	}
	if !apiwire.RequireSingleJSONValue(w, decoder, "bad_request") {
		return ImportJobRequest{}, false
	}
	req.Account = strings.TrimSpace(req.Account)
	if validationErr := validateImportJobRequest(req); validationErr != "" {
		apiwire.WriteError(w, http.StatusUnprocessableEntity, "validation_failed", validationErr)
		return ImportJobRequest{}, false
	}
	return req, true
}

func (s *Server) handleGetImportJob(w http.ResponseWriter, r *http.Request) {
	jobStore, ok := s.store.(importJobStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "Historical imports are unavailable")
		return
	}
	op, err := jobStore.GetSyncOperation(r.PathValue("job_id"))
	if errors.Is(err, store.ErrSyncRunNotFound) {
		apiwire.WriteError(w, http.StatusNotFound, "not_found", "Import job not found")
		return
	}
	if err != nil {
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to read import job")
		return
	}
	response, err := importJobResponse(jobStore, op)
	if err != nil {
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to read import job")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, response)
}

func importJobResponse(jobStore importJobStore, op *store.SyncOperation) (ImportJobResponse, error) {
	if op == nil {
		return ImportJobResponse{}, store.ErrSyncRunNotFound
	}
	source, err := jobStore.GetSourceByID(op.SourceID)
	if err != nil {
		return ImportJobResponse{}, err
	}
	response := ImportJobResponse{
		JobID: op.ID, Account: source.Identifier, Status: op.Status,
		CreatedAt: op.CreatedAt.UTC(),
	}
	if op.StartedAt.Valid {
		startedAt := op.StartedAt.Time.UTC()
		response.StartedAt = &startedAt
	}
	var summary, scan ImportJobSummary
	var resuming bool
	for _, run := range op.Runs {
		switch {
		case run.SyncType == "incremental" && run.PausedForChange():
			summary.add(run.MessagesAdded, run.MessagesAdded, 0, 0) // Replay skips saved additions.
		case run.SyncType == "incremental" || (!resuming && !run.PausedForChange()):
			summary.add(run.MessagesProcessed, run.MessagesAdded, run.MessagesUpdated, run.ErrorsCount)
		default:
			scan.Added = max(scan.Added, run.MessagesAdded)
			scan.Updated = max(scan.Updated, run.MessagesUpdated)
			scan.Errors = run.ErrorsCount
			scan.Processed = max(scan.Processed, run.MessagesProcessed, scan.Added+scan.Updated)
			resuming = run.PausedForChange()
			if !resuming {
				summary.add(scan.Processed, scan.Added, scan.Updated, scan.Errors)
				scan = ImportJobSummary{}
			}
		}
	}
	summary.add(scan.Processed, scan.Added, scan.Updated, scan.Errors)
	response.Processed = summary.Processed
	response.Added = summary.Added
	response.Skipped = summary.Skipped
	if op.FinishedAt.Valid {
		finishedAt := op.FinishedAt.Time.UTC()
		response.FinishedAt = &finishedAt
	}
	switch op.Status {
	case "done":
		response.Summary = &summary
	case "failed":
		response.Error = "import failed"
	}
	return response, nil
}

func newImportJobID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate import job id: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

func validateImportJobRequest(req ImportJobRequest) string {
	if req.Account == "" {
		return "account is required"
	}
	if req.Limit < 0 {
		return "limit must be a non-negative integer"
	}
	return ValidateImportJobDates(req.After, req.Before)
}

// ValidateImportJobDates checks the optional bounds of a historical import.
func ValidateImportJobDates(afterRaw, beforeRaw string) string {
	after, afterSet, err := parseImportDate(afterRaw)
	if err != nil {
		return "after must use YYYY-MM-DD"
	}
	before, beforeSet, err := parseImportDate(beforeRaw)
	if err != nil {
		return "before must use YYYY-MM-DD"
	}
	if afterSet && beforeSet && !after.Before(before) {
		return "after must be earlier than before"
	}
	return ""
}

func parseImportDate(raw string) (time.Time, bool, error) {
	if raw == "" {
		return time.Time{}, false, nil
	}
	parsed, err := time.Parse("2006-01-02", raw)
	if err != nil {
		return time.Time{}, true, fmt.Errorf("parse import date: %w", err)
	}
	return parsed, true, nil
}

func resolveExactImportSource(sources []*store.Source, account string) (*store.Source, error) {
	var match *store.Source
	selectorFound := false
	for _, source := range sources {
		if source == nil {
			continue
		}
		matchesIdentifier := strings.EqualFold(source.Identifier, account)
		matchesDisplayName := source.DisplayName.Valid && strings.EqualFold(source.DisplayName.String, account)
		if !matchesIdentifier && !matchesDisplayName {
			continue
		}
		selectorFound = true
		sourceType := source.SourceType
		if sourceType == "" {
			sourceType = "gmail"
		}
		if sourceType != "gmail" && sourceType != "imap" {
			continue
		}
		if match != nil {
			return nil, errImportAmbiguousSource
		}
		match = source
	}
	if match != nil {
		return match, nil
	}
	if selectorFound {
		return nil, errImportUnsyncable
	}
	return nil, store.ErrSourceNotFound
}
