package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/explorecatalog"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/savedview"
	"go.kenn.io/msgvault/internal/store"
)

type savedViewDefinition struct {
	IncompatibilityReason string    `json:"incompatibility_reason,omitempty"`
	ID                    int64     `json:"id"`
	Name                  string    `json:"name"`
	Description           *string   `json:"description,omitzero"`
	CanonicalState        any       `json:"canonical_state" jsonschema:"Stored definition, including incompatible values; check incompatibility_reason before execution"`
	SchemaVersion         int       `json:"schema_version"`
	Revision              int64     `json:"revision"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}

type listSavedViewsResponse struct {
	SavedViews []savedViewDefinition `json:"saved_views"`
}

type runSavedViewResponse struct {
	SavedView              savedViewDefinition         `json:"saved_view"`
	ResultKind             savedview.ResultKind        `json:"result_kind"`
	Rows                   []query.EntryRow            `json:"rows,omitempty"`
	Groups                 []query.ExploreGroupRow     `json:"groups,omitempty"`
	Files                  []query.ExploreFileFact     `json:"files,omitempty"`
	ScopeCounts            []query.SavedViewScopeCount `json:"scope_counts,omitempty"`
	TotalCount             *int64                      `json:"total_count,omitzero"`
	Returned               int                         `json:"returned"`
	HasMore                bool                        `json:"has_more"`
	NextCursor             string                      `json:"next_cursor,omitempty"`
	CacheRevision          string                      `json:"cache_revision"`
	SearchProvenance       query.SearchProvenance      `json:"search_provenance"`
	CandidateSnapshotID    string                      `json:"candidate_snapshot_id,omitempty"`
	CandidatePoolSaturated bool                        `json:"candidate_pool_saturated,omitzero"`
	SearchDeletionScope    string                      `json:"search_deletion_scope,omitempty"`
}

type deleteSavedViewResponse struct {
	ID      int64 `json:"id"`
	Deleted bool  `json:"deleted"`
}

func listSavedViewsDefinition(_ *handlers) toolDefinition {
	return savedViewTool(readDefinition(
		ToolListSavedViews,
		"List Saved Views with their complete definitions.",
		closedObject(map[string]*jsonschema.Schema{}),
		outputSchemaFor[listSavedViewsResponse](),
		(*handlers).listSavedViews,
	))
}

func getSavedViewDefinition(_ *handlers) toolDefinition {
	return savedViewTool(readDefinition(
		ToolGetSavedView,
		"Get one persistent reusable msgvault Saved View by stable ID, including its complete query, filters, grouping, presentation, and revision.",
		closedObject(map[string]*jsonschema.Schema{
			"id": safeIDSchema("Stable Saved View ID returned by list_saved_views"),
		}, "id"),
		outputSchemaFor[savedViewDefinition](),
		(*handlers).getSavedView,
	))
}

func runSavedViewDefinition(_ *handlers) toolDefinition {
	return savedViewTool(readDefinition(
		ToolRunSavedView,
		"Run a Saved View instead of rebuilding its Explore query. The definition selects typed entries, groups, or files. Semantic and hybrid views need vector search. Month and Year groups sort newest first, others by descending count.",
		closedObject(map[string]*jsonschema.Schema{
			"id":       safeIDSchema("Stable Saved View ID returned by list_saved_views"),
			"limit":    searchLimitProperty(),
			"cursor":   stringSchema("Opaque next_cursor from the previous run_saved_view page; omit for the first page"),
			"timezone": stringSchema("IANA timezone for calendar groups; defaults to UTC and must match between pages"),
		}, "id"),
		outputSchemaFor[runSavedViewResponse](),
		(*handlers).runSavedView,
	))
}

func createSavedViewDefinition(_ *handlers) toolDefinition {
	return savedViewTool(writeDefinition(
		ToolCreateSavedView,
		"Create a persistent reusable msgvault Saved View using the canonical Saved View definition. Returns the created view and its revision.",
		closedObject(map[string]*jsonschema.Schema{
			"name":            stringSchema("Unique Saved View name"),
			"description":     stringSchema("Optional description that helps agents choose the Saved View"),
			"canonical_state": savedViewStateInputSchema(),
			"schema_version":  boundedIntegerSchema("Use 3 for local date bounds with numeric offsets, or 2 for UTC bounds; 1 preserves legacy literal pipes", 1, store.CurrentSavedViewSchemaVersion),
		}, "name", "canonical_state", "schema_version"),
		outputSchemaFor[savedViewDefinition](),
		(*handlers).createSavedView,
	))
}

func updateSavedViewDefinition(_ *handlers) toolDefinition {
	return savedViewTool(writeDefinition(
		ToolUpdateSavedView,
		"Patch a Saved View using the latest revision from list_saved_views or get_saved_view. Empty description clears it. Omit schema_version to keep it. Schema 1 treats pipes literally, 2 and 3 use pipe OR. Returns the updated view.",
		closedObject(map[string]*jsonschema.Schema{
			"id":              safeIDSchema("Stable Saved View ID"),
			"revision":        safeIDSchema("Latest Saved View revision for optimistic concurrency"),
			"name":            stringSchema("Replacement Saved View name"),
			"description":     stringSchema("Replacement description; use an empty string to clear it"),
			"canonical_state": savedViewStateInputSchema(),
			"schema_version":  boundedIntegerSchema("Omit to keep the stored version; use 3 for local date bounds with numeric offsets, or 2 for UTC bounds", 1, store.CurrentSavedViewSchemaVersion),
		}, "id", "revision"),
		outputSchemaFor[savedViewDefinition](),
		(*handlers).updateSavedView,
	))
}

func deleteSavedViewDefinition(_ *handlers) toolDefinition {
	return savedViewTool(destructiveWriteDefinition(
		ToolDeleteSavedView,
		"Delete a Saved View using its latest revision. Archive messages are kept.",
		closedObject(map[string]*jsonschema.Schema{
			"id":       safeIDSchema("Stable Saved View ID"),
			"revision": safeIDSchema("Latest Saved View revision for optimistic concurrency"),
		}, "id", "revision"),
		outputSchemaFor[deleteSavedViewResponse](),
		(*handlers).deleteSavedView,
	))
}

func savedViewTool(definition toolDefinition) toolDefinition {
	definition.availability = savedViewsAvailable
	return definition
}

func (h *handlers) listSavedViews(ctx context.Context, _ contract.Request) (*contract.Result, error) {
	views, err := h.savedViews.ListSavedViews(ctx)
	if err != nil {
		return savedViewHandlerError("list Saved Views", err)
	}
	response := listSavedViewsResponse{SavedViews: make([]savedViewDefinition, 0, len(views))}
	for i := range views {
		definition := savedViewDefinitionFromStore(views[i])
		response.SavedViews = append(response.SavedViews, definition)
	}
	return contract.JSONResult(response)
}

func (h *handlers) getSavedView(ctx context.Context, req contract.Request) (*contract.Result, error) {
	id, err := contract.GetIDArg(req.GetArguments(), "id")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	view, err := h.savedViews.GetSavedView(ctx, id)
	if err != nil {
		return savedViewHandlerError("get Saved View", err)
	}
	definition := savedViewDefinitionFromStore(*view)
	return contract.JSONResult(definition)
}

func (h *handlers) runSavedView(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()
	id, err := contract.GetIDArg(args, "id")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	cursor, _ := args["cursor"].(string)
	timezone, _ := args["timezone"].(string)
	page, err := h.savedViews.RunSavedView(ctx, id, messages.SearchLimitArg(args), cursor, timezone)
	if err != nil {
		return savedViewHandlerError("run Saved View", err)
	}
	definition := savedViewDefinitionFromStore(page.View)
	return contract.JSONResult(runSavedViewResponse{
		SavedView: definition, ResultKind: page.ResultKind,
		Rows: page.Rows, Groups: page.Groups, Files: page.Files,
		ScopeCounts: page.ScopeCounts, TotalCount: page.TotalCount, Returned: page.Returned(),
		HasMore: page.NextCursor != "", NextCursor: page.NextCursor,
		CacheRevision: page.CacheRevision, SearchProvenance: page.SearchProvenance,
		CandidateSnapshotID:    page.CandidateSnapshotID,
		CandidatePoolSaturated: page.CandidatePoolSaturated,
		SearchDeletionScope:    page.SearchDeletionScope,
	})
}

func (h *handlers) createSavedView(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()
	name, _ := args["name"].(string)
	if name == "" {
		return contract.ErrorResult("name parameter is required"), nil
	}
	_, rawState, err := savedViewStateArgument(args, "canonical_state")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	version, err := contract.GetIDArg(args, "schema_version")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	var description *string
	if value, present := args["description"].(string); present {
		description = &value
	}
	created, err := h.savedViews.CreateSavedView(ctx, store.SavedViewInput{
		Name: name, Description: description, CanonicalState: rawState, SchemaVersion: int(version),
	})
	if err != nil {
		return savedViewHandlerError("create Saved View", err)
	}
	definition := savedViewDefinitionFromStore(*created)
	return contract.JSONResult(definition)
}

func (h *handlers) updateSavedView(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()
	id, err := contract.GetIDArg(args, "id")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	revision, err := contract.GetIDArg(args, "revision")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	patch := savedview.Patch{}
	if value, present := args["name"].(string); present {
		patch.Name = &value
	}
	if value, present := args["description"].(string); present {
		patch.Description = &value
	}
	if _, present := args["canonical_state"]; present {
		state, _, err := savedViewStateArgument(args, "canonical_state")
		if err != nil {
			return contract.ErrorResult(err.Error()), nil
		}
		patch.CanonicalState = &state
	}
	if _, present := args["schema_version"]; present {
		version, err := contract.GetIDArg(args, "schema_version")
		if err != nil {
			return contract.ErrorResult(err.Error()), nil
		}
		value := int(version)
		patch.SchemaVersion = &value
	}
	if patch.Name == nil && patch.Description == nil && patch.CanonicalState == nil && patch.SchemaVersion == nil {
		return contract.ErrorResult("at least one mutable Saved View field is required"), nil
	}
	updated, err := h.savedViews.UpdateSavedView(ctx, id, revision, patch)
	if err != nil {
		return savedViewHandlerError("update Saved View", err)
	}
	definition := savedViewDefinitionFromStore(*updated)
	return contract.JSONResult(definition)
}

func (h *handlers) deleteSavedView(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()
	id, err := contract.GetIDArg(args, "id")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	revision, err := contract.GetIDArg(args, "revision")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	if err := h.savedViews.DeleteSavedView(ctx, id, revision); err != nil {
		return savedViewHandlerError("delete Saved View", err)
	}
	return contract.JSONResult(deleteSavedViewResponse{ID: id, Deleted: true})
}

func savedViewDefinitionFromStore(view store.SavedView) savedViewDefinition {
	return savedViewDefinition{
		IncompatibilityReason: view.IncompatibilityReason,
		ID:                    view.ID, Name: view.Name, Description: view.Description,
		CanonicalState: view.CanonicalState, SchemaVersion: view.SchemaVersion, Revision: view.Revision,
		CreatedAt: view.CreatedAt, UpdatedAt: view.UpdatedAt,
	}
}

func savedViewHandlerError(operation string, err error) (*contract.Result, error) {
	switch {
	case errors.Is(err, store.ErrSavedViewNotFound):
		return contract.ErrorResult("saved_view_not_found: Saved View not found"), nil
	case errors.Is(err, store.ErrSavedViewInvalidState),
		errors.Is(err, store.ErrSavedViewUnsupportedSchemaVersion):
		return contract.ErrorResult("invalid_saved_view: " + err.Error()), nil
	case errors.Is(err, store.ErrSavedViewNameConflict):
		return contract.ErrorResult("saved_view_name_conflict: A Saved View with that name already exists"), nil
	case errors.Is(err, store.ErrSavedViewRevisionConflict):
		return contract.ErrorResult("saved_view_revision_conflict: Saved View changed; read the latest revision and retry"), nil
	}
	if result := messages.TranslateVectorErr(err); result != nil {
		return result, nil
	}
	if result := translateSavedViewRunError(err); result != nil {
		return result, nil
	}
	return nil, contract.NewInternalError(operation, err)
}

// translateSavedViewRunError maps the documented failure codes of
// POST /api/v1/saved-views/{id}/run onto tool errors an agent can act on:
// restart pagination, wait for an index, or fix the definition. Anything
// else stays an internal error.
func translateSavedViewRunError(err error) *contract.Result {
	var coded messages.DaemonAPIErrorCoder
	if !errors.As(err, &coded) {
		return nil
	}
	code := coded.APIErrorCode()
	var advice string
	switch code {
	case "archive_revision_changed", "search_revision_changed",
		"candidate_snapshot_expired", "candidate_snapshot_required":
		advice = "the archive or search index changed; run the Saved View again without a cursor"
	case "candidate_pool_saturated":
		advice = "the semantic candidate pool is full; narrow the Saved View's filters or query"
	case "analytical_cache_unavailable", "lexical_index_unavailable", "semantic_search_unavailable",
		"identity_filter_unavailable", "identity_matches_unavailable", "search_filter_unavailable",
		"saved_views_unavailable":
		advice = "the daemon cannot serve this Saved View right now; retry after it finishes preparing"
	case "invalid_cursor", "invalid_filter", "invalid_identity_filter", "invalid_grouping", "invalid_limit",
		"invalid_presentation", "invalid_query", "invalid_search", "invalid_search_mode", "invalid_sort",
		"invalid_explore_request", "analytical_cache_unsupported":
		advice = "Saved View execution failed"
	default:
		return nil
	}
	return contract.ErrorResult(code + ": " + advice + ": " + err.Error())
}

func savedViewStateArgument(
	args map[string]any,
	key string,
) (store.SavedViewStateEnvelope, jsontext.Value, error) {
	value, present := args[key]
	if !present || value == nil {
		return store.SavedViewStateEnvelope{}, nil, fmt.Errorf("%s parameter is required", key)
	}
	data, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		return store.SavedViewStateEnvelope{}, nil, fmt.Errorf("%s is invalid", key)
	}
	if err := store.ValidateSavedViewStateJSON(data); err != nil {
		return store.SavedViewStateEnvelope{}, nil, fmt.Errorf("%s is invalid: %w", key, err)
	}
	var state store.SavedViewStateEnvelope
	if err := json.Unmarshal(data, &state); err != nil {
		return store.SavedViewStateEnvelope{}, nil, fmt.Errorf("%s is invalid: %w", key, err)
	}
	return state, jsontext.Value(data), nil
}

func savedViewStateInputSchema() *jsonschema.Schema {
	one := 1
	filterValues := arraySchema(stringSchema("Exact values. IDs are decimal strings. conversation_scope accepts source:<id> or conversation:<id> in one list. inbox_state: inbox, outside, unknown. read_state: unread, read, unknown. Sync reports provider state separately from local read state. unknown means missing metadata."))
	filterValues.MinItems = &one
	return closedObject(map[string]*jsonschema.Schema{
		"query":       stringSchema("Optional full-text, semantic, or hybrid query"),
		"search_mode": stringSchema("Query mode", explorecatalog.SearchModes()...),
		"filters": arraySchema(closedObject(map[string]*jsonschema.Schema{
			"field":    stringSchema("Explore filter field", store.SavedViewFilterFields()...),
			"operator": stringSchema("Filter operator", store.SavedViewFilterOperators...),
			"values":   filterValues,
		}, "field", "operator", "values")),
		"grouping":     arraySchema(stringSchema("Analytical grouping dimension", explorecatalog.GroupingDimensions()...)),
		"presentation": stringSchema("Presentation", explorecatalog.Presentations()...),
		"sort": arraySchema(closedObject(map[string]*jsonschema.Schema{
			"field":     stringSchema("Sort field", explorecatalog.EntrySortField),
			"direction": stringSchema("Sort direction", explorecatalog.EntrySortDirections()...),
		}, "field", "direction")),
		"columns":          arraySchema(stringSchema("Visible column", store.SavedViewColumns...)),
		"inspector_pinned": booleanSchema("Optional inspector pin metadata; the current Web UI keeps the inspector pinned and ignores this field"),
	})
}

func arraySchema(items *jsonschema.Schema) *jsonschema.Schema {
	return &jsonschema.Schema{Type: schemaTypeArray, Items: items}
}
