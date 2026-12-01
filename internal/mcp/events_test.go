package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mcpevents"
)

type eventTestBackend struct {
	calls        int
	subscribe    mcpevents.MCPEventsSubscribeRequest
	unsubscribe  mcpevents.MCPEventsUnsubscribeRequest
	listErr      error
	subscribeErr error
	lastError    string
}

func (b *eventTestBackend) MCPEventsList(context.Context) (mcpevents.MCPEventsListResult, error) {
	b.calls++
	if b.listErr != nil {
		return mcpevents.MCPEventsListResult{}, b.listErr
	}
	return mcpevents.MCPEventsListResult{Enabled: true, Events: mcpevents.Definitions()}, nil
}
func (b *eventTestBackend) MCPEventsSubscribe(_ context.Context, in mcpevents.MCPEventsSubscribeRequest) (mcpevents.MCPEventsSubscribeResult, error) {
	b.calls++
	b.subscribe = in
	if b.subscribeErr != nil {
		return mcpevents.MCPEventsSubscribeResult{}, b.subscribeErr
	}
	return mcpevents.MCPEventsSubscribeResult{ID: "fixture", RefreshBefore: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), DeliveryStatus: mcpevents.MCPEventsDeliveryStatus{Active: true, LastError: b.lastError}}, nil
}

func TestEventsListPropagatesBackendFailure(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		err          error
		reason       string
		code, status int
	}{
		{"generic list", "events/list", errors.New("daemon offline"), "daemon_unavailable", mcpevents.Unavailable, http.StatusOK},
		{"disabled list", "events/list", &mcpevents.Error{Code: mcpevents.Unavailable, Reason: "disabled"}, "disabled", mcpevents.Unavailable, http.StatusOK},
		{"invalid", "events/subscribe", &mcpevents.Error{Code: mcpevents.InvalidParams, Reason: "invalid_scope"}, "invalid_scope", mcpevents.InvalidParams, http.StatusBadRequest},
		{"not found", "events/subscribe", &mcpevents.Error{Code: mcpevents.NotFound, Reason: "event"}, "event", mcpevents.NotFound, http.StatusOK},
		{"capacity", "events/subscribe", &mcpevents.Error{Code: mcpevents.ResourceExhausted, Reason: "subscriptions"}, "subscriptions", mcpevents.ResourceExhausted, http.StatusOK},
		{"verification limit", "events/subscribe", &mcpevents.Error{Code: mcpevents.ResourceExhausted, Reason: "verification"}, "verification", mcpevents.ResourceExhausted, http.StatusOK},
		{"unsupported", "events/subscribe", &mcpevents.Error{Code: mcpevents.Unsupported, Reason: "delivery"}, "delivery", mcpevents.Unsupported, http.StatusOK},
		{"callback", "events/subscribe", &mcpevents.Error{Code: mcpevents.CallbackEndpoint, Reason: "challenge_failed"}, "challenge_failed", mcpevents.CallbackEndpoint, http.StatusOK},
		{"permission", "events/subscribe", &mcpevents.Error{Code: mcpevents.Forbidden, Reason: "permission_denied"}, "permission_denied", mcpevents.Forbidden, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			backend := &eventTestBackend{}
			if tc.method == "events/list" {
				backend.listErr = tc.err
			} else {
				backend.subscribeErr = tc.err
			}
			params := map[string]any{"_meta": modernRequestMeta()}
			if tc.method != "events/list" {
				params["name"] = mcpevents.Name
				params["arguments"] = map[string]any{"source_id": 1}
				params["delivery"] = map[string]any{"mode": "webhook", "url": "https://example.com/hook", "secret": "whsec_YWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFh"}
			}
			body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": tc.method, "params": params})
			require.NoError(err)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Mcp-Protocol-Version", modernProtocolVersion)
			req.Header.Set("Mcp-Method", tc.method)
			req.Header.Set("Mcp-Name", mcpevents.Name)
			req.Header.Set("Authorization", "Bearer fixture-key")
			recorder := httptest.NewRecorder()
			newMCPHTTPServer(ServeOptions{Events: backend}, HTTPOptions{APIKey: "fixture-key", AllowWrites: true}).Handler.ServeHTTP(recorder, req)
			require.Equal(tc.status, recorder.Code)
			var response rawRPCResponse
			require.NoError(json.Unmarshal(recorder.Body.Bytes(), &response))
			assert.InDelta(float64(tc.code), response.Error["code"], 0)
			data := map[string]any{"reason": tc.reason}
			switch tc.code {
			case mcpevents.NotFound:
				data = map[string]any{"kind": tc.reason}
			case mcpevents.ResourceExhausted:
				data = map[string]any{"limit": tc.reason}
			case mcpevents.Unsupported:
				data = map[string]any{"feature": "deliveryMode", "value": "webhook"}
			}
			assert.Equal(data, response.Error["data"])
		})
	}
}

func (b *eventTestBackend) MCPEventsUnsubscribe(_ context.Context, in mcpevents.MCPEventsUnsubscribeRequest) error {
	b.calls++
	b.unsubscribe = in
	return nil
}

type eventListParams struct{ sdkmcp.ParamsBase }
type eventListResult struct {
	sdkmcp.ResultBase

	Events []mcpevents.MCPEventsDefinition `json:"events"`
}

func TestEventsStdioAndModernHTTP(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &eventTestBackend{}
	delivery := mcpevents.MCPEventsDelivery{Mode: "webhook", URL: "https://example.com/hook", Secret: "whsec_YWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFh"}
	opts := ServeOptions{Events: backend}
	for _, tc := range []struct {
		method string
		params map[string]any
	}{
		{"events/list", nil},
		{"events/subscribe", map[string]any{"name": mcpevents.Name, "arguments": map[string]any{"source_id": 1}, "delivery": delivery}},
		{"events/unsubscribe", map[string]any{"name": mcpevents.Name, "arguments": map[string]any{"source_id": 1}, "delivery": map[string]any{"mode": "webhook", "url": delivery.URL}}},
	} {
		response := rawModernCall(t, opts, HTTPOptions{AllowWrites: true, APIKey: "fixture-key"}, tc.method, tc.params)
		switch tc.method {
		case "events/list":
			assert.Len(response.Result["events"], 1)
		case "events/subscribe":
			assert.Equal("fixture", response.Result["id"])
			cursor, exists := response.Result["cursor"]
			assert.True(exists)
			assert.Nil(cursor)
			assert.Equal("complete", response.Result["resultType"])
			assert.Equal(int64(1), backend.subscribe.Arguments.SourceID)
			assert.Equal(delivery.URL, backend.subscribe.Delivery.URL)
		case "events/unsubscribe":
			assert.Equal(int64(1), backend.unsubscribe.Arguments.SourceID)
		}
	}
	for _, delegated := range []bool{false, true} {
		peer := newTask5RawStdioPeer(t, ServeOptions{Events: backend, DelegatedOnly: delegated})
		for _, tc := range []struct {
			method string
			params map[string]any
		}{
			{"events/list", map[string]any{}},
			{"events/subscribe", map[string]any{"name": mcpevents.Name, "arguments": map[string]any{"source_id": 1}, "delivery": delivery}},
			{"events/unsubscribe", map[string]any{"name": mcpevents.Name, "arguments": map[string]any{"source_id": 1}, "delivery": map[string]any{"mode": "webhook", "url": delivery.URL}}},
		} {
			tc.params["_meta"] = modernRequestMeta()
			raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": tc.method, "params": tc.params})
			require.NoError(err)
			response := peer.call(t, string(raw))
			require.Nil(response.Error)
			assert.Equal("complete", response.Result["resultType"])
			if tc.method == "events/list" {
				assert.Len(response.Result["events"], 1)
			}
			if tc.method == "events/subscribe" {
				assert.Equal("fixture", response.Result["id"])
			}
			if tc.method == "events/unsubscribe" {
				assert.Equal(int64(1), backend.unsubscribe.Arguments.SourceID)
			}
		}
	}
}

func TestEventsHTTPWriteAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		options      HTTPOptions
		header       bool
		status, code int
		list         bool
	}{
		{"keyed list", "events/list", HTTPOptions{APIKey: "fixture-key"}, false, http.StatusNotFound, -32601, false},
		{"keyed readonly subscribe", "events/subscribe", HTTPOptions{APIKey: "fixture-key"}, false, http.StatusNotFound, -32601, false},
		{"keyed readonly unsubscribe", "events/unsubscribe", HTTPOptions{APIKey: "fixture-key"}, true, http.StatusNotFound, -32601, false},
		{"keyless list", "events/list", HTTPOptions{AllowWrites: true}, false, http.StatusNotFound, -32601, false},
		{"keyless subscribe", "events/subscribe", HTTPOptions{AllowWrites: true}, false, http.StatusNotFound, -32601, false},
		{"keyless unsubscribe", "events/unsubscribe", HTTPOptions{AllowWrites: true}, false, http.StatusNotFound, -32601, false},
		{"missing name header", "events/subscribe", HTTPOptions{APIKey: "fixture-key", AllowWrites: true}, false, http.StatusBadRequest, -32020, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			backend := &eventTestBackend{}
			params := map[string]any{"_meta": modernRequestMeta()}
			if tc.method != "events/list" {
				params["name"] = mcpevents.Name
				params["arguments"] = map[string]any{"source_id": 1}
				params["delivery"] = map[string]any{"mode": "webhook", "url": "https://example.com/hook", "secret": "whsec_YWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFh"}
			}
			body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": tc.method, "params": params})
			require.NoError(err)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Mcp-Protocol-Version", modernProtocolVersion)
			req.Header.Set("Mcp-Method", tc.method)
			if tc.header {
				req.Header.Set("Mcp-Name", mcpevents.Name)
			}
			if tc.options.APIKey != "" {
				req.Header.Set("Authorization", "Bearer "+tc.options.APIKey)
			}
			recorder := httptest.NewRecorder()
			newMCPHTTPServer(ServeOptions{Events: backend}, tc.options).Handler.ServeHTTP(recorder, req)
			require.Equal(tc.status, recorder.Code)
			var response rawRPCResponse
			require.NoError(json.Unmarshal(recorder.Body.Bytes(), &response))
			if tc.list {
				assert.Len(response.Result["events"], 1)
				assert.Equal(1, backend.calls)
			} else {
				assert.InDelta(tc.code, response.Error["code"], 0)
				assert.Zero(backend.calls)
			}
		})
	}
}

func TestEventsLegacyAndDelegatedDoNotReachBackend(t *testing.T) {
	for _, tc := range []struct {
		name              string
		legacy, delegated bool
	}{{"legacy", true, false}, {"delegated", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &eventTestBackend{}
			server := newMCPServer(ServeOptions{Events: backend, legacyHTTP: tc.legacy, DelegatedOnly: tc.delegated}, true)
			peer := newTask5RawStdioPeerWithServer(t, server)
			response := peer.call(t, `{"jsonrpc":"2.0","id":1,"method":"events/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
			require.NotNil(t, response.Error)
			assert.Equal(t, int64(-32601), response.Error.Code)
			assert.Zero(t, backend.calls)
		})
	}
}

func TestDelegatedHTTPEventsDoNotReachBackend(t *testing.T) {
	backend := &eventTestBackend{}
	h, closeHandler := NewHTTPHandler(ServeOptions{Events: backend, DelegatedOnly: true}, HTTPOptions{})
	defer closeHandler()
	body := `{"jsonrpc":"2.0","id":1,"method":"events/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}}}`
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Mcp-Protocol-Version", modernProtocolVersion)
	r.Header.Set("Mcp-Method", "events/list")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	assert.Contains(t, w.Body.String(), `"code":-32601`)
	assert.Zero(t, backend.calls)
	httpDiscovery := rawModernCall(t, ServeOptions{Events: &eventTestBackend{}, DelegatedOnly: true}, HTTPOptions{APIKey: "fixture-key"}, "server/discover", nil)
	require.Nil(t, httpDiscovery.Error)
	httpCaps, ok := httpDiscovery.Result["capabilities"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, httpCaps, "extensions")
}

func TestEventsDiscoveryAndLegacyWire(t *testing.T) {
	for _, requested := range []string{"2025-11-25", "2026-07-28"} {
		t.Run(requested, func(t *testing.T) {
			peer := newTask5RawStdioPeer(t, ServeOptions{Events: &eventTestBackend{}})
			initialized := peer.call(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":%q,"capabilities":{},"clientInfo":{"name":"fixture","version":"1"}}}`, requested))
			require.Nil(t, initialized.Error)
			assert.Equal(t, "2025-11-25", initialized.Result["protocolVersion"])
			caps, ok := initialized.Result["capabilities"].(map[string]any)
			require.True(t, ok)
			assert.NotContains(t, caps, "events")
			if extensions, ok := caps["extensions"].(map[string]any); ok {
				assert.NotContains(t, extensions, "io.modelcontextprotocol/events")
			}
			peer.writeLiteralLine(t, `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`)
			list := peer.call(t, `{"jsonrpc":"2.0","id":2,"method":"events/list"}`)
			require.NotNil(t, list.Error)
			assert.Equal(t, int64(-32601), list.Error.Code)
		})
	}
	modern := newTask5RawStdioPeer(t, ServeOptions{Events: &eventTestBackend{}})
	modernDiscover := modern.call(t, `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"fixture","version":"1"}}}}`)
	require.Nil(t, modernDiscover.Error)
	modernList := modern.call(t, `{"jsonrpc":"2.0","id":2,"method":"events/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	require.Nil(t, modernList.Error)
	assert.Equal(t, "complete", modernList.Result["resultType"])

	discover := rawModernCall(t, ServeOptions{Events: &eventTestBackend{}}, HTTPOptions{APIKey: "fixture-key", AllowWrites: true}, "server/discover", nil)
	require.Nil(t, discover.Error)
	modernCaps, ok := discover.Result["capabilities"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, modernCaps, "events")
	assert.Contains(t, modernCaps["extensions"], "io.modelcontextprotocol/events")
	assert.Equal(t, "complete", discover.Result["resultType"])

	delegated := newTask5RawStdioPeer(t, ServeOptions{Events: &eventTestBackend{}, DelegatedOnly: true})
	initDelegated := delegated.call(t, `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"fixture","version":"1"}}}}`)
	require.Nil(t, initDelegated.Error)
	delegatedCaps, ok := initDelegated.Result["capabilities"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, delegatedCaps["extensions"], "io.modelcontextprotocol/events")
}

func TestEventsDeliveryStatusUsesSEPCategories(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"dns_error", "connection_refused"},
		{"timeout", "timeout"},
		{"http_4xx", "http_4xx"},
		{"secret_unavailable", ""},
		{"person_unavailable", ""},
		{"http_3xx", ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			backend := &eventTestBackend{lastError: tc.input}
			params := map[string]any{"name": mcpevents.Name, "arguments": map[string]any{"source_id": 1}, "delivery": map[string]any{"mode": "webhook", "url": "https://example.com/hook", "secret": "whsec_YWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFh"}}
			response := rawModernCall(t, ServeOptions{Events: backend}, HTTPOptions{APIKey: "fixture-key", AllowWrites: true}, "events/subscribe", params)
			require.Nil(t, response.Error)
			status, ok := response.Result["deliveryStatus"].(map[string]any)
			require.True(t, ok)
			if tc.want == "" {
				assert.NotContains(t, status, "lastError")
			} else {
				assert.Equal(t, tc.want, status["lastError"])
			}
		})
	}
}

func TestEventsFinalWireEdges(t *testing.T) {
	for _, params := range []map[string]any{nil, {"cursor": "next"}} {
		response := rawModernCall(t, ServeOptions{Events: &eventTestBackend{}}, HTTPOptions{APIKey: "fixture-key", AllowWrites: true}, "events/list", params)
		assert.Equal(t, "complete", response.Result["resultType"])
	}
}

func TestEventsReadOnlyDoesNotAdvertise(t *testing.T) {
	backend := &eventTestBackend{}
	opts := ServeOptions{Events: backend}
	httpOpts := HTTPOptions{APIKey: "fixture-key"}
	discover := rawModernCall(t, opts, httpOpts, "server/discover", nil)
	caps, ok := discover.Result["capabilities"].(map[string]any)
	require.True(t, ok)
	if extensions, ok := caps["extensions"].(map[string]any); ok {
		assert.NotContains(t, extensions, "io.modelcontextprotocol/events")
	}
}

func TestEventsDisabledMapsToNotFound(t *testing.T) {
	err := rpcSubscribeError(&mcpevents.Error{Code: mcpevents.Unavailable, Reason: "disabled"}, "webhook")
	var rpcErr *jsonrpc.Error
	require.ErrorAs(t, err, &rpcErr)
	assert.Equal(t, int64(mcpevents.NotFound), rpcErr.Code)
	assert.JSONEq(t, `{"kind":"event"}`, string(rpcErr.Data))
}

func TestEventsNullTTLWire(t *testing.T) {
	backend := &eventTestBackend{}
	params := map[string]any{"name": mcpevents.Name, "arguments": map[string]any{"source_id": 1}, "delivery": map[string]any{"mode": "webhook", "url": "https://example.com/hook", "secret": "whsec_YWFhYWFhYWFhYWFhYWFhYWFhYWFhYWFh"}, "ttlMs": nil}
	response := rawModernCall(t, ServeOptions{Events: backend}, HTTPOptions{APIKey: "fixture-key", AllowWrites: true}, "events/subscribe", params)
	require.Nil(t, response.Error)
	assert.Equal(t, 30*24*time.Hour, backend.subscribe.TTL.Duration())
}
