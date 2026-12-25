package mcp

import (
	"context"
	"errors"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/store"
)

// ChatDiscoveryBackend discovers archived chats through the daemon.
type ChatDiscoveryBackend interface {
	SearchChats(ctx context.Context, q store.ChatDiscoveryQuery) (*store.ChatDiscoveryPage, error)
}

func findChatDefinition() toolDefinition {
	definition := readDefinition(ToolFindChat,
		"Find archived chats matching any whole query token in participant names, aliases, identifiers and titles. Exact matches rank first, then the most matching tokens within one name or title, then recent activity. Inspect the evidence before linking identities. Open the live archive with list_thread(id=result.message_id).",
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgQuery:    stringSchema("Name or chat title (max 256 UTF-8 bytes, 16 unique tokens)"),
			contract.ArgLimit:    boundedIntegerWithDefault("Maximum results (default 20, max 100)", 1, 100, store.DefaultChatDiscoveryLimit),
			contract.ArgSourceID: safeIDSchema("Optional archived source ID"),
		}, contract.ArgQuery), outputSchemaFor[store.ChatDiscoveryPage](),
		func(h *handlers, ctx context.Context, req contract.Request) (*contract.Result, error) {
			return h.findChat(ctx, req)
		},
	)
	definition.availability = func(c catalogCapabilities) bool { return c.chatDiscovery }
	return definition
}

func (h *handlers) findChat(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()
	source, err := contract.PositiveInt64Arg(args, contract.ArgSourceID)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	q := store.ChatDiscoveryQuery{Query: contract.StringArgument(args, contract.ArgQuery), Limit: contract.LimitArg(args, contract.ArgLimit, store.DefaultChatDiscoveryLimit), SourceID: source}
	if err := store.ValidateChatDiscoveryQuery(q); err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	page, err := h.chatDiscoveryBackend.SearchChats(ctx, q)
	if err != nil {
		var coded messages.DaemonAPIErrorCoder
		if errors.As(err, &coded) && coded.APIErrorCode() == "invalid_query" {
			return contract.ErrorResult("invalid_query: chat discovery query is invalid"), nil
		}
		return nil, contract.NewInternalError("find chat", err)
	}
	return contract.JSONResult(page)
}
