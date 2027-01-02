package directory

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
)

const attributeDefinitionsPath = "/api/v1/attribute-definitions"

var attributeReservedRequestKeys = map[string]struct{}{
	"is_unique": {},
	"unique":    {},
}

// AttributeDefinitionStore is the definition capability required by the API.
type AttributeDefinitionStore interface {
	ListAttributeDefinitionsContext(
		ctx context.Context, filter store.AttributeDefinitionFilter,
	) ([]store.AttributeDefinition, error)
	GetAttributeDefinitionContext(
		ctx context.Context, id int64,
	) (*store.AttributeDefinition, error)
	GetAttributeDefinitionBySlugContext(
		ctx context.Context, objectType store.AttributeObjectType, slug string,
	) (*store.AttributeDefinition, error)
	CreateAttributeDefinitionContext(
		ctx context.Context, input store.AttributeDefinitionInput,
	) (*store.AttributeDefinition, error)
	UpdateAttributeDefinitionContext(
		ctx context.Context, id, expectedRevision int64,
		update store.AttributeDefinitionUpdate,
	) (*store.AttributeDefinition, error)
	DeleteAttributeDefinitionContext(ctx context.Context, id, expectedRevision int64) error
}

// AttributeDefinitionsResponse wraps a definition listing.
type AttributeDefinitionsResponse struct {
	Definitions []store.AttributeDefinition `json:"definitions"`
}

// CreateAttributeDefinitionRequest is the user-creatable definition subset.
type CreateAttributeDefinitionRequest struct {
	ObjectType    string                  `json:"object_type" enum:"person,organization"`
	Slug          string                  `json:"slug,omitempty"`
	Label         string                  `json:"label"`
	Description   *string                 `json:"description,omitzero" nullable:"false"`
	ValueType     string                  `json:"value_type"`
	FieldType     string                  `json:"field_type"`
	RecordTarget  *string                 `json:"record_target,omitzero" nullable:"false"`
	Cardinality   string                  `json:"cardinality,omitempty" enum:"single,multi"`
	DisplayOrder  int64                   `json:"display_order,omitzero"`
	IsRequired    bool                    `json:"is_required,omitzero"`
	IsSearchable  bool                    `json:"is_searchable,omitzero"`
	IsSensitive   bool                    `json:"is_sensitive,omitzero"`
	IsAudited     bool                    `json:"is_audited,omitzero"`
	Options       *store.AttributeOptions `json:"options,omitzero" nullable:"false"`
	VCardProperty *string                 `json:"vcard_property,omitzero" nullable:"false"`
}

// StoreInput maps the request onto the store's input shape, fixing the
// capability flags the API grants to user-created definitions. The CLI
// dry-run path reuses it so local validation matches the create path.
func (r CreateAttributeDefinitionRequest) StoreInput(
	universalID string,
) store.AttributeDefinitionInput {
	return store.AttributeDefinitionInput{
		UniversalID: universalID, ObjectType: store.AttributeObjectType(r.ObjectType),
		Slug: r.Slug, Label: r.Label, Description: r.Description,
		ValueType:    store.AttributeValueType(r.ValueType),
		FieldType:    store.AttributeFieldType(r.FieldType),
		RecordTarget: r.RecordTarget, Cardinality: store.AttributeCardinality(r.Cardinality),
		DisplayOrder: r.DisplayOrder, IsRequired: r.IsRequired,
		Ownership: store.AttributeOwnershipUser, UICreatable: true, UIEditable: true,
		APIMutable: true, IsSearchable: r.IsSearchable, IsSensitive: r.IsSensitive,
		IsAudited:   r.IsAudited,
		IsDeletable: true, Options: r.Options, VCardProperty: r.VCardProperty,
	}
}

// PatchAttributeDefinitionRequest carries mutable definition fields.
type PatchAttributeDefinitionRequest struct {
	Label        *string `json:"label,omitzero" nullable:"false"`
	Description  *string `json:"description,omitzero" nullable:"true"`
	DisplayOrder *int64  `json:"display_order,omitzero" nullable:"false"`
	IsSensitive  *bool   `json:"is_sensitive,omitzero" nullable:"false"`
	IsActive     *bool   `json:"is_active,omitzero" nullable:"false"`
}

func (resolve Routes) RegisterAttributeDefinitionRoutes(api huma.API) {
	list := apiwire.NewOperation("listAttributeDefinitions", http.MethodGet,
		"/attribute-definitions", "List portable attribute definitions")
	list.Parameters = append(list.Parameters,
		apiwire.QueryStringParam("object_type", "Filter by object type", false),
		apiwire.QueryBooleanParam("include_hidden", "Include deactivated definitions"))
	list.Responses = apiwire.JSONResponsesFor[AttributeDefinitionsResponse](api)
	apiwire.AddErrorResponses(api, list.Responses, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, list, resolve.bind((*Handler).handleListAttributeDefinitions))

	create := apiwire.NewOperation("createAttributeDefinition", http.MethodPost,
		"/attribute-definitions", "Create a user attribute definition")
	create.RequestBody = apiwire.JSONRequestBodyFor[CreateAttributeDefinitionRequest](api)
	create.Responses = apiwire.JSONResponsesFor[store.AttributeDefinition](api, http.StatusCreated)
	addAttributeDefinitionETagHeader(create.Responses[apiwire.HTTPStatusKey(http.StatusCreated)])
	apiwire.AddErrorResponses(api, create.Responses, http.StatusBadRequest,
		http.StatusConflict, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, create, resolve.bind((*Handler).handleCreateAttributeDefinition))

	get := apiwire.NewOperation("getAttributeDefinition", http.MethodGet,
		"/attribute-definitions/{id}", "Get one attribute definition")
	addAttributeDefinitionIDParameter(&get)
	get.Responses = apiwire.JSONResponsesFor[store.AttributeDefinition](api)
	addAttributeDefinitionETagHeader(get.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, get.Responses, http.StatusNotFound, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, get, resolve.bind((*Handler).handleGetAttributeDefinition))

	patch := apiwire.NewOperation("patchAttributeDefinition", http.MethodPatch,
		"/attribute-definitions/{id}", "Update mutable attribute definition fields")
	addAttributeDefinitionIDParameter(&patch)
	addAttributeDefinitionIfMatchParameter(&patch)
	patch.RequestBody = apiwire.JSONRequestBodyFor[PatchAttributeDefinitionRequest](api)
	patch.Responses = apiwire.JSONResponsesFor[store.AttributeDefinition](api)
	addAttributeDefinitionETagHeader(patch.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, patch.Responses, http.StatusBadRequest, http.StatusConflict,
		http.StatusNotFound, http.StatusPreconditionRequired, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, patch, resolve.bind((*Handler).handlePatchAttributeDefinition))

	remove := apiwire.NewOperation("deleteAttributeDefinition", http.MethodDelete,
		"/attribute-definitions/{id}", "Delete a user attribute definition")
	addAttributeDefinitionIDParameter(&remove)
	addAttributeDefinitionIfMatchParameter(&remove)
	remove.Responses = apiwire.RawHumaResponses(http.StatusNoContent)
	remove.Responses["default"] = apiwire.ErrorResponseFor(api)
	apiwire.AddErrorResponses(api, remove.Responses, http.StatusBadRequest, http.StatusConflict,
		http.StatusNotFound, http.StatusPreconditionRequired, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, remove, resolve.bind((*Handler).handleDeleteAttributeDefinition))
}

func (s *Handler) handleListAttributeDefinitions(w http.ResponseWriter, r *http.Request) {
	definitions, ok := s.attributeDefinitionStore(w)
	if !ok {
		return
	}
	filter := store.AttributeDefinitionFilter{}
	if raw := strings.TrimSpace(r.URL.Query().Get("object_type")); raw != "" {
		if raw != string(store.AttributeObjectPerson) &&
			raw != string(store.AttributeObjectOrganization) {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_object_type",
				"object_type must be person or organization")
			return
		}
		filter.ObjectType = store.AttributeObjectType(raw)
	}
	includeHidden, _, err := apiwire.QueryBool(r, "include_hidden")
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	filter.IncludeHidden = includeHidden
	listed, err := definitions.ListAttributeDefinitionsContext(r.Context(), filter)
	if err != nil {
		s.writeAttributeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, AttributeDefinitionsResponse{Definitions: listed})
}

func (s *Handler) handleCreateAttributeDefinition(w http.ResponseWriter, r *http.Request) {
	definitions, ok := s.attributeDefinitionStore(w)
	if !ok {
		return
	}
	var request CreateAttributeDefinitionRequest
	if !decodeAttributeRequest(w, r, &request) {
		return
	}
	universalID, err := store.NewAttributeUniversalID()
	if err != nil {
		s.writeAttributeError(w, err)
		return
	}
	created, err := definitions.CreateAttributeDefinitionContext(
		r.Context(), request.StoreInput(universalID))
	if err != nil {
		s.writeAttributeError(w, err)
		return
	}
	w.Header().Set("Location",
		attributeDefinitionsPath+"/"+strconv.FormatInt(created.ID, 10))
	writeAttributeDefinition(w, http.StatusCreated, created)
}

func (s *Handler) handleGetAttributeDefinition(w http.ResponseWriter, r *http.Request) {
	definitions, ok := s.attributeDefinitionStore(w)
	if !ok {
		return
	}
	id, ok := attributeDefinitionID(w, r)
	if !ok {
		return
	}
	definition, err := definitions.GetAttributeDefinitionContext(r.Context(), id)
	if err != nil {
		s.writeAttributeError(w, err)
		return
	}
	writeAttributeDefinition(w, http.StatusOK, definition)
}

func (s *Handler) handlePatchAttributeDefinition(w http.ResponseWriter, r *http.Request) {
	definitions, ok := s.attributeDefinitionStore(w)
	if !ok {
		return
	}
	id, ok := attributeDefinitionID(w, r)
	if !ok {
		return
	}
	revision, ok := attributeDefinitionIfMatch(w, r, id)
	if !ok {
		return
	}
	var request PatchAttributeDefinitionRequest
	fields, ok := decodeAttributeRequestFields(w, r, &request)
	if !ok {
		return
	}
	update := store.AttributeDefinitionUpdate{
		Label: request.Label, DisplayOrder: request.DisplayOrder,
		IsSensitive: request.IsSensitive, IsActive: request.IsActive,
	}
	if raw, present := fields["description"]; present {
		description := request.Description
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			description = nil
		}
		update.Description = &description
	}
	updated, err := definitions.UpdateAttributeDefinitionContext(
		r.Context(), id, revision, update)
	if err != nil {
		s.writeAttributeError(w, err)
		return
	}
	writeAttributeDefinition(w, http.StatusOK, updated)
}

func (s *Handler) handleDeleteAttributeDefinition(w http.ResponseWriter, r *http.Request) {
	definitions, ok := s.attributeDefinitionStore(w)
	if !ok {
		return
	}
	id, ok := attributeDefinitionID(w, r)
	if !ok {
		return
	}
	revision, ok := attributeDefinitionIfMatch(w, r, id)
	if !ok {
		return
	}
	if err := definitions.DeleteAttributeDefinitionContext(
		r.Context(), id, revision); err != nil {
		s.writeAttributeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Handler) attributeDefinitionStore(
	w http.ResponseWriter,
) (AttributeDefinitionStore, bool) {
	definitions, ok := s.Store.(AttributeDefinitionStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "attributes_unavailable",
			"Attribute definitions are unavailable")
	}
	return definitions, ok
}

func (s *Handler) writeAttributeError(w http.ResponseWriter, err error) {
	if apiwire.WriteIfContextError(w, err) {
		return
	}
	var valueConflict *store.AttributeValueConflictError
	switch {
	case errors.Is(err, store.ErrAttributeUniquenessUnsupported):
		apiwire.WriteError(w, http.StatusBadRequest, "attribute_uniqueness_unsupported", err.Error())
	case errors.Is(err, store.ErrAttributeDefinitionInvalid):
		apiwire.WriteError(w, http.StatusBadRequest, "attribute_invalid", err.Error())
	case errors.Is(err, store.ErrAttributeValueInvalid), errors.Is(err, store.ErrInvalidProvenance):
		apiwire.WriteError(w, http.StatusBadRequest, "attribute_value_invalid", err.Error())
	case errors.Is(err, store.ErrAttributeDefinitionNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "attribute_definition_not_found",
			"Attribute definition not found")
	case errors.Is(err, store.ErrAttributeValueNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "attribute_value_not_found", "Attribute value not found")
	case errors.Is(err, store.ErrPersonNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "person_profile_not_found", "Person profile not found")
	case errors.Is(err, store.ErrAttributeDefinitionSlugConflict):
		apiwire.WriteError(w, http.StatusConflict, "attribute_definition_slug_conflict",
			"An attribute definition with that slug already exists")
	case errors.Is(err, store.ErrAttributeDefinitionUniversalIDConflict):
		apiwire.WriteError(w, http.StatusConflict, "attribute_definition_universal_id_conflict",
			"An attribute definition with that universal identifier already exists")
	case errors.Is(err, store.ErrAttributeDefinitionRevisionConflict):
		apiwire.WriteError(w, http.StatusConflict, "attribute_definition_revision_conflict",
			"Attribute definition changed; reload and retry")
	case errors.Is(err, store.ErrAttributeDefinitionNotDeletable):
		apiwire.WriteError(w, http.StatusConflict, "attribute_definition_not_deletable",
			"This attribute definition cannot be deleted")
	case errors.Is(err, store.ErrAttributeDefinitionHasValues):
		apiwire.WriteError(w, http.StatusConflict, "attribute_definition_has_values",
			"This attribute definition still has stored values, including "+
				"superseded history; definitions with recorded values cannot be deleted")
	case errors.Is(err, store.ErrAttributeDefinitionNotWritable):
		apiwire.WriteError(w, http.StatusConflict, "attribute_definition_not_writable", err.Error())
	case errors.Is(err, store.ErrAttributeDefinitionInactive):
		apiwire.WriteError(w, http.StatusConflict, "attribute_definition_inactive", err.Error())
	case errors.As(err, &valueConflict):
		response := PersonAttributeConflictResponse{
			Error:        "attribute_value_conflict",
			Message:      "Attribute value changed; reload and retry",
			CurrentValue: valueConflict.CurrentValue,
		}
		if valueConflict.CurrentValue != nil {
			currentValueID := valueConflict.CurrentValue.ID
			response.CurrentValueID = &currentValueID
		}
		apiwire.WriteJSON(w, http.StatusConflict, response)
	case errors.Is(err, store.ErrAttributeValueConflict):
		apiwire.WriteError(w, http.StatusConflict, "attribute_value_conflict",
			"Attribute value changed; reload and retry")
	default:
		s.Logger.Error("attribute operation failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "attribute_failed",
			"Attribute operation failed")
	}
}

func writeAttributeDefinition(
	w http.ResponseWriter, status int, definition *store.AttributeDefinition,
) {
	w.Header().Set(apiwire.ETagHeaderName, AttributeDefinitionETag(*definition))
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, status, definition)
}

func AttributeDefinitionETag(definition store.AttributeDefinition) string {
	return fmt.Sprintf(`"attribute-definition-%d-r%d"`, definition.ID, definition.Revision)
}

func addAttributeDefinitionIDParameter(operation *huma.Operation) {
	operation.Parameters = append(operation.Parameters, &huma.Param{
		Name: "id", In: apiwire.PathKey, Required: true, Description: "Attribute definition ID",
		Schema: &huma.Schema{Type: huma.TypeInteger, Format: apiwire.FormatInt64},
	})
}

func addAttributeDefinitionIfMatchParameter(operation *huma.Operation) {
	operation.Parameters = append(operation.Parameters, &huma.Param{
		Name: apiwire.IfMatchHeaderName, In: apiwire.HeaderParamLocation, Required: true,
		Description: "Strong ETag returned by the latest definition read",
		Schema:      &huma.Schema{Type: huma.TypeString},
	})
}

func addAttributeDefinitionETagHeader(response *huma.Response) {
	response.Headers = map[string]*huma.Param{
		apiwire.ETagHeaderName: {
			Description: "Strong attribute definition revision tag",
			Schema:      &huma.Schema{Type: huma.TypeString},
		},
	}
}

func attributeDefinitionID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_attribute_definition_id",
			"Attribute definition ID must be a positive integer")
		return 0, false
	}
	return id, true
}

func attributeDefinitionIfMatch(
	w http.ResponseWriter, r *http.Request, id int64,
) (int64, bool) {
	values := r.Header.Values(apiwire.IfMatchHeaderName)
	if len(values) == 0 || (len(values) == 1 && strings.TrimSpace(values[0]) == "") {
		apiwire.WriteError(w, http.StatusPreconditionRequired, "if_match_required",
			"If-Match is required")
		return 0, false
	}
	if len(values) != 1 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_if_match",
			"If-Match must contain exactly one revision tag")
		return 0, false
	}
	prefix := fmt.Sprintf(`"attribute-definition-%d-r`, id)
	value := strings.TrimSpace(values[0])
	if !strings.HasPrefix(value, prefix) || !strings.HasSuffix(value, `"`) {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_if_match",
			"If-Match is not an attribute definition revision tag")
		return 0, false
	}
	revision, err := strconv.ParseInt(
		strings.TrimSuffix(strings.TrimPrefix(value, prefix), `"`), 10, 64)
	if err != nil || revision <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_if_match",
			"If-Match is not an attribute definition revision tag")
		return 0, false
	}
	return revision, true
}

func decodeAttributeRequest(w http.ResponseWriter, r *http.Request, target any) bool {
	_, ok := decodeAttributeRequestFields(w, r, target)
	return ok
}

func decodeAttributeRequestFields(
	w http.ResponseWriter, r *http.Request, target any,
) (map[string]jsontext.Value, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid attribute request")
		return nil, false
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request",
			"Attribute request must be a JSON object")
		return nil, false
	}
	for key := range attributeReservedRequestKeys {
		if _, present := fields[key]; present {
			apiwire.WriteError(w, http.StatusBadRequest, "attribute_uniqueness_unsupported",
				store.ErrAttributeUniquenessUnsupported.Error())
			return nil, false
		}
	}
	decoder := jsontext.NewDecoder(bytes.NewReader(body), json.RejectUnknownMembers(true))

	if err := json.UnmarshalDecode(decoder, target); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request",
			"Invalid attribute request: "+err.Error())
		return nil, false
	}
	if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request",
			"Attribute request must contain one JSON object")
		return nil, false
	}
	return fields, true
}
