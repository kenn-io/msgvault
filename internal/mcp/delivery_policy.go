package mcp

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/contract"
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
	readDefinition(ToolGetDeliveryPolicy, "Use person_uid (+ saved email), source_id or domain.", outputSchemaFor[store.DeliveryPolicyQuery](), outputSchemaFor[store.DeliveryPolicyState](), (*handlers).getDeliveryPolicy),
	explicitlyConfirmedWriteDefinition(ToolSetDeliveryPolicy, "With owner confirmation, set policy for a person, saved address, source, or exact domain. Only sources accept off. Person defaults need scope_acknowledgement=person_all_routes. Person and address receipts exclude account rules.", outputSchemaFor[store.DeliveryPolicyWrite](), outputSchemaFor[store.DeliveryPolicyReceipt](), (*handlers).setDeliveryPolicy, toolSecurityDeliveryPolicyWrite),
	explicitlyConfirmedWriteDefinition(ToolClearDeliveryPolicy, "With owner confirmation, clear policy for a person, address, source, or exact domain. Person and address receipts exclude account rules.", outputSchemaFor[store.DeliveryPolicyWrite](), outputSchemaFor[store.DeliveryPolicyReceipt](), (*handlers).clearDeliveryPolicy, toolSecurityDeliveryPolicyWrite),
}

func decodeDeliveryToolArgs(req contract.Request, dst interface{ Validate() error }) error {
	args := req.GetArguments()
	// Check presence before the daemon client omits zero-valued selectors.
	if endpoint, present := args["endpoint"]; !store.HasOneDeliveryTarget(args) || (present && (endpoint == nil || endpoint == "")) {
		return store.ErrDeliveryPolicyInvalid
	}
	data, err := json.Marshal(args)
	if err != nil {
		return err
	}
	// Validate the target here so no malformed selector reaches a prompt.
	if err := json.Unmarshal(data, dst); err != nil {
		return err
	}
	return dst.Validate()
}

func deliveryPolicyResult(value any, err error) (*contract.Result, error) {
	if err != nil {
		return contract.ErrorResult(daemonclient.SafeMCPError(err).Error()), nil
	}
	if value == nil {
		return nil, contract.NewInternalError("delivery policy daemon response", errors.New("empty response"))
	}
	return contract.JSONResult(value)
}

func (h *handlers) getDeliveryPolicy(ctx context.Context, req contract.Request) (*contract.Result, error) {
	var query store.DeliveryPolicyQuery
	if err := decodeDeliveryToolArgs(req, &query); err != nil {
		return contract.ErrorResult("invalid_policy: " + store.ErrDeliveryPolicyInvalid.Error()), nil //nolint:nilerr // MCP tool errors are returned as error results.
	}
	state, err := h.deliveryPolicies.GetDeliveryPolicy(ctx, query)
	return deliveryPolicyResult(state, err)
}

func (h *handlers) setDeliveryPolicy(ctx context.Context, req contract.Request) (*contract.Result, error) {
	return h.writeDeliveryPolicy(ctx, req, false)
}

func (h *handlers) clearDeliveryPolicy(ctx context.Context, req contract.Request) (*contract.Result, error) {
	return h.writeDeliveryPolicy(ctx, req, true)
}

func (h *handlers) writeDeliveryPolicy(ctx context.Context, req contract.Request, reset bool) (*contract.Result, error) {
	var write store.DeliveryPolicyWrite
	if err := decodeDeliveryToolArgs(req, &write); err != nil {
		return contract.ErrorResult("invalid_policy: " + store.ErrDeliveryPolicyInvalid.Error()), nil //nolint:nilerr // MCP tool errors are returned as error results.
	}
	if (reset && write.Policy != "") || (!reset && write.Clear) {
		return contract.ErrorResult("invalid_policy: omit policy when clearing a rule and omit clear when setting one"), nil
	}
	write.Clear = reset
	details, err := json.Marshal(write, json.Deterministic(true))
	if err != nil {
		return contract.ErrorResult("invalid_policy"), nil //nolint:nilerr // MCP tool errors are returned as error results.
	}
	action := "Set"
	if reset {
		action = "Clear"
	}
	prompt := fmt.Sprintf("%s delivery policy: %s. No message will be sent.", action, details)
	if err := req.ConfirmUserAction(ctx, prompt); err != nil {
		return contract.ConfirmationToolError(err)
	}
	var receipt *store.DeliveryPolicyReceipt
	if reset {
		receipt, err = h.deliveryPolicies.ClearDeliveryPolicy(ctx, write)
	} else {
		receipt, err = h.deliveryPolicies.SetDeliveryPolicy(ctx, write)
	}
	return deliveryPolicyResult(receipt, err)
}
