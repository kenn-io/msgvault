package api

import (
	"context"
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
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/store"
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

func triageTestServer(t *testing.T) *Server {
	t.Helper()
	backend := struct {
		*mockStore
		TriageFeedbackStore
	}{&mockStore{}, testutil.NewTestStore(t)}
	cfg := &config.Config{HomeDir: t.TempDir()}
	cfg.Data.DataDir = t.TempDir()
	srv := NewServer(cfg, backend, nil, testLogger())
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	return srv
}

func TestTriageFeedbackInvalidRequests(t *testing.T) {
	srv := triageTestServer(t)
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "triage-feedback", `{"source":"human","identifier_type":"email","identifier":"ann@example.com"}`, 400},
		{"POST", "triage-feedback", `{"source":"rule","reconfirm_id":1}`, 400},
		{"POST", "triage-feedback", `{"source":"human","identifier_type":"email","identifier":"ann@example.com","category":"work","batch":null}`, 400},
		{"GET", "triage-exclusions?category=work;urgent", "", 400},
		{"GET", "triage-exclusions?category=%ZZ", "", 400},
		{"GET", "triage-exclusions?category=", "", 400},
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

func TestTriageFeedbackSafeDaemonErrors(t *testing.T) {
	srv := httptest.NewServer(triageTestServer(t).Router())
	t.Cleanup(srv.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: srv.URL, AllowInsecure: true, HTTPClient: srv.Client()})
	require.NoError(t, err)
	ctx := t.Context()
	in := store.TriageFeedbackInput{Source: "agent", Instructed: true, IdentifierType: "email", Identifier: "ann@example.com"}
	check := func(err error, code, advice string) {
		t.Helper()
		require.Error(t, err)
		safe := daemonclient.SafeMCPError(err).Error()
		assert.Contains(t, safe, code)
		assert.Contains(t, safe, advice)
		assert.NotContains(t, safe, "ann@example.com")
	}
	_, err = client.RecordTriageFeedback(ctx, in)
	check(err, "invalid_triage_category", "shared category")
	in.Category, in.ConversationID = "news", new(int64(999999))
	_, err = client.RecordTriageFeedback(ctx, in)
	check(err, "unknown_triage_conversation", "conversation_id")
	_, err = client.RecordTriageFeedback(ctx, store.TriageFeedbackInput{Source: "agent", Instructed: true, ReconfirmID: new(int64(1))})
	check(err, "invalid_triage_reconfirmation", "non-batch")
	_, err = client.ListTriageExclusions(ctx, store.TriageFilter{IdentifierType: "emial", Identifier: in.Identifier})
	check(err, "invalid_triage_feedback", "identifier type")
	check(client.RemoveTriageExclusion(ctx, 1), "exclusion_not_found", "active ID")
}
