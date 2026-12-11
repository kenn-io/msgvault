package cmd

import (
	"context"
	"net/http"
	"slices"

	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/deletion"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func deletionReviewMCPCapabilities(hasRoute mcpRouteCheck) []string {
	var names []string
	if hasRoute("listDeletions", http.MethodGet, "/api/v1/deletions", "status") {
		names = append(names, "list_deletions")
	}
	if hasRoute("getDeletion", http.MethodGet, "/api/v1/deletions/{id}") {
		names = append(names, "get_deletion")
	}
	return names
}

// deletionSelectionMCPCapabilities advertises exploration only together with
// the preflight and selection staging that make an explored selection usable.
func deletionSelectionMCPCapabilities(hasRoute mcpRouteCheck, capabilities *apiprotocol.MCPCapabilities) []string {
	if !hasRoute("explore", http.MethodPost, "/api/v1/explore") ||
		!hasRoute("preflightExploreSelection", http.MethodPost, "/api/v1/explore/preflight") ||
		!hasRoute("stageDeletion", http.MethodPost, "/api/v1/deletions") ||
		!mcpRequestPropertiesPresent(capabilities, "stageDeletion", "selection", "operation_token", "dry_run", "description") {
		return nil
	}
	return []string{"explore_deletion_selection", "preflight_deletion_selection", "stage_deletion_selection"}
}

// deletionSelectionRefusals are the daemon codes a client can act on by
// correcting, narrowing, or re-exploring a selection. Any other failure stays
// the generic refusal.
var deletionSelectionRefusals = []string{
	"invalid_request", "invalid_selection", "invalid_selection_predicate", "invalid_filter", "invalid_identity_filter",
	"invalid_search", "invalid_search_mode", "invalid_sort", "invalid_limit", "invalid_cursor", "invalid_grouping",
	"invalid_presentation", "invalid_explore_request", "index_scope_mismatch", "lexical_search_required",
	"lexical_index_unavailable", "vector_not_enabled", "semantic_search_unavailable", "index_building",
	"candidate_snapshot_required", "candidate_snapshot_expired", "candidate_pool_saturated",
	"archive_revision_changed", "search_revision_changed", "operation_token_invalid", "selection_changed",
	"no_messages_matched", "selection_not_deletable", "multi_account_selection", "source_resolution_conflict",
}

func deletionSelectionRefusal(code string) bool {
	return slices.Contains(deletionSelectionRefusals, code)
}

func (b *daemonMCPOperations) executeDeletionReviewOperation(ctx context.Context, name string, args map[string]any) (*mcpserver.OperationResult, bool, error) {
	switch name {
	case "list_deletions":
		input, err := decodeMCPOperationArguments[struct {
			Status *string `json:"status,omitempty"`
		}](args)
		if err != nil {
			return operationFailure("invalid_arguments", false), true, nil //nolint:nilerr // Invalid arguments become a fixed structured tool refusal.
		}
		result, err := readMCPOperationJSONWithClassifier[generated.ListDeletionsResponse](ctx, b.client, http.MethodGet, "/api/v1/deletions", &generated.ListDeletionsRequestOptions{Query: &generated.ListDeletionsQuery{Status: input.Status}}, func(code string) bool { return code == "invalid_status" }, http.StatusOK)
		return result, true, err
	case "get_deletion":
		input, err := decodeMCPOperationArguments[struct {
			BatchID string `json:"batch_id"`
		}](args)
		if err != nil {
			return operationFailure("invalid_arguments", false), true, nil //nolint:nilerr // Invalid arguments become a fixed structured tool refusal.
		}
		// The generated client substitutes path parameters verbatim into the URL.
		if deletion.ValidateManifestID(input.BatchID) != nil {
			return operationFailure("invalid_manifest_id", false), true, nil //nolint:nilerr // Invalid IDs become a fixed structured tool refusal.
		}
		result, err := readMCPOperationJSON[generated.DeletionManifestDetail](ctx, b.client, http.MethodGet, "/api/v1/deletions/{id}", &generated.GetDeletionRequestOptions{PathParams: &generated.GetDeletionPath{ID: input.BatchID}}, http.StatusOK)
		return result, true, err
	case "explore_deletion_selection":
		input, err := decodeMCPOperationArguments[generated.ExploreHTTPRequest](args)
		if err != nil {
			return operationFailure("invalid_arguments", false), true, nil //nolint:nilerr // Invalid arguments become a fixed structured tool refusal.
		}
		result, err := readMCPOperationJSONWithClassifier[generated.ExploreHTTPResponse](ctx, b.client, http.MethodPost, "/api/v1/explore", &generated.ExploreRequestOptions{Body: &input}, deletionSelectionRefusal, http.StatusOK)
		if err != nil || result.IsError {
			return result, true, err
		}
		// The selection predicate is the request without its page position.
		input.Cursor = nil
		result.Output = mcpserver.DeletionExploreResponse{ExploreHTTPResponse: result.Output.(generated.ExploreHTTPResponse), Predicate: input} //nolint:forcetypeassert // readMCPOperationJSON decoded this type.
		return result, true, nil
	case "preflight_deletion_selection":
		input, err := decodeMCPOperationArguments[generated.PreflightExploreSelectionBody](args)
		if err != nil {
			return operationFailure("invalid_arguments", false), true, nil //nolint:nilerr // Invalid arguments become a fixed structured tool refusal.
		}
		result, err := readMCPOperationJSONWithClassifier[generated.ExplorePreflightResponse](ctx, b.client, http.MethodPost, "/api/v1/explore/preflight", &generated.PreflightExploreSelectionRequestOptions{Body: &input}, deletionSelectionRefusal, http.StatusOK)
		return result, true, err
	case "stage_deletion_selection":
		input, err := decodeMCPOperationArguments[generated.StageDeletionBody](args)
		if err != nil || input.Selection == nil || input.Filter != nil || len(input.MessageIds) > 0 {
			return operationFailure("invalid_arguments", false), true, nil //nolint:nilerr // Invalid arguments become a fixed structured tool refusal.
		}
		status := http.StatusCreated
		if input.DryRun != nil && *input.DryRun {
			status = http.StatusOK
		}
		// A failed save may leave a partial manifest behind, so it is uncertain.
		result, err := readMCPOperationJSONWithUncertainCodes[generated.StageDeletionResponse](ctx, b.client, http.MethodPost, "/api/v1/deletions", &generated.StageDeletionRequestOptions{Body: &input}, deletionSelectionRefusal, []string{"stage_deletion_failed"}, status)
		return result, true, err
	default:
		return nil, false, nil
	}
}
