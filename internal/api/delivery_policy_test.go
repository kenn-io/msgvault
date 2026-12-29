package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/apiprotocol"
)

func TestDeliveryPolicyAPIRequiresOwner(t *testing.T) {
	srv, reg := newTestServerWithAgentGrants(t)
	_, secret, _, err := reg.Issue("delivery-agent",
		[]agentgrant.Permission{agentgrant.PermissionMessageRead, agentgrant.PermissionDraftCreate},
		[]agentgrant.SourceRef{{ID: 1, Type: "imap", Identifier: "owner@example.test"}}, time.Time{})
	require.NoError(t, err)

	for _, path := range []string{"/api/v1/people/delivery-policy/read", "/api/v1/people/delivery-policy/write"} {
		for _, tc := range []struct {
			name, header, value string
			want                int
		}{
			{"anonymous", "", "", http.StatusUnauthorized},
			{"delegated", apiprotocol.AgentTokenHeader, secret, http.StatusUnauthorized},
			{"owner unavailable backend", "Authorization", "Bearer owner-key", http.StatusServiceUnavailable},
		} {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader([]byte(`{}`)))
			req.RemoteAddr = "192.0.2.2:4242"
			req.Header.Set("Content-Type", "application/json")
			if tc.header != "" {
				req.Header.Set(tc.header, tc.value)
			}
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			assert.Equal(t, tc.want, rec.Code, tc.name+" "+path+" "+rec.Body.String())
		}
	}
}
