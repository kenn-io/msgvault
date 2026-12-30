package messages

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

func forwardedSourceSelection(account string, args map[string]any) (AccountSelection, error) {
	_, hasCollection := args["collection"]
	if account != "" || hasCollection {
		return AccountSelection{}, &expectedHandlerError{message: "source_id, account, and collection are mutually exclusive; pass only one"}
	}
	id, err := contract.PositiveInt64Arg(args, contract.ArgSourceID)
	if err != nil {
		return AccountSelection{}, &expectedHandlerError{message: err.Error()}
	}
	return AccountSelection{SourceID: &id}, nil
}

func (h *Handlers) sourceExists(ctx context.Context, id int64) (bool, error) {
	accounts, err := h.Engine.ListAccounts(ctx)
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

func (h *Handlers) ResolveReadSelection(ctx context.Context, account string, args map[string]any) (AccountSelection, error) {
	_, hasCollection := args["collection"]
	if _, ok := args[contract.ArgSourceID]; ok {
		selection, err := forwardedSourceSelection(account, args)
		if err != nil {
			return AccountSelection{}, err
		}
		id := *selection.SourceID
		found, err := h.sourceExists(ctx, id)
		if err != nil {
			return AccountSelection{}, contract.NewInternalError("look up source", err)
		}
		if !found {
			return AccountSelection{}, &expectedHandlerError{message: fmt.Sprintf("source not found: %d", id)}
		}
		return selection, nil
	}
	if !hasCollection {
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
