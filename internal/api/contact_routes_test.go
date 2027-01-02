package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/apiprotocol"
)

func TestContactRoutesHTTPRequiresOwnerAndAvailableBackend(t *testing.T) {
	srv, reg := newTestServerWithAgentGrants(t)
	_, secret, _, err := reg.Issue("contact-lookup", []agentgrant.Permission{agentgrant.PermissionDraftCreate}, []agentgrant.SourceRef{{ID: 1, Type: "imap", Identifier: "owner@example.test"}}, time.Time{})
	require.NoError(t, err)
	for _, path := range []string{"/api/v1/people/contact-candidates?query=Avery", "/api/v1/people/messaging-routes?person_uid=synthetic"} {
		for _, test := range []struct {
			name, header, value string
			status              int
		}{
			{"anonymous", "", "", http.StatusUnauthorized},
			{"delegated", apiprotocol.AgentTokenHeader, secret, http.StatusUnauthorized},
			{"owner unavailable", "Authorization", "Bearer owner-key", http.StatusServiceUnavailable},
		} {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			req.RemoteAddr = "192.0.2.2:4242"
			if test.header != "" {
				req.Header.Set(test.header, test.value)
			}
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			assert.Equal(t, test.status, w.Code, test.name+" "+w.Body.String())
		}
	}
}
