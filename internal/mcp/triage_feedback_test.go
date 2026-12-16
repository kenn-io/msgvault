package mcp

import (
	"context"
	"fmt"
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
	assert.Contains(t, writes, ToolRemoveTriageExclusion)

	handler := newMCPHTTPServer(opts, HTTPOptions{AllowWrites: true}).Handler
	rec, listed := task5LegacyHTTPPost(t, handler, "2025-11-25", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	task3RequireSuccess(t, rec, listed)
	legacy := task3ToolNames(t, listed)
	assert.Contains(t, legacy, ToolListTriageExclusions)
	assert.Contains(t, legacy, ToolRecordTriageFeedback)
	assert.NotContains(t, legacy, ToolRemoveTriageExclusion)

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
	logged := toolStructuredContent(t, result)
	assert.Equal(t, "agent", logged["source"])
	assert.Equal(t, false, logged["instructed"])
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

	// A rolled-back row in another category must be absent from this list.
	other := store.TriageFeedbackInput{Source: "human", IdentifierType: "email", Identifier: "ann@example.com", Category: "updates"}
	rolled, err := backend.RecordTriageFeedback(t.Context(), other)
	require.NoError(t, err)
	for range store.TriageSweepThreshold - 1 {
		_, err = backend.RecordTriageFeedback(t.Context(), other)
		require.NoError(t, err)
	}
	result = rawCallTool(t, opts, ToolListTriageExclusions, map[string]any{"category": "newsletters"})
	require.NotEqual(t, true, result["isError"], result)
	listed := firstStructuredRow(t, toolStructuredContent(t, result), "exclusions")
	assert.EqualValues(t, row.ID, listed["id"])
	for _, filter := range []map[string]any{
		{"category": ""}, {"identifier_type": "", "identifier": "", "category": "newsletters"},
	} {
		result = rawCallTool(t, opts, ToolListTriageExclusions, filter)
		assert.Equal(t, true, result["isError"])
	}
	args["batch"] = true
	var batchPrompted bool
	result = confirmedCallTool(t, opts, ToolRecordTriageFeedback, args, true, func(prompt string) {
		batchPrompted = true
		assert.Contains(t, prompt, "without creating an exclusion")
		assert.Contains(t, prompt, "undo exclusions")
	})
	require.True(t, batchPrompted, "batch feedback must ask for confirmation")
	require.NotEqual(t, true, result["isError"], result)
	assert.Equal(t, true, toolStructuredContent(t, result)["batch"])
	result = rawCallTool(t, opts, ToolRecordTriageFeedback, map[string]any{"reconfirm_id": rolled.ID})
	assert.Equal(t, true, result["isError"])
	assert.Contains(t, toolErrorTextFromResult(t, result), "user_instructed")
	var removePrompted bool
	result = confirmedCallTool(t, opts, ToolRemoveTriageExclusion, map[string]any{"id": row.ID}, true, func(prompt string) {
		removePrompted = true
		assert.Equal(t, fmt.Sprintf("Remove local triage exclusion %d?", row.ID), prompt)
	})
	require.True(t, removePrompted, "removal must ask for confirmation")
	require.NotEqual(t, true, result["isError"], result)
	list, err = backend.ListTriageExclusions(t.Context(), store.TriageFilter{Category: "newsletters"})
	require.NoError(t, err)
	assert.Empty(t, list.Exclusions)
}
