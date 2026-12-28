package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcpevents"
)

const (
	eventsExtensionID        = "io.modelcontextprotocol/events"
	eventsMinProtocolVersion = "2026-07-28"
	maxEventsNameHeaderBytes = 1 << 20
	maxEventsParamsBytes     = 64 << 10
	nativeEventsInstructions = " Native Events exposes msgvault.messages.changed with signed content-free webhook pings; read list_changes with your own cursor after a ping."

	codeHeaderMismatch    = -32020
	codeNotFound          = -32023
	codeForbidden         = -32024
	codeResourceExhausted = -32025
	codeUnsupported       = -32026
	codeCallbackEndpoint  = -32027
	codeInvalidParams     = -32602
	codeUnavailable       = -32010
)

// EventsBackend forwards native MCP Events mutations to the daemon.
type EventsBackend interface {
	MCPEventsSubscribe(ctx context.Context, req mcpevents.MCPEventsSubscribeRequest) (mcpevents.MCPEventsSubscribeResult, error)
	MCPEventsUnsubscribe(ctx context.Context, req mcpevents.MCPEventsUnsubscribeRequest) error
}

type mcpSubscribeParams struct {
	Name      string                       `json:"name"`
	Arguments mcpevents.MCPEventsArguments `json:"arguments"`
	Delivery  mcpevents.MCPEventsDelivery  `json:"delivery"`
	TTLMs     jsontext.Value               `json:"ttlMs,omitempty"`
	Cursor    *string                      `json:"cursor,omitempty"`
	MaxAgeMs  *int64                       `json:"maxAgeMs,omitempty"`
}

func decodeMCPSubscribe(body []byte) (mcpevents.MCPEventsSubscribeRequest, error) {
	in, err := mcpevents.Decode[mcpSubscribeParams](body)
	if err != nil {
		return mcpevents.MCPEventsSubscribeRequest{}, err
	}
	var ttlMs *int64
	if raw := bytes.TrimSpace(in.TTLMs); len(raw) > 0 {
		if bytes.Equal(raw, []byte("null")) {
			ttl := mcpevents.MaxTTLMs
			ttlMs = &ttl
		} else {
			var n int64
			if err := json.Unmarshal(raw, &n); err != nil {
				return mcpevents.MCPEventsSubscribeRequest{Delivery: in.Delivery}, &mcpevents.Error{Status: http.StatusBadRequest, Reason: "invalid_ttl"}
			}
			ttlMs = &n
		}
	}
	return mcpevents.MCPEventsSubscribeRequest{
		Name:      in.Name,
		Arguments: in.Arguments,
		Delivery:  in.Delivery,
		TTLMs:     ttlMs,
	}, nil
}

type nativeEventParams struct {
	sdkmcp.ParamsBase

	raw jsontext.Value
}

func (p *nativeEventParams) UnmarshalJSON(data []byte) error {
	var meta struct {
		Meta sdkmcp.Meta `json:"_meta,omitempty"`
	}
	if err := json.Unmarshal(data, &meta, jsontext.AllowDuplicateNames(true)); err != nil {
		return err
	}
	p.Meta = meta.Meta
	p.raw = append(p.raw[:0], data...)
	return nil
}

func (p *nativeEventParams) clean() ([]byte, error) {
	if p == nil || len(p.raw) > maxEventsParamsBytes {
		return nil, rpcEventError(&mcpevents.Error{Status: http.StatusBadRequest, Reason: "invalid_params"}, "", false)
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(p.raw, &fields); err != nil || fields == nil {
		return nil, rpcEventError(&mcpevents.Error{Status: http.StatusBadRequest, Reason: "invalid_params"}, "", false)
	}
	delete(fields, "_meta")
	return json.Marshal(fields)
}

type nativeEventResult struct {
	sdkmcp.ResultBase

	value any
}

func (r *nativeEventResult) MarshalJSON() ([]byte, error) {
	raw, err := json.Marshal(r.value)
	if err != nil {
		return nil, err
	}
	var wire map[string]jsontext.Value
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, err
	}
	if len(r.Meta) > 0 {
		wire["_meta"], err = json.Marshal(r.Meta)
		if err != nil {
			return nil, err
		}
	}
	wire["resultType"] = jsontext.Value(`"complete"`)
	return json.Marshal(wire)
}

func wireErrorName(code int) string {
	switch code {
	case codeHeaderMismatch:
		return "HeaderMismatch"
	case codeNotFound:
		return "NotFound"
	case codeForbidden:
		return "Forbidden"
	case codeResourceExhausted:
		return "ResourceExhausted"
	case codeUnsupported:
		return "Unsupported"
	case codeCallbackEndpoint:
		return "CallbackEndpointError"
	case codeInvalidParams:
		return "InvalidParams"
	default:
		return "Unavailable"
	}
}

func rpcEventError(err error, mode string, isSubscribe bool) error {
	eventErr, ok := errors.AsType[*mcpevents.Error](err)
	if !ok {
		eventErr = &mcpevents.Error{Status: http.StatusServiceUnavailable, Reason: "daemon_unavailable"}
	}
	if isSubscribe && eventErr.Status == http.StatusServiceUnavailable && eventErr.Reason == "disabled" {
		return &jsonrpc.Error{Code: codeNotFound, Message: wireErrorName(codeNotFound), Data: []byte(`{"kind":"event"}`)}
	}
	code := codeUnavailable
	payload := map[string]any{"reason": eventErr.Reason}
	switch eventErr.Status {
	case http.StatusBadRequest:
		if eventErr.Reason == "unsupported_delivery" {
			code = codeUnsupported
			payload = map[string]any{"feature": "deliveryMode"}
			if mode != "" {
				payload["value"] = mode
			}
		} else {
			code = codeInvalidParams
		}
	case http.StatusUnauthorized, http.StatusForbidden:
		code = codeForbidden
		payload = map[string]any{"reason": "forbidden"}
	case http.StatusNotFound:
		code = codeNotFound
		payload = map[string]any{"kind": eventErr.Reason}
	case http.StatusTooManyRequests:
		code = codeResourceExhausted
		payload = map[string]any{contract.ArgLimit: eventErr.Reason}
	case http.StatusBadGateway:
		code = codeCallbackEndpoint
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return mapInternalError(fmt.Errorf("encode event error: %w", err))
	}
	return &jsonrpc.Error{Code: int64(code), Message: wireErrorName(code), Data: data}
}

// registerNativeEvents wires SEP-3415 methods and capability advertisement onto a
// writable owner MCP server. Legacy protocol sessions (< 2026-07-28) do not see
// the capability and get MethodNotFound for events/*.
func registerNativeEvents(server *sdkmcp.Server, backend EventsBackend) {
	_ = sdkmcp.AddReceivingCustomMethod(server, "events/list", func(_ context.Context, _ *sdkmcp.ServerSession, p *nativeEventParams) (*nativeEventResult, error) {
		body := []byte(`{}`)
		if p != nil && len(p.raw) > 0 {
			var err error
			body, err = p.clean()
			if err != nil {
				return nil, err
			}
		}
		var req struct {
			Cursor *string `json:"cursor,omitempty"`
		}
		if err := json.Unmarshal(body, &req, json.RejectUnknownMembers(true)); err != nil {
			return nil, rpcEventError(&mcpevents.Error{Status: http.StatusBadRequest, Reason: "invalid_params"}, "", false)
		}
		return &nativeEventResult{
			value: map[string]any{"events": mcpevents.Definitions()},
		}, nil
	})
	_ = sdkmcp.AddReceivingCustomMethod(server, "events/subscribe", func(ctx context.Context, _ *sdkmcp.ServerSession, p *nativeEventParams) (*nativeEventResult, error) {
		body, err := p.clean()
		if err != nil {
			return nil, err
		}
		in, err := decodeMCPSubscribe(body)
		if err != nil {
			return nil, rpcEventError(err, in.Delivery.Mode, true)
		}
		out, err := backend.MCPEventsSubscribe(ctx, in)
		if err != nil {
			return nil, rpcEventError(err, in.Delivery.Mode, true)
		}
		return &nativeEventResult{value: map[string]any{
			"id":             out.ID,
			"refreshBefore":  out.RefreshBefore,
			"cursor":         nil,
			"truncated":      false,
			"deliveryStatus": map[string]any{"active": true},
		}}, nil
	})
	_ = sdkmcp.AddReceivingCustomMethod(server, "events/unsubscribe", func(ctx context.Context, _ *sdkmcp.ServerSession, p *nativeEventParams) (*nativeEventResult, error) {
		body, err := p.clean()
		if err != nil {
			return nil, err
		}
		in, err := mcpevents.Decode[mcpevents.MCPEventsUnsubscribeRequest](body)
		if err != nil {
			return nil, rpcEventError(err, in.Delivery.Mode, false)
		}
		if err := backend.MCPEventsUnsubscribe(ctx, in); err != nil {
			return nil, rpcEventError(err, in.Delivery.Mode, false)
		}
		return &nativeEventResult{value: struct{}{}}, nil
	})
	server.AddReceivingMiddleware(eventsProtocolMiddleware)
}

func eventsProtocolMiddleware(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
	return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
		if strings.HasPrefix(method, "events/") {
			params, ok := req.GetParams().(*nativeEventParams)
			if !ok || params == nil {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "Method not found"}
			}
			version, _ := params.Meta[sdkmcp.MetaKeyProtocolVersion].(string)
			if version < eventsMinProtocolVersion {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "Method not found"}
			}
		}
		result, err := next(ctx, method, req)
		if method == "initialize" && err == nil {
			if init, ok := result.(*sdkmcp.InitializeResult); ok && init.ProtocolVersion < eventsMinProtocolVersion && init.Capabilities != nil {
				copyResult := *init
				capabilities := *init.Capabilities
				capabilities.Extensions = maps.Clone(capabilities.Extensions)
				delete(capabilities.Extensions, eventsExtensionID)
				copyResult.Capabilities = &capabilities
				copyResult.Instructions = strings.TrimSuffix(copyResult.Instructions, nativeEventsInstructions)
				return &copyResult, nil
			}
		}
		return result, err
	}
}

// eventsNameHeaderHandler enforces SEP-3415 Mcp-Name header parity for
// name-addressed events/* HTTP requests on modern protocol sessions.
func eventsNameHeaderHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.Header.Get("Mcp-Method")
		if r.Method != http.MethodPost ||
			r.Header.Get("Mcp-Protocol-Version") < eventsMinProtocolVersion ||
			(method != "events/subscribe" && method != "events/unsubscribe") {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxEventsNameHeaderBytes))
		if err != nil {
			if limit, ok := errors.AsType[*http.MaxBytesError](err); ok {
				http.Error(w, fmt.Sprintf("request body exceeds %d bytes", limit.Limit), http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))

		var rpcReq struct {
			ID     jsontext.Value `json:"id"`
			Params *struct {
				Name *string `json:"name"`
			} `json:"params"`
		}
		if err := json.Unmarshal(body, &rpcReq); err != nil || rpcReq.Params == nil || rpcReq.Params.Name == nil || *rpcReq.Params.Name == "" {
			next.ServeHTTP(w, r)
			return
		}
		headerVal := r.Header.Get("Mcp-Name")
		decoded, ok := decodeMcpNameHeader(headerVal)
		if headerVal == "" || !ok || decoded != *rpcReq.Params.Name {
			writeEventsHeaderMismatch(w, rpcReq.ID)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func decodeMcpNameHeader(v string) (string, bool) {
	const prefix, suffix = "=?base64?", "?="
	if !strings.HasPrefix(v, prefix) || !strings.HasSuffix(v, suffix) || len(v) < len(prefix)+len(suffix) {
		return v, true
	}
	decoded, err := base64.StdEncoding.DecodeString(v[len(prefix) : len(v)-len(suffix)])
	if err != nil {
		return "", false
	}
	return string(decoded), true
}

func writeEventsHeaderMismatch(w http.ResponseWriter, id jsontext.Value) {
	if len(id) == 0 {
		id = jsontext.Value("null")
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    codeHeaderMismatch,
			"message": wireErrorName(codeHeaderMismatch),
			"data":    map[string]string{"header": "Mcp-Name"},
		},
	})
	if err != nil {
		http.Error(w, "encode error response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write(body)
}
