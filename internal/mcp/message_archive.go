package mcp

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/emailtags"
	"go.kenn.io/msgvault/internal/mcp/contract"
)

const ToolArchiveMessage = "archive_message"

type MessageArchiveBackend interface {
	ArchiveMessage(ctx context.Context, id int64, change emailtags.ArchiveChange) (*emailtags.ArchiveResult, error)
}

func messageArchiveDefinition() toolDefinition {
	result, failure := outputSchemaFor[emailtags.ArchiveResult](), outputSchemaFor[emailtags.MessageTagError]()
	result.Schema, failure.Schema = "", ""
	definition := writeDefinition(ToolArchiveMessage, "Set a Gmail message's archive state, or archive its entire Beeper chat with whole_chat=true. Beeper requires a source-wide grant without incoming sender restrictions. archived=false restores the inbox. Other providers return archive_unsupported. dry_run previews without writing.", closedObject(map[string]*jsonschema.Schema{
		"whole_chat":          booleanSchema("Required for Beeper: affects the entire chat"),
		contract.ArgMessageID: safeIDSchema("Archived message ID"), "archived": booleanSchema("Desired archive state"), "dry_run": booleanSchema("Preview without writing"),
	}, contract.ArgMessageID, "archived"), &jsonschema.Schema{Type: "object", AnyOf: []*jsonschema.Schema{result, failure}}, (*handlers).archiveMessage)
	definition.availability = func(c catalogCapabilities) bool { return c.messageArchive }
	yes := true
	definition.annotations.OpenWorldHint = &yes
	definition.annotations.IdempotentHint = true
	return definition
}

func (h *handlers) archiveMessage(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()
	id, err := contract.GetIDArg(args, contract.ArgMessageID)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	archived, ok := args["archived"].(bool)
	if !ok {
		return contract.ErrorResult("archived must be true or false"), nil
	}
	dryRun, _ := args["dry_run"].(bool)
	wholeChat, _ := args["whole_chat"].(bool)
	value, err := h.messageArchive.ArchiveMessage(ctx, id, emailtags.ArchiveChange{Archived: &archived, DryRun: dryRun, WholeChat: wholeChat})
	if err != nil {
		return messageTagErrorResult(err)
	}
	return contract.JSONResult(value)
}
