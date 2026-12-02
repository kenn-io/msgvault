package mcp

import (
	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func importJobDefinitions() []operationalDefinition {
	return []operationalDefinition{
		newOperationalDefinition("create_import_job", "Start an explicitly bounded historical Gmail or IMAP import. Acceptance is not completion; poll the returned job ID. Requires approval.", OperationFamilyImports, importJobInputSchema(), outputSchemaFor[generated.ImportJobResponse](), true),
		newOperationalDefinition("get_import_job", "Read the durable status and summary of one historical import job.", OperationFamilyImports, closedObject(map[string]*jsonschema.Schema{"job_id": stringSchema("Exact job ID from create_import_job")}, "job_id"), outputSchemaFor[generated.ImportJobResponse](), false),
	}
}

func importJobInputSchema() *jsonschema.Schema {
	schema := closedObject(map[string]*jsonschema.Schema{
		"account":    stringSchema("Exact configured Gmail or IMAP account"),
		"source_id":  {Type: "integer", Minimum: new(float64(1)), Description: "Exact Gmail or IMAP source ID"},
		toolArgLimit: {Type: "integer", Minimum: new(float64(1)), Description: "Maximum messages to import; required and positive"},
		"after":      {Type: "string", Pattern: "^[0-9]{4}-[0-9]{2}-[0-9]{2}$", Description: "Optional lower date bound, YYYY-MM-DD; must be earlier than before"},
		"before":     {Type: "string", Pattern: "^[0-9]{4}-[0-9]{2}-[0-9]{2}$", Description: "Optional upper date bound, YYYY-MM-DD"},
		"query":      stringSchema("Optional Gmail search query; IMAP rejects it"),
		"noresume":   booleanSchema("Start without resuming prior progress"),
	}, toolArgLimit)
	schema.OneOf = []*jsonschema.Schema{{Required: []string{"account"}}, {Required: []string{"source_id"}}}
	schema.Properties["account"].Pattern = `\S`
	return schema
}
