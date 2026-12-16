package mcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/daemonclient"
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
		"List saved Directory people by contact, cadence or place. Exact locality never expands to a metro area. For nearby places supply a center and radius. No geocoding. Use search_people for observed contacts.",
		closedObject(map[string]*jsonschema.Schema{
			"locality":            stringSchema("Exact saved city or locality"),
			"region":              stringSchema("Exact region with locality"),
			"country":             stringSchema("Country name or code with locality"),
			"near_latitude":       &jsonschema.Schema{Type: "number", Minimum: new(-90.0), Maximum: new(90.0), Description: "Center with near_longitude and radius_km"},
			"near_longitude":      &jsonschema.Schema{Type: "number", Minimum: new(-180.0), Maximum: new(180.0)},
			"radius_km":           &jsonschema.Schema{Type: "number", ExclusiveMinimum: new(0.0), Maximum: new(20000.0), Description: "Uses saved geo URIs only"},
			"present_from":        stringSchema("Window start with present_until, RFC3339 or YYYY-MM-DD"),
			"present_until":       stringSchema("Inclusive end, RFC3339 or whole UTC day"),
			toolArgQuery:          stringSchema("Optional lexical query over durable person fields"),
			"address":             stringSchema("Optional literal case-insensitive address or identifier substring. Sparse matches can scan all saved people."),
			toolArgCursor:         stringSchema("Opaque cursor from the previous list_directory_people response"),
			toolArgLimit:          nonNegativeIntegerSchema("Maximum rows to return (default 50, max 100)", store.DefaultDirectoryPeopleLimit),
			"sort":                sort,
			"cadence":             stringSchema("Cadence filter", "overdue", "due", "no_list", "unknown"),
			"due_within_days":     &jsonschema.Schema{Type: "integer", Minimum: new(float64(0)), Maximum: new(float64(3660)), Description: "UTC days ahead, only with cadence=due (default 0)"},
			"last_contact_after":  stringSchema("Inclusive lower bound for last contact: RFC3339 timestamp or YYYY-MM-DD (midnight UTC)"),
			"last_contact_before": stringSchema("Inclusive upper bound for last contact: RFC3339 timestamp or YYYY-MM-DD (midnight UTC)"),
			"contact_state":       stringSchema("Current contact state", "active", "inactive"),
			"category":            stringSchema("Current person category"),
			"organization":        stringSchema("Current canonical organization name"),
			"organization_id":     boundedIntegerSchema("Exact active canonical organization ID; current employment only", 0, maxJSONSafeInteger),
			"primary_channel":     stringSchema("Curated primary communication channel"),
		}),
		outputSchemaFor[store.DirectoryPeoplePage](),
		func(h *handlers, ctx context.Context, req toolRequest) (*toolResult, error) {
			return h.listDirectoryPeople(ctx, req)
		},
	)
	definition.availability = directoryPeopleAvailable
	return definition
}

func (h *handlers) listDirectoryPeople(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()
	after, err := parseDirectoryDate(args, "last_contact_after")
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	before, err := parseDirectoryDate(args, "last_contact_before")
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	organizationID, err := nonnegativeInt64Arg(args, "organization_id")
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	location, err := store.ParseDirectoryLocation(func(key string) (string, bool) {
		v, ok := args[key]
		switch key {
		case "near_latitude", "near_longitude", "radius_km":
			if n, numeric := v.(float64); numeric {
				return strconv.FormatFloat(n, 'g', -1, 64), true
			}
			return "", ok
		default:
			// A supplied non-string is invalid, just like an empty string.
			return stringArgument(args, key), ok
		}
	})
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	query := store.DirectoryPeopleQuery{
		Location:          location,
		OrganizationID:    organizationID,
		Query:             stringArgument(args, toolArgQuery),
		Address:           stringArgument(args, "address"),
		Cursor:            stringArgument(args, toolArgCursor),
		Limit:             limitArg(args, toolArgLimit, store.DefaultDirectoryPeopleLimit),
		Sort:              stringArgument(args, "sort"),
		Cadence:           stringArgument(args, "cadence"),
		LastContactAfter:  after,
		LastContactBefore: before,
		ContactState:      stringArgument(args, "contact_state"),
		Category:          stringArgument(args, "category"),
		Organization:      stringArgument(args, "organization"),
		PrimaryChannel:    stringArgument(args, "primary_channel"),
	}
	if _, ok := args["due_within_days"]; ok {
		days64, err := nonnegativeInt64Arg(args, "due_within_days")
		if err != nil {
			return toolErrorResult(err.Error()), nil
		}
		if query.Cadence != "due" || days64 > 3660 {
			return toolErrorResult("due_within_days requires cadence=due and an integer from 0 to 3660"), nil
		}
		days := int(days64)
		query.DueWithinDays = &days
	}
	if query.Sort == "" {
		query.Sort = store.DirectoryPeopleSortLastContactDesc
	}

	if h.directoryBackend == nil {
		return nil, newInternalError("list directory people", errors.New("directory listing is unavailable"))
	}
	page, err := h.directoryBackend.ListDirectoryPeople(ctx, query)
	if err != nil {
		if result := directoryDaemonError(err); result != nil {
			return result, nil
		}
		return nil, newInternalError("list directory people", err)
	}
	if page == nil {
		return nil, newInternalError("list directory people", errors.New("empty response"))
	}
	return jsonResult(page)
}

func stringArgument(args map[string]any, key string) string {
	value, _ := args[key].(string)
	return value
}

func parseDirectoryDate(args map[string]any, key string) (*time.Time, error) {
	parsed, err := store.ParseDirectoryDate(stringArgument(args, key), false)
	if err != nil {
		return nil, fmt.Errorf("%s must be RFC3339 or YYYY-MM-DD", key)
	}
	return parsed, nil
}

func directoryDaemonError(err error) *toolResult {
	if errors.Is(err, daemonclient.ErrDirectoryLocationUnsupported) {
		return toolErrorResult(daemonclient.ErrDirectoryLocationUnsupported.Error())
	}
	var coded daemonAPIErrorCoder
	if !errors.As(err, &coded) {
		return nil
	}
	switch coded.APIErrorCode() {
	case "invalid_cursor":
		return toolErrorResult("invalid_cursor: directory cursor is invalid; restart the query")
	case "ambiguous_locality":
		return toolErrorResult("ambiguous_locality: multiple places match this locality. Specify region or country to narrow the search.")
	case "invalid_query":
		return toolErrorResult("invalid_query: directory query is invalid")
	case "directory_projection_stale":
		return toolErrorResult("directory_projection_stale: directory data is refreshing; retry shortly")
	default:
		return nil
	}
}
