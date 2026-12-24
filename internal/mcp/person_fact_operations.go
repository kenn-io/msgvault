package mcp

import (
	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/pkg/client/generated"
)

type PersonFactClaimsOutput struct {
	Claims     []generated.PersonFactClaim    `json:"claims"`
	Evidence   []generated.PersonFactEvidence `json:"evidence,omitzero"`
	Decisions  []generated.PersonFactDecision `json:"decisions,omitzero"`
	NextOffset *int64                         `json:"next_offset,omitzero"`
}

func personFactClaimsOutputSchema() *jsonschema.Schema {
	schema := outputSchemaFor[PersonFactClaimsOutput]()
	targetRef := outputSchemaFor[generated.TargetRef]()
	targetRef.Schema = ""
	schema.Defs = map[string]*jsonschema.Schema{"target_ref": targetRef}
	schema.Properties["claims"].Items.Properties["target"] = &jsonschema.Schema{Ref: "#/$defs/target_ref"}
	schema.Properties["decisions"].Items.Properties["target"] = &jsonschema.Schema{Ref: "#/$defs/target_ref"}
	return schema
}

func personFactPinWriteOutputSchema() *jsonschema.Schema {
	schema := outputSchemaFor[generated.PersonFactPinWrite]()
	targetRef := outputSchemaFor[generated.TargetRef]()
	targetRef.Schema = ""
	projectionRef := outputSchemaFor[generated.ProjectionRef]()
	projectionRef.Schema = ""
	schema.Defs = map[string]*jsonschema.Schema{
		"target_ref":     targetRef,
		"projection_ref": projectionRef,
	}
	schema.Properties["state"].Properties["target"] = &jsonschema.Schema{Ref: "#/$defs/target_ref"}
	schema.Properties["projections"].Items = &jsonschema.Schema{Ref: "#/$defs/projection_ref"}
	res := schema.Properties["resolutions"].Items.Properties
	res["target"] = &jsonschema.Schema{Ref: "#/$defs/target_ref"}
	res["projections"].Items = &jsonschema.Schema{Ref: "#/$defs/projection_ref"}
	res["decisions"].Items.Properties["target"] = &jsonschema.Schema{Ref: "#/$defs/target_ref"}
	return schema
}

func personFactOperationalDefinitions() []operationalDefinition {
	pin := newOperationalDefinition(
		"set_person_fact_pin",
		"Pin or unpin an active non-sensitive person fact target. Person must be tracked. Requires confirmation.",
		OperationFamilyPersonFacts,
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgPersonID: safeIDSchema("Durable person ID"),
			"kind":               {Type: "string", Enum: []any{"attribute", "employment"}},
			"key":                {Type: "string", Description: "Active target key", MinLength: new(1)},
			"pinned":             booleanSchema("Desired pin state"),
		}, contract.ArgPersonID, "kind", "key", "pinned"),
		personFactPinWriteOutputSchema(),
		true,
	)
	pin.definition.annotations.DestructiveHint = new(true)
	tracking := newOperationalDefinition(
		"set_person_tracking",
		"Replace a person's tracking state. No revision guard. Requires confirmation.",
		OperationFamilyPersonFacts,
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgPersonID: safeIDSchema("Durable person ID"),
			"tracked":            booleanSchema("Desired tracking state"),
		}, contract.ArgPersonID, "tracked"),
		outputSchemaFor[generated.PersonTracking](),
		true,
	)
	tracking.definition.annotations.DestructiveHint = new(true)
	tracking.definition.annotations.OpenWorldHint = new(true)
	return []operationalDefinition{
		newOperationalDefinition(
			"list_person_fact_claims",
			"List non-sensitive person fact claims, optionally with evidence and decisions for a target. Sensitive or retired targets require the CLI.",
			OperationFamilyPersonFacts,
			closedObject(map[string]*jsonschema.Schema{
				contract.ArgPersonID: safeIDSchema("Durable person ID"),
				"target":             {Type: "string", Description: "Exact target as kind:key:revision from a claim", MinLength: new(1)},
				contract.ArgLimit:    boundedIntegerSchema("Max rows per list (default 50)", 1, 200),
				"offset":             nonNegativeIntegerSchema("Zero-based offset per list", 0),
				"include_evidence":   booleanSchema("Include evidence page; requires target"),
				"include_decisions":  booleanSchema("Include decisions page; requires target"),
			}, contract.ArgPersonID),
			personFactClaimsOutputSchema(),
			false,
		),
		newOperationalDefinition(
			"list_person_fact_pins",
			"List effective non-sensitive person fact pins.",
			OperationFamilyPersonFacts,
			closedObject(map[string]*jsonschema.Schema{
				contract.ArgPersonID: safeIDSchema("Durable person ID"),
			}, contract.ArgPersonID),
			outputSchemaFor[generated.PersonFactPinsResponse](),
			false,
		),
		pin,
		tracking,
	}
}
