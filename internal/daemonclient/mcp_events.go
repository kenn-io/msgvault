package daemonclient

import (
	"context"
	"encoding/json/v2"
	"net/http"

	"go.kenn.io/msgvault/internal/mcpevents"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// MCPEventsSubscribe registers or refreshes a native MCP Events subscription through the daemon.
func (c *Client) MCPEventsSubscribe(ctx context.Context, req mcpevents.MCPEventsSubscribeRequest) (mcpevents.MCPEventsSubscribeResult, error) {
	var zero mcpevents.MCPEventsSubscribeResult
	mode := req.Delivery.Mode
	secret := req.Delivery.Secret
	resp, err := apiResponseWithErrorDecoder(c, func(client *apiclient.Client) (*generated.McpEventsSubscribeResp, error) {
		return client.McpEventsSubscribeWithResponse(ctx, &generated.McpEventsSubscribeRequestOptions{
			Body: &generated.McpEventsSubscribeBody{
				Name: req.Name,
				Arguments: generated.MCPEventsArguments{
					ConversationID: req.Arguments.ConversationID,
					IncomingOnly:   req.Arguments.IncomingOnly,
				},
				Delivery: generated.MCPEventsDelivery{
					Mode:   &mode,
					URL:    req.Delivery.URL,
					Secret: &secret,
				},
				TTLMs: req.TTLMs,
			},
		})
	}, decodeMCPEventsError)
	if err != nil {
		return zero, err
	}
	if resp.JSON200 == nil {
		return zero, &mcpevents.Error{Status: http.StatusServiceUnavailable, Reason: "daemon_unavailable"}
	}
	return mcpevents.MCPEventsSubscribeResult{
		ID:            resp.JSON200.ID,
		RefreshBefore: resp.JSON200.RefreshBefore,
	}, nil
}

// MCPEventsUnsubscribe removes a native MCP Events subscription through the daemon.
func (c *Client) MCPEventsUnsubscribe(ctx context.Context, req mcpevents.MCPEventsUnsubscribeRequest) error {
	var mode *string
	if req.Delivery.Mode != "" {
		m := req.Delivery.Mode
		mode = &m
	}
	_, err := apiResponseWithErrorDecoder(c, func(client *apiclient.Client) (*generated.McpEventsUnsubscribeResp, error) {
		return client.McpEventsUnsubscribeWithResponse(ctx, &generated.McpEventsUnsubscribeRequestOptions{
			Body: &generated.McpEventsUnsubscribeBody{
				Name: req.Name,
				Arguments: generated.MCPEventsArguments{
					ConversationID: req.Arguments.ConversationID,
					IncomingOnly:   req.Arguments.IncomingOnly,
				},
				Delivery: generated.MCPEventsDelivery{
					Mode: mode,
					URL:  req.Delivery.URL,
				},
			},
		})
	}, decodeMCPEventsError)
	return err
}

func decodeMCPEventsError(status int, body []byte) error {
	var payload struct {
		Error string `json:"error"`
	}
	if len(body) > 0 && json.Unmarshal(body, &payload) == nil && payload.Error != "" {
		return &mcpevents.Error{Status: status, Reason: payload.Error}
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return &mcpevents.Error{Status: status, Reason: "forbidden"}
	case http.StatusNotFound:
		return &mcpevents.Error{Status: status, Reason: "not_found"}
	case http.StatusTooManyRequests:
		return &mcpevents.Error{Status: status, Reason: "rate_limited"}
	case http.StatusBadRequest:
		return &mcpevents.Error{Status: status, Reason: "invalid_params"}
	default:
		return &mcpevents.Error{Status: http.StatusServiceUnavailable, Reason: "daemon_unavailable"}
	}
}
