package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type triageBackend struct{ *store.Store }

func (b triageBackend) RecordTriageFeedback(ctx context.Context, in store.TriageFeedbackInput) (*store.TriageFeedback, error) {
	return b.RecordTriageFeedbackContext(ctx, in)
}
func (b triageBackend) ListTriageExclusions(ctx context.Context, filter store.TriageFilter) (*store.TriageExclusions, error) {
	filter.IncludeRolledBack = true
	return b.TriageExclusionsContext(ctx, filter)
}
func (b triageBackend) RemoveTriageExclusion(ctx context.Context, id int64) error {
	return b.RemoveTriageExclusionContext(ctx, id)
}

func TestTriageFeedbackToolAccess(t *testing.T) {
	opts := ServeOptions{Engine: &querytest.MockEngine{}, TriageFeedback: triageBackend{}}
	tools := toolsByName(t, rawListTools(t, opts, false))
	assert.Contains(t, tools, ToolListTriageExclusions)
	assert.NotContains(t, tools, ToolRecordTriageFeedback)
	assert.NotContains(t, tools, ToolRemoveTriageExclusion)
	writes := toolsByName(t, rawListTools(t, opts, true))
	annotations, ok := writes[ToolRecordTriageFeedback]["annotations"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, annotations["destructiveHint"])
	assert.Contains(t, writes[ToolRecordTriageFeedback]["description"], "15 minutes")
	opts.DelegatedOnly = true
	tools = toolsByName(t, rawListTools(t, opts, true))
	for _, name := range []string{ToolRecordTriageFeedback, ToolListTriageExclusions, ToolRemoveTriageExclusion} {
		assert.NotContains(t, tools, name)
	}
}

func TestTriageFeedbackToolConfirmation(t *testing.T) {
	backend := triageBackend{testutil.NewTestStore(t)}
	opts := ServeOptions{Engine: &querytest.MockEngine{}, TriageFeedback: backend}
	args := map[string]any{"identifier_type": "email", "identifier": "ann@example.com", "category": "Newsletters"}
	result := rawCallTool(t, opts, ToolRecordTriageFeedback, args)
	require.NotEqual(t, true, result["isError"], result)
	assert.Contains(t, result["structuredContent"], "outcome")
	logged, ok := result["structuredContent"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "unconfirmed", logged["outcome"])
	assert.Equal(t, "agent", logged["source"])
	args["user_instructed"] = true
	result = confirmedCallTool(t, opts, ToolRecordTriageFeedback, args, false, func(prompt string) {
		assert.Contains(t, prompt, "ann@example.com")
		assert.Contains(t, prompt, "Newsletters")
		assert.Contains(t, prompt, "undo exclusions")
	})
	require.Equal(t, true, result["isError"])
	list, err := backend.ListTriageExclusions(t.Context(), store.TriageFilter{})
	require.NoError(t, err)
	assert.Empty(t, list.Exclusions)
	result = confirmedCallTool(t, opts, ToolRecordTriageFeedback, args, true)
	require.NotEqual(t, true, result["isError"], result)
	list, err = backend.ListTriageExclusions(t.Context(), store.TriageFilter{})
	require.NoError(t, err)
	require.Len(t, list.Exclusions, 1)
	row := list.Exclusions[0]
	assert.True(t, row.Instructed)
	assert.Equal(t, "agent", row.Source)
	result = rawCallTool(t, opts, ToolListTriageExclusions, map[string]any{"category": "newsletters"})
	require.NotEqual(t, true, result["isError"], result)
	assert.Contains(t, result["structuredContent"], "exclusions")
	for _, filter := range []map[string]any{
		{"category": ""}, {"identifier_type": "", "identifier": "", "category": "newsletters"},
	} {
		result = rawCallTool(t, opts, ToolListTriageExclusions, filter)
		assert.Equal(t, true, result["isError"])
	}
	args["batch"] = true
	result = confirmedCallTool(t, opts, ToolRecordTriageFeedback, args, true, func(prompt string) {
		assert.Contains(t, prompt, "without creating an exclusion")
		assert.Contains(t, prompt, "undo exclusions")
	})
	require.NotEqual(t, true, result["isError"], result)
	batch, ok := result["structuredContent"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "batch", batch["outcome"])
	result = rawCallTool(t, opts, ToolRecordTriageFeedback, map[string]any{"reconfirm_id": row.ID})
	assert.Equal(t, true, result["isError"])
	result = confirmedCallTool(t, opts, ToolRemoveTriageExclusion, map[string]any{"id": row.ID}, true)
	require.NotEqual(t, true, result["isError"], result)
	list, err = backend.ListTriageExclusions(t.Context(), store.TriageFilter{})
	require.NoError(t, err)
	assert.Empty(t, list.Exclusions)
}
