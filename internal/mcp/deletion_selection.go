package mcp

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const toolExploreDeletionSelection = "explore_deletion_selection"

// Daemon operations behind stage_deletion's selection input. They are
// capabilities rather than tools: stage_deletion runs both itself.
const (
	operationPreflightDeletionSelection = "preflight_deletion_selection"
	operationStageDeletionSelection     = "stage_deletion_selection"
)

// maxDisclosedValues bounds each list shown in a deletion confirmation.
const maxDisclosedValues = 10

// DeletionExploreResponse is a native exploration page plus the predicate a
// deletion selection must reuse unchanged.
type DeletionExploreResponse struct {
	generated.ExploreHTTPResponse

	Predicate generated.ExploreHTTPRequest `json:"predicate"`
}

func deletionSelectionDefinitions() []operationalDefinition {
	return []operationalDefinition{newOperationalDefinition(toolExploreDeletionSelection,
		"Explore native rows to build an exact stage_deletion selection: pass the returned predicate unchanged with cache_revision, search_provenance, any candidate_snapshot_id, and either mode all_matching or mode explicit with row keys. A saturated candidate pool cannot be staged.",
		OperationFamilyRecords, outputSchemaFor[generated.ExploreHTTPRequest](), outputSchemaFor[DeletionExploreResponse](), false)}
}

// selectionProperty is the native selection schema with its definitions
// hoisted to the enclosing input root.
func selectionProperty(input *jsonschema.Schema) *jsonschema.Schema {
	selection := outputSchemaFor[generated.ExploreSelection]()
	selection.Schema = ""
	input.Defs, selection.Defs = selection.Defs, nil
	input.Definitions, selection.Definitions = selection.Definitions, nil
	selection.Description = "Exact selection built from explore_deletion_selection; cannot be combined with other arguments"
	return selection
}

// stageDeletionSelection preflights the selection, shows the owner what the
// daemon's dry run would stage, and stages it with the same operation token.
func (h *handlers) stageDeletionSelection(ctx context.Context, req contract.Request) (*contract.Result, error) {
	if h.deletionSelections == nil {
		return contract.ErrorResult("selection staging is not supported by this daemon"), nil
	}
	if len(req.Arguments) != 1 {
		return contract.ErrorResult("selection cannot be combined with other arguments"), nil
	}
	var selection generated.ExploreSelection
	data, err := json.Marshal(req.Arguments["selection"])
	if err == nil {
		err = json.Unmarshal(data, &selection, json.RejectUnknownMembers(true))
	}
	if err != nil {
		return contract.ErrorResult("selection must be an exact selection from explore_deletion_selection"), nil //nolint:nilerr // A malformed selection is a tool refusal.
	}
	preflight, err := h.deletionSelections.ExecuteOperation(ctx, operationPreflightDeletionSelection, map[string]any{"selection": selection})
	if err != nil || preflight == nil || preflight.IsError {
		return operationalToolResponse(ToolStageDeletion, preflight, err)
	}
	grant, ok := preflight.Output.(generated.ExplorePreflightResponse)
	if !ok {
		return nil, contract.NewInternalError("preflight deletion selection", errors.New("unexpected response"))
	}
	args := map[string]any{"selection": selection, "operation_token": grant.OperationToken, "dry_run": true}
	dryRun, err := h.deletionSelections.ExecuteOperation(ctx, operationStageDeletionSelection, args)
	if err != nil || dryRun == nil || dryRun.IsError {
		return operationalToolResponse(ToolStageDeletion, dryRun, err)
	}
	counts, ok := dryRun.Output.(generated.StageDeletionResponse)
	if !ok || counts.Account == nil {
		return nil, contract.NewInternalError("dry run deletion selection", errors.New("unexpected response"))
	}
	if err := req.ConfirmUserAction(ctx, deletionSelectionDisclosure(selection, counts)); err != nil {
		return contract.ConfirmationToolError(err)
	}
	delete(args, "dry_run")
	args["description"] = deletionSelectionDescription(selection)
	result, err := h.deletionSelections.ExecuteOperation(ctx, operationStageDeletionSelection, args)
	if err != nil || result == nil || result.IsError {
		return operationalToolResponse(ToolStageDeletion, result, err)
	}
	staged, ok := result.Output.(generated.StageDeletionResponse)
	if !ok || staged.ID == nil || staged.Status == nil {
		return operationalToolResponse(ToolStageDeletion, &OperationResult{IsError: true, Output: map[string]any{"error": "operation_receipt_unavailable", "operation_may_have_completed": true}}, nil)
	}
	skipped := 0
	if staged.SkippedCount != nil {
		skipped = int(*staged.SkippedCount)
	}
	return contract.JSONResult(stageDeletionResponse{
		BatchID: *staged.ID, Status: *staged.Status, MessageCount: int(staged.MessageCount), SkippedCount: skipped,
		NextStep: deletionNextStep(*staged.ID, skipped, int(staged.MessageCount), ""),
	})
}

// deletionSelectionDisclosure states what the owner approves: the selection
// as the daemon will evaluate it, the dry run's counts, and sample source IDs.
func deletionSelectionDisclosure(selection generated.ExploreSelection, counts generated.StageDeletionResponse) string {
	var matched, skipped int64
	if counts.MatchedCount != nil {
		matched = *counts.MatchedCount
	}
	if counts.SkippedCount != nil {
		skipped = *counts.SkippedCount
	}
	predicate := selection.Predicate
	query := "none"
	if predicate.Query != nil && strings.TrimSpace(*predicate.Query) != "" {
		query = fmt.Sprintf("%q", *predicate.Query)
		if predicate.SearchMode != nil {
			query += fmt.Sprintf(" (%s)", *predicate.SearchMode)
		}
	}
	filters := make([]string, 0, len(predicate.Filters))
	for _, filter := range predicate.Filters {
		filters = append(filters, fmt.Sprintf("%s %q", filter.Dimension, filter.Values))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Stage a local deletion manifest for account %s. No remote deletion occurs.\n", *counts.Account)
	fmt.Fprintf(&b, "Mode: %s\nQuery: %s\nFilters: %s\n", selection.Mode, query, disclosedList(filters))
	if selection.Mode == generated.ExploreSelectionModeExplicit {
		fmt.Fprintf(&b, "Selected rows: %s\n", disclosedList(selection.RowKeys))
	}
	fmt.Fprintf(&b, "Exclusions: %s\n", disclosedList(selection.Exclusions))
	fmt.Fprintf(&b, "Matched: %d; staged: %d; skipped: %d\n", matched, counts.MessageCount, skipped)
	fmt.Fprintf(&b, "Sample message IDs: %s", disclosedList(counts.SampleGmailIds))
	return b.String()
}

func disclosedList(values []string) string {
	if len(values) == 0 {
		return "none"
	}
	if len(values) <= maxDisclosedValues {
		return strings.Join(values, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(values[:maxDisclosedValues], ", "), len(values)-maxDisclosedValues)
}

// deletionSelectionDescription names the manifest after the query when there
// is one, within the 50 bytes other MCP staging uses.
func deletionSelectionDescription(selection generated.ExploreSelection) string {
	description := "selection: " + string(selection.Mode)
	if query := selection.Predicate.Query; query != nil && strings.TrimSpace(*query) != "" {
		description = "query: " + strings.TrimSpace(*query)
	}
	for len(description) > 50 {
		_, size := utf8.DecodeLastRuneInString(description)
		description = description[:len(description)-size]
	}
	return description
}

// deletionSelectionAvailable requires a session that can ask the client to
// confirm: stateless HTTP before protocol 2026-07-28 cannot.
func deletionSelectionAvailable(opts ServeOptions) bool {
	return opts.Operations != nil && !opts.DelegatedOnly && !opts.legacyHTTP &&
		slices.Contains(opts.OperationCapabilities, operationStageDeletionSelection)
}
