package api

import (
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/store"
)

func TestOpenAPISchemaVersionSavedViewRun(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	doc := OpenAPIDocument()
	run := doc.Paths["/api/v1/saved-views/{id}/run"]
	requirements.NotNil(run, "Saved View run path")
	requirements.NotNil(run.Post, "Saved View run operation")
	assertions.Equal("runSavedView", run.Post.OperationID)

	schemas := doc.Components.Schemas.Map()
	filter := schemas["SavedViewFilter"]
	requirements.NotNil(filter)
	assertions.Equal(enumValues(store.SavedViewFilterFields()), filter.Properties["field"].Enum,
		"the Saved View schema publishes the store vocabulary")
	sort := schemas["SavedViewSort"]
	requirements.NotNil(sort)
	assertions.Equal([]any{"desc", "asc"}, sort.Properties["direction"].Enum)
}

func TestOpenAPISemanticPersonSearchReturnsOnlyDurableRootsAndScores(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	for _, document := range []*huma.OpenAPI{OpenAPIDocument(), OpenAPIClientDocument()} {
		path := document.Paths["/api/v1/people/search"]
		requirements.NotNil(path)
		requirements.NotNil(path.Post)
		assertions.Equal("searchPeople", path.Post.OperationID)
		requirements.Len(path.Post.Security, 1)
		_, secured := path.Post.Security[0]["apiKey"]
		assertions.True(secured)

		request := operationBodySchema(t, document, path.Post)
		assertions.Contains(request.Required, "query")
		assertions.InDelta(100, *request.Properties["limit"].Maximum, 0)
		assertions.Equal(defaultPersonSearchLimit, request.Properties["limit"].Default)

		schemas := document.Components.Schemas.Map()
		response := schemas["PersonSearchResponse"]
		requirements.NotNil(response)
		requirements.Contains(response.Properties, "results")
		assertions.False(response.Properties["results"].Nullable,
			"an empty search is an empty array, never null")
		result := schemas["PersonSearchResult"]
		requirements.NotNil(result)
		assertions.ElementsMatch([]string{"person", "score"}, result.Required)
		assertions.NotContains(result.Properties, "text")
		assertions.NotContains(result.Properties, "revision")
		assertions.Nil(schemas["PersonSemanticDocument"])
	}
}

func TestOrganizationCreateSchemaOmitsPatchOnlyRetiredState(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	for _, document := range []*huma.OpenAPI{
		OpenAPIDocument(),
		OpenAPIClientDocument(),
	} {
		createSchema := operationBodySchema(
			t, document, document.Paths[directory.OrganizationsPath].Post)
		patchSchema := operationBodySchema(
			t, document, document.Paths[directory.OrganizationsPath+"/{id}"].Patch)
		requirements.NotContains(createSchema.Properties, "retired")
		requirements.Contains(patchSchema.Properties, "retired")
	}
}

func operationBodySchema(
	t *testing.T, document *huma.OpenAPI, operation *huma.Operation,
) *huma.Schema {
	t.Helper()
	requirements := require.New(t)
	requirements.NotNil(operation)
	requirements.NotNil(operation.RequestBody)
	schema := operation.RequestBody.Content["application/json"].Schema
	requirements.NotNil(schema)
	if schema.Ref == "" {
		return schema
	}
	const prefix = "#/components/schemas/"
	requirements.True(strings.HasPrefix(schema.Ref, prefix), schema.Ref)
	resolved := document.Components.Schemas.Map()[strings.TrimPrefix(schema.Ref, prefix)]
	requirements.NotNil(resolved)
	return resolved
}

func TestOpenAPIPersonAttributeContract(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)

	doc := OpenAPIDocument()
	definitions := doc.Paths["/api/v1/attribute-definitions"]
	requirements.NotNil(definitions, "attribute definitions path")
	assertions.NotNil(definitions.Get, "attribute definitions list operation")
	assertions.NotNil(definitions.Post, "attribute definitions create operation")
	definition := doc.Paths["/api/v1/attribute-definitions/{id}"]
	requirements.NotNil(definition, "attribute definition path")
	assertions.NotNil(definition.Patch, "attribute definition patch operation")
	assertions.NotNil(definition.Delete, "attribute definition delete operation")
	values := doc.Paths["/api/v1/people/{id}/attributes"]
	requirements.NotNil(values, "person attributes path")
	assertions.NotNil(values.Get, "person attributes list operation")
	value := doc.Paths["/api/v1/people/{id}/attributes/{slug}"]
	requirements.NotNil(value, "person attribute value path")
	assertions.NotNil(value.Put, "person attribute set operation")
	assertions.NotNil(value.Delete, "person attribute clear operation")

	createSchema := operationBodySchema(t, doc, definitions.Post)
	assertions.Contains(createSchema.Properties, "slug")
	assertions.NotContains(createSchema.Required, "slug",
		"the server generates a slug when the client omits it")
}
