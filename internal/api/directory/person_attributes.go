package directory

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
)

var errPersonsUnavailable = errors.New("person profiles are unavailable")

// PersonAttributeStore is the value capability required by the API.
type PersonAttributeStore interface {
	AttributeDefinitionStore
	ListPersonAttributeValuesContext(
		ctx context.Context, personID int64, query store.PersonAttributeQuery,
	) ([]store.PersonAttributeValue, error)
	SetPersonAttributeValueContext(
		ctx context.Context, input store.PersonAttributeValueInput,
	) (*store.PersonAttributeWrite, error)
	AppendPersonNoteContext(
		ctx context.Context, input store.PersonNoteAppendInput,
	) (*store.PersonAttributeWrite, error)
	SupersedePersonAttributeValueContext(
		ctx context.Context, input store.PersonAttributeSupersedeInput,
	) (*store.PersonAttributeWrite, error)
}

// PersonAttributeGroup pairs a definition with current and historical values.
type PersonAttributeGroup struct {
	Definition store.AttributeDefinition    `json:"definition"`
	Current    []store.PersonAttributeValue `json:"current"`
	History    []store.PersonAttributeValue `json:"history,omitempty"`
}

// PersonAttributesResponse is the grouped attribute read model.
type PersonAttributesResponse struct {
	PersonID   int64                  `json:"person_id"`
	Attributes []PersonAttributeGroup `json:"attributes"`
}

// PersonAttributeConflictResponse gives optimistic clients the current value
// needed to review and retry a lost compare-and-swap write.
type PersonAttributeConflictResponse struct {
	Error          string                      `json:"error"`
	Message        string                      `json:"message,omitempty"`
	CurrentValueID *int64                      `json:"current_value_id,omitzero" nullable:"false"`
	CurrentValue   *store.PersonAttributeValue `json:"current_value,omitzero" nullable:"false"`
}

// SetPersonAttributeRequest carries a typed value and its provenance.
type SetPersonAttributeRequest struct {
	Value           store.AttributeValue `json:"value"`
	Ordinal         *int64               `json:"ordinal,omitzero" nullable:"false"`
	Source          string               `json:"source,omitempty" enum:"user,carddav_import,vcard_import,archive_observation,extraction,enrichment,system"`
	SourceRef       *string              `json:"source_ref,omitzero" nullable:"false"`
	Confidence      *float64             `json:"confidence,omitzero" nullable:"false"`
	Actor           *string              `json:"actor,omitzero" nullable:"false"`
	ActiveFrom      *time.Time           `json:"active_from,omitempty"`
	ActiveUntil     *time.Time           `json:"active_until,omitempty"`
	ExpectedValueID *int64               `json:"expected_value_id,omitzero" nullable:"false" doc:"Positive ID compares the current value; zero requires no current value"`
}

// AppendPersonNoteRequest carries one note fragment and its provenance.
type AppendPersonNoteRequest struct {
	Text       string   `json:"text"`
	Source     string   `json:"source,omitempty" enum:"user,carddav_import,vcard_import,archive_observation,extraction,enrichment,system"`
	SourceRef  *string  `json:"source_ref,omitzero" nullable:"false"`
	Confidence *float64 `json:"confidence,omitzero" nullable:"false"`
	Actor      *string  `json:"actor,omitzero" nullable:"false"`
}

func (resolve Routes) RegisterPersonAttributeRoutes(api huma.API) {
	list := apiwire.NewOperation("listPersonAttributes", http.MethodGet,
		"/people/{id}/attributes", "List a person's typed attributes")
	AddPersonIDParameter(&list)
	ordinal := apiwire.QueryIntegerParam("ordinal", "Restrict values to one ordinal within a definition")
	ordinal.Schema.Minimum = new(float64(0))
	list.Parameters = append(list.Parameters,
		apiwire.QueryBooleanParam("history", "Include superseded values"),
		apiwire.QueryStringParam("slug", "Restrict the response to one definition slug", false),
		ordinal,
		apiwire.QueryStringParam("universal_id", "Restrict the response to one portable definition identifier", false))
	list.Responses = apiwire.JSONResponsesFor[PersonAttributesResponse](api)
	apiwire.AddErrorResponses(api, list.Responses, http.StatusNotFound, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, list, resolve.bind((*Handler).handleListPersonAttributes))

	set := apiwire.NewOperation("setPersonAttribute", http.MethodPut,
		"/people/{id}/attributes/{slug}", "Set a person's attribute value")
	AddPersonIDParameter(&set)
	addAttributeSlugParameter(&set)
	set.Parameters = append(set.Parameters,
		apiwire.QueryBooleanParam("dry_run", "Validate and preview without writing"))
	set.RequestBody = apiwire.JSONRequestBodyFor[SetPersonAttributeRequest](api)
	set.Responses = apiwire.JSONResponsesFor[store.PersonAttributeWrite](api)
	apiwire.AddErrorResponses(api, set.Responses, http.StatusBadRequest, http.StatusConflict,
		http.StatusNotFound, http.StatusServiceUnavailable)
	set.Responses[apiwire.HTTPStatusKey(http.StatusConflict)] = personAttributeConflictResponse(api)
	apiwire.RegisterRawRoute(api, set, resolve.bind((*Handler).handleSetPersonAttribute))

	appendNote := apiwire.NewOperation("appendPersonNote", http.MethodPost,
		"/people/{id}/notes/append", "Append to a person's notes")
	AddPersonIDParameter(&appendNote)
	appendNote.Parameters = append(appendNote.Parameters,
		apiwire.QueryBooleanParam("dry_run", "Validate and preview without writing"))
	appendNote.RequestBody = apiwire.JSONRequestBodyFor[AppendPersonNoteRequest](api)
	appendNote.Responses = apiwire.JSONResponsesFor[store.PersonAttributeWrite](api)
	apiwire.AddErrorResponses(api, appendNote.Responses, http.StatusBadRequest, http.StatusConflict,
		http.StatusNotFound, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, appendNote, resolve.bind((*Handler).handleAppendPersonNote))

	clearOperation := apiwire.NewOperation("clearPersonAttribute", http.MethodDelete,
		"/people/{id}/attributes/{slug}", "Supersede a person's attribute value")
	AddPersonIDParameter(&clearOperation)
	addAttributeSlugParameter(&clearOperation)
	sourceParam := apiwire.QueryStringParam("source", "Provenance of the attribute clear; defaults to user", false)
	sourceParam.Schema.Enum = []any{"user", "enrichment"}
	clearOperation.Parameters = append(clearOperation.Parameters,
		apiwire.QueryIntegerParam("ordinal", "Ordinal for a multi-valued definition"),
		apiwire.QueryIntegerParam("expected_value_id",
			"Compare-and-swap: the current value ID expected to be superseded"),
		apiwire.QueryBooleanParam("dry_run", "Validate and preview without writing"),
		sourceParam)
	clearOperation.Responses = apiwire.JSONResponsesFor[store.PersonAttributeWrite](api)
	apiwire.AddErrorResponses(api, clearOperation.Responses, http.StatusBadRequest, http.StatusConflict,
		http.StatusNotFound, http.StatusServiceUnavailable)
	clearOperation.Responses[apiwire.HTTPStatusKey(http.StatusConflict)] = personAttributeConflictResponse(api)
	apiwire.RegisterRawRoute(api, clearOperation, resolve.bind((*Handler).handleClearPersonAttribute))
}

func personAttributeConflictResponse(api huma.API) *huma.Response {
	return &huma.Response{
		Description: http.StatusText(http.StatusConflict),
		Content: map[string]*huma.MediaType{
			apiwire.JSONMediaType: {Schema: apiwire.SchemaFor[PersonAttributeConflictResponse](api)},
		},
	}
}

func addAttributeSlugParameter(operation *huma.Operation) {
	operation.Parameters = append(operation.Parameters, &huma.Param{
		Name: "slug", In: apiwire.PathKey, Required: true,
		Description: "Immutable attribute definition slug",
		Schema:      &huma.Schema{Type: huma.TypeString},
	})
}

func (s *Handler) handleListPersonAttributes(w http.ResponseWriter, r *http.Request) {
	attributes, ok := s.personAttributeStore(w)
	if !ok {
		return
	}
	personID, ok := PersonProfileID(w, r)
	if !ok {
		return
	}
	includeHistory, _, err := apiwire.QueryBool(r, "history")
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	ordinal, ok := attributeOrdinalQuery(w, r)
	if !ok {
		return
	}
	slug := strings.TrimSpace(r.URL.Query().Get("slug"))
	universalID := strings.TrimSpace(r.URL.Query().Get("universal_id"))
	if ordinal != nil && slug == "" && universalID == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "ordinal requires slug or universal_id")
		return
	}
	if slug != "" && universalID != "" {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request",
			"slug and universal_id cannot both be provided")
		return
	}
	if slug != "" {
		if err := store.ValidateAttributeSlug(slug); err != nil {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_attribute_slug", err.Error())
			return
		}
	}
	if _, err := s.requirePersonForAttributes(w, r, personID); err != nil {
		return
	}
	definitions, err := attributes.ListAttributeDefinitionsContext(r.Context(),
		store.AttributeDefinitionFilter{
			ObjectType: store.AttributeObjectPerson, IncludeHidden: true})
	if err != nil {
		s.writeAttributeError(w, err)
		return
	}
	valueSlug := slug
	if universalID != "" {
		for _, definition := range definitions {
			if definition.UniversalID == universalID {
				valueSlug = definition.Slug
				break
			}
		}
	}
	values := []store.PersonAttributeValue{}
	if universalID == "" || valueSlug != "" {
		values, err = attributes.ListPersonAttributeValuesContext(r.Context(), personID,
			store.PersonAttributeQuery{
				DefinitionSlug: valueSlug, Ordinal: ordinal, IncludeHistory: includeHistory,
			})
		if err != nil {
			s.writeAttributeError(w, err)
			return
		}
	}

	current := make(map[string][]store.PersonAttributeValue, len(definitions))
	history := make(map[string][]store.PersonAttributeValue, len(definitions))
	stored := make(map[string]bool, len(definitions))
	for _, value := range values {
		stored[value.DefinitionSlug] = true
		if value.ActiveUntil == nil && value.SupersededAt == nil {
			current[value.DefinitionSlug] = append(current[value.DefinitionSlug], value)
		}
		if includeHistory {
			history[value.DefinitionSlug] = append(history[value.DefinitionSlug], value)
		}
	}

	response := PersonAttributesResponse{
		PersonID: personID, Attributes: make([]PersonAttributeGroup, 0, len(definitions)),
	}
	for _, definition := range definitions {
		if slug != "" && definition.Slug != slug {
			continue
		}
		if universalID != "" && definition.UniversalID != universalID {
			continue
		}
		// Inactive definitions appear only while values remain stored under
		// them; hiding those values entirely would look like data loss.
		if !definition.IsActive && !stored[definition.Slug] {
			continue
		}
		group := PersonAttributeGroup{
			Definition: definition, Current: current[definition.Slug],
		}
		if group.Current == nil {
			group.Current = []store.PersonAttributeValue{}
		}
		if includeHistory {
			group.History = history[definition.Slug]
		}
		response.Attributes = append(response.Attributes, group)
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, response)
}

func (s *Handler) handleSetPersonAttribute(w http.ResponseWriter, r *http.Request) {
	attributes, ok := s.personAttributeStore(w)
	if !ok {
		return
	}
	personID, slug, ok := personAttributeTarget(w, r)
	if !ok {
		return
	}
	dryRun, _, err := apiwire.QueryBool(r, "dry_run")
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	var request SetPersonAttributeRequest
	if !decodeAttributeRequest(w, r, &request) {
		return
	}
	if request.ExpectedValueID != nil && *request.ExpectedValueID < 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_expected_value_id",
			"expected_value_id must be zero (expect no current value) or a positive integer")
		return
	}
	source := store.Provenance(strings.TrimSpace(request.Source))
	if source == "" {
		source = store.ProvenanceUser
	}
	write, err := attributes.SetPersonAttributeValueContext(r.Context(),
		store.PersonAttributeValueInput{
			PersonID: personID, DefinitionSlug: slug, Ordinal: request.Ordinal,
			Value: request.Value, ActiveFrom: request.ActiveFrom,
			ActiveUntil: request.ActiveUntil, Source: source, SourceRef: request.SourceRef,
			Confidence: request.Confidence, Actor: request.Actor,
			ExpectedValueID: request.ExpectedValueID, DryRun: dryRun,
		})
	if err != nil {
		s.writeAttributeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, write)
}

func (s *Handler) handleClearPersonAttribute(w http.ResponseWriter, r *http.Request) {
	attributes, ok := s.personAttributeStore(w)
	if !ok {
		return
	}
	personID, slug, ok := personAttributeTarget(w, r)
	if !ok {
		return
	}
	query, ok := s.attributeClearQuery(w, r)
	if !ok {
		return
	}
	source := store.Provenance(strings.TrimSpace(r.URL.Query().Get("source")))
	write, err := attributes.SupersedePersonAttributeValueContext(r.Context(),
		store.PersonAttributeSupersedeInput{
			PersonID: personID, DefinitionSlug: slug, Ordinal: query.ordinal,
			Source: source, ExpectedValueID: query.expectedValueID, DryRun: query.dryRun,
		})
	if err != nil {
		s.writeAttributeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, write)
}

func (s *Handler) handleAppendPersonNote(w http.ResponseWriter, r *http.Request) {
	attributes, ok := s.personAttributeStore(w)
	if !ok {
		return
	}
	personID, ok := PersonProfileID(w, r)
	if !ok {
		return
	}
	dryRun, _, err := apiwire.QueryBool(r, "dry_run")
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	var request AppendPersonNoteRequest
	if !decodeAttributeRequest(w, r, &request) {
		return
	}
	source := store.Provenance(strings.TrimSpace(request.Source))
	if source == "" {
		source = store.ProvenanceUser
	}
	write, err := attributes.AppendPersonNoteContext(r.Context(), store.PersonNoteAppendInput{
		PersonID: personID, Text: request.Text, Source: source,
		SourceRef: request.SourceRef, Confidence: request.Confidence,
		Actor: request.Actor, DryRun: dryRun,
	})
	if err != nil {
		s.writeAttributeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, write)
}

func (s *Handler) personAttributeStore(w http.ResponseWriter) (PersonAttributeStore, bool) {
	attributes, ok := s.Store.(PersonAttributeStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "attributes_unavailable",
			"Person attributes are unavailable")
	}
	return attributes, ok
}

func personAttributeTarget(w http.ResponseWriter, r *http.Request) (int64, string, bool) {
	personID, ok := PersonProfileID(w, r)
	if !ok {
		return 0, "", false
	}
	slug := strings.TrimSpace(r.PathValue("slug"))
	if err := store.ValidateAttributeSlug(slug); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_attribute_slug", err.Error())
		return 0, "", false
	}
	return personID, slug, true
}

// attributeClearParams holds the query parameters both attribute clear routes accept.
type attributeClearParams struct {
	ordinal, expectedValueID *int64
	dryRun                   bool
}

func (s *Handler) attributeClearQuery(w http.ResponseWriter, r *http.Request) (attributeClearParams, bool) {
	var params attributeClearParams
	dryRun, _, err := apiwire.QueryBool(r, "dry_run")
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return params, false
	}
	params.dryRun = dryRun
	expectedValueID, hasExpectedValueID, err := apiwire.QueryInt64(r, "expected_value_id")
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return params, false
	}
	if hasExpectedValueID {
		if expectedValueID < 1 {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_expected_value_id",
				"expected_value_id must be a positive integer")
			return params, false
		}
		params.expectedValueID = &expectedValueID
	}
	ordinal, ok := attributeOrdinalQuery(w, r)
	params.ordinal = ordinal
	return params, ok
}

// attributeOrdinalQuery reads the optional non-negative ordinal query parameter.
func attributeOrdinalQuery(w http.ResponseWriter, r *http.Request) (*int64, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get("ordinal"))
	if raw == "" {
		return nil, true
	}
	parsed, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || parsed < 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_ordinal",
			"ordinal must be a non-negative integer")
		return nil, false
	}
	return &parsed, true
}

func (s *Handler) requirePersonForAttributes(
	w http.ResponseWriter, r *http.Request, personID int64,
) (*store.Person, error) {
	profiles, ok := s.Store.(PersonProfileStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "persons_unavailable",
			"Person profiles are unavailable")
		return nil, errPersonsUnavailable
	}
	person, err := profiles.GetPersonContext(r.Context(), personID)
	if err != nil {
		s.writeAttributeError(w, err)
		return nil, err
	}
	return person, nil
}
