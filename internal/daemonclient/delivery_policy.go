package daemonclient

import (
	"context"
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/msgvault/internal/store"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func (c *Client) GetDeliveryPolicy(ctx context.Context, q store.DeliveryPolicyQuery) (*store.DeliveryPolicyState, error) {
	response, err := APIResponse(c, func(api *apiclient.Client) (*generated.GetDeliveryPolicyResp, error) {
		return api.GetDeliveryPolicyWithResponse(ctx, &generated.GetDeliveryPolicyRequestOptions{
			Body: &generated.GetDeliveryPolicyBody{PersonUID: q.PersonUID, Endpoint: optionalString(q.Endpoint)},
		})
	})
	if err != nil {
		return nil, err
	}
	state := &store.DeliveryPolicyState{}
	if err := json.Unmarshal(response.Body, state); err != nil {
		return nil, fmt.Errorf("decode delivery policy response: %w", err)
	}
	return state, nil
}

func (c *Client) SetDeliveryPolicy(ctx context.Context, w store.DeliveryPolicyWrite) (*store.DeliveryPolicyReceipt, error) {
	w.Clear = false
	return c.writeDeliveryPolicy(ctx, w)
}

func (c *Client) ClearDeliveryPolicy(ctx context.Context, w store.DeliveryPolicyWrite) (*store.DeliveryPolicyReceipt, error) {
	w.Clear = true
	w.Policy = ""
	return c.writeDeliveryPolicy(ctx, w)
}

func (c *Client) writeDeliveryPolicy(ctx context.Context, w store.DeliveryPolicyWrite) (*store.DeliveryPolicyReceipt, error) {
	var clearPtr *bool
	if w.Clear {
		clearPtr = new(true)
	}
	response, err := APIResponse(c, func(api *apiclient.Client) (*generated.WriteDeliveryPolicyResp, error) {
		return api.WriteDeliveryPolicyWithResponse(ctx, &generated.WriteDeliveryPolicyRequestOptions{
			Body: &generated.WriteDeliveryPolicyBody{
				PersonUID:            w.PersonUID,
				Endpoint:             optionalString(w.Endpoint),
				ExpectedRevision:     w.ExpectedRevision,
				Policy:               optionalString(string(w.Policy)),
				Clear:                clearPtr,
				ScopeAcknowledgement: optionalString(w.ScopeAcknowledgement),
				Reason:               w.Reason,
			},
		})
	})
	if err != nil {
		return nil, err
	}
	receipt := &store.DeliveryPolicyReceipt{}
	if err := json.Unmarshal(response.Body, receipt); err != nil {
		return nil, fmt.Errorf("decode delivery policy write response: %w", err)
	}
	return receipt, nil
}
