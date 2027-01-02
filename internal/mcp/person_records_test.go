package mcp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPersonRecordPatchSchemaOmitsSourceAndRejectsIt(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	spy := &attributeValidationSpy{}
	opts := ServeOptions{
		Operations:             spy,
		OperationCapabilities:  []string{"get_person_record", "patch_person_record"},
		OperationWriteFamilies: []OperationFamily{OperationFamilyCurated},
	}
	tools := toolsByName(t, rawListTools(t, opts, true))
	tool := tools["patch_person_record"]
	require.NotNil(tool)

	inputSchema, ok := tool["inputSchema"].(map[string]any)
	require.True(ok)
	properties, ok := inputSchema["properties"].(map[string]any)
	require.True(ok)
	patchSchema, ok := properties["patch"].(map[string]any)
	require.True(ok)
	patchProps, ok := patchSchema["properties"].(map[string]any)
	require.True(ok)
	assert.NotContains(patchProps, "source")

	sections := []string{"names", "contact_points", "addresses", "dates", "categories", "media"}
	for _, sectionName := range sections {
		section, ok := patchProps[sectionName].(map[string]any)
		require.True(ok, sectionName)
		sectionProps, ok := section["properties"].(map[string]any)
		require.True(ok, sectionName)
		addSchema, ok := sectionProps["add"].(map[string]any)
		require.True(ok, sectionName)
		itemSchema, ok := addSchema["items"].(map[string]any)
		require.True(ok, sectionName)
		if required, ok := itemSchema["required"].([]any); ok {
			assert.NotContains(required, "envelope", sectionName)
		}
		itemProps, ok := itemSchema["properties"].(map[string]any)
		require.True(ok, sectionName)
		envelopeSchema, ok := itemProps["envelope"].(map[string]any)
		require.True(ok, sectionName)
		envProps, ok := envelopeSchema["properties"].(map[string]any)
		require.True(ok, sectionName)
		assert.NotContains(envProps, "source", sectionName)
		if envReq, ok := envelopeSchema["required"].([]any); ok {
			assert.NotContains(envReq, "source", sectionName)
		}
	}

	for _, tc := range []struct {
		name  string
		patch map[string]any
	}{
		{"names", map[string]any{"names": map[string]any{"add": []any{map[string]any{"name_kind": "formatted", "formatted": "Example", "envelope": map[string]any{"source": "user"}}}}}},
		{"contact_points", map[string]any{"contact_points": map[string]any{"add": []any{map[string]any{"address_kind": "email", "original_value": "a@example.test", "envelope": map[string]any{"source": "user"}}}}}},
		{"addresses", map[string]any{"addresses": map[string]any{"add": []any{map[string]any{"address_kind": "postal", "free_text": "123 Example", "envelope": map[string]any{"source": "user"}}}}}},
		{"dates", map[string]any{"dates": map[string]any{"add": []any{map[string]any{"date_kind": "custom", "date_text": "2020", "envelope": map[string]any{"source": "user"}}}}}},
		{"categories", map[string]any{"categories": map[string]any{"add": []any{map[string]any{"original_value": "Friends", "envelope": map[string]any{"source": "enrichment"}}}}}},
		{"media", map[string]any{"media": map[string]any{"add": []any{map[string]any{"media_kind": "photo", "uri": "https://example.test/a.png", "envelope": map[string]any{"source": "user"}}}}}},
		{"patch_source", map[string]any{"source": "user", "contact_points": map[string]any{"supersede": []int64{1}}}},
	} {
		result := rawCallTool(t, opts, "patch_person_record", map[string]any{
			"person_id": 1, "etag": `"person-1-r1"`, "patch": tc.patch,
		})
		assert.Equal(true, result["isError"], tc.name)
	}
	assert.Zero(spy.disclosures.Load())
	assert.Zero(spy.operations.Load())
}
