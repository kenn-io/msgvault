package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

func TestDelegatedDraftRecoverRequiresActionPermission(t *testing.T) {
	t.Parallel()
	source := agentgrant.SourceRef{ID: 1, Type: "imap", Identifier: "alice@example.com"}
	assert.True(t, delegatedDraftAdmitted(
		DraftRecover,
		&agentgrant.Grant{Permissions: []agentgrant.Permission{agentgrant.PermissionDraftEdit}},
	))
	assert.True(t, delegatedDraftAdmitted(
		DraftRecover,
		&agentgrant.Grant{Permissions: []agentgrant.Permission{agentgrant.PermissionDraftDelete}},
	))
	assert.False(t, delegatedDraftAdmitted(
		DraftRecover,
		&agentgrant.Grant{Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate}, Sources: []agentgrant.SourceRef{source}},
	))
}

func TestDelegatedDraftLifecycleRequiresActionPermission(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		command     string
		permissions []agentgrant.Permission
		want        bool
	}{
		{name: "get with create", command: DraftGet, permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate}, want: true},
		{name: "get with edit", command: DraftGet, permissions: []agentgrant.Permission{agentgrant.PermissionDraftEdit}, want: true},
		{name: "get with delete", command: DraftGet, permissions: []agentgrant.Permission{agentgrant.PermissionDraftDelete}, want: true},
		{name: "get with no permission", command: DraftGet},
		{name: "edit with edit", command: DraftEdit, permissions: []agentgrant.Permission{agentgrant.PermissionDraftEdit}, want: true},
		{name: "edit with create", command: DraftEdit, permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate}},
		{name: "edit with delete", command: DraftEdit, permissions: []agentgrant.Permission{agentgrant.PermissionDraftDelete}},
		{name: "delete with delete", command: DraftDelete, permissions: []agentgrant.Permission{agentgrant.PermissionDraftDelete}, want: true},
		{name: "delete with create", command: DraftDelete, permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate}},
		{name: "delete with edit", command: DraftDelete, permissions: []agentgrant.Permission{agentgrant.PermissionDraftEdit}},
		{name: "send-as", command: DraftSendAs, permissions: []agentgrant.Permission{agentgrant.PermissionDraftDelete}},
		{name: "nil grant", command: DraftGet, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var grant *agentgrant.Grant
			if tc.name != "nil grant" {
				grant = &agentgrant.Grant{Permissions: tc.permissions}
			}
			assert.Equal(t, tc.want, delegatedDraftAdmitted(tc.command, grant))
		})
	}
}

// newDelegatedTestServer creates a server with agentGrants enabled and issues a grant.
func newDelegatedTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	return newDelegatedTestServerWithGate(t, nil)
}

func newDelegatedTestServerWithGate(t *testing.T, gate OperationGate) (*Server, string) {
	t.Helper()
	reg := agentgrant.NewRegistry()
	stub := &stubSourceStore{
		src: &store.Source{
			ID:         1,
			SourceType: "imap",
			Identifier: "alice@example.com",
		},
	}
	cfg := &config.Config{
		Server: config.ServerConfig{
			APIKey:      "test-owner-key",
			AgentAccess: true,
		},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config:        cfg,
		Store:         stub,
		Logger:        testLogger(),
		Scheduler:     newMockScheduler(),
		OperationGate: gate,
	})
	srv.agentGrants = reg

	// Issue a grant and return the secret
	srcRef := agentgrant.SourceRef{ID: 1, Type: "imap", Identifier: "alice@example.com"}
	_, secret, _, err := reg.Issue("test-agent", []agentgrant.Permission{agentgrant.PermissionDraftCreate}, []agentgrant.SourceRef{srcRef}, time.Time{})
	require.NoError(t, err)

	return srv, secret
}

func (s *stubSourceStore) RunDraft(_ context.Context, _ apiprotocol.DraftRequest, grant *agentgrant.Grant, _ func(CLIRunEvent) error) error {
	s.draftCalls++
	s.draftGrant = grant
	return nil
}

func TestDraftRouteAdmission(t *testing.T) {
	t.Parallel()
	gate := &recordingOperationGate{allow: true}
	srv, token := newDelegatedTestServerWithGate(t, gate)
	stub, ok := srv.store.(*stubSourceStore)
	require.True(t, ok)
	reader := newRemoteClientFixture(t, false)
	for _, tc := range []struct {
		op              string
		read, delegated bool
	}{
		{DraftGet, true, true}, {DraftSendAs, true, false},
		{DraftReply, false, true}, {DraftCompose, false, true}, {DraftForward, false, false},
		{DraftEdit, false, false}, {DraftDelete, false, false}, {DraftRecover, false, false},
	} {
		t.Run(tc.op, func(t *testing.T) {
			body, err := json.Marshal(apiprotocol.DraftRequest{Operation: tc.op})
			require.NoError(t, err)
			resp := reader.do(t, remoteClientTestReaderKey, http.MethodPost, "/api/v1/cli/draft", string(body))
			assert.Equal(t, http.StatusForbidden, resp.Code)
			for _, agent := range []bool{false, true} {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/draft", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				if agent {
					req.Header.Set(apiprotocol.AgentTokenHeader, token)
				} else {
					req.Header.Set("X-Api-Key", "test-owner-key")
				}
				before := stub.draftCalls
				begins, ends := gate.counts()
				w := httptest.NewRecorder()
				srv.Router().ServeHTTP(w, req)
				if agent && !tc.delegated {
					assert.Equal(t, http.StatusBadRequest, w.Code)
					assert.Contains(t, w.Body.String(), "command_not_allowed")
					assert.Equal(t, before, stub.draftCalls)
				} else {
					require.Equal(t, http.StatusOK, w.Code, w.Body.String())
					assert.Equal(t, before+1, stub.draftCalls)
					assert.Equal(t, agent, stub.draftGrant != nil)
					if !tc.read {
						begins++
						ends++
					}
				}
				gotBegins, gotEnds := gate.counts()
				assert.Equal(t, begins, gotBegins)
				assert.Equal(t, ends, gotEnds)
			}
		})
	}
}

func TestDraftRejectsCLIArgumentsAndInjectedOptions(t *testing.T) {
	t.Parallel()
	srv, token := newDelegatedTestServer(t)
	for _, tc := range []struct{ path, body, code string }{
		{"run", `{"args":["draft","reply","42","--body=hi"]}`, "command_not_allowed"},
		{"run", `{"args":["draft-get","d1"]}`, "command_not_allowed"},
		{"draft", `{"operation":"draft-get","draft_id":"d1","cwd":"."}`, "invalid_request"},
		{"draft", `{"operation":"draft-recover","draft_id":"d1","env":{"X":"y"}}`, "invalid_request"},
		{"draft", `{"operation":"draft-reply","grant":{}}`, "invalid_request"},
		{"draft", `{"operation":"draft-get","operation":"draft-delete"}`, "invalid_request"},
		{"draft", `{"operation":"draft-get"} {}`, "invalid_request"},
	} {
		for _, agent := range []bool{false, true} {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/"+tc.path, strings.NewReader(tc.body))
			r.Header.Set("Content-Type", "application/json")
			if agent {
				r.Header.Set(apiprotocol.AgentTokenHeader, token)
			} else {
				r.Header.Set("X-Api-Key", "test-owner-key")
			}
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, r)
			assert.Equal(t, http.StatusBadRequest, w.Code)
			var resp apiwire.ErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, tc.code, resp.Error)
		}
	}
	stub, ok := srv.store.(*stubSourceStore)
	require.True(t, ok)
	assert.Zero(t, stub.draftCalls)
}
