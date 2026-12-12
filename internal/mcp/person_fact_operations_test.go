package mcp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPersonFactCatalogGatesAnnotations(t *testing.T) {
	assertions := assert.New(t)
	names := []string{"list_person_fact_claims", "list_person_fact_pins", "set_person_fact_pin", "set_person_tracking"}
	opts := ServeOptions{Operations: operationalTestBackend{}, OperationCapabilities: names}
	reads := toolsByName(t, rawListTools(t, opts, true))
	for _, name := range names[:2] {
		assertions.Contains(reads, name)
	}
	for _, name := range names[2:] {
		assertions.NotContains(reads, name)
	}
	opts.OperationWriteFamilies = []OperationFamily{OperationFamilyPersonFacts}
	tools := toolsByName(t, rawListTools(t, opts, true))
	for _, name := range names {
		assertions.Contains(tools, name)
	}
	for _, name := range names[2:] {
		annotations, ok := tools[name]["annotations"].(map[string]any)
		require.True(t, ok)
		assertions.Equal(true, annotations["destructiveHint"], name)
		assertions.Equal(name == "set_person_tracking", annotations["openWorldHint"], name)
	}

	delegated := opts
	delegated.DelegatedOnly = true
	delegated.GrantPermissions = []string{"message.read", "search.read", "stats.read", "attachment.read", "calendar.event.read"}
	delegatedTools := toolsByName(t, rawListTools(t, delegated, true))
	for _, name := range names {
		assertions.NotContains(delegatedTools, name, "delegated sessions must hide %s", name)
	}
}
