package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/peoplebrowser"
)

type semanticPeopleResponse struct {
	Results    []peoplebrowser.SemanticPersonMatch `json:"results"`
	Corpus     string                              `json:"corpus"`
	Excluded   []string                            `json:"excluded"`
	Exhaustive bool                                `json:"exhaustive"`
}

func searchSemanticPeopleDefinition() toolDefinition {
	d := readDefinition(ToolSearchSemanticPeople,
		"Rank saved people by supported current searchable non-sensitive profile fields. Sends your query text to the configured embedding provider under separate people-embedding consent. Availability means daemon support, not provider, consent, or index readiness; unavailable, stale, incomplete and rejected indexes return explicit errors. organization_id restricts current employment at an active canonical organization; it does not restrict the already consented people corpus sent for indexing. Ranking is non-exhaustive. Private Notes, sensitive attributes, observations and unsupported attribute types are excluded. Use list_organizations to select an organization ID, list_directory_people for exact paginated membership, and get_person_profile for current values and provenance. "+contactRouteHandling,
		closedObject(map[string]*jsonschema.Schema{
			"query":           stringSchema("Free text sent to the configured embedding provider"),
			"organization_id": boundedIntegerSchema("Optional canonical organization ID; zero omits scope", 0, contract.MaxJSONSafeInteger),
			contract.ArgLimit: boundedIntegerWithDefault("Maximum ranked people", 1, 100, 20),
		}, "query"), outputSchemaFor[semanticPeopleResponse](), (*handlers).searchSemanticPeople)
	d.availability = func(c catalogCapabilities) bool { return c.semanticPeople }
	d.annotations.OpenWorldHint = new(true)
	return d
}

func listOrganizationsDefinition() toolDefinition {
	d := readDefinition(ToolListOrganizations,
		"Find active organizations by canonical name or current saved name (alias, former, legal, or abbreviation) prefix. Returns canonical IDs and names; ambiguous names remain separate organizations. Follow has_more with offset + limit and the same query; pages reflect live data. Use the chosen ID with list_directory_people or search_semantic_people. "+contactRouteHandling,
		closedObject(map[string]*jsonschema.Schema{
			"query":           stringSchema("Optional canonical name or current saved name (alias, former, legal, or abbreviation) prefix; wildcard characters are literal"),
			contract.ArgLimit: boundedIntegerWithDefault("Maximum organizations", 1, 100, 20),
			"offset":          boundedIntegerSchema("Rows to skip from the previous page", 0, contract.MaxJSONSafeInteger),
		}), outputSchemaFor[peoplebrowser.OrganizationPage](), (*handlers).listOrganizations)
	d.availability = func(c catalogCapabilities) bool { return c.organizations }
	return d
}

func (h *handlers) searchSemanticPeople(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()
	query := strings.TrimSpace(contract.StringArgument(args, "query"))
	if query == "" {
		return contract.ErrorResult("query must contain non-whitespace text"), nil
	}
	limit, err := contactLookupLimit(args)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	if limit == 0 {
		limit = 20
	}
	organizationID, err := contract.NonnegativeInt64Arg(args, "organization_id")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	if h.semanticPeople == nil {
		return nil, contract.NewInternalError("search semantic people", errors.New("backend unavailable"))
	}
	page, err := h.semanticPeople.SearchSemanticPeople(ctx, peoplebrowser.SemanticPeopleRequest{
		Query: query, Limit: limit, OrganizationID: organizationID,
	})
	if err != nil {
		return personDiscoveryToolError("search semantic people", err)
	}
	if page == nil {
		return nil, contract.NewInternalError("search semantic people", errors.New("empty response"))
	}
	results := append([]peoplebrowser.SemanticPersonMatch{}, page.Results...)
	return contract.JSONResult(semanticPeopleResponse{Results: results, Corpus: "current_searchable_non_sensitive_profile_fields", Excluded: []string{"sensitive_attributes", "notes", "observations"}, Exhaustive: false})
}

func (h *handlers) listOrganizations(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()
	limit, err := contactLookupLimit(args)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	if limit == 0 {
		limit = 20
	}
	offset, err := contract.NonnegativeInt64Arg(args, "offset")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	if h.organizationBackend == nil {
		return nil, contract.NewInternalError("list organizations", errors.New("backend unavailable"))
	}
	page, err := h.organizationBackend.ListOrganizations(ctx, contract.StringArgument(args, "query"), limit, int(offset))
	if err != nil {
		return personDiscoveryToolError("list organizations", err)
	}
	if page == nil {
		return nil, contract.NewInternalError("list organizations", errors.New("empty response"))
	}
	return contract.JSONResult(page)
}

func personDiscoveryToolError(operation string, err error) (*contract.Result, error) {
	if apiErr, ok := errors.AsType[*daemonclient.APIError](err); ok {
		return contract.ErrorResult(fmt.Sprintf("%s: %s", apiErr.Code, apiErr.Message)), nil
	}
	return nil, contract.NewInternalError(operation, err)
}
