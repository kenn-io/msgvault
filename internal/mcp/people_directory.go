package mcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/store"
)

func listDirectoryPeopleDefinition(_ *handlers) toolDefinition {
	sort := stringSchema(
		"Directory order",
		store.DirectoryPeopleSortName,
		store.DirectoryPeopleSortLastContactDesc,
		store.DirectoryPeopleSortLastContactAsc,
		store.DirectoryPeopleSortMostOverdue, store.DirectoryPeopleSortNextDue,
	)
	sort.Default = jsontext.Value(`"last_contact_desc"`)
	definition := readDefinition(
		ToolListDirectoryPeople,
		"List durable people from the Directory, with cadence filters and ordering by name, last contact, or due date. Search observed contacts separately with search_people.",
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgQuery:     stringSchema("Optional lexical query over durable person fields"),
			"address":             stringSchema("Optional literal case-insensitive address or identifier substring. Sparse matches can scan all saved people."),
			contract.ArgCursor:    stringSchema("Opaque cursor from the previous list_directory_people response"),
			contract.ArgLimit:     nonNegativeIntegerSchema("Maximum rows to return (default 50, max 100)", store.DefaultDirectoryPeopleLimit),
			"sort":                sort,
			"cadence":             stringSchema("Cadence filter", "overdue", "due", "no_list", "unknown"),
			"due_within_days":     &jsonschema.Schema{Type: "integer", Minimum: new(float64(0)), Maximum: new(float64(3660)), Description: "UTC days ahead, only with cadence=due (default 0)"},
			"last_contact_after":  stringSchema("Inclusive lower bound for last contact: RFC3339 timestamp or YYYY-MM-DD (midnight UTC)"),
			"last_contact_before": stringSchema("Inclusive upper bound for last contact: RFC3339 timestamp or YYYY-MM-DD (midnight UTC)"),
			"contact_state":       stringSchema("Current contact state", "active", "inactive"),
			"category":            stringSchema("Current person category"),
			"organization":        stringSchema("Current canonical organization name"),
			"organization_id":     boundedIntegerSchema("Exact active canonical organization ID; current employment only", 0, contract.MaxJSONSafeInteger),
			"primary_channel":     stringSchema("Curated primary communication channel"),
		}),
		outputSchemaFor[store.DirectoryPeoplePage](),
		func(h *handlers, ctx context.Context, req contract.Request) (*contract.Result, error) {
			return h.listDirectoryPeople(ctx, req)
		},
	)
	definition.availability = directoryPeopleAvailable
	return definition
}

func (h *handlers) listDirectoryPeople(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()
	afterValue, hasAfter, err := parseDirectoryDate(args, "last_contact_after")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	beforeValue, hasBefore, err := parseDirectoryDate(args, "last_contact_before")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	var after, before *time.Time
	if hasAfter {
		after = &afterValue
	}
	if hasBefore {
		before = &beforeValue
	}

	organizationID, err := contract.NonnegativeInt64Arg(args, "organization_id")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	query := store.DirectoryPeopleQuery{
		OrganizationID:    organizationID,
		Query:             contract.StringArgument(args, contract.ArgQuery),
		Address:           contract.StringArgument(args, "address"),
		Cursor:            contract.StringArgument(args, contract.ArgCursor),
		Limit:             contract.LimitArg(args, contract.ArgLimit, store.DefaultDirectoryPeopleLimit),
		Sort:              contract.StringArgument(args, "sort"),
		Cadence:           contract.StringArgument(args, "cadence"),
		LastContactAfter:  after,
		LastContactBefore: before,
		ContactState:      contract.StringArgument(args, "contact_state"),
		Category:          contract.StringArgument(args, "category"),
		Organization:      contract.StringArgument(args, "organization"),
		PrimaryChannel:    contract.StringArgument(args, "primary_channel"),
	}
	if _, ok := args["due_within_days"]; ok {
		days64, err := contract.NonnegativeInt64Arg(args, "due_within_days")
		if err != nil {
			return contract.ErrorResult(err.Error()), nil
		}
		if query.Cadence != "due" || days64 > 3660 {
			return contract.ErrorResult("due_within_days requires cadence=due and an integer from 0 to 3660"), nil
		}
		days := int(days64)
		query.DueWithinDays = &days
	}
	if query.Sort == "" {
		query.Sort = store.DirectoryPeopleSortLastContactDesc
	}

	if h.directoryBackend == nil {
		return nil, contract.NewInternalError("list directory people", errors.New("directory listing is unavailable"))
	}
	page, err := h.directoryBackend.ListDirectoryPeople(ctx, query)
	if err != nil {
		return directoryDaemonError("list directory people", err)
	}
	if page == nil {
		return nil, contract.NewInternalError("list directory people", errors.New("empty response"))
	}
	return contract.JSONResult(page)
}

func parseDirectoryDate(args map[string]any, key string) (time.Time, bool, error) {
	value := strings.TrimSpace(contract.StringArgument(args, key))
	if value == "" {
		return time.Time{}, false, nil
	}
	layout := time.RFC3339
	if len(value) == len(time.DateOnly) {
		layout = time.DateOnly
	}
	parsed, err := time.Parse(layout, value)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("%s must be RFC3339 or YYYY-MM-DD", key)
	}
	return parsed, true, nil
}

func directoryDaemonError(operation string, err error) (*contract.Result, error) {
	var coded messages.DaemonAPIErrorCoder
	if errors.As(err, &coded) {
		switch coded.APIErrorCode() {
		case "invalid_cursor":
			return contract.ErrorResult("invalid_cursor: directory cursor is invalid; restart the query"), nil
		case "invalid_query":
			return contract.ErrorResult("invalid_query: directory query is invalid"), nil
		case "directory_projection_stale":
			return contract.ErrorResult("directory_projection_stale: directory data is refreshing; retry shortly"), nil
		case "analytical_cache_unsupported":
			return contract.ErrorResult("analytical_cache_unsupported: This feature requires a SQLite archive; this archive uses PostgreSQL"), nil
		}
	}
	return nil, contract.NewInternalError(operation, err)
}
