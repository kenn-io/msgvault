package api

import (
	"errors"
	"io"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/mcpevents"
)

const (
	mcpEventsSubscribePath   = "/api/v1/mcp-events/subscribe"
	mcpEventsUnsubscribePath = "/api/v1/mcp-events/unsubscribe"
	maxMCPEventsRequestBytes = 64 << 10
)

func registerMCPEventsRoutes(apiV1 huma.API) {
	registerMCPEventsMutation[mcpevents.MCPEventsSubscribeRequest, mcpevents.MCPEventsSubscribeResult](
		apiV1, "mcpEventsSubscribe", http.MethodPost, "/mcp-events/subscribe",
		"Subscribe to native MCP Events", withServer((*Server).handleMCPEventsSubscribe),
	)
	registerMCPEventsMutation[mcpevents.MCPEventsUnsubscribeRequest, mcpevents.MCPEventsUnsubscribeResult](
		apiV1, "mcpEventsUnsubscribe", http.MethodPost, "/mcp-events/unsubscribe",
		"Unsubscribe from native MCP Events", withServer((*Server).handleMCPEventsUnsubscribe),
	)
}

func registerMCPEventsMutation[Req, Resp any](apiV1 huma.API, operationID, method, path, summary string, handler http.HandlerFunc) {
	op := rawAPIV1Operation(operationID, method, path, summary)
	op.RequestBody = apiwire.JSONRequestBodyFor[Req](apiV1)
	op.Responses = apiwire.JSONResponsesFor[Resp](apiV1)
	apiwire.RegisterRawRoute(apiV1, op, handler)
}

func writeMCPEventsError(w http.ResponseWriter, err error) {
	eventErr, ok := errors.AsType[*mcpevents.Error](err)
	if !ok {
		eventErr = &mcpevents.Error{Status: http.StatusServiceUnavailable, Reason: "unavailable"}
	}
	apiwire.WriteJSON(w, eventErr.Status, apiwire.ErrorResponse{Error: eventErr.Reason})
}

func readMCPEventsBody(r *http.Request) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r.Body, maxMCPEventsRequestBytes+1))
	if err != nil || len(data) > maxMCPEventsRequestBytes {
		return nil, &mcpevents.Error{Status: http.StatusBadRequest, Reason: "invalid_params"}
	}
	return data, nil
}

func (s *Server) handleMCPEventsSubscribe(w http.ResponseWriter, r *http.Request) {
	raw, err := readMCPEventsBody(r)
	if err != nil {
		writeMCPEventsError(w, err)
		return
	}
	req, err := mcpevents.Decode[mcpevents.MCPEventsSubscribeRequest](raw)
	if err != nil {
		writeMCPEventsError(w, err)
		return
	}
	res, err := s.mcpEvents.Subscribe(r.Context(), req)
	if err != nil {
		writeMCPEventsError(w, err)
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleMCPEventsUnsubscribe(w http.ResponseWriter, r *http.Request) {
	raw, err := readMCPEventsBody(r)
	if err != nil {
		writeMCPEventsError(w, err)
		return
	}
	req, err := mcpevents.Decode[mcpevents.MCPEventsUnsubscribeRequest](raw)
	if err != nil {
		writeMCPEventsError(w, err)
		return
	}
	if err := s.mcpEvents.Unsubscribe(r.Context(), req); err != nil {
		writeMCPEventsError(w, err)
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, mcpevents.MCPEventsUnsubscribeResult{})
}
