package cmd

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/msgvault/internal/apiprotocol"

	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const relationshipInvalidArguments = "invalid_arguments"

var relationshipWriteBodyKeys = map[string][]string{
	"create_relationship_type":   {"slug", "forward_label", "reverse_label", "is_symmetric", "vcard_related_type", "color", "icon", "description"},
	"update_relationship_type":   {"forward_label", "reverse_label", "vcard_related_type", "color", "icon", "description"},
	"create_person_relationship": {"source_person_id", "target_person_id", "relationship_type_slug", "start_date", "end_date", "notes"},
	"update_person_relationship": {"end_date", "notes"},
}

func relationshipRecordCapabilities(hasRoute mcpRouteCheck, capabilities *apiprotocol.MCPCapabilities) []string {
	var names []string
	for _, route := range []struct {
		name, id, path string
		query          []string
	}{
		{"list_relationship_types", "listRelationshipTypes", "/api/v1/relationship-types", nil},
		{"get_relationship_type", "getRelationshipType", "/api/v1/relationship-types/{id}", nil},
		{"get_person_relationship_record", "getPersonRelationship", "/api/v1/person-relationships/{id}", nil},
		{"list_person_relationships", "listPersonRelationships", "/api/v1/people/{id}/relationships", []string{"include_ended"}},
		{"list_person_relationship_reviews", "listPersonRelationshipReviews", "/api/v1/person-relationship-reviews", []string{relationshipReviewStatusQuery, "person_id"}},
		{"get_person_network", "getPersonNetwork", "/api/v1/people/{id}/network", []string{"depth", "include_ended"}},
	} {
		if hasRoute(route.id, http.MethodGet, route.path, route.query...) {
			names = append(names, route.name)
		}
	}

	for _, route := range []struct {
		name, id, method, path string
		properties             []string
	}{
		{"create_relationship_type", "createRelationshipType", http.MethodPost, "/api/v1/relationship-types", relationshipWriteBodyKeys["create_relationship_type"]},
		{"update_relationship_type", "patchRelationshipType", http.MethodPatch, "/api/v1/relationship-types/{id}", relationshipWriteBodyKeys["update_relationship_type"]},
		{"delete_relationship_type", "deleteRelationshipType", http.MethodDelete, "/api/v1/relationship-types/{id}", nil},
		{"create_person_relationship", "createPersonRelationship", http.MethodPost, "/api/v1/person-relationships", relationshipWriteBodyKeys["create_person_relationship"]},
		{"update_person_relationship", "patchPersonRelationship", http.MethodPatch, "/api/v1/person-relationships/{id}", relationshipWriteBodyKeys["update_person_relationship"]},
		{"delete_person_relationship", "deletePersonRelationship", http.MethodDelete, "/api/v1/person-relationships/{id}", nil},
	} {
		if !hasRoute(route.id, route.method, route.path) || !mcpRequestPropertiesPresent(capabilities, route.id, route.properties...) {
			continue
		}
		// Confirmations read the current record, and a person relationship's
		// confirmation also names both people and the type's labels.
		var context bool
		switch route.name {
		case "create_relationship_type":
			context = true
		case "update_relationship_type", "delete_relationship_type":
			context = hasRoute("getRelationshipType", http.MethodGet, "/api/v1/relationship-types/{id}")
		case "create_person_relationship":
			context = hasRoute("listRelationshipTypes", http.MethodGet, "/api/v1/relationship-types") && hasRoute("getPersonProfile", http.MethodGet, "/api/v1/people/{id}")
		default:
			context = hasRoute("getPersonRelationship", http.MethodGet, "/api/v1/person-relationships/{id}") && hasRoute("getPersonProfile", http.MethodGet, "/api/v1/people/{id}")
		}
		if context {
			names = append(names, route.name)
		}
	}
	return names
}

func relationshipProjection(result *mcpserver.OperationResult, writes bool) *mcpserver.OperationResult {
	if result == nil || result.IsError {
		return result
	}
	if result.ETag == "" {
		return operationFailure("invalid_operation_response", writes)
	}
	switch value := result.Output.(type) {
	case generated.RelationshipType:
		result.Output = mcpserver.RelationshipTypeRecord{ETag: result.ETag, RelationshipType: value}
	case generated.PersonRelationship:
		result.Output = mcpserver.PersonRelationshipRecord{ETag: result.ETag, Relationship: redactPersonRelationship(value)}
	default:
		return operationFailure("invalid_operation_response", writes)
	}
	return result
}

func redactPersonRelationship(value generated.PersonRelationship) generated.PersonRelationship {
	value.SourceRef = nil
	value.SourceResourceUID = nil
	return value
}

type relationshipReadArguments struct {
	ID           int64                                               `json:"id,omitempty"`
	PersonID     int64                                               `json:"person_id,omitempty"`
	IncludeEnded *bool                                               `json:"include_ended,omitempty"`
	Depth        *int64                                              `json:"depth,omitempty"`
	Status       *generated.ListPersonRelationshipReviewsQueryStatus `json:"status,omitempty"`
}

func (b *daemonMCPOperations) executeRelationshipRead(ctx context.Context, name string, args map[string]any) (*mcpserver.OperationResult, bool, error) {
	switch name {
	case "list_relationship_types", "get_relationship_type", "get_person_relationship_record", "list_person_relationships", "list_person_relationship_reviews", "get_person_network":
	default:
		return nil, false, nil
	}
	input, err := decodeMCPOperationArguments[relationshipReadArguments](args)
	if err != nil {
		return operationFailure(relationshipInvalidArguments, false), true, nil //nolint:nilerr // Invalid arguments become a fixed structured tool refusal.
	}
	var result *mcpserver.OperationResult
	switch name {
	case "list_relationship_types":
		result, err = relationshipListData(ctx, b, "/api/v1/relationship-types", nil, func(*generated.RelationshipTypesResponse) {})
	case "get_relationship_type":
		if !validLoopID(input.ID) {
			return operationFailure(relationshipInvalidArguments, false), true, nil
		}
		result, err = readMCPOperationJSONWithClassifier[generated.RelationshipType](ctx, b.client, http.MethodGet, "/api/v1/relationship-types/{id}", &generated.GetRelationshipTypeRequestOptions{PathParams: &generated.GetRelationshipTypePath{ID: input.ID}}, relationshipRefusal, http.StatusOK)
		result = relationshipProjection(result, false)
	case "get_person_relationship_record":
		if !validLoopID(input.ID) {
			return operationFailure(relationshipInvalidArguments, false), true, nil
		}
		result, err = readMCPOperationJSONWithClassifier[generated.PersonRelationship](ctx, b.client, http.MethodGet, "/api/v1/person-relationships/{id}", &generated.GetPersonRelationshipRequestOptions{PathParams: &generated.GetPersonRelationshipPath{ID: input.ID}}, relationshipRefusal, http.StatusOK)
		result = relationshipProjection(result, false)
	case "list_person_relationships":
		if !validLoopID(input.PersonID) {
			return operationFailure(relationshipInvalidArguments, false), true, nil
		}
		result, err = relationshipListData(ctx, b, "/api/v1/people/{id}/relationships", &generated.ListPersonRelationshipsRequestOptions{PathParams: &generated.ListPersonRelationshipsPath{ID: input.PersonID}, Query: &generated.ListPersonRelationshipsQuery{IncludeEnded: input.IncludeEnded}}, func(value *generated.PersonRelationshipsResponse) {
			for i := range value.Relationships {
				value.Relationships[i].Relationship = redactPersonRelationship(value.Relationships[i].Relationship)
			}
		})
	case "list_person_relationship_reviews":
		var personID *int64
		if input.PersonID != 0 {
			if !validLoopID(input.PersonID) {
				return operationFailure(relationshipInvalidArguments, false), true, nil
			}
			personID = &input.PersonID
		}
		result, err = relationshipListData(ctx, b, "/api/v1/person-relationship-reviews", &generated.ListPersonRelationshipReviewsRequestOptions{Query: &generated.ListPersonRelationshipReviewsQuery{PersonID: personID, Status: input.Status}}, func(value *generated.RelationshipReviewsResponse) {
			for i := range value.Reviews {
				value.Reviews[i].SourceRef = nil
				value.Reviews[i].SourceResourceUID = nil
			}
		})
	case "get_person_network":
		if !validLoopID(input.PersonID) || input.Depth != nil && (*input.Depth < 1 || *input.Depth > 3) {
			return operationFailure(relationshipInvalidArguments, false), true, nil
		}
		result, err = readMCPOperationJSONWithClassifier[generated.PersonNetwork](ctx, b.client, http.MethodGet, "/api/v1/people/{id}/network", &generated.GetPersonNetworkRequestOptions{PathParams: &generated.GetPersonNetworkPath{ID: input.PersonID}, Query: &generated.GetPersonNetworkQuery{Depth: input.Depth, IncludeEnded: input.IncludeEnded}}, relationshipRefusal, http.StatusOK)
	}
	return result, true, err
}

// relationshipListData returns a redacted list as JSON bytes, which the MCP
// server returns inline or in chunks when it exceeds 1 MiB.
func relationshipListData[T any](ctx context.Context, b *daemonMCPOperations, path string, options runtime.RequestOptions, redact func(*T)) (*mcpserver.OperationResult, error) {
	data, _, failure, err := readMCPOperationBytes(ctx, b.client, http.MethodGet, path, options, relationshipRefusal, http.StatusOK)
	if failure != nil {
		return failure, err
	}
	var list T
	if err := json.Unmarshal(data, &list); err != nil {
		return invalidOperationResponse(false), err
	}
	redact(&list)
	data, err = json.Marshal(list, json.Deterministic(true))
	if err != nil {
		return nil, err
	}
	return &mcpserver.OperationResult{Data: data}, nil
}

// relationshipBodyOptions retains explicit null and empty PATCH members while
// reusing the generated route, path and header serialization.
type relationshipBodyOptions struct {
	runtime.RequestOptions

	body map[string]any
}

func (o relationshipBodyOptions) GetBody() any { return o.body }

type relationshipWriteArguments struct {
	ID                   int64   `json:"id,omitempty"`
	ETag                 string  `json:"etag,omitempty"`
	Slug                 string  `json:"slug,omitempty"`
	ForwardLabel         *string `json:"forward_label,omitempty"`
	ReverseLabel         *string `json:"reverse_label,omitempty"`
	IsSymmetric          *bool   `json:"is_symmetric,omitempty"`
	VCardRelatedType     *string `json:"vcard_related_type,omitempty"`
	Color                *string `json:"color,omitempty"`
	Icon                 *string `json:"icon,omitempty"`
	Description          *string `json:"description,omitempty"`
	SourcePersonID       int64   `json:"source_person_id,omitempty"`
	TargetPersonID       int64   `json:"target_person_id,omitempty"`
	RelationshipTypeSlug string  `json:"relationship_type_slug,omitempty"`
	StartDate            *string `json:"start_date,omitempty"`
	EndDate              *string `json:"end_date,omitempty"`
	Notes                *string `json:"notes,omitempty"`
}

func relationshipWriteInput(name string, args map[string]any) (relationshipWriteArguments, map[string]any, bool) {
	input, err := decodeMCPOperationArguments[relationshipWriteArguments](args)
	if err != nil {
		return input, nil, false
	}
	bodyKeys := relationshipWriteBodyKeys[name]
	hasIdentity := !strings.HasPrefix(name, "create_")
	body := make(map[string]any)
	for key, value := range args {
		if hasIdentity && (key == "id" || key == "etag") {
			continue
		}
		if !slices.Contains(bodyKeys, key) {
			return input, nil, false
		}
		body[key] = value
	}
	switch name {
	case "create_relationship_type":
		if input.Slug == "" || input.ForwardLabel == nil || input.ReverseLabel == nil {
			return input, nil, false
		}
	case "create_person_relationship":
		if !validLoopID(input.SourcePersonID) || !validLoopID(input.TargetPersonID) || input.RelationshipTypeSlug == "" {
			return input, nil, false
		}
	case "update_relationship_type", "update_person_relationship":
		if !validLoopID(input.ID) || input.ETag == "" || len(body) == 0 {
			return input, nil, false
		}
	case "delete_relationship_type", "delete_person_relationship":
		if !validLoopID(input.ID) || input.ETag == "" {
			return input, nil, false
		}
	}
	return input, body, true
}

func relationshipRefusal(code string) bool {
	switch code {
	case serverBusyCode, "invalid_relationship", "invalid_relationship_type", "invalid_partial_date", "invalid_status", "invalid_if_match", "relationship_revision_conflict", "relationship_type_not_found", "person_relationship_not_found", "person_not_found", "relationship_type_slug_conflict", "relationship_type_related_type_conflict", "relationship_type_not_deletable", "relationship_type_in_use", "person_relationship_duplicate", "person_relationships_unavailable":
		return true
	}
	return false
}

func (b *daemonMCPOperations) executeRelationshipWrite(ctx context.Context, name string, args map[string]any) (*mcpserver.OperationResult, bool, error) {
	switch name {
	case "create_relationship_type", "update_relationship_type", "delete_relationship_type", "create_person_relationship", "update_person_relationship", "delete_person_relationship":
	default:
		return b.executeRelationshipRead(ctx, name, args)
	}
	input, body, ok := relationshipWriteInput(name, args)
	if !ok {
		return operationFailure(relationshipInvalidArguments, false), true, nil
	}
	var method, path string
	var options runtime.RequestOptions
	switch name {
	case "create_relationship_type":
		method, path = http.MethodPost, "/api/v1/relationship-types"
		options = relationshipBodyOptions{&generated.CreateRelationshipTypeRequestOptions{}, body}
	case "update_relationship_type":
		method, path = http.MethodPatch, "/api/v1/relationship-types/{id}"
		options = relationshipBodyOptions{&generated.PatchRelationshipTypeRequestOptions{PathParams: &generated.PatchRelationshipTypePath{ID: input.ID}, Header: &generated.PatchRelationshipTypeHeaders{IfMatch: input.ETag}}, body}
	case "delete_relationship_type":
		method, path = http.MethodDelete, "/api/v1/relationship-types/{id}"
		options = &generated.DeleteRelationshipTypeRequestOptions{PathParams: &generated.DeleteRelationshipTypePath{ID: input.ID}, Header: &generated.DeleteRelationshipTypeHeaders{IfMatch: input.ETag}}
	case "create_person_relationship":
		method, path = http.MethodPost, "/api/v1/person-relationships"
		options = relationshipBodyOptions{&generated.CreatePersonRelationshipRequestOptions{}, body}
	case "update_person_relationship":
		method, path = http.MethodPatch, "/api/v1/person-relationships/{id}"
		options = relationshipBodyOptions{&generated.PatchPersonRelationshipRequestOptions{PathParams: &generated.PatchPersonRelationshipPath{ID: input.ID}, Header: &generated.PatchPersonRelationshipHeaders{IfMatch: input.ETag}}, body}
	case "delete_person_relationship":
		method, path = http.MethodDelete, "/api/v1/person-relationships/{id}"
		options = &generated.DeletePersonRelationshipRequestOptions{PathParams: &generated.DeletePersonRelationshipPath{ID: input.ID}, Header: &generated.DeletePersonRelationshipHeaders{IfMatch: input.ETag}}
	}
	if method == http.MethodDelete {
		_, _, failure, err := readMCPOperationBytes(ctx, b.client, method, path, options, relationshipRefusal, http.StatusNoContent)
		if failure != nil || err != nil {
			return failure, true, err
		}
		return &mcpserver.OperationResult{Output: mcpserver.RelationshipDeletion{Deleted: true}}, true, nil
	}
	if strings.Contains(name, "relationship_type") {
		result, err := readMCPOperationJSONWithClassifier[generated.RelationshipType](ctx, b.client, method, path, options, relationshipRefusal, http.StatusOK, http.StatusCreated)
		return relationshipProjection(result, true), true, err
	}
	result, err := readMCPOperationJSONWithClassifier[generated.PersonRelationship](ctx, b.client, method, path, options, relationshipRefusal, http.StatusOK, http.StatusCreated)
	return relationshipProjection(result, true), true, err
}

func (b *daemonMCPOperations) relationshipDisclosure(ctx context.Context, name string, args map[string]any) (string, bool, error) {
	switch name {
	case "create_relationship_type", "update_relationship_type", "delete_relationship_type", "create_person_relationship", "update_person_relationship", "delete_person_relationship":
	default:
		return "", false, nil
	}
	input, _, ok := relationshipWriteInput(name, args)
	if !ok {
		return "", true, &mcpserver.OperationRefusalError{Code: relationshipInvalidArguments}
	}
	var current any
	if input.ID > 0 {
		readName := "get_person_relationship_record"
		if strings.Contains(name, "relationship_type") {
			readName = "get_relationship_type"
		}
		result, _, err := b.executeRelationshipRead(ctx, readName, map[string]any{"id": input.ID})
		if err != nil {
			return "", true, err
		}
		if result == nil || result.IsError {
			return "", true, relationshipContextRefusal(result)
		}
		if result.ETag != input.ETag {
			return "", true, &mcpserver.OperationRefusalError{Code: "relationship_revision_conflict"}
		}
		current = result.Output
	}
	var relationship *relationshipParties
	if strings.Contains(name, "person_relationship") {
		var err error
		if relationship, err = b.relationshipParties(ctx, input, current); err != nil {
			return "", true, err
		}
	}
	data, err := json.Marshal(struct {
		Operation    string               `json:"operation"`
		Relationship *relationshipParties `json:"relationship,omitzero"`
		Current      any                  `json:"current"`
		Changes      map[string]any       `json:"changes"`
	}{name, relationship, current, args}, json.Deterministic(true))
	return string(data), true, err
}

// relationshipParties names both people in a person relationship write so the
// user can see who each person is and which way the relationship points.
type relationshipParties struct {
	Statement string            `json:"statement"`
	Source    relationshipParty `json:"source"`
	Target    relationshipParty `json:"target"`
}

type relationshipParty struct {
	PersonID int64  `json:"person_id"`
	VCardUID string `json:"vcard_uid"`
	Name     string `json:"name"`
	Role     string `json:"role"`
}

func (b *daemonMCPOperations) relationshipParties(ctx context.Context, input relationshipWriteArguments, current any) (*relationshipParties, error) {
	sourceID, targetID := input.SourcePersonID, input.TargetPersonID
	var forward, reverse string
	if record, ok := current.(mcpserver.PersonRelationshipRecord); ok {
		sourceID, targetID = record.Relationship.SourcePersonID, record.Relationship.TargetPersonID
		forward, reverse = record.Relationship.ForwardLabel, record.Relationship.ReverseLabel
	} else {
		// The type catalog can pass the 1 MiB inline limit that list chunking
		// handles, so read it under the download bound before picking the slug.
		data, _, failure, err := readMCPOperationBytes(ctx, b.client, http.MethodGet, "/api/v1/relationship-types", nil, relationshipRefusal, http.StatusOK)
		if err != nil {
			return nil, err
		}
		if failure != nil {
			return nil, relationshipContextRefusal(failure)
		}
		var types generated.RelationshipTypesResponse
		if err := json.Unmarshal(data, &types); err != nil {
			return nil, relationshipContextRefusal(nil)
		}
		index := slices.IndexFunc(types.RelationshipTypes, func(t generated.RelationshipType) bool { return t.Slug == input.RelationshipTypeSlug })
		if index < 0 {
			return nil, &mcpserver.OperationRefusalError{Code: "relationship_type_not_found"}
		}
		relationshipType := types.RelationshipTypes[index]
		// Storage records a non-canonical type as its inverse with the people
		// swapped, so confirm the relationship that will be stored.
		if !relationshipType.IsCanonical && relationshipType.InverseTypeID != nil {
			inverse := slices.IndexFunc(types.RelationshipTypes, func(t generated.RelationshipType) bool { return t.ID == *relationshipType.InverseTypeID })
			if inverse < 0 {
				return nil, relationshipContextRefusal(nil)
			}
			relationshipType = types.RelationshipTypes[inverse]
			sourceID, targetID = targetID, sourceID
		}
		forward, reverse = relationshipType.ForwardLabel, relationshipType.ReverseLabel
	}
	source, err := b.relationshipParty(ctx, sourceID, forward)
	if err != nil {
		return nil, err
	}
	target, err := b.relationshipParty(ctx, targetID, reverse)
	if err != nil {
		return nil, err
	}
	return &relationshipParties{
		Statement: fmt.Sprintf("%s (person %d) is the %s of %s (person %d)", source.Name, source.PersonID, forward, target.Name, target.PersonID),
		Source:    source, Target: target,
	}, nil
}

func (b *daemonMCPOperations) relationshipParty(ctx context.Context, personID int64, role string) (relationshipParty, error) {
	result, err := readMCPOperationJSONWithClassifier[generated.Person](ctx, b.client, http.MethodGet, "/api/v1/people/{id}", &generated.GetPersonProfileRequestOptions{PathParams: &generated.GetPersonProfilePath{ID: personID}}, relationshipRefusal, http.StatusOK)
	if err != nil {
		return relationshipParty{}, err
	}
	if result == nil || result.IsError {
		return relationshipParty{}, relationshipContextRefusal(result)
	}
	person, _ := result.Output.(generated.Person)
	name := "unnamed person"
	if person.DisplayName != nil && strings.TrimSpace(*person.DisplayName) != "" {
		name = *person.DisplayName
	}
	return relationshipParty{PersonID: person.ID, VCardUID: person.VcardUID, Name: name, Role: role}, nil
}

// relationshipReviewStatusQuery filters relationship reviews by state.
const relationshipReviewStatusQuery = "status"

// serverBusyCode is the daemon's refusal code when it cannot take more work.
const serverBusyCode = "server_busy"

func relationshipContextRefusal(result *mcpserver.OperationResult) error {
	if result != nil {
		if failure, ok := result.Output.(operationFailureOutput); ok {
			return &mcpserver.OperationRefusalError{Code: failure.Error}
		}
	}
	return &mcpserver.OperationRefusalError{Code: operationContextUnavailable}
}
