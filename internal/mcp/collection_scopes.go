package mcp

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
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

func (h *handlers) listMessageCollections(ctx context.Context, _ toolRequest) (*toolResult, error) {
	lister, ok := h.engine.(query.CollectionScopeLister)
	if !ok {
		return toolErrorResult("message collections are unavailable"), nil
	}
	scopes, err := lister.ListCollectionScopes(ctx)
	if err != nil {
		return nil, newInternalError("list message collections", err)
	}
	out := messageCollectionsResponse{Collections: make([]messageCollection, 0, len(scopes))}
	for _, scope := range scopes {
		out.Collections = append(out.Collections, messageCollection{Name: scope.Name, SourceIDs: append([]int64{}, scope.SourceIDs...)})
	}
	return jsonResult(out)
}

func forwardedSourceSelection(account string, args map[string]any) (accountSelection, error) {
	_, hasCollection := args["collection"]
	if account != "" || hasCollection {
		return accountSelection{}, &expectedHandlerError{message: "source_id, account, and collection are mutually exclusive; pass only one"}
	}
	id, err := positiveInt64Arg(args, toolArgSourceID)
	if err != nil {
		return accountSelection{}, &expectedHandlerError{message: err.Error()}
	}
	return accountSelection{sourceID: &id}, nil
}

func (h *handlers) sourceExists(ctx context.Context, id int64) (bool, error) {
	accounts, err := h.engine.ListAccounts(ctx)
	if err != nil {
		return false, err
	}
	for _, source := range accounts {
		if source.ID == id {
			return true, nil
		}
	}
	return false, nil
}

func (h *handlers) resolveAccountOrSource(ctx context.Context, account string, args map[string]any) (accountSelection, error) {
	if _, ok := args[toolArgSourceID]; ok {
		selection, err := forwardedSourceSelection(account, args)
		if err != nil {
			return accountSelection{}, err
		}
		id := *selection.sourceID
		found, err := h.sourceExists(ctx, id)
		if err != nil {
			return accountSelection{}, newInternalError("look up source", err)
		}
		if !found {
			return accountSelection{}, &expectedHandlerError{message: fmt.Sprintf("source not found: %d", id)}
		}
		return selection, nil
	}
	return h.resolveAccount(ctx, account)
}

func (h *handlers) resolveReadSelection(ctx context.Context, account string, args map[string]any) (accountSelection, error) {
	_, hasCollection := args["collection"]
	if _, hasSource := args[toolArgSourceID]; hasSource || !hasCollection {
		return h.resolveAccountOrSource(ctx, account, args)
	}
	if account != "" {
		return accountSelection{}, &expectedHandlerError{message: "account and collection are mutually exclusive"}
	}
	collection := stringArgument(args, "collection")
	if collection == "" {
		return accountSelection{}, &expectedHandlerError{message: "collection name is required"}
	}
	getter, ok := h.engine.(query.CollectionScopeGetter)
	if !ok {
		return accountSelection{}, &expectedHandlerError{message: "message collections are unavailable"}
	}
	scope, err := getter.GetCollectionScope(ctx, collection)
	if errors.Is(err, store.ErrCollectionNotFound) {
		return accountSelection{}, &expectedHandlerError{message: "collection not found: " + collection}
	}
	if err != nil {
		return accountSelection{}, newInternalError("get message collection", err)
	}
	return accountSelection{sourceIDs: append([]int64{}, scope.SourceIDs...)}, nil
}

// singleSourceCollection limits native paths whose wire contract has one source.
func (a accountSelection) singleSourceCollection() error {
	if len(a.sourceIDs) > 1 {
		return &expectedHandlerError{message: "collection contains multiple sources; this operation requires one source"}
	}
	return nil
}
