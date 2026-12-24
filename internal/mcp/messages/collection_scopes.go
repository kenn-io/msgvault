package messages

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

func (h *Handlers) ResolveReadSelection(ctx context.Context, account string, args map[string]any) (AccountSelection, error) {
	if _, ok := args["collection"]; !ok {
		return h.ResolveAccount(ctx, account)
	}
	if account != "" {
		return AccountSelection{}, &expectedHandlerError{message: "account and collection are mutually exclusive"}
	}
	collection := contract.StringArgument(args, "collection")
	if collection == "" {
		return AccountSelection{}, &expectedHandlerError{message: "collection name is required"}
	}
	getter, ok := h.Engine.(query.CollectionScopeGetter)
	if !ok {
		return AccountSelection{}, &expectedHandlerError{message: "message collections are unavailable"}
	}
	scope, err := getter.GetCollectionScope(ctx, collection)
	if errors.Is(err, store.ErrCollectionNotFound) {
		return AccountSelection{}, &expectedHandlerError{message: "collection not found: " + collection}
	}
	if err != nil {
		return AccountSelection{}, contract.NewInternalError("get message collection", err)
	}
	return AccountSelection{sourceIDs: append([]int64{}, scope.SourceIDs...)}, nil
}

// singleSourceCollection limits native paths whose wire contract has one source.
func (a AccountSelection) singleSourceCollection() error {
	if len(a.sourceIDs) > 1 {
		return &expectedHandlerError{message: "collection contains multiple sources; this operation requires one source"}
	}
	return nil
}
