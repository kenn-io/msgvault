package mcp

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/spf13/cobra"
	"go.kenn.io/kit/clisearch"
)

const (
	ToolSearchTools = "search_tools"

	maxToolDiscoveryQueryBytes = 512
	maxToolDiscoveryResults    = 20
)

type toolDiscoveryInput struct {
	Name        string   `json:"name"`
	Types       []string `json:"types"`
	Description string   `json:"description"`
	Required    bool     `json:"required"`
}

type toolDiscoveryResult struct {
	Name        string               `json:"name"`
	Description string               `json:"description"`
	Inputs      []toolDiscoveryInput `json:"inputs"`
}

type toolDiscoveryResponse struct {
	Query     string                `json:"query"`
	Results   []toolDiscoveryResult `json:"results"`
	Truncated bool                  `json:"truncated"`
}

var stableToolDiscoveryDefinition = readDefinition(
	ToolSearchTools,
	"Find available MCP tools for a task using tool names, descriptions, and input metadata. Does not search archive content or run the matched tools. Use tools/list for complete input schemas.",
	closedObject(map[string]*jsonschema.Schema{
		"query": {Type: "string", MinLength: new(1), Description: "Task description or tool/input name; 1-512 UTF-8 bytes, with non-whitespace text"},
		"limit": boundedIntegerSchema("Maximum results (default 5, max 20)", 1, maxToolDiscoveryResults),
	}, "query"),
	outputSchemaFor[toolDiscoveryResponse](),
	(*handlers).searchTools,
)

// Capture only the catalog this server registers. Dynamic family discovery is
// applied again per search, just as HTTP tools/list does before pagination.
type toolDiscovery struct {
	definitions      []toolDefinition
	discoverFamilies func(context.Context) *ArchiveFamilies
}

func authorizedOperationCatalog(opts ServeOptions, allowWrites bool) []toolDefinition {
	return slices.DeleteFunc(operationCatalog(opts, nil), func(d toolDefinition) bool {
		return !toolClassAllowed(d.security, opts, allowWrites)
	})
}

func (h *handlers) searchTools(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()
	query, _ := args["query"].(string)
	if len(query) > maxToolDiscoveryQueryBytes || strings.TrimSpace(query) == "" {
		return toolErrorResult("query must contain 1-512 UTF-8 bytes of non-whitespace text"), nil
	}
	limit := limitArg(args, "limit", 5)
	return h.toolDiscovery.discoverTools(ctx, query, limit)
}

func (d toolDiscovery) visible(ctx context.Context) (map[string]toolDefinition, []string) {
	var families *ArchiveFamilies
	if d.discoverFamilies != nil {
		families = d.discoverFamilies(ctx)
	}
	byName := make(map[string]toolDefinition, len(d.definitions))
	var hidden []string
	for _, def := range d.definitions {
		if families.allows(def.name) {
			byName[def.name] = def
		} else {
			hidden = append(hidden, def.name)
		}
	}
	describeCalendarTools(byName)
	return byName, hidden
}

func (d toolDiscovery) discoverTools(ctx context.Context, query string, limit int) (*toolResult, error) {
	root := &cobra.Command{Use: "msgvault"}
	byName, _ := d.visible(ctx)
	booking := calendarBookingTool(byName)
	for _, definition := range byName {
		terms := calendarSearchTerms(definition.name, booking, query)
		// Kit's shipped ranker accepts Cobra metadata. These private descriptors
		// are never executed and have no links to the CLI or its lifecycle hooks.
		// Index task phrases in both fields like the canonical name, so a
		// matching input on another tool doesn't outweigh the task itself.
		command := &cobra.Command{
			Use: definition.name, Aliases: terms, Short: definition.description,
			Run: func(*cobra.Command, []string) {},
		}
		keywords := append([]string{definition.name}, terms...)
		for name, input := range definition.inputSchema.Properties {
			keywords = append(keywords, name+" "+input.Description)
		}
		clisearch.SetKeywords(command, keywords...)
		root.AddCommand(command)
	}
	ranked := clisearch.Search(root, query, maxToolDiscoveryResults, clisearch.Options{})
	response := toolDiscoveryResponse{
		Query: query, Results: make([]toolDiscoveryResult, 0, min(limit, len(ranked))),
		Truncated: len(ranked) > limit || len(ranked) == maxToolDiscoveryResults,
	}
	for _, match := range ranked[:min(limit, len(ranked))] {
		definition := byName[strings.TrimPrefix(match.Command, root.Name()+" ")]
		response.Results = append(response.Results, discoveryResult(definition))
	}
	return jsonResult(response)
}

func discoveryResult(definition toolDefinition) toolDiscoveryResult {
	result := toolDiscoveryResult{
		Name: definition.name, Description: definition.description,
		Inputs: make([]toolDiscoveryInput, 0, len(definition.inputSchema.Properties)),
	}
	for _, name := range slices.Sorted(maps.Keys(definition.inputSchema.Properties)) {
		input := definition.inputSchema.Properties[name]
		types := append([]string{}, input.Types...)
		if input.Type != "" {
			types = append(types, input.Type)
		}
		slices.Sort(types)
		result.Inputs = append(result.Inputs, toolDiscoveryInput{
			Name: name, Types: types, Required: slices.Contains(definition.inputSchema.Required, name), Description: input.Description,
		})
	}
	return result
}
