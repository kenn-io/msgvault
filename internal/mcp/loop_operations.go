package mcp

import (
	"encoding/json/jsontext"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func loopOperationalDefinitions() []operationalDefinition {
	return []operationalDefinition{
		newOperationalDefinition("list_open_loops", "List unanswered reply_owed and awaiting_reply questions. coverage_incomplete means call again to continue checking retained evidence; truncated means more questions are open. Narrow by person_id in this tool. Only the HTTP API accepts next_cursor as cursor. skipped_unparseable means an unreadable original may contain a reply that settled a listed loop. behind_sources names scheduled email and chat accounts that never synced or last synced over 36 hours ago, so a new question or reply may be missing; behind_sources_unknown means that check failed.", OperationFamilyLoops, closedObject(map[string]*jsonschema.Schema{
			"person_id": safeIDSchema("Only questions with this durable person ID"),
			"limit":     {Type: "integer", Minimum: new(float64(1)), Maximum: new(float64(200)), Default: jsontext.Value("50")},
		}), outputSchemaFor[generated.LoopListResponse](), false),
		newOperationalDefinition("close_open_loop", "Mark done exactly the listed questions after rechecking the anchor's evidence. Questions that appeared after the list stay open. Requires approval.", OperationFamilyLoops, closedObject(map[string]*jsonschema.Schema{
			"message_id":           safeIDSchema("Exact anchor_message_id from a list or decision receipt"),
			"question_message_ids": listedQuestionsSchema(),
		}, "message_id", "question_message_ids"), outputSchemaFor[generated.LoopDecisionResponse](), true),
		newOperationalDefinition("snooze_open_loop", "Snooze exactly the listed questions after rechecking the anchor's evidence. Questions that appeared after the list stay open. Requires approval. until accepts RFC3339 or YYYY-MM-DD at the start of the local date; relative durations are rejected.", OperationFamilyLoops, closedObject(map[string]*jsonschema.Schema{
			"message_id":           safeIDSchema("Exact anchor_message_id from a list or decision receipt"),
			"question_message_ids": listedQuestionsSchema(),
			"until":                stringSchema("Future RFC3339 instant or YYYY-MM-DD at the start of the local date"),
		}, "message_id", "question_message_ids", "until"), outputSchemaFor[generated.LoopDecisionResponse](), true),
		newOperationalDefinition("reopen_open_loop", "Clear the saved decision on one exact question. Use its anchor_message_id from a previous list or decision receipt because hidden questions are absent from the current list. Requires approval.", OperationFamilyLoops, closedObject(map[string]*jsonschema.Schema{"message_id": safeIDSchema("Exact anchor_message_id from a previous list or decision receipt")}, "message_id"), outputSchemaFor[generated.LoopDecisionResponse](), true),
	}
}

func listedQuestionsSchema() *jsonschema.Schema {
	one := 1
	return &jsonschema.Schema{Type: schemaTypeArray, Description: "question_message_ids from the same list item", Items: safeIDSchema("Question message ID"), MinItems: &one}
}
