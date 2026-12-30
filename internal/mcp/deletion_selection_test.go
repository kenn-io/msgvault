package mcp

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestDeletionSelectionToolsFollowStageDeletion(t *testing.T) {
	supported := []string{toolExploreDeletionSelection, operationPreflightDeletionSelection, operationStageDeletionSelection}
	for _, tc := range []struct {
		name         string
		capabilities []string
		allowWrites  bool
		available    bool
	}{
		{"supported with writes", supported, true, true},
		{"read-only session", supported, false, false},
		{"daemon without selection staging", nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := toolsByName(t, rawListTools(t, ServeOptions{Operations: operationalTestBackend{}, OperationCapabilities: tc.capabilities}, tc.allowWrites))
			assert.NotContains(t, tools, operationPreflightDeletionSelection)
			assert.NotContains(t, tools, operationStageDeletionSelection)
			if !tc.available {
				assert.NotContains(t, tools, toolExploreDeletionSelection)
				if stage, ok := tools[ToolStageDeletion]; ok {
					assert.NotContains(t, toolPropertyNames(t, stage), "selection")
				}
				return
			}
			assert.Contains(t, tools, toolExploreDeletionSelection)
			require.Contains(t, tools, ToolStageDeletion)
			assert.Contains(t, toolPropertyNames(t, tools[ToolStageDeletion]), "selection")
			assert.NotContains(t, toolPropertyNames(t, tools[ToolStageDeletion]), "operation_token")
		})
	}
}

type recordingOperations struct{ names []string }

func (r *recordingOperations) ExecuteOperation(_ context.Context, name string, _ map[string]any) (*OperationResult, error) {
	r.names = append(r.names, name)
	return &OperationResult{IsError: true, Output: map[string]any{"error": "unexpected_call"}}, nil
}

func (*recordingOperations) OperationDisclosure(context.Context, string, map[string]any) (string, error) {
	return "", nil
}

func TestStageDeletionSelectionRefusesAmbiguousInputBeforeDaemon(t *testing.T) {
	backend := &recordingOperations{}
	h := &handlers{deletionSelections: backend}
	selection := map[string]any{"mode": "all_matching", "predicate": map[string]any{}, "cache_revision": "revision", "search_provenance": map[string]any{}}
	for _, args := range []map[string]any{
		{"selection": selection, "query": "from:sender@example.com"},
		{"selection": selection, "account": "owner@example.com"},
		{"selection": map[string]any{"mode": "all_matching", "operation_token": "token"}},
	} {
		result, err := h.stageDeletion(t.Context(), contract.Request{Arguments: args})
		require.NoError(t, err)
		assert.True(t, result.IsError)
	}
	assert.Empty(t, backend.names)

	result, err := (&handlers{}).stageDeletion(t.Context(), contract.Request{Arguments: map[string]any{"selection": selection}})
	require.NoError(t, err)
	assert.True(t, result.IsError)
}

// Stateless HTTP before protocol 2026-07-28 cannot ask the client to confirm,
// so it keeps query and filter staging but offers no selection path.
func TestDeletionSelectionHiddenOnLegacyHTTP(t *testing.T) {
	opts := ServeOptions{
		Engine: &querytest.MockEngine{}, Operations: operationalTestBackend{},
		OperationCapabilities: []string{toolExploreDeletionSelection, operationPreflightDeletionSelection, operationStageDeletionSelection},
	}
	handler := newMCPHTTPServer(opts, HTTPOptions{AllowWrites: true}).Handler
	const version = "2025-11-25"
	recorder, initialized := task5LegacyHTTPPost(t, handler, "", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":%q,"capabilities":{"elicitation":{"form":{}}},"clientInfo":{"name":"legacy-deletion","version":"1"}}}`, version))
	task3RequireSuccess(t, recorder, initialized)
	recorder, listed := task5LegacyHTTPPost(t, handler, version, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	task3RequireSuccess(t, recorder, listed)
	tools := toolsByName(t, toolMaps(t, listed.Result["tools"]))
	names := task3ToolNames(t, listed)
	assert.NotContains(t, names, toolExploreDeletionSelection)
	require.Contains(t, names, ToolStageDeletion)
	properties := toolPropertyNames(t, tools[ToolStageDeletion])
	assert.Contains(t, properties, "query")
	assert.NotContains(t, properties, "selection")
}

func toolMaps(t *testing.T, value any) []map[string]any {
	t.Helper()
	listed, ok := value.([]any)
	require.True(t, ok, "tools: %#v", value)
	tools := make([]map[string]any, 0, len(listed))
	for _, item := range listed {
		tool, ok := item.(map[string]any)
		require.True(t, ok)
		tools = append(tools, tool)
	}
	return tools
}

func TestDeletionSelectionDescriptionNamesModeWithoutQuery(t *testing.T) {
	selection := generated.ExploreSelection{Mode: "all_matching"}
	assert.Equal(t, "selection: all_matching", deletionSelectionDescription(selection))
	blank := " "
	selection.Predicate.Query = &blank
	assert.Equal(t, "selection: all_matching", deletionSelectionDescription(selection))
}
