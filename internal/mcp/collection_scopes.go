package mcp

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/query"
)

const ToolListMessageCollections = "list_message_collections"

type messageCollection struct {
	Name      string  `json:"name"`
	SourceIDs []int64 `json:"source_ids"`
}
type messageCollectionsResponse struct {
	Collections []messageCollection `json:"collections"`
}

func collectionProperty() *jsonschema.Schema {
	return stringSchema("Collection name from list_message_collections; mutually exclusive with account")
}

func listMessageCollectionsDefinition() toolDefinition {
	d := readDefinition(ToolListMessageCollections, "List named message collections and their source IDs. Empty collections match no messages.", closedObject(map[string]*jsonschema.Schema{}), outputSchemaFor[messageCollectionsResponse](), (*handlers).listMessageCollections)
	d.availability = func(c catalogCapabilities) bool { return c.collections }
	return d
}

func (h *handlers) listMessageCollections(ctx context.Context, _ contract.Request) (*contract.Result, error) {
	lister, ok := h.Engine.(query.CollectionScopeLister)
	if !ok {
		return contract.ErrorResult("message collections are unavailable"), nil
	}
	scopes, err := lister.ListCollectionScopes(ctx)
	if err != nil {
		return nil, contract.NewInternalError("list message collections", err)
	}
	out := messageCollectionsResponse{Collections: make([]messageCollection, 0, len(scopes))}
	for _, scope := range scopes {
		out.Collections = append(out.Collections, messageCollection{Name: scope.Name, SourceIDs: append([]int64{}, scope.SourceIDs...)})
	}
	return contract.JSONResult(out)
}
