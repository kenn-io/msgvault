package mcp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDocumentStatusCatalogIsClosedReadOnlyAndOwnerOnly(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	opts := ServeOptions{
		Operations:            operationalTestBackend{},
		OperationCapabilities: []string{"get_docbank_attachment_status"},
	}
	tools := toolsByName(t, rawListTools(t, opts, false))
	assertions.Contains(tools, "get_docbank_attachment_status")
	annotations, ok := tools["get_docbank_attachment_status"]["annotations"].(map[string]any)
	requirements.True(ok)
	assertions.Equal(true, annotations["readOnlyHint"])
	assertions.Equal(false, annotations["openWorldHint"])
	schema, ok := tools["get_docbank_attachment_status"]["inputSchema"].(map[string]any)
	requirements.True(ok)
	assertions.Equal(false, schema["additionalProperties"])

	opts.DelegatedOnly = true
	assertions.NotContains(toolsByName(t, rawListTools(t, opts, true)), "get_docbank_attachment_status")

	opts.DelegatedOnly = false
	opts.OperationCapabilities = nil
	assertions.NotContains(toolsByName(t, rawListTools(t, opts, true)), "get_docbank_attachment_status")
}
