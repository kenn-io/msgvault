package mcp

import (
	"context"
	"errors"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const ToolSearchMedia = "search_media"

type MediaSearcher interface {
	SearchMedia(ctx context.Context, opts daemonclient.MediaSearchOptions) (generated.MediaSearchResponse, error)
}

func searchMediaDefinition() toolDefinition {
	definition := readDefinition(ToolSearchMedia, "Find text in recording transcripts and Docbank-extracted mirrored attachments as visible messages. Recordings preserve origin, optional timing, and partial coverage. Recordings and attachments support lexical, semantic, and hybrid retrieval and report the actual mode, coverage, partial status, degradations, truncation, and error. Attachment coverage counts versions delivered to Docbank. Semantic requires a configured Docbank processing profile with embeddings for each list; hybrid can fall back to lexical. Semantic/hybrid may send the query to Docbank's configured embedding provider.", closedObject(map[string]*jsonschema.Schema{
		contract.ArgQuery:    stringSchema("Words to find"),
		contract.ArgMode:     stringSchema("Retrieval mode for recordings and attachments", "lexical", "semantic", "hybrid"),
		contract.ArgPersonID: safeIDSchema("Optional durable person ID"),
		"directions":         {Type: schemaTypeArray, Items: stringSchema("Person relation", "from_person", "to_person", "group")},
		contract.ArgLimit:    boundedIntegerSchema("Maximum occurrences per list, default 20", 1, 100),
	}, contract.ArgQuery), outputSchemaFor[generated.MediaSearchResponse](), (*handlers).searchMedia)
	definition.availability = func(capabilities catalogCapabilities) bool { return capabilities.mediaSearch }
	return definition
}

func (h *handlers) searchMedia(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()
	query, _ := args[contract.ArgQuery].(string)
	if strings.TrimSpace(query) == "" {
		return contract.ErrorResult("query parameter is required"), nil
	}
	if h.mediaSearcher == nil {
		return contract.ErrorResult("media_search_unavailable: media search requires the daemon"), nil
	}
	personID, err := contract.PositiveInt64Arg(args, contract.ArgPersonID)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	directions, err := contract.StringArrayArg(args, "directions")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	limit := int64(20)
	if _, exists := args[contract.ArgLimit]; exists {
		limit, err = contract.PositiveInt64Arg(args, contract.ArgLimit)
		if err != nil {
			return contract.ErrorResult(err.Error()), nil
		}
	}
	if int64(int(limit)) != limit {
		return contract.ErrorResult("limit is out of range"), nil
	}
	request := daemonclient.MediaSearchOptions{Query: query, PersonID: personID, Limit: int(limit), Mode: "lexical"}
	if mode, exists := args[contract.ArgMode].(string); exists {
		request.Mode = mode
	}
	for _, direction := range directions {
		request.Directions = append(request.Directions, personscope.Direction(direction))
	}
	response, err := h.mediaSearcher.SearchMedia(ctx, request)
	if err != nil {
		if busy, ok := errors.AsType[*daemonclient.OperationInProgressError](err); ok {
			return contract.ErrorResult("operation_in_progress: " + busy.Message + "; retry later"), nil
		}
		return contract.ErrorResult(err.Error()), nil
	}
	return contract.JSONResult(response)
}
