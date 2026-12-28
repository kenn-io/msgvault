package api

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/jsonexact"
	"go.kenn.io/msgvault/internal/store"
)

const savedViewsPath = "/api/v1/saved-views"

type SavedViewStore interface {
	ListSourcesContext(ctx context.Context, sourceType string) ([]*store.Source, error)
	CreateSavedView(ctx context.Context, input store.SavedViewInput) (*store.SavedView, error)
	ListSavedViews(ctx context.Context) ([]store.SavedView, error)
	GetSavedView(ctx context.Context, id int64) (*store.SavedView, error)
	UpdateSavedView(ctx context.Context, id, expectedRevision int64, input store.SavedViewInput) (*store.SavedView, error)
	DeleteSavedView(ctx context.Context, id, expectedRevision int64) error
}

type SavedView struct {
	IncompatibilityReason string         `json:"incompatibility_reason,omitempty" doc:"Definition validation error that prevents this Saved View from executing"`
	ID                    int64          `json:"id"`
	Name                  string         `json:"name"`
	Description           *string        `json:"description,omitzero" nullable:"false"`
	CanonicalState        jsontext.Value `json:"canonical_state" doc:"Stored definition, including incompatible values; check incompatibility_reason before execution"`
	SchemaVersion         int            `json:"schema_version"`
	Revision              int64          `json:"revision"`
	CreatedAt             time.Time      `json:"created_at"`
	UpdatedAt             time.Time      `json:"updated_at"`
}

type SavedViewsResponse struct {
	SavedViews []SavedView `json:"saved_views"`
}

type CreateSavedViewRequest struct {
	Name           string                       `json:"name"`
	Description    *string                      `json:"description,omitzero" nullable:"false"`
	CanonicalState store.SavedViewStateEnvelope `json:"canonical_state"`
	SchemaVersion  int                          `json:"schema_version"`
}

type PatchSavedViewRequest struct {
	Name           *string                       `json:"name,omitzero" nullable:"false"`
	Description    *string                       `json:"description,omitzero" nullable:"false"`
	CanonicalState *store.SavedViewStateEnvelope `json:"canonical_state,omitzero" nullable:"false"`
	SchemaVersion  *int                          `json:"schema_version,omitzero" nullable:"false"`
}

func registerSavedViewRoutes(api huma.API) {
	list := rawAPIV1Operation("listSavedViews", http.MethodGet, "/saved-views", "List shared analytical Saved Views")
	list.Responses = apiwire.JSONResponsesFor[SavedViewsResponse](api)
	apiwire.RegisterRawRoute(api, list, withServer((*Server).handleListSavedViews))

	create := rawAPIV1Operation("createSavedView", http.MethodPost, "/saved-views", "Create a shared analytical Saved View")
	create.RequestBody = apiwire.JSONRequestBodyFor[CreateSavedViewRequest](api)
	create.Responses = apiwire.JSONResponsesFor[SavedView](api, http.StatusCreated)
	addSavedViewETagHeader(create.Responses[apiwire.HTTPStatusKey(http.StatusCreated)])
	apiwire.AddErrorResponses(api, create.Responses, http.StatusBadRequest, http.StatusConflict, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, create, withServer((*Server).handleCreateSavedView))

	get := rawAPIV1Operation("getSavedView", http.MethodGet, "/saved-views/{id}", "Get a shared analytical Saved View")
	addSavedViewIDParameter(&get)
	get.Responses = apiwire.JSONResponsesFor[SavedView](api)
	addSavedViewETagHeader(get.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, get.Responses, http.StatusNotFound, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, get, withServer((*Server).handleGetSavedView))

	patch := rawAPIV1Operation("patchSavedView", http.MethodPatch, "/saved-views/{id}", "Update a shared analytical Saved View")
	patch.Description = "Sending canonical_state without schema_version keeps the stored schema version, so schema 1 keeps pipes as literal text. Send schema_version 2 to adopt pipe OR, or 3 for local date offsets."
	addSavedViewIDParameter(&patch)
	addSavedViewIfMatchParameter(&patch)
	patch.RequestBody = apiwire.JSONRequestBodyFor[PatchSavedViewRequest](api)
	patch.Responses = apiwire.JSONResponsesFor[SavedView](api)
	addSavedViewETagHeader(patch.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, patch.Responses, http.StatusBadRequest, http.StatusConflict, http.StatusNotFound,
		http.StatusPreconditionRequired, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, patch, withServer((*Server).handlePatchSavedView))

	remove := rawAPIV1Operation("deleteSavedView", http.MethodDelete, "/saved-views/{id}", "Delete a shared analytical Saved View")
	addSavedViewIDParameter(&remove)
	addSavedViewIfMatchParameter(&remove)
	remove.Responses = apiwire.RawHumaResponses(http.StatusNoContent)
	remove.Responses["default"] = apiwire.ErrorResponseFor(api)
	apiwire.AddErrorResponses(api, remove.Responses, http.StatusBadRequest, http.StatusUnauthorized,
		http.StatusConflict, http.StatusNotFound, http.StatusPreconditionRequired,
		http.StatusInternalServerError, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, remove, withServer((*Server).handleDeleteSavedView))

	registerRunSavedViewRoute(api)
}

func addSavedViewIDParameter(operation *huma.Operation) {
	operation.Parameters = append(operation.Parameters, &huma.Param{
		Name: "id", In: apiwire.PathKey, Required: true, Description: "Saved View ID",
		Schema: &huma.Schema{Type: huma.TypeInteger, Format: apiwire.FormatInt64},
	})
}

func addSavedViewIfMatchParameter(operation *huma.Operation) {
	operation.Parameters = append(operation.Parameters, &huma.Param{
		Name: apiwire.IfMatchHeaderName, In: apiwire.HeaderParamLocation, Required: true,
		Description: "Strong ETag returned by the latest Saved View read",
		Schema:      &huma.Schema{Type: huma.TypeString},
	})
}

func addSavedViewETagHeader(response *huma.Response) {
	response.Headers = map[string]*huma.Param{
		apiwire.ETagHeaderName: {
			Description: "Strong Saved View revision tag for optimistic concurrency",
			Schema:      &huma.Schema{Type: huma.TypeString},
		},
	}
}

func (s *Server) handleListSavedViews(w http.ResponseWriter, r *http.Request) {
	if !s.requireSavedViewStore(w) {
		return
	}
	views, err := s.savedViewStore.ListSavedViews(r.Context())
	if err != nil {
		s.writeSavedViewError(w, err)
		return
	}
	response := SavedViewsResponse{SavedViews: make([]SavedView, 0, len(views))}
	var sources savedViewSources
	for i := range views {
		_, err := sources.prepare(r.Context(), s.savedViewStore, views[i])
		if err != nil && !isSavedViewIncompatibility(err) {
			s.writeSavedViewError(w, err)
			return
		}
		response.SavedViews = append(response.SavedViews, savedViewResponse(&views[i], err))
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, response)
}

func (s *Server) handleCreateSavedView(w http.ResponseWriter, r *http.Request) {
	if !s.requireSavedViewStore(w) {
		return
	}
	var request CreateSavedViewRequest
	fields, ok := decodeSavedViewRequest(w, r, &request)
	if !ok {
		return
	}
	canonicalState, present := fields["canonical_state"]
	if !present || apiwire.IsJSONNull(canonicalState) {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "canonical_state is required and must not be null")
		return
	}
	input := savedViewInput(request.Name, request.Description, canonicalState, request.SchemaVersion)
	var sources savedViewSources
	if _, err := sources.prepare(r.Context(), s.savedViewStore, store.SavedView{
		CanonicalState: input.CanonicalState, SchemaVersion: input.SchemaVersion,
	}); err != nil {
		s.writeSavedViewError(w, err)
		return
	}
	created, err := s.savedViewStore.CreateSavedView(r.Context(), input)
	if err != nil {
		s.writeSavedViewError(w, err)
		return
	}
	response := savedViewResponse(created, nil)
	w.Header().Set(apiwire.ETagHeaderName, savedViewETag(*created))
	w.Header().Set("Location", savedViewsPath+"/"+strconv.FormatInt(created.ID, 10))
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusCreated, response)
}

func (s *Server) handleGetSavedView(w http.ResponseWriter, r *http.Request) {
	if !s.requireSavedViewStore(w) {
		return
	}
	id, ok := savedViewID(w, r)
	if !ok {
		return
	}
	view, err := s.savedViewStore.GetSavedView(r.Context(), id)
	if err != nil {
		s.writeSavedViewError(w, err)
		return
	}
	var sources savedViewSources
	_, incompatibility := sources.prepare(r.Context(), s.savedViewStore, *view)
	if incompatibility != nil && !isSavedViewIncompatibility(incompatibility) {
		s.writeSavedViewError(w, incompatibility)
		return
	}
	response := savedViewResponse(view, incompatibility)
	w.Header().Set(apiwire.ETagHeaderName, savedViewETag(*view))
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, response)
}

func (s *Server) handlePatchSavedView(w http.ResponseWriter, r *http.Request) {
	if !s.requireSavedViewStore(w) {
		return
	}
	id, ok := savedViewID(w, r)
	if !ok {
		return
	}
	revision, ok := savedViewIfMatch(w, r, id)
	if !ok {
		return
	}
	var request PatchSavedViewRequest
	fields, ok := decodeSavedViewRequest(w, r, &request)
	if !ok {
		return
	}
	if canonicalState, present := fields["canonical_state"]; present && apiwire.IsJSONNull(canonicalState) {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "canonical_state must not be null")
		return
	}
	if request.Name == nil && request.Description == nil && request.CanonicalState == nil && request.SchemaVersion == nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "At least one Saved View field is required")
		return
	}
	current, err := s.savedViewStore.GetSavedView(r.Context(), id)
	if err != nil {
		s.writeSavedViewError(w, err)
		return
	}
	if current.Revision != revision {
		s.writeSavedViewError(w, store.ErrSavedViewRevisionConflict)
		return
	}
	input := store.SavedViewInput{
		Name: current.Name, Description: current.Description,
		CanonicalState: current.CanonicalState, SchemaVersion: current.SchemaVersion,
	}
	if request.Name != nil {
		input.Name = *request.Name
	}
	if request.Description != nil {
		input.Description = normalizedDescription(request.Description)
	}
	if request.CanonicalState != nil {
		input.CanonicalState = append(jsontext.Value(nil), fields["canonical_state"]...)
	}
	if request.SchemaVersion != nil {
		input.SchemaVersion = *request.SchemaVersion
	}
	var sources savedViewSources
	if _, err := sources.prepare(r.Context(), s.savedViewStore, store.SavedView{
		CanonicalState: input.CanonicalState, SchemaVersion: input.SchemaVersion,
	}); err != nil {
		s.writeSavedViewError(w, err)
		return
	}
	updated, err := s.savedViewStore.UpdateSavedView(r.Context(), id, revision, input)
	if err != nil {
		s.writeSavedViewError(w, err)
		return
	}
	response := savedViewResponse(updated, nil)
	w.Header().Set(apiwire.ETagHeaderName, savedViewETag(*updated))
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, response)
}

func (s *Server) handleDeleteSavedView(w http.ResponseWriter, r *http.Request) {
	if !s.requireSavedViewStore(w) {
		return
	}
	id, ok := savedViewID(w, r)
	if !ok {
		return
	}
	revision, ok := savedViewIfMatch(w, r, id)
	if !ok {
		return
	}
	if err := s.savedViewStore.DeleteSavedView(r.Context(), id, revision); err != nil {
		s.writeSavedViewError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) requireSavedViewStore(w http.ResponseWriter) bool {
	if s.savedViewStore != nil {
		return true
	}
	apiwire.WriteError(w, http.StatusServiceUnavailable, "saved_views_unavailable", "Saved Views are unavailable")
	return false
}

func decodeSavedViewRequest(
	w http.ResponseWriter, r *http.Request, target any,
) (map[string]jsontext.Value, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid Saved View request")
		return nil, false
	}
	if err := jsonexact.Validate(body, target); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid Saved View request")
		return nil, false
	}
	decoder := jsontext.NewDecoder(bytes.NewReader(body), json.RejectUnknownMembers(true), jsonexact.PreserveNumbers)

	if err := json.UnmarshalDecode(decoder, target); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid Saved View request")
		return nil, false
	}
	if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid Saved View request")
		return nil, false
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid Saved View request")
		return nil, false
	}
	return fields, true
}

func savedViewInput(
	name string, description *string, state jsontext.Value, schemaVersion int,
) store.SavedViewInput {
	return store.SavedViewInput{
		Name: name, Description: normalizedDescription(description),
		CanonicalState: append(jsontext.Value(nil), state...), SchemaVersion: schemaVersion,
	}
}

func normalizedDescription(description *string) *string {
	if description == nil || strings.TrimSpace(*description) == "" {
		return nil
	}
	value := *description
	return &value
}

// savedViewResponse preserves the stored definition even when preparation failed.
// Callers reuse their preparation result so constructing a response never validates
// or decodes the definition again.
func savedViewResponse(view *store.SavedView, incompatibility error) SavedView {
	var reason string
	if incompatibility != nil {
		reason = incompatibility.Error()
	}
	return SavedView{
		IncompatibilityReason: reason,
		ID:                    view.ID, Name: view.Name, Description: view.Description,
		CanonicalState: view.CanonicalState, SchemaVersion: view.SchemaVersion, Revision: view.Revision,
		CreatedAt: view.CreatedAt, UpdatedAt: view.UpdatedAt,
	}
}

func savedViewID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_saved_view_id", "Saved View ID must be a positive integer")
		return 0, false
	}
	return id, true
}

func savedViewETag(view store.SavedView) string {
	return fmt.Sprintf(`"saved-view-%d-r%d"`, view.ID, view.Revision)
}

func savedViewIfMatch(w http.ResponseWriter, r *http.Request, id int64) (int64, bool) {
	values := r.Header.Values(apiwire.IfMatchHeaderName)
	if len(values) == 0 || (len(values) == 1 && strings.TrimSpace(values[0]) == "") {
		apiwire.WriteError(w, http.StatusPreconditionRequired, "if_match_required", "If-Match is required")
		return 0, false
	}
	if len(values) != 1 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_if_match", "If-Match must contain exactly one revision tag")
		return 0, false
	}
	prefix := fmt.Sprintf(`"saved-view-%d-r`, id)
	value := strings.TrimSpace(values[0])
	if !strings.HasPrefix(value, prefix) || !strings.HasSuffix(value, `"`) {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_if_match", "If-Match is not a Saved View revision tag")
		return 0, false
	}
	revision, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(value, prefix), `"`), 10, 64)
	if err != nil || revision <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_if_match", "If-Match is not a Saved View revision tag")
		return 0, false
	}
	return revision, true
}

func (s *Server) writeSavedViewError(w http.ResponseWriter, err error) {
	if apiwire.WriteIfContextError(w, err) {
		return
	}
	switch {
	case errors.Is(err, store.ErrSavedViewNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "saved_view_not_found", "Saved View not found")
	case errors.Is(err, store.ErrSavedViewNameConflict):
		apiwire.WriteError(w, http.StatusConflict, "saved_view_name_conflict", "A Saved View with that name already exists")
	case errors.Is(err, store.ErrSavedViewRevisionConflict):
		apiwire.WriteError(w, http.StatusConflict, "saved_view_revision_conflict", "Saved View changed; reload and retry")
	case isSavedViewIncompatibility(err):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_saved_view", err.Error())
	default:
		apiwire.WriteError(w, http.StatusInternalServerError, "saved_view_failed", "Saved View operation failed")
	}
}

var errSavedViewAccountMissing = errors.New("an account filter in this view matches no accounts in the archive")

func isSavedViewIncompatibility(err error) bool {
	return errors.Is(err, store.ErrSavedViewInvalidState) ||
		errors.Is(err, store.ErrSavedViewUnsupportedSchemaVersion) ||
		errors.Is(err, errSavedViewAccountMissing)
}

// savedViewSources loads the account catalog at most once per request.
type savedViewSources struct{ ids map[int64]bool }

func (sources *savedViewSources) prepare(ctx context.Context, st SavedViewStore, view store.SavedView) (preparedSavedView, error) {
	prepared, err := prepareSavedView(view)
	if err != nil {
		return prepared, err
	}
	for _, filter := range prepared.state.Filters {
		ids := filter.SourceIDs()
		if len(ids) == 0 {
			continue
		}
		if sources.ids == nil {
			all, err := st.ListSourcesContext(ctx, "")
			if err != nil {
				return preparedSavedView{}, err
			}
			sources.ids = make(map[int64]bool, len(all))
			for _, source := range all {
				sources.ids[source.ID] = true
			}
		}
		if !slices.ContainsFunc(ids, func(id int64) bool { return sources.ids[id] }) {
			return preparedSavedView{}, errSavedViewAccountMissing
		}
	}
	return prepared, nil
}
