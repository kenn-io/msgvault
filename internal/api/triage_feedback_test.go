package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestTriageFeedbackRequiresOwner(t *testing.T) {
	srv, reg := newTestServerWithAgentGrants(t)
	_, secret, _, err := reg.Issue("triage-agent", []agentgrant.Permission{agentgrant.PermissionMessageRead, agentgrant.PermissionDraftCreate}, []agentgrant.SourceRef{{ID: 1, Type: "imap", Identifier: "owner@example.test"}}, time.Time{})
	require.NoError(t, err)
	for method, path := range map[string]string{
		http.MethodPost: "/api/v1/triage-feedback", http.MethodGet: "/api/v1/triage-exclusions", http.MethodDelete: "/api/v1/triage-exclusions/1",
	} {
		for _, tc := range []struct {
			header, value string
			want          int
		}{
			{"", "", http.StatusUnauthorized}, {apiprotocol.AgentTokenHeader, secret, http.StatusUnauthorized}, {"Authorization", "Bearer owner-key", http.StatusServiceUnavailable},
		} {
			req := httptest.NewRequestWithContext(t.Context(), method, path, nil)
			req.RemoteAddr = "192.0.2.2:4242"
			if tc.header != "" {
				req.Header.Set(tc.header, tc.value)
			}
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			assert.Equal(t, tc.want, rec.Code, path+" "+rec.Body.String())
		}
	}
}

func TestTriageFeedbackInvalidRequests(t *testing.T) {
	backend := struct {
		*mockStore
		TriageFeedbackStore
	}{&mockStore{}, testutil.NewTestStore(t)}
	srv := NewServer(&config.Config{}, backend, nil, testLogger())
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "triage-feedback", `{"source":"human","identifier_type":"email","identifier":"ann@example.com"}`, 400},
		{"POST", "triage-feedback", `{"source":"rule","reconfirm_id":1}`, 400},
		{"GET", "triage-exclusions?identifier=ann", "", 400},
		{"GET", "triage-exclusions?category=one&category=two", "", 400},
		{"DELETE", "triage-exclusions/0", "", 400},
		{"DELETE", "triage-exclusions/1", "", 404},
	} {
		req := httptest.NewRequestWithContext(t.Context(), tc.method, "/api/v1/"+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		assert.Equal(t, tc.want, rec.Code, tc.path+" "+rec.Body.String())
	}
}
