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

func TestGetPersonCardRejectsDelegatedAndRemoteCredentials(t *testing.T) {
	srv, grants := newTestServerWithAgentGrants(t)
	_, token, _, err := grants.Issue(
		"delegated-reader",
		[]agentgrant.Permission{agentgrant.PermissionMessageRead, agentgrant.PermissionCalendarEventRead},
		[]agentgrant.SourceRef{{ID: 1, Type: "gmail", Identifier: "owner@example.com"}},
		time.Now().Add(time.Hour),
	)
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/people/person:1/card", nil)
	req.Header.Set(apiprotocol.AgentTokenHeader, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code, "delegated token must not read person cards")

	remote := newRemoteClientFixture(t, true)
	rec = remote.do(t, remoteClientTestReaderKey, http.MethodGet, "/api/v1/people/person:1/card", "")
	assert.Equal(t, http.StatusForbidden, rec.Code, "remote client must not read person cards")
}
