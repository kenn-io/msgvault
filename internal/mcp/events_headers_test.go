package mcp

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEventsNameGuardRejectsBeforeHandler(t *testing.T) {
	for _, tc := range []struct {
		name, header, body string
		status             int
		called             bool
	}{
		{"missing", "", `{"jsonrpc":"2.0","id":1,"method":"events/subscribe","params":{"name":"msgvault.messages.changed"}}`, 400, false},
		{"mismatch", "other", `{"jsonrpc":"2.0","id":1,"method":"events/subscribe","params":{"name":"msgvault.messages.changed"}}`, 400, false},
		{"duplicate", "msgvault.messages.changed", `{"jsonrpc":"2.0","id":1,"method":"events/subscribe","params":{"name":"msgvault.messages.changed","name":"other"}}`, 204, true},
		{"missing name", "msgvault.messages.changed", `{"jsonrpc":"2.0","id":1,"method":"events/subscribe","params":{}}`, 204, true},
		{"non-string name", "msgvault.messages.changed", `{"jsonrpc":"2.0","id":1,"method":"events/subscribe","params":{"name":3}}`, 204, true},
		{"malformed", "msgvault.messages.changed", `{`, 204, true},
		{"matching", "msgvault.messages.changed", `{"jsonrpc":"2.0","id":1,"method":"events/subscribe","params":{"name":"msgvault.messages.changed"}}`, 204, true},
		{"encoded matching", "=?base64?" + base64.StdEncoding.EncodeToString([]byte("msgvault.messages.changed")) + "?=", `{"jsonrpc":"2.0","id":1,"method":"events/subscribe","params":{"name":"msgvault.messages.changed"}}`, 204, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			h := eventsNameHeaderHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true; w.WriteHeader(http.StatusNoContent) }))
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(tc.body))
			r.Header.Set("Mcp-Protocol-Version", modernProtocolVersion)
			r.Header.Set("Mcp-Method", "events/subscribe")
			r.Header.Set("Mcp-Name", tc.header)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			assert.Equal(t, tc.status, w.Code)
			assert.Equal(t, tc.called, called)
			if !tc.called {
				assert.Contains(t, w.Body.String(), `-32020`)
			}
		})
	}
}

func TestEventsMalformedNameUsesRequestError(t *testing.T) {
	for _, method := range []string{"events/subscribe", "events/unsubscribe"} {
		for _, tc := range []struct {
			name, params string
			want         int
		}{
			{"missing", `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}`, -32602},
			{"non-string", `{"name":3,"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}`, -32602},
			{"unknown", `{"name":"unknown","_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}`, -32023},
		} {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				h, closeHandler := NewHTTPHandler(ServeOptions{Events: &eventTestBackend{}}, HTTPOptions{AllowWrites: true})
				defer closeHandler()
				body := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":` + tc.params + `}`
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Accept", "application/json, text/event-stream")
				r.Header.Set("Mcp-Protocol-Version", modernProtocolVersion)
				r.Header.Set("Mcp-Method", method)
				if tc.name == "unknown" {
					r.Header.Set("Mcp-Name", "unknown")
				} else {
					r.Header.Set("Mcp-Name", "msgvault.messages.changed")
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				var response struct {
					Error struct {
						Code int `json:"code"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
				assert.Equal(t, tc.want, response.Error.Code, "%s", w.Body.String())
			})
		}
	}
}
