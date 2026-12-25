package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
)

type deliveryPolicyMCPStub struct {
	state         *store.DeliveryPolicyState
	receipt       *store.DeliveryPolicyReceipt
	reads, writes int
	method        string
	last          store.DeliveryPolicyWrite
}

func (b *deliveryPolicyMCPStub) GetDeliveryPolicy(_ context.Context, _ store.DeliveryPolicyQuery) (*store.DeliveryPolicyState, error) {
	b.reads++
	return b.state, nil
}
func (b *deliveryPolicyMCPStub) SetDeliveryPolicy(_ context.Context, w store.DeliveryPolicyWrite) (*store.DeliveryPolicyReceipt, error) {
	b.writes++
	b.method = ToolSetDeliveryPolicy
	b.last = w
	return b.receipt, nil
}
func (b *deliveryPolicyMCPStub) ClearDeliveryPolicy(_ context.Context, w store.DeliveryPolicyWrite) (*store.DeliveryPolicyReceipt, error) {
	b.writes++
	b.method = ToolClearDeliveryPolicy
	b.last = w
	return b.receipt, nil
}

func TestDeliveryPolicyMCPSeparateOptInAndDelegation(t *testing.T) {
	assert := assert.New(t)
	backend := &deliveryPolicyMCPStub{}
	opts := ServeOptions{Engine: &querytest.MockEngine{}, DeliveryPolicies: backend}

	tools := toolsByName(t, rawListTools(t, opts, true))
	assert.Contains(tools, ToolGetDeliveryPolicy)
	assert.NotContains(tools, ToolSetDeliveryPolicy)
	assert.NotContains(tools, ToolClearDeliveryPolicy)

	opts.AllowDeliveryPolicyWrites = true
	tools = toolsByName(t, rawListTools(t, opts, true))
	assert.Contains(tools, ToolSetDeliveryPolicy)
	assert.Contains(tools, ToolClearDeliveryPolicy)

	// General allowWrites=false suppresses policy writes even with the opt-in flag.
	tools = toolsByName(t, rawListTools(t, opts, false))
	assert.NotContains(tools, ToolSetDeliveryPolicy)

	// Delegated sessions never expose delivery policy tools.
	opts.DelegatedOnly = true
	tools = toolsByName(t, rawListTools(t, opts, true))
	assert.NotContains(tools, ToolGetDeliveryPolicy)
	assert.NotContains(tools, ToolSetDeliveryPolicy)
}

func TestDeliveryPolicyMCPRejectsConflictingSet(t *testing.T) {
	backend := &deliveryPolicyMCPStub{}
	opts := ServeOptions{Engine: &querytest.MockEngine{}, DeliveryPolicies: backend, AllowDeliveryPolicyWrites: true}
	args := map[string]any{"source_id": 42, "expected_revision": 1, "reason": "restore", "clear": true, "policy": "send_allowed"}
	res := confirmedCallTool(t, opts, ToolSetDeliveryPolicy, args, true, func(string) { assert.Fail(t, "unexpected prompt") })
	assert.Contains(t, toolErrorTextFromResult(t, res), "invalid_policy")
	assert.Zero(t, backend.writes)
}

func TestDeliveryPolicyMCPRejectsInvalidTargetsBeforeConfirmation(t *testing.T) {
	backend := &deliveryPolicyMCPStub{}
	opts := ServeOptions{Engine: &querytest.MockEngine{}, DeliveryPolicies: backend, AllowDeliveryPolicyWrites: true}
	for _, tool := range []string{ToolGetDeliveryPolicy, ToolSetDeliveryPolicy, ToolClearDeliveryPolicy} {
		for _, args := range []map[string]any{
			{"person_uid": "uid-1", "endpoint": ""}, {"source_id": 42, "domain": ""}, {"source_id": 0, "domain": "example.test"},
			{"person_uid": "uid-1", "source_id": 0}, {"person_uid": "uid-1", "domain": ""},
			{"person_uid": "uid-1", "source_id": 42},
			{"source_id": -1}, {"domain": "example.test", "endpoint": "alice@example.test"},
			{"source_id": 0}, {"domain": ""}, {"person_uid": ""}, {},
		} {
			if tool != ToolGetDeliveryPolicy {
				args["expected_revision"], args["reason"] = 1, "fixture"
			}
			if tool == ToolSetDeliveryPolicy {
				args["policy"] = "draft_only"
			}
			res := confirmedCallTool(t, opts, tool, args, true, func(string) { assert.Fail(t, "unexpected prompt") })
			require.Equal(t, true, res["isError"], "%s %v", tool, args)
			assert.Contains(t, toolErrorTextFromResult(t, res), "invalid_policy")
		}
	}
	args := map[string]any{"source_id": 42, "expected_revision": 1, "reason": "restore", "policy": "draft_only"}
	res := confirmedCallTool(t, opts, ToolClearDeliveryPolicy, args, true, func(string) { assert.Fail(t, "unexpected prompt") })
	assert.Contains(t, toolErrorTextFromResult(t, res), "invalid_policy")
	assert.Zero(t, backend.reads)
	assert.Zero(t, backend.writes)
}

func TestDeliveryPolicyMCPWriteRequiresConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, tool, prefix, target string
		args                       map[string]any
		wantClear                  bool
	}{
		{
			name: "set account", tool: ToolSetDeliveryPolicy, prefix: "Set delivery policy: ", target: `"source_id":42`,
			args: map[string]any{"source_id": 42, "policy": "off", "expected_revision": 1, "reason": "pause"},
		},
		{name: "clear domain", tool: ToolClearDeliveryPolicy, prefix: "Clear delivery policy: ", target: `"domain":"example.test"`,
			args: map[string]any{"domain": "example.test", "expected_revision": 3, "reason": "restore"}, wantClear: true,
		},
		{
			name: "set address", tool: ToolSetDeliveryPolicy, prefix: "Set delivery policy: ",
			args: map[string]any{
				"person_uid": "uid-1", "endpoint": "alice@example.test",
				"expected_revision": 3, "policy": "send_allowed", "reason": "owner approval",
			},
		},
		{
			name: "clear address", tool: ToolClearDeliveryPolicy, prefix: "Clear delivery policy: ",
			args: map[string]any{
				"person_uid": "uid-1", "endpoint": "alice@example.test",
				"expected_revision": 4, "reason": "restore default",
			},
			wantClear: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			state := store.DeliveryPolicyState{PersonUID: "uid-1", Endpoint: "alice@example.test", Revision: 4, EffectivePolicy: store.DeliveryDraftOnly}
			backend := &deliveryPolicyMCPStub{receipt: &store.DeliveryPolicyReceipt{Before: state, After: state}}
			opts := ServeOptions{Engine: &querytest.MockEngine{}, DeliveryPolicies: backend, AllowDeliveryPolicyWrites: true}

			var prompt string
			res := confirmedCallTool(t, opts, tc.tool, tc.args, false, func(message string) { prompt = message })
			require.Equal(true, res["isError"])
			assert.Zero(backend.writes)
			if tc.target != "" {
				assert.Contains(prompt, tc.target)
			}
			assert.True(strings.HasPrefix(prompt, tc.prefix), "prompt: %s", prompt)
			assert.True(strings.HasSuffix(prompt, ". No message will be sent."), "prompt: %s", prompt)

			res = confirmedCallTool(t, opts, tc.tool, tc.args, true)
			assert.NotEqual(true, res["isError"])
			assert.Equal(1, backend.writes)
			assert.Equal(tc.tool, backend.method)
			assert.Equal(tc.wantClear, backend.last.Clear)
		})
	}
}
