package api

import (
	jsonv2 "encoding/json/v2"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/query"
)

const schemaRefPrefix = "#/components/schemas/"

// generatedSchemas holds the schemas that Huma derives from Go types. They
// depend only on the types, so a process derives each one once. Servers change
// their schemas after registration, so they get copies and never these.
var generatedSchemas = struct {
	sync.Mutex

	registry huma.Registry
}{registry: newGeneratedSchemas()}

func newGeneratedSchemas() huma.Registry {
	registry := huma.NewMapRegistry(schemaRefPrefix, prefixedSchemaName)
	registry.RegisterTypeAlias(
		reflect.TypeFor[query.MessageSummary](),
		reflect.TypeFor[CLIQueryMessageSummary](),
	)
	return registry
}

// schemaRegistry is the schema registry of one server.
type schemaRegistry struct {
	schemas map[string]*huma.Schema
	types   map[string]reflect.Type
}

func newSchemaRegistry() *schemaRegistry {
	return &schemaRegistry{schemas: map[string]*huma.Schema{}, types: map[string]reflect.Type{}}
}

func (r *schemaRegistry) Schema(t reflect.Type, allowRef bool, hint string) *huma.Schema {
	generatedSchemas.Lock()
	defer generatedSchemas.Unlock()
	schema := r.copySchema(generatedSchemas.registry.Schema(t, true, hint))
	if schema.Ref != "" && !allowRef {
		return r.SchemaFromRef(schema.Ref)
	}
	return schema
}

// copySchema copies a generated schema and adds the schemas it refers to. The
// caller holds the generatedSchemas lock.
func (r *schemaRegistry) copySchema(source *huma.Schema) *huma.Schema {
	if source == nil {
		return nil
	}
	schema := *source
	if name, ok := strings.CutPrefix(schema.Ref, schemaRefPrefix); ok && r.types[name] == nil {
		// Set the type first: a schema can refer to itself.
		r.types[name] = generatedSchemas.registry.TypeFromRef(schema.Ref)
		r.schemas[name] = r.copySchema(generatedSchemas.registry.SchemaFromRef(schema.Ref))
	}
	schema.Items = r.copySchema(schema.Items)
	schema.Not = r.copySchema(schema.Not)
	if additional, ok := schema.AdditionalProperties.(*huma.Schema); ok {
		schema.AdditionalProperties = r.copySchema(additional)
	}
	schema.Properties = maps.Clone(schema.Properties)
	for name, property := range schema.Properties {
		schema.Properties[name] = r.copySchema(property)
	}
	for _, list := range []*[]*huma.Schema{&schema.OneOf, &schema.AnyOf, &schema.AllOf} {
		*list = slices.Clone(*list)
		for i, item := range *list {
			(*list)[i] = r.copySchema(item)
		}
	}
	if schema.Discriminator != nil {
		discriminator := *schema.Discriminator
		discriminator.Mapping = maps.Clone(discriminator.Mapping)
		schema.Discriminator = &discriminator
	}
	schema.Required = slices.Clone(schema.Required)
	schema.Enum = slices.Clone(schema.Enum)
	schema.Examples = slices.Clone(schema.Examples)
	schema.Extensions = maps.Clone(schema.Extensions)
	schema.DependentRequired = maps.Clone(schema.DependentRequired)
	return &schema
}

func (r *schemaRegistry) SchemaFromRef(ref string) *huma.Schema {
	name, ok := strings.CutPrefix(ref, schemaRefPrefix)
	if !ok {
		return nil
	}
	return r.schemas[name]
}

func (r *schemaRegistry) TypeFromRef(ref string) reflect.Type {
	return r.types[strings.TrimPrefix(ref, schemaRefPrefix)]
}

func (r *schemaRegistry) Map() map[string]*huma.Schema { return r.schemas }

// RegisterTypeAlias is not supported here, because an alias would change the
// schemas of every server. Add aliases in newGeneratedSchemas.
func (r *schemaRegistry) RegisterTypeAlias(t, alias reflect.Type) {
	panic(fmt.Sprintf("schema type aliases are not supported: %s to %s", t, alias))
}

func (r *schemaRegistry) MarshalJSON() ([]byte, error) {
	return jsonv2.Marshal(r.schemas, jsonv2.Deterministic(true))
}

func (r *schemaRegistry) MarshalYAML() (any, error) { return r.schemas, nil }
