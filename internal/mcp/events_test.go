package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/mcpevents"
	"go.kenn.io/msgvault/internal/query/querytest"
)

type stubEventsBackend struct {
	subCalls   []mcpevents.MCPEventsSubscribeRequest
	unsubCalls []mcpevents.MCPEventsUnsubscribeRequest
	subRes     mcpevents.MCPEventsSubscribeResult
	subErr     error
	unsubErr   error
}

func (s *stubEventsBackend) MCPEventsSubscribe(_ context.Context, req mcpevents.MCPEventsSubscribeRequest) (mcpevents.MCPEventsSubscribeResult, error) {
	s.subCalls = append(s.subCalls, req)
	return s.subRes, s.subErr
}

func (s *stubEventsBackend) MCPEventsUnsubscribe(_ context.Context, req mcpevents.MCPEventsUnsubscribeRequest) error {
	s.unsubCalls = append(s.unsubCalls, req)
	return s.unsubErr
}

func mcpTestSecret() string {
	return "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))
}

func postModernMCP(t *testing.T, handler http.Handler, protocolVersion, method, nameHeader, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if protocolVersion != "" {
		req.Header.Set("Mcp-Protocol-Version", protocolVersion)
	}
	if method != "" {
		req.Header.Set("Mcp-Method", method)
	}
	if nameHeader != "" {
		req.Header.Set("Mcp-Name", nameHeader)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestNativeEventsProtocolVersionAndWriteGating(t *testing.T) {
	backend := &stubEventsBackend{
		subRes: mcpevents.MCPEventsSubscribeResult{
			ID:            "sub_test_123",
			RefreshBefore: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
		},
	}
	opts := ServeOptions{
		Engine: &querytest.MockEngine{},
		Events: backend,
	}

	writeHandler, closeWrite := NewHTTPHandler(opts, HTTPOptions{AllowWrites: true})
	t.Cleanup(closeWrite)
	readHandler, closeRead := NewHTTPHandler(opts, HTTPOptions{AllowWrites: false})
	t.Cleanup(closeRead)

	// Modern writable server/discover advertises the events extension without altering SDK fields.
	discoverModern := `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	rec := postModernMCP(t, writeHandler, "2026-07-28", "server/discover", "", discoverModern)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), `"listChanged":false`)
	var initResp struct {
		Result struct {
			ResultType   string `json:"resultType"`
			Capabilities struct {
				Extensions map[string]map[string]any `json:"extensions"`
			} `json:"capabilities"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &initResp))
	assert.Equal(t, "complete", initResp.Result.ResultType)
	assert.Contains(t, initResp.Result.Capabilities.Extensions, eventsExtensionID)

	// Read-only HTTP handler does NOT advertise events capability and rejects events/subscribe.
	readRec := postModernMCP(t, readHandler, "2026-07-28", "server/discover", "", discoverModern)
	require.Equal(t, http.StatusOK, readRec.Code, readRec.Body.String())
	assert.NotContains(t, readRec.Body.String(), eventsExtensionID)

	subReq := `{"jsonrpc":"2.0","id":3,"method":"events/subscribe","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"name":"msgvault.messages.changed","arguments":{"conversation_id":7},"delivery":{"mode":"webhook","url":"https://hooks.example.com/events","secret":"` + mcpTestSecret() + `"}}}`
	readSubRec := postModernMCP(t, readHandler, "2026-07-28", "events/subscribe", mcpevents.EventName, subReq)
	var readSubErr struct {
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(readSubRec.Body.Bytes(), &readSubErr))
	assert.Equal(t, -32601, readSubErr.Error.Code)

	// Legacy protocol initialize does NOT advertise events capability.
	initLegacy := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
	legacyRec := postModernMCP(t, writeHandler, "2025-11-25", "initialize", "", initLegacy)
	require.Equal(t, http.StatusOK, legacyRec.Code, legacyRec.Body.String())
	assert.NotContains(t, legacyRec.Body.String(), eventsExtensionID)

	// Modern events/list returns msgvault.messages.changed.
	listReq := `{"jsonrpc":"2.0","id":2,"method":"events/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	listRec := postModernMCP(t, writeHandler, "2026-07-28", "events/list", "", listReq)
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	var listResp struct {
		Result struct {
			ResultType string                 `json:"resultType"`
			Events     []mcpevents.Definition `json:"events"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &listResp))
	assert.Equal(t, "complete", listResp.Result.ResultType)
	require.Len(t, listResp.Result.Events, 1)
	assert.Equal(t, mcpevents.EventName, listResp.Result.Events[0].Name)

	// Modern events/subscribe forwards ttlMs: null as MaxTTLMs, ignores cursor/maxAgeMs, and returns SEP-3415 result fields.
	subWithTTLNull := `{"jsonrpc":"2.0","id":3,"method":"events/subscribe","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"name":"msgvault.messages.changed","arguments":{"conversation_id":7},"delivery":{"mode":"webhook","url":"https://hooks.example.com/events","secret":"` + mcpTestSecret() + `"},"ttlMs":null,"cursor":"ignored","maxAgeMs":60000}}`
	subRec := postModernMCP(t, writeHandler, "2026-07-28", "events/subscribe", mcpevents.EventName, subWithTTLNull)
	require.Equal(t, http.StatusOK, subRec.Code, subRec.Body.String())
	require.Len(t, backend.subCalls, 1)
	assert.Equal(t, int64(7), backend.subCalls[0].Arguments.ConversationID)
	require.NotNil(t, backend.subCalls[0].TTLMs)
	assert.Equal(t, mcpevents.MaxTTLMs, *backend.subCalls[0].TTLMs)
	var subResp struct {
		Result struct {
			ID             string  `json:"id"`
			ResultType     string  `json:"resultType"`
			Cursor         *string `json:"cursor"`
			Truncated      bool    `json:"truncated"`
			DeliveryStatus struct {
				Active bool `json:"active"`
			} `json:"deliveryStatus"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))
	assert.Equal(t, "sub_test_123", subResp.Result.ID)
	assert.Equal(t, "complete", subResp.Result.ResultType)
	assert.Nil(t, subResp.Result.Cursor)
	assert.False(t, subResp.Result.Truncated)
	assert.True(t, subResp.Result.DeliveryStatus.Active)

	// Base64-encoded Mcp-Name header works on events/unsubscribe.
	unsubReq := `{"jsonrpc":"2.0","id":4,"method":"events/unsubscribe","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"name":"msgvault.messages.changed","arguments":{"conversation_id":7},"delivery":{"mode":"webhook","url":"https://hooks.example.com/events"}}}`
	b64Header := "=?base64?" + base64.StdEncoding.EncodeToString([]byte(mcpevents.EventName)) + "?="
	unsubRec := postModernMCP(t, writeHandler, "2026-07-28", "events/unsubscribe", b64Header, unsubReq)
	require.Equal(t, http.StatusOK, unsubRec.Code, unsubRec.Body.String())
	require.Len(t, backend.unsubCalls, 1)

	// Missing or mismatched Mcp-Name returns HTTP 400 with JSON-RPC -32020 HeaderMismatch.
	mismatchRec := postModernMCP(t, writeHandler, "2026-07-28", "events/subscribe", "wrong.event", subReq)
	assert.Equal(t, http.StatusBadRequest, mismatchRec.Code)
	var errResp struct {
		Error struct {
			Code    int               `json:"code"`
			Message string            `json:"message"`
			Data    map[string]string `json:"data"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(mismatchRec.Body.Bytes(), &errResp))
	assert.Equal(t, codeHeaderMismatch, errResp.Error.Code)
	assert.Equal(t, "HeaderMismatch", errResp.Error.Message)
	assert.Equal(t, "Mcp-Name", errResp.Error.Data["header"])

	// Disabled daemon maps to SEP-3415 -32023 NotFound on subscribe.
	backend.subErr = &mcpevents.Error{Status: http.StatusServiceUnavailable, Reason: "disabled"}
	disabledRec := postModernMCP(t, writeHandler, "2026-07-28", "events/subscribe", mcpevents.EventName, subReq)
	require.Equal(t, http.StatusOK, disabledRec.Code, disabledRec.Body.String())
	require.NoError(t, json.Unmarshal(disabledRec.Body.Bytes(), &errResp))
	assert.Equal(t, codeNotFound, errResp.Error.Code)
	assert.Equal(t, "NotFound", errResp.Error.Message)
	assert.Equal(t, "event", errResp.Error.Data["kind"])

	// Unsupported delivery mode maps to SEP-3415 -32026 Unsupported with deliveryMode value.
	backend.subErr = &mcpevents.Error{Status: http.StatusBadRequest, Reason: "unsupported_delivery"}
	streamReq := `{"jsonrpc":"2.0","id":5,"method":"events/subscribe","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},"name":"msgvault.messages.changed","arguments":{"conversation_id":7},"delivery":{"mode":"stream","url":"https://hooks.example.com/events","secret":"` + mcpTestSecret() + `"}}}`
	unsupportedRec := postModernMCP(t, writeHandler, "2026-07-28", "events/subscribe", mcpevents.EventName, streamReq)
	require.Equal(t, http.StatusOK, unsupportedRec.Code, unsupportedRec.Body.String())
	require.NoError(t, json.Unmarshal(unsupportedRec.Body.Bytes(), &errResp))
	assert.Equal(t, codeUnsupported, errResp.Error.Code)
	assert.Equal(t, "Unsupported", errResp.Error.Message)
	assert.Equal(t, "deliveryMode", errResp.Error.Data["feature"])
	assert.Equal(t, "stream", errResp.Error.Data["value"])
}

func TestNativeEventsExcludedFromDelegatedStdio(t *testing.T) {
	opts := ServeOptions{
		Engine:        &querytest.MockEngine{},
		DelegatedOnly: true,
		Events:        &stubEventsBackend{},
	}
	peer := newTask5RawStdioPeer(t, opts)
	discover := peer.call(t, `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	require.Nil(t, discover.Error)
	rawDiscover, err := json.Marshal(discover.Result)
	require.NoError(t, err)
	assert.NotContains(t, string(rawDiscover), eventsExtensionID)
	list := peer.call(t, `{"jsonrpc":"2.0","id":2,"method":"events/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	require.NotNil(t, list.Error)
	assert.Equal(t, int64(-32601), list.Error.Code)
}
