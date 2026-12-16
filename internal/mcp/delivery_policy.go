package mcp

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/store"
)

const (
	ToolGetDeliveryPolicy   = "get_delivery_policy"
	ToolSetDeliveryPolicy   = "set_delivery_policy"
	ToolClearDeliveryPolicy = "clear_delivery_policy"
)

// DeliveryPolicyBackend is owner-only and separate from draft tools.
type DeliveryPolicyBackend interface {
	GetDeliveryPolicy(ctx context.Context, query store.DeliveryPolicyQuery) (*store.DeliveryPolicyState, error)
	SetDeliveryPolicy(ctx context.Context, write store.DeliveryPolicyWrite) (*store.DeliveryPolicyReceipt, error)
	ClearDeliveryPolicy(ctx context.Context, write store.DeliveryPolicyWrite) (*store.DeliveryPolicyReceipt, error)
}

var stableDeliveryPolicyDefinitions = []toolDefinition{
	readDefinition(ToolGetDeliveryPolicy, "Inspect stored and effective delivery policy, inheritance, revision, and reason for exactly one of person_uid (optional saved email endpoint), source_id or exact lowercase ASCII domain. Person and address reads exclude domain and account rules.", outputSchemaFor[store.DeliveryPolicyQuery](), outputSchemaFor[store.DeliveryPolicyState](), (*handlers).getDeliveryPolicy),
	explicitlyConfirmedWriteDefinition(ToolSetDeliveryPolicy, "Set draft_only or send_allowed for a person, saved address, source or exact domain after owner confirmation. Only a source accepts off. Requires expected_revision and reason. Approving a person default requires scope_acknowledgement=person_all_routes. Person and address receipts exclude domain and account rules. Does not send messages.", outputSchemaFor[store.DeliveryPolicyWrite](), outputSchemaFor[store.DeliveryPolicyReceipt](), (*handlers).setDeliveryPolicy, toolSecurityDeliveryPolicyWrite),
	explicitlyConfirmedWriteDefinition(ToolClearDeliveryPolicy, "Clear a person, address, source or exact domain policy after owner confirmation. Requires expected_revision and reason. Person and address receipts exclude domain and account rules.", outputSchemaFor[store.DeliveryPolicyWrite](), outputSchemaFor[store.DeliveryPolicyReceipt](), (*handlers).clearDeliveryPolicy, toolSecurityDeliveryPolicyWrite),
}

func decodeDeliveryToolArgs(req toolRequest, dst any) error {
	args := req.GetArguments()
	// Check presence before the daemon client omits zero-valued selectors.
	count := 0
	for _, key := range []string{"person_uid", toolArgSourceID, "domain"} {
		if value, present := args[key]; present {
			if value == nil || value == "" || value == float64(0) {
				return store.ErrDeliveryPolicyInvalid
			}
			count++
		}
	}
	if count != 1 {
		return store.ErrDeliveryPolicyInvalid
	}
	data, err := json.Marshal(args)
	if err != nil {
		return err
	}
	// Validate the target here so no malformed selector reaches a prompt.
	var target store.DeliveryPolicyQuery
	if err := json.Unmarshal(data, &target); err != nil {
		return err
	}
	if err := target.Validate(); err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func deliveryPolicyResult(value any, err error) (*toolResult, error) {
	if err != nil {
		return toolErrorResult(daemonclient.SafeMCPError(err).Error()), nil
	}
	if value == nil {
		return nil, newInternalError("delivery policy daemon response", errors.New("empty response"))
	}
	return jsonResult(value)
}

func (h *handlers) getDeliveryPolicy(ctx context.Context, req toolRequest) (*toolResult, error) {
	var query store.DeliveryPolicyQuery
	if err := decodeDeliveryToolArgs(req, &query); err != nil {
		return toolErrorResult("invalid_policy: " + store.ErrDeliveryPolicyInvalid.Error()), nil //nolint:nilerr // MCP tool errors are returned as error results.
	}
	state, err := h.deliveryPolicies.GetDeliveryPolicy(ctx, query)
	return deliveryPolicyResult(state, err)
}

func (h *handlers) setDeliveryPolicy(ctx context.Context, req toolRequest) (*toolResult, error) {
	return h.writeDeliveryPolicy(ctx, req, false)
}

func (h *handlers) clearDeliveryPolicy(ctx context.Context, req toolRequest) (*toolResult, error) {
	return h.writeDeliveryPolicy(ctx, req, true)
}

func (h *handlers) writeDeliveryPolicy(ctx context.Context, req toolRequest, reset bool) (*toolResult, error) {
	var write store.DeliveryPolicyWrite
	if err := decodeDeliveryToolArgs(req, &write); err != nil {
		return toolErrorResult("invalid_policy: " + store.ErrDeliveryPolicyInvalid.Error()), nil //nolint:nilerr // MCP tool errors are returned as error results.
	}
	write.Clear = reset
	details, err := json.Marshal(write, json.Deterministic(true))
	if err != nil {
		return toolErrorResult("invalid_policy"), nil //nolint:nilerr // MCP tool errors are returned as error results.
	}
	action := "Set"
	if reset {
		action = "Clear"
	}
	prompt := fmt.Sprintf("%s delivery policy: %s. No message will be sent.", action, details)
	if err := req.confirmUserAction(ctx, prompt); err != nil {
		return confirmationToolError(err)
	}
	var receipt *store.DeliveryPolicyReceipt
	if reset {
		receipt, err = h.deliveryPolicies.ClearDeliveryPolicy(ctx, write)
	} else {
		receipt, err = h.deliveryPolicies.SetDeliveryPolicy(ctx, write)
	}
	return deliveryPolicyResult(receipt, err)
}
