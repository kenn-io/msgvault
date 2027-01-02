package api

import (
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kit/humaschema"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/mediasearch"
	"go.kenn.io/msgvault/internal/explorecatalog"
	"go.kenn.io/msgvault/internal/store"
)

// APISchemaVersion is the version stamped into the OpenAPI document
// (info.version). It tracks the HTTP wire contract, not the binary build
// version, so clients can reason about compatibility independently of releases.
//
// An additive change needs no bump unless an older server would widen results or
// actions (for example, by ignoring a new filter), which takes the next minor. A
// breaking change, including a change in what an existing route or field means,
// takes the next major.
// Record each bump with a summary in internal/api/testdata/api-version-contracts.
// See docs/development.md#api-schema-version-maintenance.
//
// Replace the next line with each bump. If two branches take the same version
// and the schema stays the same, only this line makes Git report a conflict.
// 9.0.0 moves managed drafts from CLI arguments to typed requests.
const APISchemaVersion = "9.0.0"

// OpenAPIDocument builds the API schema from the same Huma route registration
// used by the daemon. It binds no socket and needs no database.
func OpenAPIDocument() *huma.OpenAPI {
	doc := baseOpenAPIDocument(false)
	hardenSourceStatusPublicSchemas(doc)
	hardenEmbeddingStatusSchemas(doc, false)
	hardenPersonCardSchemas(doc, false)
	relaxResponseAdditionalProperties(doc)
	hardenOperationSchemas(doc)
	return doc
}

// OpenAPIClientDocument builds the schema for Go client generation, including hidden routes.
func OpenAPIClientDocument() *huma.OpenAPI {
	doc := baseOpenAPIDocument(true)
	hardenSourceStatusClientSchemas(doc)
	hardenEmbeddingStatusSchemas(doc, true)
	hardenPersonCardSchemas(doc, true)
	clearResponseAdditionalProperties(doc)
	hardenOperationSchemas(doc)
	applyClientCodegenExtensions(doc)
	return doc
}

func hardenOperationSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	for _, name := range []string{
		"OperationErrorResponse",
		"OperationPublicCounter",
		"OperationPublicError",
		"OperationRunSummary",
		"OperationRunDetail",
		"OperationUnavailableKind",
		"OperationRunsResponse",
		"OperationLaneStatus",
		"OperationStatusResponse",
	} {
		if schema := doc.Components.Schemas.Map()[name]; schema != nil {
			schema.AdditionalProperties = false
		}
	}
}

func baseOpenAPIDocument(includeHidden bool) *huma.OpenAPI {
	mux := http.NewServeMux()
	api := setupHumaAPI(mux, "")
	if includeHidden {
		group := huma.NewGroup(api)
		group.UseSimpleModifier(func(operation *huma.Operation) {
			operation.Hidden = false
		})
		api = group
	}
	apiV1 := setupAPIV1Group(api)
	registerHumaRoutes(api, apiV1)
	doc := api.OpenAPI()
	hardenSettingsSchemas(doc)
	hardenSavedViewSchemas(doc)
	hardenExploreSchemas(doc)
	hardenSearchCoverageSchemas(doc)
	hardenTaskLinkSchemas(doc)
	hardenPersonRelationshipSchemas(doc)
	hardenPersonSearchSchemas(doc)
	hardenActivitySchemas(doc)
	hardenMeetingSchemas(doc)
	hardenCalendarControlSchemas(doc)
	return doc
}

func hardenCalendarControlSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schemas := doc.Components.Schemas.Map()
	request := schemas["CalendarRequest"]
	if request != nil {
		// Availability can use calendar_ids without a positional calendar_id.
		// The daemon validator still enforces the action-specific target rules.
		required := make([]string, 0, len(request.Required))
		for _, name := range request.Required {
			if name != "calendar_id" {
				required = append(required, name)
			}
		}
		request.Required = required
		if field := request.Properties["calendar_id"]; field != nil {
			field.Description = "Required for event mutations. For freebusy, use this as the target or omit it and provide calendar_ids. conflicts needs calendar_ids."
		}
		if field := request.Properties["calendar_ids"]; field != nil {
			field.Description = "Availability target IDs. When nonempty, only these calendars are checked; calendar_id may be omitted. conflicts needs at least two different calendars."
		}
		if field := request.Properties["expected_plan_fingerprint"]; field != nil {
			field.Description = "Optional precondition from a prior dry run; rejects the mutation if the OAuth account, planned writes, or normalized notification mode differs."
		}
		request.Not = &huma.Schema{
			Type: "object",
			Properties: map[string]*huma.Schema{
				"action": {Type: "string", Enum: []any{"move", "respond"}},
				"scope":  {Type: "string", Enum: []any{"future"}},
			},
			Required: []string{"action", "scope"},
		}
	}
	if attendee := schemas["GCalAttendee"]; attendee != nil {
		for name, description := range map[string]string{
			"organizer":      "Provider-controlled attendee role; do not send in event input.",
			"responseStatus": "Provider-controlled RSVP state; use the self RSVP operation to change your response.",
			"self":           "Provider-controlled marker for the authenticated attendee; do not send in event input.",
		} {
			if field := attendee.Properties[name]; field != nil {
				field.ReadOnly = true
				field.Description = description
			}
		}
	}
	input := schemas["GCalEventInput"]
	if input == nil {
		return
	}
	// The strict control decoder rejects nulls. Omission preserves a field;
	// explicit empty strings and slices clear values without a null sentinel.
	for _, field := range input.Properties {
		field.Nullable = false
	}
	for _, name := range []string{"summary", "description", "location"} {
		if field := input.Properties[name]; field != nil {
			field.Description = "Omit to preserve the existing value; use an empty string to clear it on update. JSON null is not accepted."
		}
	}
	// Plans share this event shape, but the daemon supplies these two fields.
	for name, description := range map[string]string{
		"id":               "Server-assigned event ID returned in plans. Do not send this field in a control request.",
		"attendeesOmitted": "Internal self-RSVP marker returned in plans. Do not send this field in a control request.",
	} {
		if field := input.Properties[name]; field != nil {
			field.ReadOnly = true
			field.Description = description
		}
	}
}

func hardenMeetingSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schemas := doc.Components.Schemas.Map()
	contextRequest := schemas["MeetingContextRequest"]
	if contextRequest != nil {
		if messageIDs := contextRequest.Properties["message_ids"]; messageIDs != nil {
			messageIDs.Nullable = false
			one := 1
			messageIDs.MinItems = &one
			hardenMeetingIDItems(messageIDs)
		}
		if selection := contextRequest.Properties["selection"]; selection != nil {
			selection.Nullable = false
		}
		contextRequest.OneOf = []*huma.Schema{
			{
				Type: huma.TypeObject, Required: []string{"message_ids"},
				Properties: map[string]*huma.Schema{"message_ids": contextRequest.Properties["message_ids"]},
			},
			{
				Type: huma.TypeObject, Required: []string{"selection"},
				Properties: map[string]*huma.Schema{"selection": contextRequest.Properties["selection"]},
			},
		}
	}
	for _, name := range []string{"MeetingActionsRequest", "MeetingMetricsRequest"} {
		request := schemas[name]
		if request == nil {
			continue
		}
		for _, field := range []string{"scope", "explore"} {
			if property := request.Properties[field]; property != nil {
				property.Nullable = false
			}
		}
		request.Not = &huma.Schema{Type: huma.TypeObject, Required: []string{"scope", "explore"}}
	}
	scope := schemas["MeetingScopeRequest"]
	if scope != nil {
		if messageIDs := scope.Properties["message_ids"]; messageIDs != nil {
			messageIDs.Nullable = false
			hardenMeetingIDItems(messageIDs)
		}
		for _, field := range []string{"source_ids", "participant_ids"} {
			if property := scope.Properties[field]; property != nil {
				one := 1
				property.MinItems = &one
				hardenMeetingIDItems(property)
			}
		}
		if domains := scope.Properties["domains"]; domains != nil {
			one := 1
			domains.MinItems = &one
		}
		scope.AllOf = []*huma.Schema{
			{Not: &huma.Schema{Type: huma.TypeObject, Required: []string{"person_id", "participant_id"}}},
			{Not: &huma.Schema{Type: huma.TypeObject, Required: []string{"person_id", "participant_ids"}}},
			{Not: &huma.Schema{Type: huma.TypeObject, Required: []string{"participant_id", "participant_ids"}}},
		}
	}
}

func hardenMeetingIDItems(array *huma.Schema) {
	if array == nil || array.Items == nil {
		return
	}
	minimum, maximum := float64(1), float64(maxPublicMeetingID)
	array.Items.Minimum = &minimum
	array.Items.Maximum = &maximum
}

func hardenPersonSearchSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	response := doc.Components.Schemas.Map()["PersonSearchResponse"]
	if response != nil && response.Properties["results"] != nil {
		response.Properties["results"].Nullable = false
	}
}

func hardenPersonRelationshipSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	minProperties := 1
	for _, name := range []string{"PatchPersonRelationshipRequest", "PatchRelationshipTypeRequest"} {
		patch := doc.Components.Schemas.Map()[name]
		if patch != nil {
			patch.MinProperties = &minProperties
		}
	}
}

func hardenActivitySchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	for schemaName, arrayFields := range map[string][]string{
		"PersonDaysPage":           {"days"},
		"PersonDayPage":            {"activity", "entries"},
		"DayPage":                  {"persons", "entries"},
		"DayPerson":                {"activity"},
		"DailyNoteEntriesResponse": {"entries"},
	} {
		schema := doc.Components.Schemas.Map()[schemaName]
		if schema == nil {
			continue
		}
		for _, field := range arrayFields {
			if property := schema.Properties[field]; property != nil {
				property.Nullable = false
			}
		}
	}
	if request := doc.Components.Schemas.Map()["CreateDailyNoteEntryRequest"]; request != nil {
		if personIDs := request.Properties["person_ids"]; personIDs != nil &&
			personIDs.Items != nil {
			minimum := float64(1)
			personIDs.Items.Minimum = &minimum
		}
	}
}

func hardenTaskLinkSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	if lookup := doc.Components.Schemas.Map()["TaskLinkLookupResponse"]; lookup != nil {
		if tasks := lookup.Properties["tasks"]; tasks != nil {
			tasks.Nullable = false
		}
	}
}

func hardenSourceStatusPublicSchemas(doc *huma.OpenAPI) {
	nullablePublicObjectRefs(doc, "SourceStatus", "active_sync", "latest_sync", "last_successful_sync")
}

// nullablePublicObjectRefs publishes nullable object references as a oneOf
// with null, which Huma does not infer from pointer fields.
func nullablePublicObjectRefs(doc *huma.OpenAPI, schemaName string, names ...string) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schema := doc.Components.Schemas.Map()[schemaName]
	if schema == nil {
		return
	}
	for _, name := range names {
		if property := schema.Properties[name]; property != nil && property.Ref != "" {
			ref := property.Ref
			property.Ref = ""
			property.Type = ""
			property.Nullable = false
			property.OneOf = []*huma.Schema{{Ref: ref}, {Type: "null"}}
		}
	}
}

func hardenSourceStatusClientSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schema := doc.Components.Schemas.Map()["SourceStatus"]
	if schema == nil {
		return
	}
	nullableRuns := map[string]struct{}{
		"active_sync": {}, "latest_sync": {}, "last_successful_sync": {},
	}
	required := schema.Required[:0]
	for _, name := range schema.Required {
		if _, nullable := nullableRuns[name]; !nullable {
			required = append(required, name)
		}
	}
	schema.Required = required
	for name := range nullableRuns {
		if property := schema.Properties[name]; property != nil {
			property.Nullable = true
		}
	}
}

// embeddingStatusNullableFields are always-present nullable fields. The
// public document marks object references with nullablePublicObjectRefs; the
// Go client uses optional pointers for all of them, as with SourceStatus.
var embeddingStatusNullableFields = map[string][]string{
	"EmbeddingStatus":         {"active_generation", "diagnostics", "messages_per_minute", "eta_seconds"},
	"EmbeddingDiagnostics":    {"current_batch", "last_error", "finished_at", "last_successful_batch_at"},
	"EmbeddingBatch":          {"error"},
	"EmbeddingJobState":       {"started_at", "queued_at"},
	"EmbeddingSchedulerState": {"slot_held_since"},
}

var personCardNullableFields = map[string][]string{
	"PersonCardResult": {"card", "content", "participant_id"},
	"PersonCardCard":   {"last_interaction", "brief"},
}

func hardenPersonCardSchemas(doc *huma.OpenAPI, client bool) {
	hardenNullableObjectFields(doc, personCardNullableFields, client)
}

func hardenEmbeddingStatusSchemas(doc *huma.OpenAPI, client bool) {
	hardenNullableObjectFields(doc, embeddingStatusNullableFields, client)
}

func hardenNullableObjectFields(doc *huma.OpenAPI, fields map[string][]string, client bool) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	for schemaName, names := range fields {
		if !client {
			nullablePublicObjectRefs(doc, schemaName, names...)
			continue
		}
		schema := doc.Components.Schemas.Map()[schemaName]
		if schema == nil {
			continue
		}
		for _, name := range names {
			property := schema.Properties[name]
			if property == nil {
				continue
			}
			if property.Ref != "" {
				property.AllOf = []*huma.Schema{{Ref: property.Ref}}
				property.Ref = ""
				property.Type = "object"
			}
			property.Nullable = true
			schema.Required = slices.DeleteFunc(schema.Required, func(required string) bool { return required == name })
			nullableSchemaProperty(schema, name)
		}
	}
}

func hardenSearchCoverageSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schema := doc.Components.Schemas.Map()["SearchCoverageResponse"]
	if schema != nil && schema.Properties["actions"] != nil {
		schema.Properties["actions"].Nullable = false
		schema.Properties["actions"].Items.Enum = []any{"retry", "build_index"}
	}
}

func hardenExploreSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schemas := doc.Components.Schemas.Map()
	dimension := &huma.Schema{
		Type: huma.TypeString,
		Enum: exploreGroupingEnum(),
	}
	schemas["ExploreGroupDimension"] = dimension
	for _, schemaName := range []string{"ExploreGroupsHTTPRequest", "FileGroupsHTTPRequest", "ExploreHTTPRequest"} {
		if schema := schemas[schemaName]; schema != nil && schema.Properties["grouping"] != nil {
			schema.Properties["grouping"].Items = &huma.Schema{Ref: "#/components/schemas/ExploreGroupDimension"}
		}
	}
	for _, schemaName := range []string{"ExploreGroupsHTTPRequest", "FileGroupsHTTPRequest"} {
		if groups := schemas[schemaName]; groups != nil && groups.Properties["grouping"] != nil {
			one := 1
			groups.Properties["grouping"].MinItems = &one
			groups.Properties["grouping"].MaxItems = &one
		}
	}
	for schemaName, properties := range map[string][]string{
		"EntryRow":                   {"matched_sender_identities", "matched_recipient_identities"},
		"ExploreFilter":              {"values"},
		"ExploreHTTPResponse":        {"rows"},
		"ExploreGroupsHTTPRequest":   {"grouping"},
		"ExploreGroupsHTTPResponse":  {"rows"},
		"FileGroupsHTTPRequest":      {"grouping", "predicate"},
		"FileGroupsHTTPResponse":     {"rows"},
		"ExploreMatchCountsRequest":  {"predicate", "row_keys"},
		"ExploreFilesHTTPResponse":   {"files"},
		"ExploreFilesHTTPRequest":    {"predicate"},
		"ExploreMatchCountsResponse": {"counts"},
		"ExplorePreflightRequest":    {"selection"},
		"ExplorePreflightResponse":   {"unavailable_actions", "action_targets"},
		"ExploreSelection":           {"predicate", "cache_revision"},
	} {
		schema := schemas[schemaName]
		if schema == nil {
			continue
		}
		for _, property := range properties {
			if schema.Properties[property] != nil {
				schema.Properties[property].Nullable = false
			}
		}
	}
}

func exploreGroupingEnum() []any {
	dimensions := explorecatalog.RequestGroupingDimensions()
	values := make([]any, len(dimensions))
	for index, dimension := range dimensions {
		values[index] = dimension
	}
	return values
}

func hardenSavedViewSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schemas := doc.Components.Schemas.Map()
	if filter := schemas["SavedViewFilter"]; filter != nil {
		filter.Properties["values"].Nullable = false
		filter.Properties["field"].Enum = enumValues(store.SavedViewFilterFields())
		filter.Properties["operator"].Enum = enumValues(store.SavedViewFilterOperators)
	}
	if sort := schemas["SavedViewSort"]; sort != nil {
		sort.Properties["field"].Enum = enumValues([]string{explorecatalog.EntrySortField})
		sort.Properties["direction"].Enum = enumValues(explorecatalog.EntrySortDirections())
	}
	if state := schemas["SavedViewStateEnvelope"]; state != nil {
		for _, name := range []string{"filters", "grouping", "sort", "columns"} {
			state.Properties[name].Nullable = false
		}
		state.Properties["search_mode"].Enum = enumValues(explorecatalog.SearchModes())
		state.Properties["presentation"].Enum = enumValues(explorecatalog.Presentations())
		state.Properties["grouping"].Items.Enum = enumValues(explorecatalog.GroupingDimensions())
		state.Properties["columns"].Items.Enum = enumValues(store.SavedViewColumns)
	}
}

// qualifiedEnumNames derives Go constant names for enum values so a new enum
// never claims a bare name (Files, Desc) that generated clients already use.
func qualifiedEnumNames(prefix string, values []string) []any {
	names := make([]any, len(values))
	for i, value := range values {
		var name strings.Builder
		name.WriteString(prefix)
		for part := range strings.SplitSeq(value, "_") {
			if part == "id" {
				name.WriteString("ID")
				continue
			}
			name.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
		names[i] = name.String()
	}
	return names
}

func enumValues(values []string) []any {
	enum := make([]any, len(values))
	for i, value := range values {
		enum[i] = value
	}
	return enum
}

func hardenSettingsSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schemas := doc.Components.Schemas.Map()
	value := schemas["SettingValue"]
	if value != nil {
		value.Type = ""
		value.Properties = nil
		value.Required = nil
		value.AdditionalProperties = nil
		value.OneOf = []*huma.Schema{
			settingsValueArm("string", &huma.Schema{Type: huma.TypeString}),
			settingsValueArm("integer", &huma.Schema{Type: huma.TypeInteger, Format: apiwire.FormatInt64}),
			settingsValueArm("number", &huma.Schema{Type: huma.TypeNumber, Format: "double"}),
			settingsValueArm("boolean", &huma.Schema{Type: huma.TypeBoolean}),
			settingsValueArm("strings", &huma.Schema{
				Type:  huma.TypeArray,
				Items: &huma.Schema{Type: huma.TypeString},
			}),
		}
	}
	if setting := schemas["Setting"]; setting != nil {
		// The enum keeps group IDs that older daemons in the compatibility
		// range still emit, so a newer generated client can validate their
		// responses. The daemon itself emits only settingsGroups.
		groupIDs := make([]any, 0, len(settingsGroups)+len(legacySettingsGroupIDs))
		for _, group := range settingsGroups {
			groupIDs = append(groupIDs, group.ID)
		}
		for _, id := range legacySettingsGroupIDs {
			groupIDs = append(groupIDs, id)
		}
		setting.Properties["group"].Enum = groupIDs
		setting.Properties["kind"].Enum = []any{"string", "integer", "number", "boolean", "string_array", "secret"}
	}
	if request := schemas["SettingsPatchRequest"]; request != nil {
		request.Properties["updates"].Nullable = false
	}
	if response := schemas["SettingsResponse"]; response != nil {
		response.Properties["settings"].Nullable = false
		response.Properties["groups"].Nullable = false
	}
}

func settingsValueArm(name string, property *huma.Schema) *huma.Schema {
	return &huma.Schema{
		Type:                 huma.TypeObject,
		AdditionalProperties: false,
		Properties:           map[string]*huma.Schema{name: property},
		Required:             []string{name},
	}
}

// OpenAPIYAML renders the OpenAPI 3.1 schema as YAML.
func OpenAPIYAML() ([]byte, error) {
	return OpenAPIYAMLVersion("3.1")
}

// OpenAPIYAMLVersion renders the schema as YAML for a supported OpenAPI
// version. Version 3.0 exists for generators that do not yet consume OpenAPI
// 3.1's JSON Schema dialect.
func OpenAPIYAMLVersion(version string) ([]byte, error) {
	switch version {
	case "3.1":
		out, err := OpenAPIDocument().YAML()
		if err != nil {
			return nil, fmt.Errorf("render OpenAPI 3.1 YAML: %w", err)
		}
		return out, nil
	case "3.0":
		out, err := OpenAPIClientDocument().DowngradeYAML()
		if err != nil {
			return nil, fmt.Errorf("render OpenAPI 3.0 YAML: %w", err)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported openapi version %q", version)
	}
}

// OpenAPIJSONVersion renders the schema as pretty JSON.
func OpenAPIJSONVersion(version string) ([]byte, error) {
	var (
		raw []byte
		err error
	)
	switch version {
	case "3.1":
		raw, err = OpenAPIDocument().MarshalJSON()
	case "3.0":
		raw, err = OpenAPIClientDocument().Downgrade()
	default:
		return nil, fmt.Errorf("unsupported openapi version %q", version)
	}
	if err != nil {
		return nil, fmt.Errorf("render OpenAPI %s JSON: %w", version, err)
	}
	pretty := jsontext.Value(raw)
	if err := pretty.Indent(jsontext.WithIndent("  ")); err != nil {
		return nil, err
	}
	return append(pretty, '\n'), nil
}

func relaxResponseAdditionalProperties(doc *huma.OpenAPI) {
	replaceStrictResponseAdditionalProperties(doc, true)
}

func clearResponseAdditionalProperties(doc *huma.OpenAPI) {
	replaceStrictResponseAdditionalProperties(doc, nil)
}

func applyClientCodegenExtensions(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schemas := doc.Components.Schemas.Map()
	// These response properties stay required in JSON, but allow empty strings.
	for _, field := range []struct{ schema, property string }{
		{"Attendee", "email"},
		{"Attendee", "display_name"},
		{"CalendarOccurrence", "start_date"},
		{"CalendarOccurrence", "end_date"},
		{"CalendarOccurrence", "subject"},
		{"ContactCandidate", "display_name"},
		{"MediaAttachmentResult", "filename"},
		{"MediaAttachmentResult", "containing_title"},
		{"MediaAttachmentResult", "excerpt"},
		{"MessageDetail", "tab_title"},
		{"MessagingRoute", "merged_into_chat_id"},
		{"MessagingRoute", "network"},
		{"MessagingRoute", "network_label"},
		{"MessagingRoute", "provider_chat_id"},
		{"PersonBriefEnrollment", "actor"},
		{"PersonMessagingRoutesPage", "alias_reason"},
		{"ParticipantAddress", "display_value"},
		{"ParticipantAddress", "service_slug"},
		{"ParticipantAddress", "service_label"},
		{"ParticipantAddress", "scope_kind"},
		{"ParticipantAddress", "scope_value"},
		{"ParticipantAddress", "participant_display_name"},
	} {
		if schema := schemas[field.schema]; schema != nil {
			if property := schema.Properties[field.property]; property != nil {
				if property.Extensions == nil {
					property.Extensions = map[string]any{}
				}
				property.Extensions["x-omitempty"] = false
				property.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
					"validate": "omitempty",
				}
			}
		}
	}
	for _, name := range []string{"FileSearchRow", "FileSuggestionRow", "PersonFileSearchRow", "PersonFileSuggestionRow"} {
		if schema := schemas[name]; schema != nil {
			if property := schema.Properties["content_available"]; property != nil {
				setCodegenGoType(property, "*bool")
				nullableSchemaProperty(schema, "content_available")
			}
		}
	}
	const emailProperty = "email"
	if calendar := schemas["CalendarProjection"]; calendar != nil {
		for name, goType := range map[string]string{"all_day": "*bool", "sequence": "*int64"} {
			if property := calendar.Properties[name]; property != nil {
				setCodegenGoType(property, goType)
			}
		}
		// Fields the stored event does not carry are present as null, including
		// zero-capable scalars. Keep every field nullable through parsing and
		// encoding.
		for _, name := range []string{statusFieldName, "sequence", "start", "end", "all_day", "time_zone", "ical_uid"} {
			nullableSchemaProperty(calendar, name)
		}
	}
	if input := schemas["GCalEventInput"]; input != nil {
		for name, goType := range map[string]string{"attendees": "*[]GCalAttendee", "recurrence": "*[]string"} {
			if field := input.Properties[name]; field != nil {
				setCodegenGoType(field, goType)
			}
		}
	}

	if contextRequest := schemas["MeetingContextRequest"]; contextRequest != nil {
		// Keep the public one-of validation, but avoid an unusable generated
		// union overlay. The concrete fields already describe both request forms.
		contextRequest.OneOf = nil
	}
	for _, schemaName := range []string{"MeetingContextRequest", "MeetingScopeRequest"} {
		if schema := schemas[schemaName]; schema != nil {
			if messageIDs := schema.Properties["message_ids"]; messageIDs != nil {
				// Optional slices otherwise collapse omission and an explicit empty
				// slice, even though the server assigns those different meanings.
				setCodegenGoType(messageIDs, "*[]int64")
				validation := "omitempty,max=100,dive,gte=1,lte=9007199254740991"
				if schemaName == "MeetingContextRequest" {
					validation = "omitempty,min=1,max=100,dive,gte=1,lte=9007199254740991"
				}
				messageIDs.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
					"validate": validation,
				}
			}
		}
	}
	if meeting := schemas["Meeting"]; meeting != nil {
		// The Go client generator treats composed object schemas as union
		// wrappers. Runtime validation and the public schema retain these
		// cross-field rules; the generated request keeps its useful struct shape.
		meeting.AllOf = nil
		for _, property := range []string{"started_at", "ended_at"} {
			if timestamp := meeting.Properties[property]; timestamp != nil {
				setCodegenGoType(timestamp, "string")
			}
		}
		if actions := meeting.Properties["action_items"]; actions != nil {
			setCodegenGoType(actions, "*[]MeetingActionItem")
			actions.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
				"validate": "omitempty,max=1000,dive",
			}
		}
	}
	if person := schemas["MeetingPerson"]; person != nil {
		// As with Meeting, keep the email-or-phone rule in the public schema but
		// give the Go client a plain struct instead of a union wrapper.
		person.AnyOf = nil
		if email := person.Properties[emailProperty]; email != nil {
			// Email used to be required. Keep the Go client field a plain string
			// so existing callers still compile, and omit it when empty so a
			// phone-only attendee never sends "" against format: email.
			if email.Extensions == nil {
				email.Extensions = map[string]any{}
			}
			email.Extensions["x-go-type-skip-optional-pointer"] = true
			email.Extensions["x-omitempty"] = true
			email.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
				"validate": "required_without=Phone",
			}
		}
	}
	if message := schemas["ImportedMessage"]; message != nil {
		// As with Meeting, the public schema keeps the title-or-body and
		// single-body rules; the Go client gets a plain struct. A string keeps
		// the caller's UTC offset, and metadata values stay arbitrary JSON.
		message.AllOf = nil
		if sentAt := message.Properties["sent_at"]; sentAt != nil {
			setCodegenGoType(sentAt, "string")
		}
		if metadata := message.Properties["metadata"]; metadata != nil {
			if values, ok := metadata.AdditionalProperties.(*huma.Schema); ok {
				setCodegenGoType(values, "any")
			}
		}
	}
	if sender := schemas["MessageImportSender"]; sender != nil {
		sender.AnyOf = nil
	}
	if ref := schemas["MessageImportReference"]; ref != nil {
		ref.AllOf = nil
	}
	if totals := schemas["DurationTotals"]; totals != nil {
		if average := totals.Properties["average_known_seconds"]; average != nil {
			setCodegenGoType(average, "*float64")
		}
		nullableSchemaProperty(totals, "average_known_seconds")
	}
	nullableSchemaProperty(schemas["Metrics"], "first_meeting_at")
	nullableSchemaProperty(schemas["Metrics"], "last_meeting_at")
	nullableSchemaProperty(schemas["FactSummary"], "latest_claim_at")
	for schemaName, property := range map[string]string{
		"MeetingPerson":       emailProperty,
		"Source":              "account_email",
		"MessageImportSource": "account_email",
	} {
		if schema := schemas[schemaName]; schema != nil {
			if email := schema.Properties[property]; email != nil {
				setCodegenGoType(email, "string")
			}
		}
	}
	queryResult := schemas["QueryResult"]
	if queryResult != nil && queryResult.Properties != nil {
		rows := queryResult.Properties["rows"]
		if rows != nil && rows.Items != nil && rows.Items.Items != nil {
			setCodegenGoType(rows.Items.Items, "any")
		}
	}

	// An account without an alias still includes the required alias property.
	if account := schemas["CliAccountResponse"]; account != nil && account.Properties["alias"] != nil {
		account.Properties["alias"].Nullable = true
	}
	for _, fields := range []struct {
		name       string
		properties []string
	}{
		{"FileSearchRow", []string{"filename", "mime_type"}},
		{"FileMetadataResponse", []string{"filename", "mime_type"}},
		{"PersonFileSearchRow", []string{"filename", "mime_type"}},
		{"MessageRecording", []string{"filename", "mime_type"}},
		{"ChatDiscoveryResult", []string{"title", "source_display_name", "source_conversation_id", "source_identifier"}},
	} {
		if schema := schemas[fields.name]; schema != nil {
			for _, property := range fields.properties {
				if schema.Properties[property] != nil {
					schema.Properties[property].Nullable = true
				}
			}
		}
	}
	if patch := schemas["PatchPersonRequest"]; patch != nil {
		if displayName := patch.Properties["display_name"]; displayName != nil {
			if displayName.Extensions == nil {
				displayName.Extensions = map[string]any{}
			}
			displayName.Extensions["x-omitempty"] = false
			displayName.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
				"validate": "omitempty",
			}
		}
	}
	// A changed or unavailable passage carries an empty excerpt.
	if evidence := schemas["Evidence"]; evidence != nil {
		if excerpt := evidence.Properties["excerpt"]; excerpt != nil {
			if excerpt.Extensions == nil {
				excerpt.Extensions = map[string]any{}
			}
			excerpt.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
				"validate": "omitempty",
			}
		}
	}
	nullableSchemaProperty(schemas["PersonTracking"], "tracked_at")
	// The brief's structure and input boundary are raw JSON documents the
	// client hands back untouched; without this the generator emits struct{}.
	if brief := schemas["PersonBrief"]; brief != nil {
		for _, propertyName := range []string{"structured", "boundary"} {
			property := brief.Properties[propertyName]
			if property == nil {
				continue
			}
			if property.Extensions == nil {
				property.Extensions = map[string]any{}
			}
			property.Extensions["x-go-type"] = "jsontext.Value"
			property.Extensions["x-go-type-import"] = map[string]any{apiwire.PathKey: "encoding/json/jsontext"}
		}
		for _, propertyName := range []string{"rejected_at", "superseded_at"} {
			nullableSchemaProperty(brief, propertyName)
		}
	}
	// Creation conflicts carry either ambiguity or participant-promotion data.
	// Keep that JSON intact instead of generating an empty details struct.
	if response := schemas["PersonCreateErrorResponse"]; response != nil {
		if details := response.Properties["details"]; details != nil {
			if details.Extensions == nil {
				details.Extensions = map[string]any{}
			}
			details.Extensions["x-go-type"] = "jsontext.Value"
			details.Extensions["x-go-type-import"] = map[string]any{apiwire.PathKey: "encoding/json/jsontext"}
		}
	}
	nullableSchemaProperty(schemas["PersonBriefEnrollment"], "enabled_at")
	// Read responses preserve definitions from any stored schema version.
	if view := schemas["SavedView"]; view != nil {
		state := view.Properties["canonical_state"]
		state.Extensions = map[string]any{
			"x-go-type":        "jsontext.Value",
			"x-go-type-import": map[string]any{apiwire.PathKey: "encoding/json/jsontext"},
		}
	}
	if response := schemas["PersonMergeSnapshotResponse"]; response != nil {
		if snapshot := response.Properties["snapshot"]; snapshot != nil {
			if snapshot.Extensions == nil {
				snapshot.Extensions = map[string]any{}
			}
			snapshot.Extensions["x-go-type"] = "jsontext.Value"
			snapshot.Extensions["x-go-type-import"] = map[string]any{apiwire.PathKey: "encoding/json/jsontext"}
		}
	}
	if manifest := schemas["Manifest"]; manifest != nil {
		if rawFilter := manifest.Properties["raw_filter"]; rawFilter != nil {
			if rawFilter.Extensions == nil {
				rawFilter.Extensions = map[string]any{}
			}
			rawFilter.Extensions["x-go-type"] = "jsontext.Value"
			rawFilter.Extensions["x-go-type-import"] = map[string]any{apiwire.PathKey: "encoding/json/jsontext"}
		}
	}
	if open := schemas["TimelineOpen"]; open != nil {
		if args := open.Properties["args"]; args != nil {
			if args.Extensions == nil {
				args.Extensions = map[string]any{}
			}
			args.AdditionalProperties = true
			args.Extensions["x-go-type"] = "map[string]jsontext.Value"
			args.Extensions["x-go-type-import"] = map[string]any{apiwire.PathKey: "encoding/json/jsontext"}
		}
	}
	for schemaName, properties := range map[string][]string{
		"PersonMergeDetail": {"participants", "review_candidates", "rows", "splits"},
		"PersonMergeResult": {"review_candidates"},
		"PersonSplitResult": {"ambiguous_rows"},
	} {
		if schema := schemas[schemaName]; schema != nil {
			for _, propertyName := range properties {
				if property := schema.Properties[propertyName]; property != nil {
					if property.Extensions == nil {
						property.Extensions = map[string]any{}
					}
					property.Extensions["x-omitempty"] = false
				}
			}
		}
	}
	for _, schemaName := range []string{"ExploreGroupsHTTPRequest", "FileGroupsHTTPRequest"} {
		if groups := schemas[schemaName]; groups != nil && groups.Properties["grouping"] != nil {
			grouping := groups.Properties["grouping"]
			if grouping.Extensions == nil {
				grouping.Extensions = map[string]any{}
			}
			grouping.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
				"validate": "required,min=1,max=1",
			}
		}
	}
	if unavailable := schemas["ExploreCacheUnavailableResponse"]; unavailable != nil {
		if recoveryAction := unavailable.Properties["recovery_action"]; recoveryAction != nil {
			if recoveryAction.Extensions == nil {
				recoveryAction.Extensions = map[string]any{}
			}
			recoveryAction.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
				"validate": "omitempty",
			}
		}
	}
	setEnumNames := func(schema *huma.Schema, enumNames []any) {
		if schema == nil {
			return
		}
		if schema.Extensions == nil {
			schema.Extensions = map[string]any{}
		}
		schema.Extensions["x-enum-names"] = enumNames
	}
	for _, name := range []string{"FileSuggestionRow", "PersonFileSuggestionRow"} {
		schema := schemas[name]
		nullableSchemaProperty(schema, "occurred_at")
		if schema == nil {
			continue
		}
		// Unknown MIME is an empty string, not a missing property.
		if mime := schema.Properties["mime_type"]; mime != nil {
			mime.Nullable = true
		}
	}
	for _, name := range []string{"FileSuggestionHTTPRequest", "PersonFileSuggestionHTTPRequest", "FileSuggestionRow", "PersonFileSuggestionRow", "CliMessageResponse", "MessageDetail", "Person", "PersonSummary"} {
		if schema := schemas[name]; schema != nil {
			for property, suffix := range map[string]string{
				"mime_families": "MimeFamilies", "mime_family": "MimeFamily",
				"directions": "Directions", "content_state": "ContentState", "filename_match": "FilenameMatch",
				"sender_class": "SenderClass", "sender_class_basis": "SenderClassBasis", "sender_relationship": "SenderRelationship",
				"sender_class_ceiling": "SenderClassCeiling", "sender_class_ceiling_basis": "SenderClassCeilingBasis",
			} {
				field := schema.Properties[property]
				if field == nil {
					continue
				}
				if field.Type == huma.TypeArray {
					field = field.Items
				}
				values := make([]string, len(field.Enum))
				for i, value := range field.Enum {
					text, ok := value.(string)
					if !ok {
						panic("client codegen enum must contain strings")
					}
					values[i] = text
				}
				setEnumNames(field, qualifiedEnumNames(name+suffix, values))
			}
		}
	}
	if recording := schemas["MessageRecording"]; recording != nil {
		setEnumNames(recording.Properties["state"], qualifiedEnumNames("MessageRecordingState",
			mediasearch.RecordingStates()))
	}
	if transcript := schemas["MessageTranscript"]; transcript != nil {
		setEnumNames(transcript.Properties["origin"], qualifiedEnumNames("MessageTranscriptOrigin", []string{"supplied", "generated"}))
	}
	if result := schemas["MediaSearchResult"]; result != nil {
		setEnumNames(result.Properties["origin"], qualifiedEnumNames("MediaSearchResultOrigin", []string{"supplied", "generated"}))
	}
	if request := schemas["CalendarRequest"]; request != nil {
		for property, names := range map[string][]any{
			"response":     qualifiedEnumNames("CalendarRequestResponse", []string{"accepted", "declined", "tentative"}),
			"scope":        qualifiedEnumNames("CalendarRequestScope", []string{"single", "future", "all"}),
			"send_updates": qualifiedEnumNames("CalendarRequestSendUpdates", []string{"none", "all", "externalOnly"}),
		} {
			setEnumNames(request.Properties[property], names)
		}
	}
	for schemaName, properties := range map[string]map[string][]any{
		"CreateAttributeDefinitionRequest": {
			"cardinality": {"Single", "Multi"},
		},
		"SecretSettingState": {
			"source": {"Stored", "Environment", "None"},
		},
	} {
		schema := schemas[schemaName]
		if schema == nil {
			continue
		}
		for property, names := range properties {
			setEnumNames(schema.Properties[property], names)
		}
	}
	for _, operation := range documentOperations(doc) {
		if operation.OperationID != "listPersonRelationshipReviews" {
			continue
		}
		for _, parameter := range operation.Parameters {
			if parameter.Name == statusFieldName {
				setEnumNames(parameter.Schema, []any{"Pending", "Accepted", "Rejected"})
			}
		}
	}
	if state := schemas["SavedViewStateEnvelope"]; state != nil {
		setEnumNames(state.Properties["grouping"].Items,
			qualifiedEnumNames("SavedViewStateEnvelopeGrouping", explorecatalog.GroupingDimensions()))
		setEnumNames(state.Properties["columns"].Items,
			qualifiedEnumNames("SavedViewStateEnvelopeColumns", store.SavedViewColumns))
		setEnumNames(state.Properties["search_mode"],
			qualifiedEnumNames("SavedViewStateEnvelopeSearchMode", explorecatalog.SearchModes()))
	}
	if filter := schemas["SavedViewFilter"]; filter != nil {
		setEnumNames(filter.Properties["field"], qualifiedEnumNames("SavedViewFilterField", store.SavedViewFilterFields()))
		setEnumNames(filter.Properties["operator"], qualifiedEnumNames("SavedViewFilterOperator", store.SavedViewFilterOperators))
	}
	if sort := schemas["SavedViewSort"]; sort != nil {
		setEnumNames(sort.Properties["field"], qualifiedEnumNames("SavedViewSortField", []string{explorecatalog.EntrySortField}))
	}
	if run := schemas["RunSavedViewResponse"]; run != nil {
		setEnumNames(run.Properties["result_kind"],
			qualifiedEnumNames("RunSavedViewResponseResultKind", []string{"entries", "groups", "files"}))
	}
	setEnumNames(schemas["ExploreGroupDimension"], []any{
		"ExploreGroupDimensionSource", "ExploreGroupDimensionParticipant", "ExploreGroupDimensionDomain",
		"ExploreGroupDimensionMessageType", "ExploreGroupDimensionMailingList", "ExploreGroupDimensionKind", "ExploreGroupDimensionYear", "ExploreGroupDimensionMonth", "ExploreGroupDimensionDay",
	})
	if counter := schemas["OperationPublicCounter"]; counter != nil {
		setEnumNames(counter.Properties["unit"], []any{
			"OperationPublicCounterUnitAttachments",
			"OperationPublicCounterUnitBooks",
			"OperationPublicCounterUnitContacts",
			"OperationPublicCounterUnitMessages",
			"OperationPublicCounterUnitPeople",
			"OperationPublicCounterUnitWrites",
		})
	}
	if response := schemas["MeetingImportResponse"]; response != nil {
		setEnumNames(response.Properties["status"], []any{
			"MeetingImportResponseStatusCreated",
			"MeetingImportResponseStatusUpdated",
		})
	}
	if response := schemas["MessageImportResponse"]; response != nil {
		setEnumNames(response.Properties["status"], []any{
			"MessageImportResponseStatusCreated",
			"MessageImportResponseStatusUpdated",
		})
	}
	if request := schemas["MeetingActionsRequest"]; request != nil {
		setEnumNames(request.Properties["status"], []any{
			"MeetingActionsRequestStatusPending",
			"MeetingActionsRequestStatusCompleted",
			"MeetingActionsRequestStatusCancelled",
			"MeetingActionsRequestStatusUnknown",
		})
	}
	// New provider enums must not claim the Muesli client's existing bare constants.
	if request := schemas["HexRemoteRequest"]; request != nil {
		setEnumNames(request.Properties["action"], qualifiedEnumNames("HexRemoteRequestAction", []string{"register", "upsert", "refresh"}))
	}
	if result := schemas["HexRemoteResult"]; result != nil {
		setEnumNames(result.Properties["status"], qualifiedEnumNames("HexRemoteResultStatus", []string{"registered", "created", "updated", "unchanged", "refreshed"}))
	}
	for _, operation := range documentOperations(doc) {
		switch operation.OperationID {
		case "importHexRecording":
			for _, parameter := range operation.Parameters {
				if parameter.Name == "track" {
					setEnumNames(parameter.Schema, qualifiedEnumNames("ImportHexRecordingQueryTrack", []string{"system", "microphone"}))
				}
			}
		case "clearPersonAttribute":
			for _, parameter := range operation.Parameters {
				if parameter.Name == exploreFilterSource {
					setEnumNames(parameter.Schema, qualifiedEnumNames("ClearPersonAttributeQuerySource", []string{"user", "enrichment"}))
				}
			}
		}
	}

	for schemaName, properties := range map[string]map[string][]any{
		"AppendPersonNoteRequest": {
			exploreFilterSource: {
				"AppendPersonNoteRequestSourceUser",
				"AppendPersonNoteRequestSourceCarddavImport",
				"AppendPersonNoteRequestSourceVcardImport",
				"AppendPersonNoteRequestSourceArchiveObservation",
				"AppendPersonNoteRequestSourceExtraction",
				"AppendPersonNoteRequestSourceEnrichment",
				"AppendPersonNoteRequestSourceSystem",
			},
		},
		"CreatePersonRequest": {
			exploreFilterSource: qualifiedEnumNames("CreatePersonRequestSource", []string{"user", "enrichment"}),
		},
		"PatchPersonRequest": {
			exploreFilterSource: qualifiedEnumNames("PatchPersonRequestSource", []string{"user", "enrichment"}),
		},
		"PersonProfilePatchRequest": {
			exploreFilterSource: qualifiedEnumNames("PersonProfilePatchRequestSource", []string{"user", "enrichment"}),
		},
		"CreateCommunicationServiceRequest": {
			"normalization": {
				"CreateCommunicationServiceRequestNormalizationNone",
				"CreateCommunicationServiceRequestNormalizationLower",
				"CreateCommunicationServiceRequestNormalizationEmail",
				"CreateCommunicationServiceRequestNormalizationPhoneE164",
				"CreateCommunicationServiceRequestNormalizationStripAtLower",
				"CreateCommunicationServiceRequestNormalizationByAddressKind",
			},
			"scope_policy": {
				"CreateCommunicationServiceRequestScopePolicyNone",
				"CreateCommunicationServiceRequestScopePolicyOptional",
				"CreateCommunicationServiceRequestScopePolicyRequired",
			},
		},
		"CardDAVBookResponse": {
			"publish_policy": {"CardDAVBookResponsePublishPolicyManual", "CardDAVBookResponsePublishPolicyAll"},
		},
		"CardDAVBookRolesRequest": {
			"publish_policy": {"CardDAVBookRolesRequestPublishPolicyManual", "CardDAVBookRolesRequestPublishPolicyAll"},
		},
		"CardDAVConflictDetailResponse": {
			"resolution": {"CardDAVConflictDetailResponseResolutionKeepLocal", "CardDAVConflictDetailResponseResolutionKeepRemote"},
			"status":     {"CardDAVConflictDetailResponseStatusUnresolved", "CardDAVConflictDetailResponseStatusResolved"},
		},
		"CardDAVConflictResolutionResponse": {
			"resolution": {"CardDAVConflictResolutionResponseResolutionKeepLocal", "CardDAVConflictResolutionResponseResolutionKeepRemote"},
			"status":     {"CardDAVConflictResolutionResponseStatusResolved"},
		},
		"CardDAVConflictResponse": {
			"local_state":  {"CardDAVConflictResponseLocalStatePresent", "CardDAVConflictResponseLocalStateDeleted", "CardDAVConflictResponseLocalStateUnavailable"},
			"remote_state": {"CardDAVConflictResponseRemoteStatePresent", "CardDAVConflictResponseRemoteStateDeleted", "CardDAVConflictResponseRemoteStateUnavailable"},
			"status":       {"CardDAVConflictResponseStatusUnresolved", "CardDAVConflictResponseStatusResolved"},
		},
		"CardDAVContactSummaryResponse": {
			"state": {"CardDAVContactSummaryResponseStatePresent", "CardDAVContactSummaryResponseStateDeleted", "CardDAVContactSummaryResponseStateUnavailable"},
		},
		"CardDAVMicrosoftAuthorizationStatus": {
			"status": {"CardDAVMicrosoftAuthorizationStatusStatusPending", "CardDAVMicrosoftAuthorizationStatusStatusAuthorized", "CardDAVMicrosoftAuthorizationStatusStatusFailed"},
		},
		"CardDAVPublicationResponse": {
			"pending_operation": {"CardDAVPublicationResponsePendingOperationCreate", "CardDAVPublicationResponsePendingOperationUpdate", "CardDAVPublicationResponsePendingOperationDelete"},
			"state":             {"CardDAVPublicationResponseStateUnpublished", "CardDAVPublicationResponseStatePublished", "CardDAVPublicationResponseStatePending", "CardDAVPublicationResponseStateConflict"},
		},
		"CardDAVPublicationPreviewResponse": {
			"kind": {"CardDAVPublicationPreviewResponseKindCurrent", "CardDAVPublicationPreviewResponseKindPending", "CardDAVPublicationPreviewResponseKindConflict"},
		},
		"ExploreCacheUnavailableResponse": {
			"readiness": {"ExploreCacheUnavailableResponseReadinessAbsent", "ExploreCacheUnavailableResponseReadinessBuilding", "ExploreCacheUnavailableResponseReadinessInterrupted", "ExploreCacheUnavailableResponseReadinessStaleSchema", "ExploreCacheUnavailableResponseReadinessDrifted"},
		},
		"ExploreFilter": {
			"dimension": {"ExploreFilterDimensionSource", "ExploreFilterDimensionParticipant", "ExploreFilterDimensionDomain", "ExploreFilterDimensionMessageType", "ExploreFilterDimensionKind", "ExploreFilterDimensionMailingList", "ExploreFilterDimensionAfter", "ExploreFilterDimensionBefore", "ExploreFilterDimensionDeletion", "ExploreFilterDimensionIdentity", "ExploreFilterDimensionAccount", "ExploreFilterDimensionInboxState", "ExploreFilterDimensionReadState", "ExploreFilterDimensionConversationScope"},
		},
		"ExploreGroupRow": {"level": {"ExploreGroupRowLevelNone", "ExploreGroupRowLevelFirstQuartile", "ExploreGroupRowLevelSecondQuartile", "ExploreGroupRowLevelThirdQuartile", "ExploreGroupRowLevelFourthQuartile"}},
		"ExploreGroupSort": {
			"direction": {"ExploreGroupSortDirectionAsc", "ExploreGroupSortDirectionDesc"},
			"field":     {"ExploreGroupSortFieldKey", "ExploreGroupSortFieldCount", "ExploreGroupSortFieldEstimatedBytes", "ExploreGroupSortFieldLatestAt"},
		},
		"ExploreGroupsHTTPRequest": {
			"presentation": {"ExploreGroupsHTTPRequestPresentationTable"},
			"search_mode":  {"ExploreGroupsHTTPRequestSearchModeFullText", "ExploreGroupsHTTPRequestSearchModeSemantic", "ExploreGroupsHTTPRequestSearchModeHybrid"},
		},
		"ExploreHTTPRequest": {
			"presentation": {"ExploreHTTPRequestPresentationTable", "ExploreHTTPRequestPresentationTimeline", "ExploreHTTPRequestPresentationFiles", "ExploreHTTPRequestPresentationConversations"},
			"search_mode":  {"ExploreHTTPRequestSearchModeFullText", "ExploreHTTPRequestSearchModeSemantic", "ExploreHTTPRequestSearchModeHybrid"},
		},
		"IdentitySearchSort": {
			"direction": {"IdentitySearchSortDirectionAsc", "IdentitySearchSortDirectionDesc"},
			"field":     {"IdentitySearchSortFieldActivityCount", "IdentitySearchSortFieldLatestAt", "IdentitySearchSortFieldDisplayLabel"},
		},
		"ImportJobResponse": {
			"status": {
				"ImportJobResponseStatusPending",
				"ImportJobResponseStatusRunning",
				"ImportJobResponseStatusDone",
				"ImportJobResponseStatusFailed",
			},
		},
		"ExploreSelection": {"mode": {"ExploreSelectionModeExplicit", "ExploreSelectionModeAllMatching"}},
		"ExploreSort": {
			"direction": {"ExploreSortDirectionDesc", "ExploreSortDirectionAsc"},
			"field":     {"ExploreSortFieldOccurredAt"},
		},
	} {
		schema := schemas[schemaName]
		if schema == nil {
			continue
		}
		for propertyName, enumNames := range properties {
			setEnumNames(schema.Properties[propertyName], enumNames)
		}
	}
	for _, schemaName := range []string{"CardDAVConflictDetailResponse", "CardDAVConflictResponse"} {
		schema := schemas[schemaName]
		if schema == nil || schema.Properties["allowed_resolutions"] == nil {
			continue
		}
		setEnumNames(schema.Properties["allowed_resolutions"].Items, []any{
			schemaName + "AllowedResolutionsKeepLocal",
			schemaName + "AllowedResolutionsKeepRemote",
		})
	}
	// Without the override, empty-schema map values generate struct{}, which cannot carry surface="web".
	if telemetry := schemas["TelemetryEventRequest"]; telemetry != nil && telemetry.Properties["properties"] != nil {
		if values, ok := telemetry.Properties["properties"].AdditionalProperties.(*huma.Schema); ok {
			setCodegenGoType(values, "any")
		}
	}
	meeting := schemas["Meeting"]
	if meeting == nil || meeting.Properties == nil {
		return
	}
	metadata := meeting.Properties["metadata"]
	if metadata == nil {
		return
	}
	values, ok := metadata.AdditionalProperties.(*huma.Schema)
	if !ok {
		return
	}
	setCodegenGoType(values, "any")
}

func setCodegenGoType(schema *huma.Schema, goType string) {
	if schema.Extensions == nil {
		schema.Extensions = map[string]any{}
	}
	schema.Extensions["x-go-type"] = goType
}

func replaceStrictResponseAdditionalProperties(doc *huma.OpenAPI, replacement any) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	reg := doc.Components.Schemas
	ops := documentOperations(doc)
	requestStrict := requestReachableSchemas(ops, reg)
	var roots []*huma.Schema
	for _, op := range ops {
		for _, resp := range op.Responses {
			for _, media := range resp.Content {
				roots = append(roots, media.Schema)
			}
		}
	}
	humaschema.Walk(reg, roots, func(schema *huma.Schema) {
		if _, ok := requestStrict[schema]; ok {
			return
		}
		if additionalProperties, ok := schema.AdditionalProperties.(bool); ok && !additionalProperties {
			schema.AdditionalProperties = replacement
		}
	})
}

func requestReachableSchemas(ops []*huma.Operation, reg huma.Registry) map[*huma.Schema]struct{} {
	var roots []*huma.Schema
	for _, op := range ops {
		if op.RequestBody == nil {
			continue
		}
		for _, media := range op.RequestBody.Content {
			roots = append(roots, media.Schema)
		}
	}
	strict := map[*huma.Schema]struct{}{}
	humaschema.Walk(reg, roots, func(schema *huma.Schema) {
		strict[schema] = struct{}{}
	})
	return strict
}

func documentOperations(doc *huma.OpenAPI) []*huma.Operation {
	if doc == nil {
		return nil
	}
	ops := []*huma.Operation{}
	for _, path := range doc.Paths {
		if path == nil {
			continue
		}
		for _, op := range []*huma.Operation{
			path.Get, path.Put, path.Post, path.Delete,
			path.Options, path.Head, path.Patch, path.Trace,
		} {
			if op != nil {
				ops = append(ops, op)
			}
		}
	}
	return ops
}

// nullableSchemaProperty keeps an always-present nullable property present in
// the generated Go client: no omitempty, and validated as optional rather than
// required, so a null timestamp round-trips instead of disappearing.
func nullableSchemaProperty(schema *huma.Schema, propertyName string) {
	if schema == nil {
		return
	}
	property := schema.Properties[propertyName]
	if property == nil {
		return
	}
	if property.Extensions == nil {
		property.Extensions = map[string]any{}
	}
	property.Extensions["x-omitempty"] = false
	property.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
		"validate": "omitempty",
	}
}
