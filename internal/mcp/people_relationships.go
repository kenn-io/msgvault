package mcp

import (
	"context"
	"errors"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/peoplebrowser"
)

func listRelationshipsDefinition(_ *handlers) toolDefinition {
	definition := readDefinition(
		ToolListRelationships,
		"List ranked observed relationships with optional durable keep-in-touch cadence context. Unsaved observed contacts remain visible without a cadence filter and are excluded when a cadence filter is requested.",
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgCursor: stringSchema("Opaque cursor from the previous list_relationships response"),
			contract.ArgLimit:  nonNegativeIntegerSchema("Maximum rows to return (default 50, max 500)", 50),
			"show_all":         {Type: "boolean", Description: "Include inbound-only observed relationships"},
			"cadence":          stringSchema("Keep-in-touch cadence filter", "overdue", "due", "no_list", "unknown"),
			"due_within_days":  boundedIntegerSchema("UTC days ahead, only with cadence=due (default 0)", 0, 3660),
		}),
		outputSchemaFor[peoplebrowser.RelationshipListPage](),
		func(h *handlers, ctx context.Context, req contract.Request) (*contract.Result, error) {
			return h.listRelationships(ctx, req)
		},
	)
	definition.availability = peopleAvailable
	return definition
}

func (h *handlers) listRelationships(ctx context.Context, req contract.Request) (*contract.Result, error) {
	if h.peopleBackend == nil {
		return contract.ErrorResult("relationship listing is unavailable"), nil
	}
	args := req.GetArguments()
	cadence := strings.ToLower(strings.TrimSpace(contract.StringArgument(args, "cadence")))
	switch cadence {
	case "", "overdue", "due", "no_list", "unknown":
	default:
		return contract.ErrorResult("cadence must be overdue, due, no_list, or unknown"), nil
	}
	dueWithinDaysValue, hasDueWithinDays, err := relationshipDueWithinDays(args, cadence)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	var dueWithinDays *int
	if hasDueWithinDays {
		dueWithinDays = &dueWithinDaysValue
	}
	limit := contract.LimitArg(args, contract.ArgLimit, 50)
	if limit < 1 || limit > 500 {
		return contract.ErrorResult("limit must be between 1 and 500"), nil
	}
	showAll, _ := args["show_all"].(bool)
	page, err := h.peopleBackend.ListRelationships(ctx, peoplebrowser.RelationshipListRequest{
		Cadence: cadence, DueWithinDays: dueWithinDays, Cursor: contract.StringArgument(args, contract.ArgCursor),
		Limit: limit, ShowAll: showAll,
	})
	if err != nil {
		if result := relationshipPaginationDaemonError(err); result != nil {
			return result, nil
		}
		if result := directoryDaemonError(err); result != nil {
			return result, nil
		}
		return nil, contract.NewInternalError("list relationships", err)
	}
	if page == nil {
		return nil, contract.NewInternalError("list relationships", errors.New("empty response"))
	}
	return contract.JSONResult(page)
}

func relationshipPaginationDaemonError(err error) *contract.Result {
	var coded messages.DaemonAPIErrorCoder
	if !errors.As(err, &coded) {
		return nil
	}
	code := coded.APIErrorCode()
	switch code {
	case "archive_revision_changed", "identity_revision_changed", "cadence_revision_changed":
		return contract.ErrorResult(code + ": relationship results changed; restart without a cursor")
	default:
		return nil
	}
}

func relationshipDueWithinDays(args map[string]any, cadence string) (int, bool, error) {
	if _, present := args["due_within_days"]; !present {
		return 0, false, nil
	}
	if cadence != "due" {
		return 0, false, errors.New("due_within_days requires cadence=due and an integer from 0 to 3660")
	}
	days64, err := contract.NonnegativeInt64Arg(args, "due_within_days")
	if err != nil || days64 > 3660 {
		return 0, false, errors.New("due_within_days requires cadence=due and an integer from 0 to 3660")
	}
	return int(days64), true, nil
}
