package mcp

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/store"
)

const (
	ToolRecordTriageFeedback  = "record_triage_feedback"
	ToolListTriageExclusions  = "list_triage_exclusions"
	ToolRemoveTriageExclusion = "remove_triage_exclusion"
)

type TriageFeedbackBackend interface {
	RecordTriageFeedback(context.Context, store.TriageFeedbackInput) (*store.TriageFeedback, error)
	ListTriageExclusions(context.Context, store.TriageFilter) (*store.TriageExclusions, error)
	RemoveTriageExclusion(context.Context, int64) error
}

type triageFeedbackArgs struct {
	IdentifierType string `json:"identifier_type,omitempty"`
	Identifier     string `json:"identifier,omitempty"`
	Category       string `json:"category,omitempty"`
	ConversationID *int64 `json:"conversation_id,omitempty"`
	Batch          bool   `json:"batch,omitempty"`
	UserInstructed bool   `json:"user_instructed,omitempty"`
	ReconfirmID    *int64 `json:"reconfirm_id,omitempty"`
}

type triageExclusionID struct {
	ID int64 `json:"id"`
}

const triageSweepWarning = "Ten corrections by humans or instructed agents in the same category within 15 minutes undo exclusions learned in that window."

var stableTriageFeedbackDefinitions = []toolDefinition{
	destructiveWriteDefinition(ToolRecordTriageFeedback, "Log an agent correction with identifier_type, identifier and shared category. Only set user_instructed on explicit user instruction (requires confirmation). Use reconfirm_id alone with user_instructed to restore a rolled-back exclusion. Instructed batch corrections count but never create exclusions. "+triageSweepWarning, outputSchemaFor[triageFeedbackArgs](), outputSchemaFor[store.TriageFeedback](), (*handlers).recordTriageFeedback),
	readDefinition(ToolListTriageExclusions, "Inspect active and rolled-back triage exclusions. Filter by category or by identifier_type and identifier together.", outputSchemaFor[store.TriageFilter](), outputSchemaFor[store.TriageExclusions](), (*handlers).listTriageExclusions),
	destructiveWriteDefinition(ToolRemoveTriageExclusion, "Remove an active local triage exclusion by ID after confirmation. Feedback history is retained.", outputSchemaFor[triageExclusionID](), outputSchemaFor[triageExclusionID](), (*handlers).removeTriageExclusion),
}

func (h *handlers) recordTriageFeedback(ctx context.Context, req toolRequest) (*toolResult, error) {
	var args triageFeedbackArgs
	if batch, supplied := req.GetArguments()["batch"]; supplied && batch == nil {
		return toolErrorResult("batch must be a boolean"), nil
	}
	if decodeToolArguments(req, &args) != nil {
		return toolErrorResult("Invalid triage correction"), nil
	}
	if args.ReconfirmID != nil && !args.UserInstructed {
		return toolErrorResult("Reconfirmation requires user_instructed"), nil
	}
	if args.UserInstructed {
		details, err := json.Marshal(args, json.Deterministic(true))
		if err != nil {
			return nil, err
		}
		prompt := "Record this correction and exclude the sender unless it triggers a sweep? " + triageSweepWarning
		if args.Batch {
			prompt = "Log this batch correction without creating an exclusion? It counts toward a sweep. " + triageSweepWarning
		} else if args.ReconfirmID != nil {
			prompt = "Restore this exclusion and protect it from future sweeps?"
		}
		if err := req.confirmUserAction(ctx, prompt+" "+string(details)); err != nil {
			return confirmationToolError(err)
		}
	}
	return daemonToolResult(h.triageFeedback.RecordTriageFeedback(ctx, store.TriageFeedbackInput{
		Source: "agent", Instructed: args.UserInstructed, IdentifierType: args.IdentifierType, Identifier: args.Identifier, Category: args.Category,
		ConversationID: args.ConversationID, Batch: args.Batch, ReconfirmID: args.ReconfirmID,
	}))
}

func (h *handlers) listTriageExclusions(ctx context.Context, req toolRequest) (*toolResult, error) {
	for _, value := range req.GetArguments() {
		if text, ok := value.(string); !ok || strings.TrimSpace(text) == "" {
			return toolErrorResult("Expected nonempty triage filters"), nil
		}
	}
	var filter store.TriageFilter
	if decodeToolArguments(req, &filter) != nil {
		return toolErrorResult("Invalid triage filter"), nil
	}
	return daemonToolResult(h.triageFeedback.ListTriageExclusions(ctx, filter))
}

func (h *handlers) removeTriageExclusion(ctx context.Context, req toolRequest) (*toolResult, error) {
	var args triageExclusionID
	if decodeToolArguments(req, &args) != nil || args.ID <= 0 {
		return toolErrorResult("Expected a positive exclusion ID"), nil
	}
	if err := req.confirmUserAction(ctx, fmt.Sprintf("Remove local triage exclusion %d?", args.ID)); err != nil {
		return confirmationToolError(err)
	}
	return daemonToolResult(args, h.triageFeedback.RemoveTriageExclusion(ctx, args.ID))
}
