package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/store"
)

type TriageFeedbackStore interface {
	RecordTriageFeedbackContext(context.Context, store.TriageFeedbackInput) (*store.TriageFeedback, error)
	TriageExclusionsContext(context.Context, store.TriageFilter) (*store.TriageExclusions, error)
	RemoveTriageExclusionContext(context.Context, int64) error
}

func (s *Server) registerTriageFeedbackRoutes(api huma.API) {
	record := rawAPIV1Operation("recordTriageFeedback", http.MethodPost, "/triage-feedback", "Record an explicit correction for a shared triage category")
	record.Description = "Owner only. Supply identifier_type, identifier and category, or reconfirm_id for a rolled-back exclusion. Only human or instructed agent removals count. Ten in the same category within 15 minutes undo exclusions learned in that window. Batch entries count but never create exclusions."
	record.RequestBody = jsonRequestBodyFor[store.TriageFeedbackInput](api)
	record.Responses = jsonResponsesFor[store.TriageFeedback](api)

	list := rawAPIV1Operation("listTriageExclusions", http.MethodGet, "/triage-exclusions", "List active and rolled-back triage exclusions")
	list.Parameters = []*huma.Param{
		queryStringParam("category", "Shared category name", false),
		queryStringParam("identifier_type", "Exact handle type, required with identifier", false),
		queryStringParam("identifier", "Handle to resolve through current person bindings", false),
	}
	list.Responses = jsonResponsesFor[store.TriageExclusions](api)

	remove := rawAPIV1Operation("removeTriageExclusion", http.MethodDelete, "/triage-exclusions/{id}", "Remove an active triage exclusion and retain its feedback")
	addPositiveInt64PathParameter(&remove, "id", "Active exclusion ID")
	remove.Responses = rawHumaResponses(http.StatusNoContent)
	addErrorResponses(api, remove.Responses, http.StatusNotFound)
	for _, op := range []huma.Operation{record, list, remove} {
		addErrorResponses(api, op.Responses, http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusServiceUnavailable)
		registerRawHumaRoute(api, op, s.handleTriageFeedback)
	}
}

func (s *Server) handleTriageFeedback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	backend, ok := s.store.(TriageFeedbackStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "Triage feedback storage unavailable")
		return
	}
	var result any
	var err error
	switch r.Method {
	case http.MethodPost:
		var in store.TriageFeedbackInput
		fields, ok := decodeEntityRequestFields(w, r, &in, "triage feedback")
		if !ok {
			return
		}
		for _, field := range fields {
			if isJSONNull(field) {
				writeError(w, http.StatusBadRequest, "bad_request", "Omit unused triage fields instead of sending null")
				return
			}
		}
		result, err = backend.RecordTriageFeedbackContext(r.Context(), in)
	case http.MethodGet:
		filter := store.TriageFilter{IncludeRolledBack: true}
		query, parseErr := url.ParseQuery(r.URL.RawQuery)
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "Malformed triage filters")
			return
		}
		for name, values := range query {
			if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
				writeError(w, http.StatusBadRequest, "bad_request", "Expected a single nonempty filter value")
				return
			}
			switch name {
			case "category":
				filter.Category = values[0]
			case "identifier_type":
				filter.IdentifierType = values[0]
			case "identifier":
				filter.Identifier = values[0]
			default:
				writeError(w, http.StatusBadRequest, "bad_request", "Unknown triage filter")
				return
			}
		}
		result, err = backend.TriageExclusionsContext(r.Context(), filter)
	case http.MethodDelete:
		id, parseErr := positivePathID(r)
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "Expected a positive exclusion ID")
			return
		}
		err = backend.RemoveTriageExclusionContext(r.Context(), id)
		if err == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, result)
	case errors.Is(err, store.ErrInvalidTriageCategory):
		writeError(w, http.StatusBadRequest, "invalid_triage_category", err.Error())
	case errors.Is(err, store.ErrUnknownTriageConversation):
		writeError(w, http.StatusBadRequest, "unknown_triage_conversation", err.Error())
	case errors.Is(err, store.ErrInvalidTriageReconfirmation):
		writeError(w, http.StatusBadRequest, "invalid_triage_reconfirmation", err.Error())
	case errors.Is(err, store.ErrInvalidTriageFeedback):
		writeError(w, http.StatusBadRequest, "invalid_triage_feedback", err.Error())
	case errors.Is(err, store.ErrTriageExclusionNotFound):
		writeError(w, http.StatusNotFound, "exclusion_not_found", err.Error())
	default:
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "Triage feedback unavailable")
	}
}
