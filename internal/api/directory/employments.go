package directory

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vcardmap"
)

const EmploymentsPath = "/api/v1/employments"

// EmploymentStore is the feature-local capability for temporal employment
// association records and the derived current-company projection.
type EmploymentStore interface {
	AddEmploymentContext(ctx context.Context, input store.EmploymentInput) (*store.Employment, error)
	GetEmploymentContext(ctx context.Context, id int64) (*store.Employment, error)
	UpdateEmploymentContext(ctx context.Context, id, expectedRevision int64, input store.EmploymentInput) (*store.Employment, error)
	EndEmploymentContext(ctx context.Context, id, expectedRevision int64, endDate store.PartialDate) (*store.Employment, error)
	SetPrimaryEmploymentContext(ctx context.Context, id, expectedRevision int64) (*store.Employment, error)
	DeleteEmploymentContext(ctx context.Context, id, expectedRevision int64) error
	ListEmploymentsContext(ctx context.Context, filter store.EmploymentFilter) ([]store.Employment, error)
	PrimaryCurrentEmploymentContext(ctx context.Context, personID int64) (store.EmploymentProjection, bool, error)
}

// EmploymentBody is the full mutable field set. Partial dates are inbound
// truncated ISO 8601 strings while responses expose their known components.
type EmploymentBody struct {
	PersonID       int64    `json:"person_id"`
	OrganizationID int64    `json:"organization_id"`
	Title          *string  `json:"title,omitzero" nullable:"true"`
	Role           *string  `json:"role,omitzero" nullable:"true"`
	Department     *string  `json:"department,omitzero" nullable:"true"`
	Location       *string  `json:"location,omitzero" nullable:"true"`
	AddressID      *int64   `json:"address_id,omitzero" nullable:"true"`
	Description    *string  `json:"description,omitzero" nullable:"true"`
	StartDate      *string  `json:"start_date,omitzero" nullable:"true"`
	EndDate        *string  `json:"end_date,omitzero" nullable:"true"`
	IsCurrent      *bool    `json:"is_current,omitzero" nullable:"true"`
	IsPrimary      *bool    `json:"is_primary,omitzero" nullable:"true"`
	Source         string   `json:"source" enum:"user,carddav_import,vcard_import,archive_observation,extraction,enrichment,system"`
	SourceRef      *string  `json:"source_ref,omitzero" nullable:"true"`
	Confidence     *float64 `json:"confidence,omitzero" nullable:"true"`
}

type EndEmploymentBody struct {
	EndDate string `json:"end_date"`
}

// EmploymentVCard is the vCard projection of the primary current employment.
type EmploymentVCard struct {
	Org   []string `json:"org,omitempty"`
	Title string   `json:"title,omitempty"`
	Role  string   `json:"role,omitempty"`
}

// EmploymentProjectionResponse is a read-time derived company and title.
type EmploymentProjectionResponse struct {
	EmploymentID     int64           `json:"employment_id"`
	OrganizationID   int64           `json:"organization_id"`
	OrganizationName string          `json:"organization_name"`
	Title            string          `json:"title,omitempty"`
	Role             string          `json:"role,omitempty"`
	Department       string          `json:"department,omitempty"`
	VCard            EmploymentVCard `json:"vcard"`
}

// EmploymentsResponse carries a listing and, only for people, their derived
// primary-current employment projection.
type EmploymentsResponse struct {
	Employments []store.Employment            `json:"employments"`
	Projection  *EmploymentProjectionResponse `json:"projection,omitzero" nullable:"false"`
}

func (resolve Routes) RegisterEmploymentRoutes(api huma.API) {
	create := apiwire.NewOperation("createEmployment", http.MethodPost, "/employments", "Create an employment record")
	create.RequestBody = apiwire.JSONRequestBodyFor[EmploymentBody](api)
	create.Responses = apiwire.JSONResponsesFor[store.Employment](api, http.StatusCreated)
	addEmploymentETagHeader(create.Responses[apiwire.HTTPStatusKey(http.StatusCreated)])
	addEmploymentLocationHeader(create.Responses[apiwire.HTTPStatusKey(http.StatusCreated)])
	apiwire.AddErrorResponses(api, create.Responses, http.StatusBadRequest, http.StatusConflict, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, create, resolve.bind((*Handler).handleCreateEmployment))

	get := apiwire.NewOperation("getEmployment", http.MethodGet, "/employments/{id}", "Get an employment record")
	addEmploymentIDParameter(&get)
	get.Responses = apiwire.JSONResponsesFor[store.Employment](api)
	addEmploymentETagHeader(get.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, get.Responses, http.StatusBadRequest, http.StatusNotFound, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, get, resolve.bind((*Handler).handleGetEmployment))

	patch := apiwire.NewOperation("patchEmployment", http.MethodPatch, "/employments/{id}", "Replace an employment record's mutable fields")
	addEmploymentIDParameter(&patch)
	addEmploymentIfMatchParameter(&patch)
	patch.RequestBody = apiwire.JSONRequestBodyFor[EmploymentBody](api)
	patch.Responses = apiwire.JSONResponsesFor[store.Employment](api)
	addEmploymentETagHeader(patch.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, patch.Responses, http.StatusBadRequest, http.StatusConflict, http.StatusNotFound, http.StatusPreconditionRequired, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, patch, resolve.bind((*Handler).handlePatchEmployment))

	remove := apiwire.NewOperation("deleteEmployment", http.MethodDelete, "/employments/{id}", "Delete an employment record")
	addEmploymentIDParameter(&remove)
	addEmploymentIfMatchParameter(&remove)
	remove.Responses = apiwire.RawHumaResponses(http.StatusNoContent)
	remove.Responses["default"] = apiwire.ErrorResponseFor(api)
	apiwire.AddErrorResponses(api, remove.Responses, http.StatusBadRequest, http.StatusConflict, http.StatusNotFound, http.StatusPreconditionRequired, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, remove, resolve.bind((*Handler).handleDeleteEmployment))

	end := apiwire.NewOperation("endEmployment", http.MethodPost, "/employments/{id}/end", "End an employment record")
	addEmploymentIDParameter(&end)
	addEmploymentIfMatchParameter(&end)
	end.RequestBody = apiwire.JSONRequestBodyFor[EndEmploymentBody](api)
	end.Responses = apiwire.JSONResponsesFor[store.Employment](api)
	addEmploymentETagHeader(end.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, end.Responses, http.StatusBadRequest, http.StatusConflict, http.StatusNotFound, http.StatusPreconditionRequired, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, end, resolve.bind((*Handler).handleEndEmployment))

	primary := apiwire.NewOperation("setPrimaryEmployment", http.MethodPost, "/employments/{id}/primary", "Set the primary current employment")
	addEmploymentIDParameter(&primary)
	addEmploymentIfMatchParameter(&primary)
	primary.Responses = apiwire.JSONResponsesFor[store.Employment](api)
	addEmploymentETagHeader(primary.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, primary.Responses, http.StatusBadRequest, http.StatusConflict, http.StatusNotFound, http.StatusPreconditionRequired, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, primary, resolve.bind((*Handler).handleSetPrimaryEmployment))

	personEmployments := apiwire.NewOperation("listPersonEmployments", http.MethodGet, "/people/{id}/employments", "List a person's employment history")
	personEmployments.Parameters = append(personEmployments.Parameters, apiwire.PathIntegerParam("Person ID"))
	personEmployments.Parameters = append(personEmployments.Parameters, employmentListParameters()...)
	personEmployments.Responses = apiwire.JSONResponsesFor[EmploymentsResponse](api)
	apiwire.AddErrorResponses(api, personEmployments.Responses, http.StatusBadRequest,
		http.StatusNotFound, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, personEmployments, resolve.bind((*Handler).handleListPersonEmployments))

	organizationEmployments := apiwire.NewOperation("listOrganizationEmployments", http.MethodGet, "/organizations/{id}/employments", "List an organization's employment records")
	addOrganizationIDParameter(&organizationEmployments)
	organizationEmployments.Parameters = append(organizationEmployments.Parameters, employmentListParameters()...)
	organizationEmployments.Responses = apiwire.JSONResponsesFor[EmploymentsResponse](api)
	apiwire.AddErrorResponses(api, organizationEmployments.Responses, http.StatusBadRequest, http.StatusNotFound, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, organizationEmployments, resolve.bind((*Handler).handleListOrganizationEmployments))
}

func employmentListParameters() []*huma.Param {
	return []*huma.Param{
		apiwire.QueryBooleanParam("current_only", "Only current employments"),
		apiwire.QueryIntegerParam("limit", "Maximum results"),
		apiwire.QueryIntegerParam("offset", "Results to skip"),
	}
}

func (s *Handler) handleCreateEmployment(w http.ResponseWriter, r *http.Request) {
	employments, ok := s.employmentStore(w)
	if !ok {
		return
	}
	var body EmploymentBody
	if _, ok := apiwire.DecodeEntityRequestFields(w, r, &body, "employment"); !ok {
		return
	}
	input, err := employmentInputFromBody(body)
	if err != nil {
		s.writeEmploymentError(w, err)
		return
	}
	employment, err := employments.AddEmploymentContext(r.Context(), input)
	if err != nil {
		s.writeEmploymentError(w, err)
		return
	}
	writeEmployment(w, http.StatusCreated, employment)
}

func (s *Handler) handleGetEmployment(w http.ResponseWriter, r *http.Request) {
	employments, ok := s.employmentStore(w)
	if !ok {
		return
	}
	id, ok := employmentID(w, r)
	if !ok {
		return
	}
	employment, err := employments.GetEmploymentContext(r.Context(), id)
	if err != nil {
		s.writeEmploymentError(w, err)
		return
	}
	writeEmployment(w, http.StatusOK, employment)
}

func (s *Handler) handlePatchEmployment(w http.ResponseWriter, r *http.Request) {
	employments, ok := s.employmentStore(w)
	if !ok {
		return
	}
	id, ok := employmentID(w, r)
	if !ok {
		return
	}
	revision, ok := employmentIfMatch(w, r, id)
	if !ok {
		return
	}
	var body EmploymentBody
	if _, ok := apiwire.DecodeEntityRequestFields(w, r, &body, "employment"); !ok {
		return
	}
	input, err := employmentInputFromBody(body)
	if err != nil {
		s.writeEmploymentError(w, err)
		return
	}
	employment, err := employments.UpdateEmploymentContext(r.Context(), id, revision, input)
	if err != nil {
		s.writeEmploymentError(w, err)
		return
	}
	writeEmployment(w, http.StatusOK, employment)
}

func (s *Handler) handleDeleteEmployment(w http.ResponseWriter, r *http.Request) {
	employments, ok := s.employmentStore(w)
	if !ok {
		return
	}
	id, ok := employmentID(w, r)
	if !ok {
		return
	}
	revision, ok := employmentIfMatch(w, r, id)
	if !ok {
		return
	}
	if err := employments.DeleteEmploymentContext(r.Context(), id, revision); err != nil {
		s.writeEmploymentError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Handler) handleEndEmployment(w http.ResponseWriter, r *http.Request) {
	employments, ok := s.employmentStore(w)
	if !ok {
		return
	}
	id, ok := employmentID(w, r)
	if !ok {
		return
	}
	revision, ok := employmentIfMatch(w, r, id)
	if !ok {
		return
	}
	var body EndEmploymentBody
	if _, ok := apiwire.DecodeEntityRequestFields(w, r, &body, "employment"); !ok {
		return
	}
	endDate, err := store.ParsePartialDate(body.EndDate)
	if err != nil {
		s.writeEmploymentError(w, err)
		return
	}
	employment, err := employments.EndEmploymentContext(r.Context(), id, revision, endDate)
	if err != nil {
		s.writeEmploymentError(w, err)
		return
	}
	writeEmployment(w, http.StatusOK, employment)
}

func (s *Handler) handleSetPrimaryEmployment(w http.ResponseWriter, r *http.Request) {
	employments, ok := s.employmentStore(w)
	if !ok {
		return
	}
	id, ok := employmentID(w, r)
	if !ok {
		return
	}
	revision, ok := employmentIfMatch(w, r, id)
	if !ok {
		return
	}
	employment, err := employments.SetPrimaryEmploymentContext(r.Context(), id, revision)
	if err != nil {
		s.writeEmploymentError(w, err)
		return
	}
	writeEmployment(w, http.StatusOK, employment)
}

func (s *Handler) handleListPersonEmployments(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileStore(w)
	if !ok {
		return
	}
	personID, ok := PersonProfileID(w, r)
	if !ok {
		return
	}
	if _, err := profiles.GetPersonContext(r.Context(), personID); err != nil {
		s.writePersonError(w, err)
		return
	}
	employments, ok := s.employmentStore(w)
	if !ok {
		return
	}
	filter, ok := s.employmentFilter(w, r, store.EmploymentFilter{PersonID: personID})
	if !ok {
		return
	}
	rows, err := employments.ListEmploymentsContext(r.Context(), filter)
	if err != nil {
		s.writeEmploymentError(w, err)
		return
	}
	projection, found, err := employments.PrimaryCurrentEmploymentContext(r.Context(), personID)
	if err != nil {
		s.writeEmploymentError(w, err)
		return
	}
	response := EmploymentsResponse{Employments: rows}
	if found {
		response.Projection = employmentProjectionResponse(projection)
	}
	writeEmployments(w, response)
}

func (s *Handler) handleListOrganizationEmployments(w http.ResponseWriter, r *http.Request) {
	organizations, ok := s.organizationStore(w)
	if !ok {
		return
	}
	organizationID, ok := organizationID(w, r)
	if !ok {
		return
	}
	if _, err := organizations.GetOrganizationContext(r.Context(), organizationID); err != nil {
		s.writeOrganizationError(w, err)
		return
	}
	employments, ok := s.employmentStore(w)
	if !ok {
		return
	}
	filter, ok := s.employmentFilter(w, r, store.EmploymentFilter{OrganizationID: organizationID})
	if !ok {
		return
	}
	rows, err := employments.ListEmploymentsContext(r.Context(), filter)
	if err != nil {
		s.writeEmploymentError(w, err)
		return
	}
	writeEmployments(w, EmploymentsResponse{Employments: rows})
}

func (s *Handler) employmentFilter(w http.ResponseWriter, r *http.Request, filter store.EmploymentFilter) (store.EmploymentFilter, bool) {
	filter.Limit = store.DefaultEmploymentPageSize
	limit, present, err := apiwire.QueryInt(r, "limit")
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return filter, false
	}
	if present {
		if limit < 0 {
			apiwire.RejectBadParam(w, apiwire.NewParamError("limit", "limit must not be negative"))
			return filter, false
		}
		if limit > 0 {
			filter.Limit = min(limit, store.MaxEmploymentPageSize)
		}
	}
	offset, present, err := apiwire.QueryInt(r, "offset")
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return filter, false
	}
	if present {
		if offset < 0 {
			apiwire.RejectBadParam(w, apiwire.NewParamError("offset", "offset must not be negative"))
			return filter, false
		}
		filter.Offset = offset
	}
	currentOnly, _, err := apiwire.QueryBool(r, "current_only")
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return filter, false
	}
	filter.CurrentOnly = currentOnly
	return filter, true
}

func employmentInputFromBody(body EmploymentBody) (store.EmploymentInput, error) {
	source, err := store.ParseProvenance(body.Source)
	if err != nil {
		return store.EmploymentInput{}, err
	}
	input := store.EmploymentInput{
		PersonID: body.PersonID, OrganizationID: body.OrganizationID,
		Title: body.Title, Role: body.Role, Department: body.Department,
		Location: body.Location, AddressID: body.AddressID, Description: body.Description,
		IsCurrent: body.IsCurrent, IsPrimary: body.IsPrimary, Source: source,
		SourceRef: body.SourceRef, Confidence: body.Confidence,
	}
	if body.StartDate != nil {
		startDate, err := store.ParsePartialDate(*body.StartDate)
		if err != nil {
			return input, err
		}
		input.StartDate = &startDate
	}
	if body.EndDate != nil {
		endDate, err := store.ParsePartialDate(*body.EndDate)
		if err != nil {
			return input, err
		}
		input.EndDate = &endDate
	}
	return input, nil
}

func employmentProjectionResponse(projection store.EmploymentProjection) *EmploymentProjectionResponse {
	employment := vcardmap.FromProjection(projection)
	return &EmploymentProjectionResponse{
		EmploymentID: projection.EmploymentID, OrganizationID: projection.OrganizationID,
		OrganizationName: projection.OrganizationName, Title: projection.Title,
		Role: projection.Role, Department: projection.Department,
		VCard: EmploymentVCard{Org: vcardmap.OrgComponents(employment), Title: vcardmap.Title(employment), Role: vcardmap.Role(employment)},
	}
}

func (s *Handler) employmentStore(w http.ResponseWriter) (EmploymentStore, bool) {
	employments, ok := s.Store.(EmploymentStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "employments_unavailable", "Employments are unavailable")
	}
	return employments, ok
}

func (s *Handler) writeEmploymentError(w http.ResponseWriter, err error) {
	if apiwire.WriteIfContextError(w, err) {
		return
	}
	switch {
	case errors.Is(err, store.ErrEmploymentNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "employment_not_found", "Employment not found")
	case errors.Is(err, store.ErrEmploymentRevisionConflict):
		apiwire.WriteError(w, http.StatusConflict, "employment_revision_conflict", "Employment changed; reload and retry")
	case errors.Is(err, store.ErrEmploymentPrimaryConflict):
		apiwire.WriteError(w, http.StatusConflict, "employment_primary_conflict", "Person already has a primary current employment")
	case errors.Is(err, store.ErrEmploymentDuplicateActive):
		apiwire.WriteError(w, http.StatusConflict, "employment_duplicate_active", "Person already has this current employment")
	case errors.Is(err, store.ErrEmploymentInvalid):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_employment", err.Error())
	case errors.Is(err, store.ErrInvalidPartialDate):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_partial_date", err.Error())
	case errors.Is(err, store.ErrInvalidProvenance):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_source", err.Error())
	case errors.Is(err, store.ErrPersonNotFound):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_person_id", "Person ID is invalid")
	case errors.Is(err, store.ErrOrganizationNotFound):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_organization_id", "Organization ID is invalid")
	case errors.Is(err, store.ErrOrganizationInvalid):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_organization", err.Error())
	default:
		s.Logger.Error("employment operation failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "employment_failed", "Employment operation failed")
	}
}

func writeEmployment(w http.ResponseWriter, status int, employment *store.Employment) {
	w.Header().Set(apiwire.ETagHeaderName, employmentETag(*employment))
	w.Header().Set("Cache-Control", "no-store")
	if status == http.StatusCreated {
		w.Header().Set("Location", EmploymentsPath+"/"+strconv.FormatInt(employment.ID, 10))
	}
	apiwire.WriteJSON(w, status, employment)
}

func writeEmployments(w http.ResponseWriter, response EmploymentsResponse) {
	if response.Employments == nil {
		response.Employments = make([]store.Employment, 0)
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, response)
}

func addEmploymentIDParameter(operation *huma.Operation) {
	operation.Parameters = append(operation.Parameters, apiwire.PathIntegerParam("Employment ID"))
}

func addEmploymentIfMatchParameter(operation *huma.Operation) {
	operation.Parameters = append(operation.Parameters, &huma.Param{Name: apiwire.IfMatchHeaderName, In: apiwire.HeaderParamLocation, Required: true, Description: "Strong ETag returned by the latest employment read", Schema: &huma.Schema{Type: huma.TypeString}})
}

func addEmploymentETagHeader(response *huma.Response) {
	response.Headers = map[string]*huma.Param{apiwire.ETagHeaderName: {Description: "Strong employment revision tag for optimistic concurrency", Schema: &huma.Schema{Type: huma.TypeString}}}
}

func addEmploymentLocationHeader(response *huma.Response) {
	response.Headers["Location"] = &huma.Param{Description: "Canonical URL of the created employment record", Schema: &huma.Schema{Type: huma.TypeString}}
}

func employmentID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_employment_id", "Employment ID must be a positive integer")
		return 0, false
	}
	return id, true
}

func employmentETag(employment store.Employment) string {
	return fmt.Sprintf(`"employment-%d-r%d"`, employment.ID, employment.Revision)
}

func employmentIfMatch(w http.ResponseWriter, r *http.Request, id int64) (int64, bool) {
	values := r.Header.Values(apiwire.IfMatchHeaderName)
	if len(values) == 0 || (len(values) == 1 && strings.TrimSpace(values[0]) == "") {
		apiwire.WriteError(w, http.StatusPreconditionRequired, "if_match_required", "If-Match is required")
		return 0, false
	}
	if len(values) != 1 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_if_match", "If-Match must contain exactly one revision tag")
		return 0, false
	}
	prefix := fmt.Sprintf(`"employment-%d-r`, id)
	value := strings.TrimSpace(values[0])
	if !strings.HasPrefix(value, prefix) || !strings.HasSuffix(value, `"`) {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_if_match", "If-Match is not an employment revision tag")
		return 0, false
	}
	revision, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(value, prefix), `"`), 10, 64)
	if err != nil || revision <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_if_match", "If-Match is not an employment revision tag")
		return 0, false
	}
	return revision, true
}
