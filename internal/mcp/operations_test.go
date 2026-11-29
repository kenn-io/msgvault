package mcp

import (
	"context"
	"fmt"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
)

type operationalTestBackend struct{}

func (operationalTestBackend) ExecuteOperation(context.Context, string, map[string]any) (*OperationResult, error) {
	return &OperationResult{Output: map[string]any{"running": false, "accounts": []any{}}}, nil
}
func (operationalTestBackend) OperationDisclosure(context.Context, string, map[string]any) (string, error) {
	return "Sync the selected configured source", nil
}

func TestOperationalCatalogUsesFixedNamesAndWriteGates(t *testing.T) {
	assertions := assert.New(t)
	opts := ServeOptions{Operations: operationalTestBackend{}, OperationCapabilities: []string{"get_source_scheduler_status", "sync_source", "get_import_job", "create_import_job", "arbitrary_command"}}
	tools := toolsByName(t, rawListTools(t, opts, true))
	assertions.Contains(tools, "get_source_scheduler_status")
	assertions.NotContains(tools, "sync_source")
	assertions.Contains(tools, "get_import_job")
	assertions.NotContains(tools, "create_import_job")
	assertions.NotContains(tools, "arbitrary_command")
	opts.OperationWriteFamilies = []OperationFamily{OperationFamilySources, OperationFamilyImports}
	assertions.Contains(toolsByName(t, rawListTools(t, opts, true)), "sync_source")
	assertions.NotContains(toolsByName(t, rawListTools(t, opts, false)), "sync_source")
	assertions.Contains(toolsByName(t, rawListTools(t, opts, true)), "create_import_job")
	readOnly := toolsByName(t, rawListTools(t, opts, false))
	assertions.Contains(readOnly, "get_import_job")
	assertions.NotContains(readOnly, "create_import_job")
	opts = ServeOptions{Operations: operationalTestBackend{}, OperationCapabilities: []string{"get_enrichment_policy", "update_enrichment_policy"}}
	assertions.Contains(toolsByName(t, rawListTools(t, opts, true)), "get_enrichment_policy")
	assertions.NotContains(toolsByName(t, rawListTools(t, opts, true)), "update_enrichment_policy")
	opts.OperationWriteFamilies = []OperationFamily{OperationFamilySources}
	assertions.NotContains(toolsByName(t, rawListTools(t, opts, true)), "update_enrichment_policy")
	opts.OperationWriteFamilies = []OperationFamily{OperationFamilyEnrichmentSettings}
	assertions.Contains(toolsByName(t, rawListTools(t, opts, true)), "update_enrichment_policy")
	assertions.NotContains(toolsByName(t, rawListTools(t, opts, false)), "update_enrichment_policy")
	sweepOpts := opts
	sweepNames := []string{"get_people_sweep_status", "list_people_sweep_history", "run_people_sweep"}
	sweepOpts.OperationCapabilities = sweepNames
	sweepOpts.OperationWriteFamilies = nil
	sweep := operationalCatalog(sweepOpts, true)
	for _, definition := range sweep {
		assertions.Contains(sweepNames[:2], definition.definition.name)
		assertions.False(*definition.definition.annotations.OpenWorldHint)
	}
	assertions.Len(sweep, 2)
	sweepOpts.OperationWriteFamilies = []OperationFamily{OperationFamilySweep}
	sweep = operationalCatalog(sweepOpts, true)
	assertions.Len(sweep, 3)
	for _, definition := range sweep {
		if definition.definition.name == "run_people_sweep" {
			assertions.True(*definition.definition.annotations.OpenWorldHint)
		}
	}
	opts.DelegatedOnly = true
	delegatedTools := toolsByName(t, rawListTools(t, opts, true))
	assertions.Len(delegatedTools, 2)
	assertions.Contains(delegatedTools, ToolSearchTools)
	assertions.Contains(delegatedTools, ToolSkills)
}

func TestOperationalCatalogSchemaRootsAreStable(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	opts := ServeOptions{Operations: operationalTestBackend{}, OperationCapabilities: []string{"get_source_scheduler_status"}}
	first := operationalCatalog(opts, true)
	second := operationalCatalog(opts, true)
	requirements.Len(first, 1)
	requirements.Len(second, 1)
	assertions.Same(first[0].definition.inputSchema, second[0].definition.inputSchema)
	assertions.Same(first[0].definition.outputSchema, second[0].definition.outputSchema)
}

func TestOperationalReadRetainsTypedStructuredOutput(t *testing.T) {
	assertions := assert.New(t)
	opts := ServeOptions{Operations: operationalTestBackend{}, OperationCapabilities: []string{"get_source_scheduler_status"}}
	result := rawCallTool(t, opts, "get_source_scheduler_status", map[string]any{})
	assertions.Equal(map[string]any{"running": false, "accounts": []any{}}, result["structuredContent"])
}

func TestOperationalWriteRecoveryFailureDoesNotExposeUncertainOutcome(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	local := &daemonclient.LocalDaemonUnavailableError{}
	result, err := operationalToolResponse("sync_source", &OperationResult{
		IsError: true,
		Output: map[string]any{
			"error":                        "daemon_unavailable",
			"operation_may_have_completed": false,
		},
	}, local)
	requirements.NoError(err)
	requirements.NotNil(result)
	assertions.True(result.isError)
	assertions.Equal("daemon_unavailable: "+daemonclient.LocalDaemonUnavailableMessage, result.text)
	assertions.JSONEq(`{"error":"daemon_unavailable","operation_may_have_completed":false}`, string(result.structuredContent))
}

type countingOperationalBackend struct {
	policy atomic.Int32
	calls  atomic.Int32
}

func (b *countingOperationalBackend) OperationDisclosure(context.Context, string, map[string]any) (string, error) {
	return fmt.Sprintf("Synchronize synthetic configured source under policy %d", b.policy.Load()), nil
}

func (b *countingOperationalBackend) ExecuteOperation(context.Context, string, map[string]any) (*OperationResult, error) {
	b.calls.Add(1)
	return &OperationResult{Output: map[string]any{"status": "accepted", "message": "scheduled", "disposition": "pending"}}, nil
}

func TestOperationalWriteConfirmsCurrentDisclosureBeforeExecution(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	backend := &countingOperationalBackend{}
	opts := ServeOptions{Operations: backend, OperationCapabilities: []string{"sync_source"}, OperationWriteFamilies: []OperationFamily{OperationFamilySources}}
	server := httptest.NewServer(newMCPHTTPServer(opts, HTTPOptions{AllowWrites: true}).Handler)
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "synthetic-client", Version: "1"}, &sdkmcp.ClientOptions{MultiRoundTrip: &sdkmcp.MultiRoundTripOptions{Disabled: true}})
	session, err := client.Connect(ctx, &sdkmcp.StreamableClientTransport{Endpoint: server.URL + "/mcp"}, nil)
	requirements.NoError(err)
	t.Cleanup(func() { _ = session.Close() })
	call := func(state string, accepted bool) *sdkmcp.CallToolResult {
		params := &sdkmcp.CallToolParams{Name: "sync_source", Arguments: map[string]any{"account": "sender@example.com", "source_type": "gmail"}, RequestState: state}
		if accepted {
			params.InputResponses = sdkmcp.InputResponseMap{"confirm": &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}}
		}
		result, err := session.CallTool(ctx, params)
		requirements.NoError(err)
		requirements.NotNil(result)
		return result
	}
	first := call("", false)
	requirements.NotEmpty(first.RequestState)
	assertions.Equal(int32(0), backend.calls.Load())
	backend.policy.Store(1)
	assertions.True(call(first.RequestState, true).IsError)
	assertions.Equal(int32(0), backend.calls.Load())
	fresh := call("", false)
	requirements.NotEmpty(fresh.RequestState)
	accepted := call(fresh.RequestState, true)
	assertions.False(accepted.IsError)
	assertions.Equal(map[string]any{"status": "accepted", "message": "scheduled", "disposition": "pending"}, accepted.StructuredContent)
	assertions.Equal(int32(1), backend.calls.Load())
	assertions.True(call(fresh.RequestState, true).IsError)
	assertions.Equal(int32(1), backend.calls.Load())
}

func TestLoopCatalogGatesSchemasAndAnnotations(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	names := []string{"list_open_loops", "close_open_loop", "snooze_open_loop", "reopen_open_loop"}
	opts := ServeOptions{Operations: operationalTestBackend{}, OperationCapabilities: append(names, "sync_source")}
	requirements.Len(operationalCatalog(opts, true), 1)
	opts.OperationWriteFamilies = []OperationFamily{OperationFamilyLoops}
	first := operationalCatalog(opts, true)
	requirements.Len(first, 4)
	second := operationalCatalog(opts, true)
	for i, definition := range first {
		assertions.Equal(names[i], definition.definition.name)
		assertions.Same(definition.definition.inputSchema, second[i].definition.inputSchema)
		assertions.Same(definition.definition.outputSchema, second[i].definition.outputSchema)
		requirements.NotNil(definition.definition.annotations.OpenWorldHint)
		assertions.False(*definition.definition.annotations.OpenWorldHint)
	}
	requirements.Len(operationalCatalog(opts, false), 1)
	opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, OperationFamilySources)
	for _, definition := range operationalCatalog(opts, true) {
		if definition.definition.name == "sync_source" {
			assertions.True(*definition.definition.annotations.OpenWorldHint)
		}
	}
	opts.DelegatedOnly = true
	assertions.Empty(operationalCatalog(opts, true))
}

func TestPersonRecordCatalogRequiresCuratedWriteOptIn(t *testing.T) {
	opts := ServeOptions{Operations: operationalTestBackend{}, OperationCapabilities: []string{"get_person_record", "get_person_record_history", "get_person_record_media", "patch_person_record"}}
	names := func(opts ServeOptions, allowWrites bool) []string {
		var result []string
		for _, definition := range operationalCatalog(opts, allowWrites) {
			result = append(result, definition.definition.name)
		}
		return result
	}
	assert.ElementsMatch(t, []string{"get_person_record", "get_person_record_history", "get_person_record_media"}, names(opts, true))
	opts.OperationWriteFamilies = []OperationFamily{OperationFamilyCurated}
	assert.Contains(t, names(opts, true), "patch_person_record")
}

func TestBriefCatalogIsOwnerOnlyAndIndependentlyGated(t *testing.T) {
	names := []string{"list_person_brief_versions", "set_person_brief_enrollment"}
	opts := ServeOptions{Operations: operationalTestBackend{}, OperationCapabilities: names}
	for _, family := range []OperationFamily{OperationFamilyLoops, OperationFamilyRecords, OperationFamilySources} {
		opts.OperationWriteFamilies = []OperationFamily{family}
		tools := toolsByName(t, rawListTools(t, opts, true))
		assert.Contains(t, tools, names[0])
		assert.NotContains(t, tools, names[1])
	}
	opts.OperationWriteFamilies = []OperationFamily{OperationFamilyBriefs}
	tools := toolsByName(t, rawListTools(t, opts, true))
	for _, name := range names {
		assert.Contains(t, tools, name)
	}
	assert.NotContains(t, toolsByName(t, rawListTools(t, opts, false)), names[1])
	assert.ElementsMatch(t, []string{"person_id", "enrolled"}, toolRequiredPropertyNames(t, tools["set_person_brief_enrollment"]))
	for _, definition := range operationalCatalog(opts, true) {
		require.NotNil(t, definition.definition.annotations.OpenWorldHint)
		assert.False(t, *definition.definition.annotations.OpenWorldHint)
	}
}
