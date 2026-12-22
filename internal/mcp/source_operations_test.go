package mcp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListChangesDefinition(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	var found *operationalDefinition
	for _, definition := range sourceOperationalDefinitions() {
		if definition.definition.name == "list_changes" {
			found = &definition
			break
		}
	}
	requirements.NotNil(found)
	for _, field := range []string{"cursor", "limit", "person_id", "source_ids", "conversation_ids", "incoming_only"} {
		assertions.Contains(found.definition.inputSchema.Properties, field)
	}
	opts := ServeOptions{Operations: operationalTestBackend{}, OperationCapabilities: []string{"list_changes"}, DelegatedOnly: true}
	assertions.Empty(operationalCatalog(opts, false))
	opts.GrantPermissions = []string{"search.read"}
	requirements.Len(operationalCatalog(opts, false), 1)
	assertions.Equal("list_changes", operationalCatalog(opts, false)[0].definition.name)
	opts.OperationCapabilities = nil
	assertions.Empty(operationalCatalog(opts, false))
}

func TestListPersonChangesDefinition(t *testing.T) {
	opts := ServeOptions{Operations: operationalTestBackend{}, OperationCapabilities: []string{"list_person_changes"}}
	catalog := operationalCatalog(opts, false)
	require.Len(t, catalog, 1)
	tool := catalog[0]
	assert.Equal(t, OperationFamilyRecords, tool.family)
	assert.False(t, tool.writes)
	assert.Equal(t, "list_person_changes", tool.definition.name)
	properties := tool.definition.inputSchema.Properties
	require.Len(t, properties, 3)
	assert.Contains(t, properties, "cursor")
	assert.Contains(t, properties, "limit")
	require.Contains(t, properties, "start")
	assert.Equal(t, []any{"now"}, properties["start"].Enum)
	opts.DelegatedOnly = true
	opts.GrantPermissions = []string{"search.read"}
	assert.Empty(t, operationalCatalog(opts, false))
}
