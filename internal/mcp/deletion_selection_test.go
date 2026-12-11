package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		result, err := h.stageDeletion(t.Context(), toolRequest{arguments: args})
		require.NoError(t, err)
		assert.True(t, result.isError)
	}
	assert.Empty(t, backend.names)

	result, err := (&handlers{}).stageDeletion(t.Context(), toolRequest{arguments: map[string]any{"selection": selection}})
	require.NoError(t, err)
	assert.True(t, result.isError)
}
